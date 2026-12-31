package runner

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"parametron/internal/pdm/model"
)

// Worker registers a runner with PDM, heartbeats, polls for jobs, and runs the
// configured executors.
type Worker struct {
	Config            Config
	Client            *Client
	Executor          *EngineExecutor
	ShellExecutor     *ShellExecutor
	ContainerExecutor *ContainerExecutor
	ContainerRuntime  ContainerRuntime

	// Internal hooks and timing overrides (zero values use production defaults).
	stateStore       *stateStore
	messages         *messageLog
	freeCADBin       string
	freeCADTimeout   time.Duration
	maxBackoff       time.Duration
	refusedRetry     time.Duration
	failedHBInterval time.Duration
	failedCheckRetry time.Duration
	isRootFunc       func() bool
	checkFunc        func(ctx context.Context, storageOrigin *string) selfCheckResult
	onReady          func(runnerID int64, name string)
	fatalErr         error

	nameNotFoundExitAfter time.Duration
	nameNotFoundWatcher   *nameNotFoundWatcher
	nameNotFoundMu        sync.Mutex
	nameNotFoundExpired   bool
	nameNotFoundExitHost  string
}

// NewWorker builds a Worker from config.
func NewWorker(cfg Config) *Worker {
	client := &Client{
		BaseURL:             strings.TrimRight(cfg.PDMURL, "/"),
		Token:               cfg.Token,
		HTTP:                &http.Client{},
		TransferIdleTimeout: cfg.TransferIdleTimeout,
	}
	interpreter := cfg.ShellInterpreter
	if strings.TrimSpace(interpreter) == "" {
		interpreter = DefaultShellInterpreter
	}
	containerRuntime := cfg.ContainerRuntime
	if strings.TrimSpace(containerRuntime) == "" {
		containerRuntime = DefaultContainerRuntime
	}
	return &Worker{
		Config:            cfg,
		Client:            client,
		Executor:          &EngineExecutor{EngineBin: cfg.EngineBin, Client: client},
		ShellExecutor:     &ShellExecutor{Client: client, Interpreter: interpreter},
		ContainerExecutor: &ContainerExecutor{Client: client, Runtime: CommandContainerRuntime{RuntimeBin: containerRuntime}},
	}
}

func (w *Worker) effectiveMessages() *messageLog {
	if w.messages == nil {
		w.messages = newMessageLog()
	}
	return w.messages
}

func (w *Worker) effectiveStateStore() *stateStore {
	if w.stateStore == nil {
		dir := w.Config.DataDir
		if strings.TrimSpace(dir) == "" {
			dir = DefaultDataDir
		}
		w.stateStore = newStateStore(dir)
	}
	return w.stateStore
}

func (w *Worker) effectiveIsRoot() bool {
	if w.isRootFunc != nil {
		return w.isRootFunc()
	}
	return isRoot()
}

func (w *Worker) effectiveMaxBackoff() time.Duration {
	if w.maxBackoff > 0 {
		return w.maxBackoff
	}
	return defaultMaxBackoff
}

func (w *Worker) effectiveRefusedRetry() time.Duration {
	if w.refusedRetry > 0 {
		return w.refusedRetry
	}
	return defaultRefusedRetry
}

func (w *Worker) effectiveFailedHBInterval() time.Duration {
	if w.failedHBInterval > 0 {
		return w.failedHBInterval
	}
	return defaultFailedHBInterval
}

func (w *Worker) effectiveFailedCheckRetry() time.Duration {
	if w.failedCheckRetry > 0 {
		return w.failedCheckRetry
	}
	return defaultFailedCheckRetry
}

func (w *Worker) effectiveFreeCADTimeout() time.Duration {
	if w.freeCADTimeout > 0 {
		return w.freeCADTimeout
	}
	return defaultFreeCADTimeout
}

func (w *Worker) effectiveNameNotFoundExitAfter() time.Duration {
	if w.nameNotFoundExitAfter > 0 {
		return w.nameNotFoundExitAfter
	}
	return defaultNameNotFoundExitAfter
}

