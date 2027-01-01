package service

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/hex"
	"errors"
	"net"
	"net/smtp"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
)

const (
	serverAdminTestTimeout = 30 * time.Second
	storageCheckInterval   = time.Minute
	emailCheckInterval     = time.Hour
	serverEmailTestSubject = "Parametron PDM server email test"
	serverEmailTestBody    = "This is a test email from Parametron PDM."
)

// ServerEmailConfig is the server-wide SMTP configuration derived from
// compose/config flags. Password is never exposed in status or logs.
type ServerEmailConfig struct {
	Host     string
	Port     int
	From     string
	Username string
	Password string
	UseTLS   bool
}

type adminCheckState struct {
	status    string
	checkedAt *string
	err       *model.AdminServerError
}

// ConfigureServerEmail sets the server-wide email configuration and resets
// cached check state. It does not contact the mail server.
func (s *Service) ConfigureServerEmail(config ServerEmailConfig) {
	config.Host = strings.TrimSpace(config.Host)
	config.From = strings.TrimSpace(config.From)
	config.Username = strings.TrimSpace(config.Username)
	s.serverStatusMu.Lock()
	s.serverEmail = config
	s.emailStatus = adminCheckState{}
	s.serverStatusMu.Unlock()
}

func (s *Service) restoreEmailLastSentAt() {
	if s.store == nil {
		return
	}
	lastSent, err := s.store.LatestServerEmailTestSuccess(context.Background())
	if err != nil || lastSent == nil {
		return
	}
	s.serverStatusMu.Lock()
	if s.emailLastSentAt == nil {
		s.emailLastSentAt = lastSent
	}
	s.serverStatusMu.Unlock()
}

// StartAdminServerChecks starts background storage (every minute) and email
// (at start and every hour) checks. Checks never block server startup.
func (s *Service) StartAdminServerChecks(ctx context.Context) {
	go s.runStorageCheckLoop(ctx)
	go s.runEmailCheckLoop(ctx)
}

func (s *Service) runStorageCheckLoop(ctx context.Context) {
	s.runStorageCheckOnce(ctx)
	ticker := time.NewTicker(storageCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runStorageCheckOnce(ctx)
		}
	}
}

func (s *Service) runEmailCheckLoop(ctx context.Context) {
	if strings.TrimSpace(s.currentServerEmail().Host) == "" {
		return
	}
	s.runEmailCheckOnce(ctx)
	ticker := time.NewTicker(emailCheckInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.runEmailCheckOnce(ctx)
		}
	}
}

func (s *Service) runStorageCheckOnce(ctx context.Context) {
	checkCtx, cancel := context.WithTimeout(ctx, serverAdminTestTimeout)
	defer cancel()
	_, _ = s.runAdminStorageCheck(checkCtx)
}

func (s *Service) runEmailCheckOnce(ctx context.Context) {
	if strings.TrimSpace(s.currentServerEmail().Host) == "" {
		return
	}
	checkCtx, cancel := context.WithTimeout(ctx, serverAdminTestTimeout)
	defer cancel()
	_ = s.runAdminEmailCheck(checkCtx)
}

// CheckServerStorage performs one storage self-test and updates status.
func (s *Service) CheckServerStorage(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, serverAdminTestTimeout)
	defer cancel()
	safeErr, _ := s.runAdminStorageCheck(checkCtx)
	if safeErr != nil {
		return model.NewError(safeErr.Code, safeErr.Message)
	}
	return nil
}

// CheckServerEmail performs one connect/auth email check without sending and
// updates status.
func (s *Service) CheckServerEmail(ctx context.Context) error {
	checkCtx, cancel := context.WithTimeout(ctx, serverAdminTestTimeout)
	defer cancel()
	if strings.TrimSpace(s.currentServerEmail().Host) == "" {
		return nil
	}
	if safeErr := s.runAdminEmailCheck(checkCtx); safeErr != nil {
		return model.NewError(safeErr.Code, safeErr.Message)
	}
	return nil
}

