// Package service implements PDM application flows over the store and bare Git
// storage.
package service

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"crypto/x509"
	"encoding/hex"
	"fmt"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/keyring"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/store"
)

// Service coordinates domain validation, persistence, object storage, and bare
// Git repository operations.
type Service struct {
	store               *store.Store
	gitRoot             string
	objects             objstore.Store
	presigner           *objstore.Presigner
	urlSigner           objstore.URLSigner
	serverConfig        *serverconfig.Manager
	setupFinishMu       sync.Mutex
	locks               *branchLocker
	pickSemaphore       chan struct{}
	notifications       *notificationHub
	notificationKeyring *keyring.Keyring
	notificationPolicy  NotificationDeliveryPolicy
	smtpRootCAs         *x509.CertPool
	webhookTransport    WebhookTransport
	emailTransport      EmailTransport

	runnerLegacyTokenEnabled bool
	runnerStaleAfter         time.Duration
	runnerOfflineAfter       time.Duration
	jobLeaseDuration         time.Duration
	staleJobPolicy           string

	startedAt           time.Time
	serverStatusMu      sync.Mutex
	serverEmail         ServerEmailConfig
	storageStatus       adminCheckState
	emailStatus         adminCheckState
	emailLastSentAt     *string
	storageTestActive   bool
	emailTestActive     bool
	storageOpCh         chan struct{}
	gitSizeWorkerWG     sync.WaitGroup
	loginThrottle       *loginThrottle
	authNow             func() time.Time
	verifyPasswordHook  func(encoded, password string) (bool, error)
	taskOnce            sync.Once
	taskMgr             *taskManager
	serverWebhookOnce   sync.Once
	serverWebhookMgr    *serverWebhookRuntime
	projectDeliveryOnce sync.Once
	projectDeliveryMgr  *projectDeliveryRuntime

	// mergeCrashHook is a test-only seam used to simulate process crashes at
	// deterministic merge stages. Production code leaves it nil.
	mergeCrashHook             func(stage string) error
	checkoutBranchHook         func(stage string) error
	checkoutAppendPreStoreHook func()
}

func (s *Service) callMergeCrashHook(stage string) error {
	if s.mergeCrashHook == nil {
		return nil
	}
	return s.mergeCrashHook(stage)
}

func (s *Service) callCheckoutBranchHook(stage string) error {
	if s.checkoutBranchHook == nil {
		return nil
	}
	return s.checkoutBranchHook(stage)
}

func (s *Service) callCheckoutAppendPreStoreHook() {
	if s.checkoutAppendPreStoreHook != nil {
		s.checkoutAppendPreStoreHook()
	}
}

// New builds a Service over the store, git root, object storage, and presigner
// with an ephemeral notification encryption key (process-local tests/dev).
func New(st *store.Store, gitRoot string, objects objstore.Store, presigner *objstore.Presigner) *Service {
	return NewWithNotificationKey(st, gitRoot, objects, presigner, nil)
}

// NewWithNotificationKey builds a Service using the provided notification
// endpoint encryption key material (derived to an AES-256 key). Production
// servers load a persistent key file; nil generates an ephemeral key.
func NewWithNotificationKey(st *store.Store, gitRoot string, objects objstore.Store, presigner *objstore.Presigner, notificationKey []byte) *Service {
	return NewWithObjectURLSigner(st, gitRoot, objects, presigner, nil, notificationKey)
}

// NewWithObjectURLSigner builds a Service where API-level local presign
// verification remains bound to the local HMAC presigner while generated
// object URLs use urlSigner (nil defaults to the local presigner). S3 mode
// passes a direct S3 SigV4 presigner here.
func NewWithObjectURLSigner(st *store.Store, gitRoot string, objects objstore.Store, presigner *objstore.Presigner, urlSigner objstore.URLSigner, notificationKey []byte) *Service {
	raw := notificationKey
	if len(raw) == 0 {
		raw = make([]byte, 32)
		_, _ = rand.Read(raw)
	}
	return NewWithObjectURLSignerAndNotificationKeyring(st, gitRoot, objects, presigner, urlSigner, keyring.NewSingle(keyring.LegacyID, raw))
}