func (w *Worker) prepareJobUser() (*jobUser, error) {
	msgLog := w.effectiveMessages()
	if !w.effectiveIsRoot() {
		msgLog.Say(msgNotRoot)
		return nil, nil
	}
	if strings.TrimSpace(w.Config.JobUser) == "" {
		if w.Config.usesJoinMode {
			return nil, errors.New("--job-user is required when running as root")
		}
		slog.Warn("runner is running as root without --job-user; jobs run as root")
		return nil, nil
	}
	user, err := resolveJobUser(w.Config.JobUser)
	if err != nil {
		return nil, err
	}
	return user, nil
}

func (w *Worker) applyJobUser(user *jobUser) {
	if w.Executor != nil {
		w.Executor.JobUser = user
	}
	if w.ShellExecutor != nil {
		w.ShellExecutor.JobUser = user
	}
}

func (w *Worker) runCheck(ctx context.Context, storageOrigin *string, user *jobUser) selfCheckResult {
	if w.checkFunc != nil {
		return w.checkFunc(ctx, storageOrigin)
	}
	return runSelfCheck(ctx, w.Client.httpClient(), storageOrigin, w.freeCADBin, w.effectiveFreeCADTimeout(), user)
}

// Run registers the runner and processes jobs until the context is canceled or
// one cycle completes in once mode.
func (w *Worker) Run(ctx context.Context) error {
	if err := cleanJobsDirectory(w.Config.WorkDir); err != nil {
		return fmt.Errorf("clean work directory jobs: %w", err)
	}
	jobUser, err := w.prepareJobUser()
	if err != nil {
		return err
	}
	w.applyJobUser(jobUser)

	runCtx, cancelRun := context.WithCancel(ctx)
	defer cancelRun()
	w.nameNotFoundMu.Lock()
	w.nameNotFoundExpired = false
	w.nameNotFoundExitHost = ""
	w.nameNotFoundMu.Unlock()
	watcher := newNameNotFoundWatcher(w.Config.ExitOnNameNotFound, w.effectiveNameNotFoundExitAfter(), func(host string) {
		w.expireNameNotFound(host, cancelRun)
	})
	w.nameNotFoundWatcher = watcher
	if watcher.enabled {
		w.installNameNotFoundObserver(watcher)
	}

	var runErr error
	if w.Config.usesJoinMode {
		runErr = w.runJoinMode(runCtx, jobUser)
	} else {
		runErr = w.runLegacyMode(runCtx)
	}
	watcher.Stop()

	w.nameNotFoundMu.Lock()
	expired := w.nameNotFoundExpired
	host := w.nameNotFoundExitHost
	w.nameNotFoundMu.Unlock()
	if expired {
		return fmt.Errorf("%s: %s", host, msgRestartingForDNS)
	}
	return runErr
}

func (w *Worker) installNameNotFoundObserver(watcher *nameNotFoundWatcher) {
	if w.Client == nil {
		return
	}
	if w.Client.HTTP == nil {
		w.Client.HTTP = &http.Client{}
	}
	base := w.Client.HTTP.Transport
	if existing, ok := base.(*nameNotFoundObservingTransport); ok {
		base = existing.base
	}
	w.Client.HTTP.Transport = &nameNotFoundObservingTransport{base: base, watcher: watcher}
}

func (w *Worker) expireNameNotFound(host string, cancelRun context.CancelFunc) {
	w.nameNotFoundMu.Lock()
	if w.nameNotFoundExpired {
		w.nameNotFoundMu.Unlock()
		return
	}
	w.nameNotFoundExpired = true
	w.nameNotFoundExitHost = host
	w.nameNotFoundMu.Unlock()

	msgLog := w.effectiveMessages()
	msgLog.Say(formatNameNotFound(host))
	msgLog.Say(msgRestartingForDNS)
	if cancelRun != nil {
		cancelRun()
	}
}