func (s *Service) currentServerEmail() ServerEmailConfig {
	s.serverStatusMu.Lock()
	defer s.serverStatusMu.Unlock()
	return s.serverEmail
}

func cloneAdminCheckState(state adminCheckState) adminCheckState {
	copied := adminCheckState{status: state.status}
	if state.checkedAt != nil {
		value := *state.checkedAt
		copied.checkedAt = &value
	}
	if state.err != nil {
		errCopy := *state.err
		copied.err = &errCopy
	}
	return copied
}

func cloneAdminString(value *string) *string {
	if value == nil {
		return nil
	}
	copied := *value
	return &copied
}

func serverStorageDescription(objects objstore.Store) objstore.StorageDescription {
	if describer, ok := objects.(objstore.Describer); ok {
		desc := describer.Describe()
		if desc.Type == "" {
			desc.Type = "local"
		}
		return desc
	}
	return objstore.StorageDescription{Type: "local"}
}

func emailEncryption(config ServerEmailConfig) string {
	if !config.UseTLS {
		return "none"
	}
	if config.Port == 465 {
		return "tls"
	}
	return "starttls"
}

// GetAdminServerStatus returns the cached admin server status. It never waits
// for object storage or the mail server.
func (s *Service) GetAdminServerStatus(ctx context.Context) model.AdminServerStatus {
	status := model.AdminServerStatus{
		StartedAt: s.startedAt.UTC().Format(time.RFC3339Nano),
	}
	dataDir := filepath.Dir(s.store.DatabasePath())
	if dataDir == "." || dataDir == "" {
		dataDir = filepath.Dir(s.gitRoot)
	}
	status.Disk = readDiskUsage(dataDir)
	status.Memory = readMemoryUsage()

	databaseStatus := "working"
	if err := s.store.Ping(ctx); err != nil {
		databaseStatus = "not_working"
	}
	var dbSize int64
	if path := s.store.DatabasePath(); path != "" && path != ":memory:" {
		if info, err := os.Stat(path); err == nil && info.Mode().IsRegular() {
			dbSize = info.Size()
		}
	}
	status.Database = model.AdminServerDatabase{Status: databaseStatus, Type: "sqlite", SizeBytes: dbSize}

	desc := serverStorageDescription(s.objects)
	var usedBytes int64
	if used, err := s.store.TotalStorageUsedBytes(ctx); err == nil {
		usedBytes = used
	}
	s.serverStatusMu.Lock()
	storageState := cloneAdminCheckState(s.storageStatus)
	emailConfig := s.serverEmail
	emailState := cloneAdminCheckState(s.emailStatus)
	lastSentAt := cloneAdminString(s.emailLastSentAt)
	s.serverStatusMu.Unlock()
	storageStatus := storageState.status
	if storageStatus == "" {
		storageStatus = "not_checked"
	}
	storage := model.AdminServerStorage{
		Status: storageStatus, Type: desc.Type, AccessKeySet: desc.AccessKeySet,
		UsedBytes: usedBytes, CheckedAt: storageState.checkedAt, Error: storageState.err,
	}
	if desc.Type != "local" {
		if desc.Address != "" {
			address := desc.Address
			storage.Address = &address
		}
		if desc.Bucket != "" {
			bucket := desc.Bucket
			storage.Bucket = &bucket
		}
	}
	status.Storage = storage

	email := model.AdminServerEmail{
		Status: "not_set_up", Host: "", Port: 0, Encryption: "none", From: "",
		UsernameSet: false, PasswordSet: false, LastSentAt: lastSentAt, CheckedAt: nil, Error: nil,
	}
	if emailConfig.Host != "" {
		emailStatus := emailState.status
		if emailStatus == "" {
			emailStatus = "not_checked"
		}
		email = model.AdminServerEmail{
			Status: emailStatus, Host: emailConfig.Host, Port: emailConfig.Port,
			Encryption: emailEncryption(emailConfig), From: emailConfig.From,
			UsernameSet: emailConfig.Username != "", PasswordSet: emailConfig.Password != "",
			LastSentAt: lastSentAt, CheckedAt: emailState.checkedAt, Error: emailState.err,
		}
	}
	status.Email = email
	return status
}