// NewWithObjectURLSignerAndNotificationKeyring builds a Service using a raw
// local notification keyring. Each raw key is derived with SHA-256 exactly like
// legacy notification keys so v1 values remain decryptable across rotation.
func NewWithObjectURLSignerAndNotificationKeyring(st *store.Store, gitRoot string, objects objstore.Store, presigner *objstore.Presigner, urlSigner objstore.URLSigner, rawNotificationKeyring *keyring.Keyring) *Service {
	derived := (*keyring.Keyring)(nil)
	if rawNotificationKeyring != nil {
		derived = rawNotificationKeyring.Derive(func(raw []byte) []byte {
			sum := sha256.Sum256(raw)
			return sum[:]
		})
	} else {
		key := make([]byte, 32)
		_, _ = rand.Read(key)
		derived = keyring.NewSingle(keyring.LegacyID, key)
	}
	if urlSigner == nil {
		urlSigner = presigner
	}
	svc := &Service{
		store:                    st,
		gitRoot:                  gitRoot,
		objects:                  objects,
		presigner:                presigner,
		urlSigner:                urlSigner,
		locks:                    newBranchLocker(),
		pickSemaphore:            make(chan struct{}, 4),
		notifications:            newNotificationHub(),
		notificationKeyring:      derived,
		notificationPolicy:       defaultNotificationDeliveryPolicy(),
		webhookTransport:         newDefaultWebhookTransport(),
		emailTransport:           newDefaultEmailTransport(),
		runnerLegacyTokenEnabled: true,
		runnerStaleAfter:         defaultRunnerStaleAfter,
		runnerOfflineAfter:       defaultRunnerOfflineAfter,
		jobLeaseDuration:         JobTokenTTL,
		staleJobPolicy:           string(store.StaleJobPolicyRequeue),
		startedAt:                time.Now().UTC(),
		storageOpCh:              make(chan struct{}, 1),
		loginThrottle:            newLoginThrottle(defaultLoginThrottleEntries),
	}
	svc.storageOpCh <- struct{}{}
	svc.restoreEmailLastSentAt()
	interruptCtx, interruptCancel := context.WithTimeout(context.Background(), 5*time.Second)
	_ = st.MarkInterruptedServerWebhookTests(interruptCtx, time.Now().UTC())
	interruptCancel()
	return svc
}

func (s *Service) ConfigureServerSettings(manager *serverconfig.Manager) {
	s.serverConfig = manager
}

// SaveServerSettings validates the complete server-wide settings and logo,
// writes one commit authored by actor, and updates the in-memory settings.
func (s *Service) SaveServerSettings(ctx context.Context, actor model.User, settings serverconfig.Settings, logo []byte) error {
	if s.serverConfig == nil {
		return model.NewError("storage_failed", "server settings are not configured")
	}
	return s.serverConfig.Save(ctx, actor, settings, logo)
}

func newLockGroupID() (string, error) {
	buf := make([]byte, 16)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("generate lock group id: %w", err)
	}
	return hex.EncodeToString(buf), nil
}

// RequestMeta carries request-origin context recorded in audit events.
type RequestMeta struct {
	Origin    audit.Origin
	IPAddress string
	UserAgent string
}

// CreateProjectInput is the raw API input for project creation.
type CreateProjectInput struct {
	Slug              string
	Name              string
	Visibility        string
	StorageQuotaBytes *int64
	StorageQuotaSet   bool
	OwnerID           *int64
}

// CreateRepositoryInput is the raw API input for repository creation.
type CreateRepositoryInput struct {
	Slug       string
	Visibility string
}

// CreateProject validates input and creates a project owned by actor.
func (s *Service) CreateProject(
	ctx context.Context,
	actor model.User,
	input CreateProjectInput,
	meta RequestMeta,
) (model.Project, error) {
	if err := model.ValidateSlug(input.Slug); err != nil {
		return model.Project{}, err
	}
	if err := model.ValidateName(input.Name); err != nil {
		return model.Project{}, err
	}
	if actor.ID <= 0 {
		return model.Project{}, model.ErrForbidden
	}
	defaults := s.serverDefaults()
	visibilityInput := strings.TrimSpace(input.Visibility)
	if visibilityInput == "" {
		visibilityInput = string(defaults.Project.Visibility)
	}
	visibility, err := model.ParseVisibility(visibilityInput)
	if err != nil {
		return model.Project{}, err
	}
	ownerID := actor.ID
	if input.OwnerID != nil {
		if !actor.IsInstanceAdmin {
			return model.Project{}, model.ErrForbidden
		}
		if *input.OwnerID <= 0 {
			return model.Project{}, model.NewError("invalid_request", "owner_id must be a positive user id")
		}
		ownerID = *input.OwnerID
	}
	quotaProvided := input.StorageQuotaSet || input.StorageQuotaBytes != nil
	if quotaProvided && !actor.IsInstanceAdmin {
		return model.Project{}, model.ErrForbidden
	}
	var quota *int64
	if quotaProvided {
		if input.StorageQuotaBytes != nil {
			if *input.StorageQuotaBytes < 0 {
				return model.Project{}, model.NewError("invalid_request", "storage_quota_bytes must be null or non-negative")
			}
			value := *input.StorageQuotaBytes
			quota = &value
		}
	} else {
		quota = s.defaultProjectStorageQuotaBytes()
	}
	maxRepositories := cloneInt64Pointer(defaults.Project.MaxRepositories.Value)
	defaultMaxProjects := cloneInt64Pointer(defaults.User.MaxProjects.Value)
	created, err := s.store.CreateProject(ctx, store.CreateProjectParams{
		Slug:               input.Slug,
		Name:               strings.TrimSpace(input.Name),
		Visibility:         visibility,
		OwnerID:            ownerID,
		ActorID:            actor.ID,
		StorageQuotaBytes:  quota,
		MaxRepositories:    maxRepositories,
		DefaultMaxProjects: defaultMaxProjects,
		Origin:             meta.Origin,
		IPAddress:          meta.IPAddress,
	})
	if err != nil {
		return model.Project{}, err
	}
	return s.bootstrapProjectConfiguration(ctx, actor, created, meta)
}