func (w *Worker) runLegacyMode(ctx context.Context) error {
	capabilities := w.effectiveCapabilities()
	registration, err := w.Client.Register(ctx, RegistrationRequest{
		Name:          w.Config.Name,
		OS:            w.Config.OS,
		EngineVersion: w.Config.EngineVersion,
		Adapters:      w.Config.Adapters,
		Capabilities:  capabilities,
		LicenseSlots:  w.Config.LicenseSlots,
		Scope:         w.Config.Scope,
	})
	if err != nil {
		return fmt.Errorf("register runner: %w", err)
	}
	runnerID := registration.ID
	if strings.TrimSpace(registration.RunnerToken) != "" {
		// Adopt the per-runner credential issued by registration (legacy
		// shared-token migration path) for subsequent heartbeat/pick calls.
		w.Client.Token = registration.RunnerToken
	}
	slog.Info("parametron-runner registered", "runner_id", runnerID, "name", registration.Name)
	if err := w.Client.Heartbeat(ctx, runnerID); err != nil {
		return fmt.Errorf("heartbeat runner: %w", err)
	}

	heartbeatCtx, stopHeartbeat := context.WithCancel(ctx)
	var heartbeatWG sync.WaitGroup
	heartbeatWG.Add(1)
	go func() {
		defer heartbeatWG.Done()
		w.heartbeatLoop(heartbeatCtx, runnerID, nil, nil)
	}()
	defer func() {
		stopHeartbeat()
		heartbeatWG.Wait()
	}()

	if w.Config.Once {
		job, err := w.Client.Pick(ctx, runnerID)
		if err != nil {
			return fmt.Errorf("pick task: %w", err)
		}
		if job == nil {
			return nil
		}
		return w.processJob(ctx, job)
	}

	pollTicker := time.NewTicker(w.Config.PollInterval)
	defer pollTicker.Stop()

	w.pollOnce(ctx, runnerID)
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-pollTicker.C:
			w.pollOnce(ctx, runnerID)
		}
	}
}