func readDiskUsage(path string) *model.AdminServerDisk {
	if strings.TrimSpace(path) == "" {
		return nil
	}
	var stats syscall.Statfs_t
	if err := syscall.Statfs(path, &stats); err != nil {
		return nil
	}
	bsize := uint64(stats.Bsize)
	total := stats.Blocks * bsize
	if total == 0 || total > uint64(^uint64(0)>>1) {
		return nil
	}
	usedBlocks := uint64(0)
	if stats.Blocks > stats.Bfree {
		usedBlocks = stats.Blocks - stats.Bfree
	}
	used := usedBlocks * bsize
	if used > total {
		used = total
	}
	return &model.AdminServerDisk{UsedBytes: int64(used), TotalBytes: int64(total)}
}

func readMemoryUsage() *model.AdminServerMemory {
	if usage, ok := readCgroupV2Memory(); ok {
		return usage
	}
	if usage, ok := readCgroupV1Memory(); ok {
		return usage
	}
	return readHostMemory()
}

func readCgroupV2Memory() (*model.AdminServerMemory, bool) {
	limitRaw, err := os.ReadFile("/sys/fs/cgroup/memory.max")
	if err != nil {
		return nil, false
	}
	limitText := strings.TrimSpace(string(limitRaw))
	if limitText == "" || limitText == "max" {
		return nil, false
	}
	limit, err := strconv.ParseInt(limitText, 10, 64)
	if err != nil || limit <= 0 {
		return nil, false
	}
	usedRaw, err := os.ReadFile("/sys/fs/cgroup/memory.current")
	if err != nil {
		return &model.AdminServerMemory{UsedBytes: 0, TotalBytes: limit}, true
	}
	used, err := strconv.ParseInt(strings.TrimSpace(string(usedRaw)), 10, 64)
	if err != nil || used < 0 {
		used = 0
	}
	if used > limit {
		used = limit
	}
	return &model.AdminServerMemory{UsedBytes: used, TotalBytes: limit}, true
}

func readCgroupV1Memory() (*model.AdminServerMemory, bool) {
	limitRaw, err := os.ReadFile("/sys/fs/cgroup/memory/memory.limit_in_bytes")
	if err != nil {
		return nil, false
	}
	limit, err := strconv.ParseInt(strings.TrimSpace(string(limitRaw)), 10, 64)
	if err != nil || limit <= 0 || limit >= 1<<60 {
		return nil, false
	}
	usedRaw, err := os.ReadFile("/sys/fs/cgroup/memory/memory.usage_in_bytes")
	used := int64(0)
	if err == nil {
		if parsed, parseErr := strconv.ParseInt(strings.TrimSpace(string(usedRaw)), 10, 64); parseErr == nil && parsed >= 0 {
			used = parsed
		}
	}
	if used > limit {
		used = limit
	}
	return &model.AdminServerMemory{UsedBytes: used, TotalBytes: limit}, true
}

func readHostMemory() *model.AdminServerMemory {
	data, err := os.ReadFile("/proc/meminfo")
	if err != nil {
		return nil
	}
	values := map[string]int64{}
	for _, line := range strings.Split(string(data), "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 {
			continue
		}
		key := strings.TrimSuffix(fields[0], ":")
		value, parseErr := strconv.ParseInt(fields[1], 10, 64)
		if parseErr != nil {
			continue
		}
		values[key] = value * 1024
	}
	total := values["MemTotal"]
	if total <= 0 {
		return nil
	}
	available := values["MemAvailable"]
	if available <= 0 {
		available = values["MemFree"] + values["Buffers"] + values["Cached"]
	}
	if available < 0 {
		available = 0
	}
	if available > total {
		available = total
	}
	return &model.AdminServerMemory{UsedBytes: total - available, TotalBytes: total}
}