// GetProject returns one project by slug when the actor may see it.
func (s *Service) GetProject(ctx context.Context, actor model.User, slug string) (model.Project, error) {
	project, access, err := s.getProjectForActor(ctx, actor, slug)
	if err != nil {
		return model.Project{}, err
	}
	if !access.Visible {
		return model.Project{}, model.ErrForbidden
	}
	return project, nil
}

// ListProjects returns visible active projects in deterministic order for the
// actor (archived projects are excluded unless ListProjectsWithOptions is used).
func (s *Service) ListProjects(ctx context.Context, actor model.User) ([]model.Project, error) {
	return s.ListProjectsWithOptions(ctx, actor, false)
}

// CreateRepository validates input, creates the repository row, initializes its
// bare Git repository under <gitRoot>/<repo-id>.git on default branch main, and
// records the repo.created audit event.
func (s *Service) CreateRepository(
	ctx context.Context,
	actor model.User,
	projectSlug string,
	input CreateRepositoryInput,
	meta RequestMeta,
) (model.Repository, error) {
	if err := model.ValidateSlug(projectSlug); err != nil {
		return model.Repository{}, err
	}
	if err := model.ValidateSlug(input.Slug); err != nil {
		return model.Repository{}, err
	}
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.Repository{}, err
	}
	if access.Archived {
		return model.Repository{}, model.ErrProjectArchived
	}
	if !access.Visible || !access.allows(PermissionRepoAdmin) {
		return model.Repository{}, model.ErrForbidden
	}
	repoDefaults := s.serverDefaults().Repository
	defaultBranch := strings.TrimSpace(repoDefaults.MainBranch)
	if defaultBranch == "" {
		defaultBranch = serverconfig.DefaultMainBranch
	}
	visibility := model.VisibilityPrivate
	visibilityFollowsProject := false
	if strings.TrimSpace(input.Visibility) != "" {
		visibility, err = model.ParseVisibility(input.Visibility)
		if err != nil {
			return model.Repository{}, err
		}
	} else if repoDefaults.Visibility == "project" {
		visibility = project.Visibility
		visibilityFollowsProject = true
	}
	maxFileBytes := s.defaultMaxFileBytes()
	deleteMergedBranch := s.defaultDeleteMergedBranch()

	createdPath := ""
	repository, err := s.store.CreateRepository(ctx, store.CreateRepositoryParams{
		ProjectSlug:              projectSlug,
		Slug:                     input.Slug,
		DefaultBranch:            defaultBranch,
		Visibility:               visibility,
		VisibilityFollowsProject: visibilityFollowsProject,
		MaxFileBytes:             maxFileBytes,
		DeleteMergedBranch:       deleteMergedBranch,
		ActorID:                  actor.ID,
		Origin:                   meta.Origin,
		IPAddress:                meta.IPAddress,
	}, func(repoID int64) error {
		path, initErr := gitstore.InitBare(ctx, s.gitRoot, repoID, defaultBranch)
		if initErr != nil {
			return model.NewError("storage_failed", "bare git repository initialization failed")
		}
		createdPath = path
		return nil
	})
	if err != nil {
		if createdPath != "" {
			_ = os.RemoveAll(createdPath)
		}
		return model.Repository{}, err
	}
	now := time.Now().UTC()
	s.enqueueNotificationBestEffort(ctx, NotificationEvent{
		ProjectID: repository.ProjectID, RepoID: repository.ID, ActorID: actor.ID,
		EventType: "repo.created", TargetType: "repository", TargetID: strconv.FormatInt(repository.ID, 10),
		Summary: fmt.Sprintf("created repository %s", repository.Slug),
		Diff: map[string]any{
			"slug": repository.Slug, "visibility": string(repository.Visibility), "default_branch": repository.DefaultBranch,
		},
	}, now)
	return repository, nil
}

// GetRepository returns one readable repository by project slug and repo slug.
func (s *Service) GetRepository(ctx context.Context, actor model.User, projectSlug, repoSlug string) (model.Repository, error) {
	repo, err := s.store.GetRepositoryBySlug(ctx, projectSlug, repoSlug)
	if err != nil {
		return model.Repository{}, err
	}
	project, err := s.store.GetProjectByID(ctx, repo.ProjectID)
	if err != nil {
		return model.Repository{}, err
	}
	decision, err := s.evaluateRepoAccess(ctx, actor, repo, project)
	if err != nil {
		return model.Repository{}, err
	}
	if !decision.Visible || !decision.ReadAllowed {
		return model.Repository{}, model.ErrForbidden
	}
	return repo, nil
}

// ListRepositories returns readable active repositories of a project in
// deterministic order (archived repositories/projects excluded unless
// ListRepositoriesWithOptions is used).
func (s *Service) ListRepositories(ctx context.Context, actor model.User, projectSlug string) ([]model.Repository, error) {
	return s.ListRepositoriesWithOptions(ctx, actor, projectSlug, false)
}