func (w *Worker) runJoinMode(ctx context.Context, user *jobUser) error {
	store := w.effectiveStateStore()
	msgLog := w.effectiveMessages()

	saved, err := store.loadState()
	if err != nil {
		return err
	}
	joinKey := strings.TrimSpace(w.Config.JoinKey)
	if joinKey == "" && saved == nil {
		return errors.New(msgNoJoinKey)
	}

	var backoff time.Duration
	sleepWithCtx := func(d time.Duration) bool {
		timer := time.NewTimer(d)
		defer timer.Stop()
		select {
		case <-ctx.Done():
			return false
		case <-timer.C:
			return true
		}
	}

	// Ensure we have valid saved state matching any provided join key.
	var activeState *RunnerState
	var serverURL string
	needJoin := false
	var joinKeyHash string
	if joinKey != "" {
		joinKeyHash = hashJoinKey(joinKey)
		if saved == nil || saved.JoinKeyHash != joinKeyHash {
			needJoin = true
		}
	}
	if needJoin {
		serverURL = strings.TrimRight(strings.TrimSpace(w.Config.PDMURL), "/")
		if serverURL == "" && saved != nil {
			serverURL = strings.TrimRight(strings.TrimSpace(saved.Server), "/")
		}
		if serverURL == "" {
			return errors.New("server address is required (set PARAMETRON_SERVER or --pdm-url)")
		}
		for {
			if ctx.Err() != nil {
				return nil
			}
			w.Client.BaseURL = serverURL
			token, tokErr := w.loadOrCreatePendingToken(store, serverURL, joinKeyHash)
			if tokErr != nil {
				// Disk full or unwritable data directory while saving token before join.
				return tokErr
			}
			joinResp, joinErr := w.Client.Join(ctx, joinKey, token)
			if joinErr != nil {
				if ctx.Err() != nil {
					return nil
				}
				msg, refused := classifyJoinOrServerError(serverURL, joinErr)
				if msg != "" {
					msgLog.Say(msg)
				} else {
					slog.Warn("runner join failed", "error", joinErr)
				}
				var wait time.Duration
				if refused {
					wait = w.effectiveRefusedRetry()
					backoff = 0
				} else {
					backoff = nextBackoff(backoff, w.effectiveMaxBackoff())
					wait = backoff
				}
				if !sleepWithCtx(wait) {
					return nil
				}
				continue
			}
			newState := RunnerState{
				Server:      serverURL,
				Token:       token,
				RunnerID:    joinResp.RunnerID,
				JoinKeyHash: joinKeyHash,
			}
			if saveErr := store.saveState(newState); saveErr != nil {
				// Keep pending-join.json intact so a retry uses the same token.
				return saveErr
			}
			store.removePending()
			activeState = &newState
			backoff = 0
			break
		}
	} else {
		activeState = saved
		serverURL = strings.TrimRight(strings.TrimSpace(w.Config.PDMURL), "/")
		if serverURL == "" {
			serverURL = strings.TrimRight(strings.TrimSpace(saved.Server), "/")
		}
		if serverURL == "" {
			return errors.New("server address is required (set PARAMETRON_SERVER or --pdm-url)")
		}
	}

	w.Client.BaseURL = serverURL
	w.Client.Token = activeState.Token
	serverDirty := serverURL != strings.TrimRight(strings.TrimSpace(activeState.Server), "/")

	for {
		if ctx.Err() != nil {
			return nil
		}
		proto := model.RunnerProtocolVersion
		pendingCheck := &model.RunnerCheck{Status: model.RunnerCheckPending}
		reg, regErr := w.Client.Register(ctx, RegistrationRequest{
			OS:            w.Config.OS,
			EngineVersion: w.Config.EngineVersion,
			Adapters:      w.Config.Adapters,
			Capabilities:  w.effectiveCapabilities(),
			LicenseSlots:  w.Config.LicenseSlots,
			Protocol:      &proto,
			Version:       Version,
			Check:         pendingCheck,
		})
		if regErr != nil {
			if ctx.Err() != nil {
				return nil
			}
			msg, refused := classifyJoinOrServerError(serverURL, regErr)
			if msg != "" {
				msgLog.Say(msg)
			} else {
				slog.Warn("runner registration failed", "error", regErr)
			}
			var wait time.Duration
			if refused {
				wait = w.effectiveRefusedRetry()
				backoff = 0
			} else {
				backoff = nextBackoff(backoff, w.effectiveMaxBackoff())
				wait = backoff
			}
			if !sleepWithCtx(wait) {
				return nil
			}
			continue
		}
		backoff = 0
		if serverDirty {
			activeState.Server = serverURL
			if saveErr := store.saveState(*activeState); saveErr != nil {
				return saveErr
			}
			serverDirty = false
		}
		runnerID := reg.ID
		runnerName := reg.Name
		storageOrigin := reg.StorageOrigin

		// Run initial check (after join and at every start).
		checkRes := w.runCheck(ctx, storageOrigin, user)
		if ctx.Err() != nil {
			return nil
		}
		if _, err := w.Client.Register(ctx, RegistrationRequest{
			OS:            w.Config.OS,
			EngineVersion: w.Config.EngineVersion,
			Adapters:      w.Config.Adapters,
			Capabilities:  w.effectiveCapabilities(),
			LicenseSlots:  w.Config.LicenseSlots,
			Protocol:      &proto,
			Version:       Version,
			CADVersion:    checkRes.CADVersion,
			Check:         checkRes.Check,
		}); err != nil {
			if ctx.Err() != nil {
				return nil
			}
			msg, refused := classifyJoinOrServerError(serverURL, err)
			if msg != "" {
				msgLog.Say(msg)
			}
			wait := w.effectiveRefusedRetry()
			if !refused {
				backoff = nextBackoff(backoff, w.effectiveMaxBackoff())
				wait = backoff
			}
			if !sleepWithCtx(wait) {
				return nil
			}
			continue
		}

		checkFailed := checkRes.Check != nil && checkRes.Check.Status != model.RunnerCheckPassed
		if checkFailed {
			if checkRes.LogMessage != "" {
				msgLog.Say(checkRes.LogMessage)
			}
		} else {
			msgLog.Say(formatReady(serverURL, runnerName))
			if w.onReady != nil {
				w.onReady(runnerID, runnerName)
			}
		}

		if w.Config.Once {
			if checkFailed {
				return nil
			}
			job, err := w.Client.Pick(ctx, runnerID)
			if err != nil {
				return fmt.Errorf("pick task: %w", err)
			}
			if job == nil {
				return nil
			}
			return w.processJob(ctx, job)
		}

		sessionOutcome := w.runConnectedSession(ctx, serverURL, runnerID, runnerName, storageOrigin, checkFailed, user)
		if ctx.Err() != nil {
			return nil
		}
		if sessionOutcome == sessionFatal {
			if w.fatalErr != nil {
				return w.fatalErr
			}
			return errors.New("runner stopped after fatal job process cleanup failure")
		}
		if sessionOutcome == sessionRefused {
			msgLog.Say(msgTokenRefused)
			if !sleepWithCtx(w.effectiveRefusedRetry()) {
				return nil
			}
		}
	}
}