func (s *Service) storageSelfTest(ctx context.Context) error {
	content := []byte(objstore.ServerStorageTestContent)
	tester, hasTester := s.objects.(objstore.AdminStorageTester)
	legacyDigest := sha256.Sum256(content)
	legacyKey := hex.EncodeToString(legacyDigest[:])
	deleteObject := func() error {
		cleanupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer cancel()
		var err error
		if hasTester {
			err = tester.DeleteAdminStorageTestObject(cleanupCtx)
		} else {
			err = s.objects.Delete(cleanupCtx, legacyKey)
		}
		if errors.Is(err, objstore.ErrObjectNotFound) {
			return nil
		}
		return err
	}
	if err := deleteObject(); err != nil {
		return err
	}
	put := func() error {
		if hasTester {
			return tester.PutAdminStorageTestObject(ctx, content)
		}
		_, err := s.objects.Put(ctx, legacyKey, strings.NewReader(objstore.ServerStorageTestContent))
		return err
	}
	read := func() ([]byte, error) {
		if hasTester {
			return tester.ReadAdminStorageTestObject(ctx)
		}
		return s.objects.Read(ctx, legacyKey)
	}
	var mainErr error
	if err := put(); err != nil {
		mainErr = err
	} else {
		data, err := read()
		if err != nil {
			mainErr = err
		} else if string(data) != objstore.ServerStorageTestContent {
			mainErr = objstore.ErrObjectCorrupt
		}
	}
	deleteErr := deleteObject()
	if mainErr != nil {
		return mainErr
	}
	return deleteErr
}

func (s *Service) acquireStorageOp(ctx context.Context) error {
	if s.storageOpCh == nil {
		return nil
	}
	select {
	case <-s.storageOpCh:
		return nil
	default:
	}
	select {
	case <-s.storageOpCh:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	}
}

func (s *Service) releaseStorageOp() {
	if s.storageOpCh != nil {
		s.storageOpCh <- struct{}{}
	}
}

func (s *Service) runAdminStorageCheck(ctx context.Context) (*model.AdminServerError, time.Duration) {
	start := time.Now()
	var err error
	if lockErr := s.acquireStorageOp(ctx); lockErr != nil {
		err = lockErr
	} else {
		err = s.storageSelfTest(ctx)
		s.releaseStorageOp()
	}
	duration := time.Since(start)
	checkedAt := time.Now().UTC().Format(time.RFC3339Nano)
	var safeErr *model.AdminServerError
	status := "working"
	if err != nil {
		code, message := objstore.ClassifyAdminError(err)
		safeErr = &model.AdminServerError{Code: code, Message: message}
		status = "not_working"
	}
	s.serverStatusMu.Lock()
	s.storageStatus = adminCheckState{status: status, checkedAt: &checkedAt, err: safeErr}
	s.serverStatusMu.Unlock()
	return safeErr, duration
}

func smtpSafeMessage(code string) string {
	switch code {
	case "smtp_timeout":
		return "email server timed out"
	case "smtp_connection_failed":
		return "email server connection failed"
	case "smtp_tls_required":
		return "email server does not support required TLS"
	case "smtp_tls_failed":
		return "email server TLS verification failed"
	case "smtp_handshake_failed":
		return "email server handshake failed"
	case "smtp_auth_failed":
		return "email server authentication failed"
	case "smtp_sender_rejected":
		return "email sender was rejected"
	case "smtp_recipient_rejected":
		return "email recipient was rejected"
	case "smtp_data_failed":
		return "email delivery failed"
	case "smtp_config_invalid":
		return "email configuration is incomplete"
	case "smtp_insecure_transport_denied":
		return "insecure email transport is not allowed"
	default:
		return "email test failed"
	}
}

func serverEmailSafeError(err error) *model.AdminServerError {
	if err == nil {
		return nil
	}
	code := deliveryFailureCode(err)
	if code == "" {
		code = "email_test_failed"
	}
	return &model.AdminServerError{Code: code, Message: smtpSafeMessage(code)}
}

func (s *Service) updateEmailStatus(status string, safeErr *model.AdminServerError, sent bool) string {
	checkedAt := time.Now().UTC().Format(time.RFC3339Nano)
	s.serverStatusMu.Lock()
	s.emailStatus = adminCheckState{status: status, checkedAt: &checkedAt, err: safeErr}
	if sent && safeErr == nil {
		lastSent := checkedAt
		s.emailLastSentAt = &lastSent
	}
	s.serverStatusMu.Unlock()
	return checkedAt
}