type sessionExitReason int

const (
	sessionCanceled sessionExitReason = iota
	sessionRefused
	sessionFatal
)

func (w *Worker) runConnectedSession(ctx context.Context, serverURL string, runnerID int64, runnerName string, storageOrigin *string, checkFailed bool, user *jobUser) sessionExitReason {
	msgLog := w.effectiveMessages()
	checkNowCh := make(chan struct{}, 1)
	refusedCh := make(chan struct{}, 1)

	hbMode := make(chan time.Duration, 1)
	hbInterval := w.Config.HeartbeatInterval
	if checkFailed {
		hbInterval = w.effectiveFailedHBInterval()
	}

	var connMu sync.Mutex
	disconnected := false
	checkFailedState := checkFailed
	var pollBackoff time.Duration
	var nextPollAt time.Time

	markDisconnected := func(advancePollBackoff bool) {
		connMu.Lock()
		disconnected = true
		if advancePollBackoff {
			pollBackoff = nextBackoff(pollBackoff, w.effectiveMaxBackoff())
			nextPollAt = time.Now().Add(pollBackoff)
		}
		connMu.Unlock()
	}
	markConnected := func() {
		connMu.Lock()
		wasDisconnected := disconnected
		ready := !checkFailedState
		disconnected = false
		pollBackoff = 0
		nextPollAt = time.Time{}
		connMu.Unlock()
		if wasDisconnected && ready {
			msgLog.Say(formatReady(serverURL, runnerName))
			if w.onReady != nil {
				w.onReady(runnerID, runnerName)
			}
		}
	}
	setCheckFailed := func(failed bool) {
		connMu.Lock()
		checkFailedState = failed
		connMu.Unlock()
	}
	shouldSkipPoll := func() bool {
		connMu.Lock()
		skip := checkFailedState || (!nextPollAt.IsZero() && time.Now().Before(nextPollAt))
		connMu.Unlock()
		return skip
	}

	hbCtx, stopHB := context.WithCancel(ctx)
	var hbWG sync.WaitGroup
	hbWG.Add(1)
	go func() {
		defer hbWG.Done()
		w.heartbeatLoopDynamic(hbCtx, runnerID, hbInterval, hbMode, checkNowCh, refusedCh, serverURL, markDisconnected, markConnected)
	}()
	defer func() {
		stopHB()
		hbWG.Wait()
	}()

	setHBInterval := func(d time.Duration) {
		select {
		case hbMode <- d:
		default:
			select {
			case <-hbMode:
			default:
			}
			hbMode <- d
		}
	}

	pollTicker := time.NewTicker(w.Config.PollInterval)
	defer pollTicker.Stop()

	var retryTimer *time.Timer
	var retryCh <-chan time.Time
	resetRetryTimer := func(active bool) {
		if retryTimer != nil {
			if !retryTimer.Stop() {
				select {
				case <-retryTimer.C:
				default:
				}
			}
		}
		if active {
			if retryTimer == nil {
				retryTimer = time.NewTimer(w.effectiveFailedCheckRetry())
			} else {
				retryTimer.Reset(w.effectiveFailedCheckRetry())
			}
			retryCh = retryTimer.C
		} else {
			retryCh = nil
		}
	}
	defer func() {
		if retryTimer != nil {
			retryTimer.Stop()
		}
	}()
	resetRetryTimer(checkFailed)

	executeCheck := func() bool {
		res := w.runCheck(ctx, storageOrigin, user)
		if ctx.Err() != nil {
			return false
		}
		proto := model.RunnerProtocolVersion
		if res.CADVersion != "" {
			if _, err := w.Client.Register(ctx, RegistrationRequest{
				OS:            w.Config.OS,
				EngineVersion: w.Config.EngineVersion,
				Adapters:      w.Config.Adapters,
				Capabilities:  w.effectiveCapabilities(),
				LicenseSlots:  w.Config.LicenseSlots,
				Protocol:      &proto,
				Version:       Version,
				CADVersion:    res.CADVersion,
				Check:         res.Check,
			}); err != nil {
				if isTokenRefusedError(err) {
					return false
				}
				if msg, _ := classifyJoinOrServerError(serverURL, err); msg != "" {
					msgLog.Say(msg)
				}
				if isCertError(err) || isConnectionError(err) {
					markDisconnected(true)
				}
				checkFailed = true
				setCheckFailed(true)
				setHBInterval(w.effectiveFailedHBInterval())
				resetRetryTimer(true)
				return true
			}
		} else if _, err := w.Client.HeartbeatWithCheck(ctx, runnerID, res.Check); err != nil {
			if isTokenRefusedError(err) {
				return false
			}
			if msg, _ := classifyJoinOrServerError(serverURL, err); msg != "" {
				msgLog.Say(msg)
			}
			if isCertError(err) || isConnectionError(err) {
				markDisconnected(true)
			}
			checkFailed = true
			setCheckFailed(true)
			setHBInterval(w.effectiveFailedHBInterval())
			resetRetryTimer(true)
			return true
		}
		markConnected()
		if res.Check != nil && res.Check.Status == model.RunnerCheckPassed {
			checkFailed = false
			setCheckFailed(false)
			setHBInterval(w.Config.HeartbeatInterval)
			resetRetryTimer(false)
			msgLog.Say(formatReady(serverURL, runnerName))
			if w.onReady != nil {
				w.onReady(runnerID, runnerName)
			}
		} else {
			checkFailed = true
			setCheckFailed(true)
			setHBInterval(w.effectiveFailedHBInterval())
			resetRetryTimer(true)
			if res.LogMessage != "" {
				msgLog.Say(res.LogMessage)
			}
		}
		return true
	}

	if !checkFailed {
		refused, fatal := w.pollOnceJoin(ctx, serverURL, runnerID, markDisconnected, markConnected)
		if fatal != nil {
			w.fatalErr = fatal
			return sessionFatal
		}
		if refused {
			return sessionRefused
		}
	}

	for {
		select {
		case <-ctx.Done():
			return sessionCanceled
		case <-refusedCh:
			return sessionRefused
		case <-checkNowCh:
			if !executeCheck() {
				if ctx.Err() != nil {
					return sessionCanceled
				}
				return sessionRefused
			}
		case <-retryCh:
			if !executeCheck() {
				if ctx.Err() != nil {
					return sessionCanceled
				}
				return sessionRefused
			}
		case <-pollTicker.C:
			// Always honor a pending check_requested before picking another job.
			select {
			case <-checkNowCh:
				if !executeCheck() {
					if ctx.Err() != nil {
						return sessionCanceled
					}
					return sessionRefused
				}
				continue
			default:
			}
			if shouldSkipPoll() {
				continue
			}
			refused, fatal := w.pollOnceJoin(ctx, serverURL, runnerID, markDisconnected, markConnected)
			if fatal != nil {
				w.fatalErr = fatal
				return sessionFatal
			}
			if refused {
				return sessionRefused
			}
		}
	}
}