func (s *Service) checkSMTPConnection(ctx context.Context, config ServerEmailConfig) error {
	timeout := s.notificationPolicy.SMTPTimeout
	if timeout <= 0 {
		timeout = defaultSMTPTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	address := net.JoinHostPort(config.Host, strconv.Itoa(config.Port))
	dialer := &net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(dialCtx, "tcp", address)
	if err != nil {
		return classifySMTPError(err, "smtp_connection_failed", "email transport connection failed")
	}
	defer conn.Close()
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	tlsConfig := &tls.Config{ServerName: config.Host, MinVersion: tls.VersionTLS12, RootCAs: s.smtpRootCAs}
	if config.UseTLS && config.Port == 465 {
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			return classifySMTPError(err, "smtp_tls_failed", "email transport TLS verification failed")
		}
		conn = tlsConn
	}
	client, err := smtp.NewClient(conn, config.Host)
	if err != nil {
		return classifySMTPError(err, "smtp_handshake_failed", "email transport handshake failed")
	}
	defer client.Close()
	if config.UseTLS && config.Port != 465 {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return deliveryError("smtp_tls_required", "smtp server does not support STARTTLS")
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return classifySMTPError(err, "smtp_tls_failed", "email transport TLS verification failed")
		}
	}
	if strings.TrimSpace(config.Username) != "" {
		auth := smtp.PlainAuth("", config.Username, config.Password, config.Host)
		if err := client.Auth(auth); err != nil {
			return classifySMTPError(err, "smtp_auth_failed", "email transport authentication failed")
		}
	}
	_ = client.Quit()
	return nil
}

func (s *Service) runAdminEmailCheck(ctx context.Context) *model.AdminServerError {
	config := s.currentServerEmail()
	if strings.TrimSpace(config.Host) == "" {
		return nil
	}
	err := s.checkSMTPConnection(ctx, config)
	if err != nil {
		safeErr := serverEmailSafeError(err)
		s.updateEmailStatus("not_working", safeErr, false)
		return safeErr
	}
	s.updateEmailStatus("working", nil, false)
	return nil
}

func (s *Service) beginServerTest(storage bool) error {
	s.serverStatusMu.Lock()
	defer s.serverStatusMu.Unlock()
	if storage {
		if s.storageTestActive {
			return model.NewError("test_running", "storage test is already running")
		}
		s.storageTestActive = true
		return nil
	}
	if s.emailTestActive {
		return model.NewError("test_running", "email test is already running")
	}
	s.emailTestActive = true
	return nil
}

func (s *Service) endServerTest(storage bool) {
	s.serverStatusMu.Lock()
	if storage {
		s.storageTestActive = false
	} else {
		s.emailTestActive = false
	}
	s.serverStatusMu.Unlock()
}

func (s *Service) recordServerStatusAudit(ctx context.Context, actor model.User, action string, meta RequestMeta, metadata map[string]any) error {
	origin := meta.Origin
	if origin == "" {
		origin = audit.OriginAPI
	}
	auditCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverAdminTestTimeout)
	defer cancel()
	if err := s.store.RecordAuditEvent(auditCtx, audit.Event{
		Action: action, ActorID: audit.Ptr(actor.ID), ScopeType: audit.ScopeSystem,
		Origin: origin, IPAddress: meta.IPAddress, Metadata: metadata, CreatedAt: time.Now().UTC(),
	}); err != nil {
		return model.NewError("storage_failed", "record server test audit failed")
	}
	return nil
}