func (w *Worker) loadOrCreatePendingToken(store *stateStore, serverURL, joinKeyHash string) (string, error) {
	pending, err := store.loadPending()
	if err == nil && pending != nil && pending.JoinKeyHash == joinKeyHash {
		return pending.Token, nil
	}
	token, err := generateRunnerToken()
	if err != nil {
		return "", err
	}
	if err := store.savePending(PendingJoin{
		Server:      serverURL,
		Token:       token,
		JoinKeyHash: joinKeyHash,
	}); err != nil {
		return "", err
	}
	return token, nil
}

// heartbeatLoop sends periodic heartbeats independently of job execution so a
// long-running job never lets the runner become stale. Failed heartbeats are
// logged and never terminate the job; the loop stops when ctx is canceled.
func (w *Worker) heartbeatLoop(ctx context.Context, runnerID int64, checkNowCh, refusedCh chan<- struct{}) {
	w.heartbeatLoopDynamic(ctx, runnerID, w.Config.HeartbeatInterval, nil, checkNowCh, refusedCh, w.Client.BaseURL, nil, nil)
}

func (w *Worker) heartbeatLoopDynamic(ctx context.Context, runnerID int64, interval time.Duration, intervalCh <-chan time.Duration, checkNowCh, refusedCh chan<- struct{}, serverURL string, onDisconnected func(bool), onConnected func()) {
	if interval <= 0 {
		interval = DefaultHeartbeatInterval
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case next := <-intervalCh:
			if next > 0 {
				ticker.Reset(next)
			}
		case <-ticker.C:
			resp, err := w.Client.HeartbeatWithCheck(ctx, runnerID, nil)
			if err != nil {
				if ctx.Err() != nil {
					return
				}
				if refusedCh != nil && isTokenRefusedError(err) {
					select {
					case refusedCh <- struct{}{}:
					default:
					}
					return
				}
				if w.Config.usesJoinMode {
					if msg, _ := classifyJoinOrServerError(serverURL, err); msg != "" {
						w.effectiveMessages().Say(msg)
					} else {
						slog.Warn("runner heartbeat failed", "error", err)
					}
					if onDisconnected != nil && (isCertError(err) || isConnectionError(err)) {
						onDisconnected(false)
					}
					continue
				}
				if host, ok := nameNotFoundHost(err, serverURL); ok {
					w.effectiveMessages().Say(formatNameNotFound(host))
					continue
				}
				slog.Warn("runner heartbeat failed", "error", err)
				continue
			}
			if onConnected != nil {
				onConnected()
			}
			if resp.CheckRequested && checkNowCh != nil {
				select {
				case checkNowCh <- struct{}{}:
				default:
				}
			}
		}
	}
}

func (w *Worker) effectiveCapabilities() []string {
	capabilities := append([]string{}, w.Config.Capabilities...)
	if len(capabilities) == 0 {
		if w.Config.usesJoinMode {
			capabilities = []string{"engine"}
		} else {
			capabilities = []string{"engine", "shell"}
		}
	}
	hasContainer := false
	for _, capability := range capabilities {
		if capability == "container" {
			hasContainer = true
			break
		}
	}
	// Injecting a container runtime (worker.ContainerRuntime) or replacing the
	// executor runtime with a non-default adapter makes container execution
	// explicitly available for that worker instance.
	containerInjected := w.ContainerRuntime != nil
	if !containerInjected && w.ContainerExecutor != nil && w.ContainerExecutor.Runtime != nil {
		if _, defaultRuntime := w.ContainerExecutor.Runtime.(CommandContainerRuntime); !defaultRuntime {
			containerInjected = true
		}
	}
	if containerInjected && !hasContainer {
		capabilities = append(capabilities, "container")
	}
	return capabilities
}

func (w *Worker) pollOnce(ctx context.Context, runnerID int64) {
	_, _ = w.pollOnceJoin(ctx, w.Client.BaseURL, runnerID, nil, nil)
}

func (w *Worker) pollOnceJoin(ctx context.Context, serverURL string, runnerID int64, onDisconnected func(bool), onConnected func()) (refused bool, fatal error) {
	job, err := w.Client.Pick(ctx, runnerID)
	if err != nil {
		if ctx.Err() != nil {
			return false, nil
		}
		if w.Config.usesJoinMode && isTokenRefusedError(err) {
			return true, nil
		}
		if w.Config.usesJoinMode {
			if onDisconnected != nil && (isCertError(err) || isConnectionError(err)) {
				onDisconnected(true)
			}
			if msg, _ := classifyJoinOrServerError(serverURL, err); msg != "" {
				w.effectiveMessages().Say(msg)
				return false, nil
			}
		}
		if host, ok := nameNotFoundHost(err, serverURL); ok {
			w.effectiveMessages().Say(formatNameNotFound(host))
			return false, nil
		}
		slog.Warn("runner pick failed", "error", err)
		return false, nil
	}
	if onConnected != nil {
		onConnected()
	}
	if job == nil {
		return false, nil
	}
	if err := w.processJob(ctx, job); err != nil {
		if errors.Is(err, errJobProcessCleanupFatal) {
			return false, err
		}
		if ctx.Err() == nil {
			slog.Warn("runner job processing failed", "error", err, "job_id", job.ID)
		}
	}
	return false, nil
}