// TestAdminServerStorage runs the admin storage self-test.
func (s *Service) TestAdminServerStorage(ctx context.Context, actor model.User, meta RequestMeta) (model.AdminServerTestResult, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminServerTestResult{}, model.ErrForbidden
	}
	if err := s.beginServerTest(true); err != nil {
		return model.AdminServerTestResult{}, err
	}
	defer s.endServerTest(true)
	testCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverAdminTestTimeout)
	defer cancel()
	safeErr, duration := s.runAdminStorageCheck(testCtx)
	metadata := map[string]any{"ok": safeErr == nil, "duration_ms": duration.Milliseconds()}
	if safeErr != nil {
		metadata["error_code"] = safeErr.Code
	}
	if err := s.recordServerStatusAudit(ctx, actor, "server.storage_tested", meta, metadata); err != nil {
		return model.AdminServerTestResult{}, err
	}
	if safeErr != nil {
		return model.AdminServerTestResult{OK: false, Error: safeErr}, nil
	}
	ms := duration.Milliseconds()
	return model.AdminServerTestResult{OK: true, DurationMS: &ms}, nil
}

// TestAdminServerEmail sends one short test email and updates email status.
func (s *Service) TestAdminServerEmail(ctx context.Context, actor model.User, to string, meta RequestMeta) (model.AdminServerTestResult, error) {
	if !actor.IsInstanceAdmin {
		return model.AdminServerTestResult{}, model.ErrForbidden
	}
	config := s.currentServerEmail()
	if strings.TrimSpace(config.Host) == "" {
		return model.AdminServerTestResult{}, model.NewError("email_not_set_up", "server email is not configured")
	}
	to = strings.TrimSpace(to)
	if err := model.ValidateEmail(to); err != nil {
		return model.AdminServerTestResult{}, model.NewError("invalid_request", "to must be a valid email address")
	}
	if err := s.beginServerTest(false); err != nil {
		return model.AdminServerTestResult{}, err
	}
	defer s.endServerTest(false)
	testCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), serverAdminTestTimeout)
	defer cancel()
	timeout := s.notificationPolicy.SMTPTimeout
	if timeout <= 0 {
		timeout = defaultSMTPTimeout
	}
	start := time.Now()
	sendErr := s.emailTransport.Send(testCtx, EmailMessage{
		Host: config.Host, Port: config.Port, From: config.From, To: to,
		Username: config.Username, Password: config.Password, UseTLS: config.UseTLS,
		Subject: serverEmailTestSubject, Body: serverEmailTestBody,
		Timeout: timeout, RootCAs: s.smtpRootCAs,
	})
	duration := time.Since(start)
	safeErr := serverEmailSafeError(sendErr)
	sentAt := ""
	if safeErr == nil {
		sentAt = s.updateEmailStatus("working", nil, true)
	} else if safeErr.Code == "smtp_recipient_rejected" {
		s.updateEmailStatus("working", nil, false)
	} else {
		s.updateEmailStatus("not_working", safeErr, false)
	}
	metadata := map[string]any{"ok": safeErr == nil, "duration_ms": duration.Milliseconds()}
	if safeErr != nil {
		metadata["error_code"] = safeErr.Code
	}
	if sentAt != "" {
		metadata["sent_at"] = sentAt
	}
	if err := s.recordServerStatusAudit(ctx, actor, "server.email_tested", meta, metadata); err != nil {
		return model.AdminServerTestResult{}, err
	}
	if safeErr != nil {
		return model.AdminServerTestResult{OK: false, Error: safeErr}, nil
	}
	ms := duration.Milliseconds()
	return model.AdminServerTestResult{OK: true, DurationMS: &ms}, nil
}

// CleanupServerStorageTestObject removes any leftover reserved storage self-test
// object from a previous run or crash.
func (s *Service) CleanupServerStorageTestObject(ctx context.Context) error {
	if err := s.acquireStorageOp(ctx); err != nil {
		return err
	}
	defer s.releaseStorageOp()
	var err error
	if tester, ok := s.objects.(objstore.AdminStorageTester); ok {
		err = tester.DeleteAdminStorageTestObject(ctx)
	} else {
		digest := sha256.Sum256([]byte(objstore.ServerStorageTestContent))
		err = s.objects.Delete(ctx, hex.EncodeToString(digest[:]))
	}
	if errors.Is(err, objstore.ErrObjectNotFound) {
		return nil
	}
	return err
}