var errJobProcessCleanupFatal = errors.New("job process cleanup failed; runner must stop")

func (w *Worker) activeJobUser() bool {
	return (w.Executor != nil && w.Executor.JobUser != nil) || (w.ShellExecutor != nil && w.ShellExecutor.JobUser != nil)
}

func (w *Worker) processJob(ctx context.Context, job *PickedJob) error {
	if w.nameNotFoundWatcher != nil {
		w.nameNotFoundWatcher.BeginJob()
		defer w.nameNotFoundWatcher.EndJob()
	}
	completion := w.executeJob(ctx, job)
	if w.Config.SuppressResultOnShutdown && ctx.Err() != nil {
		slog.Info("runner stopping without reporting job result", "job_id", job.ID)
		return nil
	}
	return w.completeJob(ctx, job, completion)
}

func (w *Worker) completeJob(ctx context.Context, job *PickedJob, completion Completion) error {
	var completeCtx context.Context
	var cancel context.CancelFunc
	if ctx.Err() != nil {
		completeCtx, cancel = context.WithTimeout(context.Background(), 30*time.Second)
	} else {
		completeCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
	}
	defer cancel()
	completeErr := w.Client.Complete(completeCtx, job.ID, job.JobToken, completion)
	cleanupFailed := completion.Status == "failed" && completion.Failure != nil && completion.Failure.Code == "job_process_cleanup_failed"
	fatal := cleanupFailed && w.Config.usesJoinMode && w.activeJobUser()
	if fatal {
		if completeErr != nil {
			return fmt.Errorf("%w: complete job %d: %v", errJobProcessCleanupFatal, job.ID, completeErr)
		}
		return fmt.Errorf("%w: job %d", errJobProcessCleanupFatal, job.ID)
	}
	if completeErr != nil {
		return fmt.Errorf("complete job %d: %w", job.ID, completeErr)
	}
	slog.Info("runner job completed", "job_id", job.ID, "status", completion.Status, "executor", job.Executor)
	return nil
}

func (w *Worker) executeJob(ctx context.Context, job *PickedJob) Completion {
	executor := strings.TrimSpace(job.Executor)
	if executor == "" {
		executor = strings.TrimSpace(job.JobDefinition.Executor)
	}
	if executor == "" {
		executor = "engine"
	}
	switch executor {
	case "engine":
		engine := w.Executor
		if engine == nil {
			engine = &EngineExecutor{EngineBin: w.Config.EngineBin, Client: w.Client}
		}
		return engine.RunJob(ctx, job, w.Config.WorkDir, w.Config.JobTimeout)
	case "shell":
		shell := w.ShellExecutor
		if shell == nil {
			interpreter := w.Config.ShellInterpreter
			if strings.TrimSpace(interpreter) == "" {
				interpreter = DefaultShellInterpreter
			}
			shell = &ShellExecutor{Client: w.Client, Interpreter: interpreter}
		}
		return shell.RunJob(ctx, job, w.Config.WorkDir, w.Config.JobTimeout)
	case "container":
		container := w.ContainerExecutor
		if w.ContainerRuntime != nil {
			container = &ContainerExecutor{Client: w.Client, Runtime: w.ContainerRuntime}
		}
		if container == nil {
			runtime := w.Config.ContainerRuntime
			if strings.TrimSpace(runtime) == "" {
				runtime = DefaultContainerRuntime
			}
			container = &ContainerExecutor{Client: w.Client, Runtime: CommandContainerRuntime{RuntimeBin: runtime}}
		}
		return container.RunJob(ctx, job, w.Config.WorkDir, w.Config.JobTimeout)
	default:
		return failureCompletion(1, "unsupported_executor", "unsupported job executor: "+executor, "")
	}
}
