package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/config"
	"parametron/internal/pdm/httpapi"
	"parametron/internal/pdm/keyring"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/serverconfig"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

const (
	recoveryInterval     = time.Minute
	notificationInterval = 5 * time.Second
	staleIntentAge       = 5 * time.Minute
	orphanObjectGrace    = 24 * time.Hour
)

func main() {
	slog.SetDefault(slog.New(slog.NewJSONHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelInfo})))
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && (args[0] == "backup" || args[0] == "restore") {
		return backup.RunCLI(context.Background(), args, os.Stdout, os.Stderr)
	}
	if len(args) > 0 && args[0] == "key" {
		return keyring.RunCLI(context.Background(), args[1:], os.Stdout, os.Stderr)
	}
	cfg, err := config.Parse(args, os.Stdout)
	if err != nil {
		return err
	}
	if cfg.Help {
		return nil
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	dbPath := filepath.Join(cfg.DataDir, "pdm.db")
	db, err := storage.Open(dbPath)
	if err != nil {
		return fmt.Errorf("open storage: %w", err)
	}
	defer db.Close()

	if err := db.Migrate(ctx); err != nil {
		return fmt.Errorf("migrate storage: %w", err)
	}

	pdmStore := store.New(db)
	var bootstrapUser model.User
	if strings.TrimSpace(cfg.BootstrapToken) != "" {
		bootstrapUser, err = pdmStore.EnsureBootstrapUser(ctx, config.BootstrapUsername, config.BootstrapEmail)
		if err != nil {
			return fmt.Errorf("ensure bootstrap user: %w", err)
		}
	} else {
		existing, lookupErr := pdmStore.GetUserByUsername(ctx, config.BootstrapUsername)
		if lookupErr != nil {
			if model.Code(lookupErr) != "not_found" {
				return fmt.Errorf("load existing bootstrap user: %w", lookupErr)
			}
		} else {
			bootstrapUser = existing
		}
	}
	if _, err := pdmStore.MarkSetupCompletedIfAdminExists(ctx, time.Now().UTC()); err != nil {
		return fmt.Errorf("ensure setup marker: %w", err)
	}
	setupCompleted, err := pdmStore.SetupCompleted(ctx)
	if err != nil {
		return fmt.Errorf("read setup marker: %w", err)
	}
	setupCode := ""
	if !setupCompleted {
		setupCode, err = httpapi.GenerateSetupCode()
		if err != nil {
			return fmt.Errorf("generate setup code: %w", err)
		}
	}
	if err := os.MkdirAll(filepath.Join(cfg.DataDir, "git"), 0o755); err != nil {
		return fmt.Errorf("create git data directory: %w", err)
	}
	if cfg.ObjectStoreBackend == "local" {
		if err := os.MkdirAll(filepath.Join(cfg.DataDir, "objects"), 0o755); err != nil {
			return fmt.Errorf("create object data directory: %w", err)
		}
	}
	presignKeyring, err := keyring.LoadOrCreate(cfg.PresignKeyFile)
	if err != nil {
		return fmt.Errorf("load presign key: %w", err)
	}
	objects, objectURLSigner, err := newObjectStore(cfg, filepath.Join(cfg.DataDir, "objects"))
	if err != nil {
		return fmt.Errorf("configure object storage: %w", err)
	}
	notificationKeyring, err := keyring.LoadOrCreate(cfg.NotificationKeyFile)
	if err != nil {
		return fmt.Errorf("load notification key: %w", err)
	}
	pdmService := service.NewWithObjectURLSignerAndNotificationKeyring(
		pdmStore,
		filepath.Join(cfg.DataDir, "git"),
		objects,
		objstore.NewPresignerFromKeyring(presignKeyring, objstore.DefaultPresignTTL),
		objectURLSigner,
		notificationKeyring,
	)
	serverSettings := serverconfig.Load(ctx, cfg.DataDir, slog.Default())
	pdmService.ConfigureServerSettings(serverSettings)
	if strings.TrimSpace(cfg.BootstrapToken) != "" {
		if err := pdmService.EnsureBootstrapCredential(ctx, cfg.BootstrapToken, bootstrapUser); err != nil {
			return fmt.Errorf("initialize bootstrap credential: %w", err)
		}
	}
	if err := pdmService.ConfigureRunnerLifecycle(cfg.RunnerLegacyTokenEnabled, cfg.RunnerStaleAfter, cfg.RunnerOfflineAfter, cfg.JobLeaseDuration, cfg.StaleJobPolicy); err != nil {
		return fmt.Errorf("configure runner lifecycle: %w", err)
	}
	if err := pdmService.ConfigureNotificationDelivery(service.NotificationDeliveryPolicy{
		WebhookAllowHTTP:           cfg.WebhookAllowHTTP,
		WebhookAllowPrivateTargets: cfg.WebhookAllowPrivateTargets,
		WebhookMaxRedirects:        cfg.WebhookMaxRedirects,
		SMTPAllowInsecure:          cfg.SMTPAllowInsecure,
		SMTPCAFile:                 cfg.SMTPCAFile,
		SMTPTimeout:                cfg.SMTPTimeout,
	}); err != nil {
		return fmt.Errorf("configure notification delivery: %w", err)
	}
	pdmService.ConfigureServerEmail(service.ServerEmailConfig{
		Host: cfg.SMTPHost, Port: cfg.SMTPPort, From: cfg.SMTPFrom,
		Username: cfg.SMTPUsername, Password: cfg.SMTPPassword,
		UseTLS: !cfg.SMTPAllowInsecure,
	})
	// Run one recovery pass synchronously before accepting requests so
	// interrupted merges/locks are reconciled first; problematic records are
	// logged and skipped inside RunRecovery and never block startup.
	runInitialRecovery(ctx, pdmService)
	pdmService.StartAdminServerChecks(ctx)
	pdmService.StartGitSizeWorker(ctx)
	go runRecoveryLoop(ctx, pdmService)
	go runNotificationLoop(ctx, pdmService)

	readiness := func(checkCtx context.Context) error {
		if err := db.PingContext(checkCtx); err != nil {
			return errors.New("database unavailable")
		}
		for _, directory := range []string{cfg.DataDir, filepath.Join(cfg.DataDir, "git")} {
			info, err := os.Stat(directory)
			if err != nil || !info.IsDir() {
				return errors.New("storage directory unavailable")
			}
		}
		if checker, ok := objects.(objstore.HealthChecker); ok {
			if err := checker.Check(checkCtx); err != nil {
				return errors.New("object storage unavailable")
			}
		}
		return nil
	}
	storageReady := func(checkCtx context.Context) error {
		for _, directory := range []string{cfg.DataDir, filepath.Join(cfg.DataDir, "git")} {
			info, err := os.Stat(directory)
			if err != nil || !info.IsDir() {
				return errors.New("storage directory unavailable")
			}
		}
		if checker, ok := objects.(objstore.HealthChecker); ok {
			if err := checker.Check(checkCtx); err != nil {
				return errors.New("object storage unavailable")
			}
		}
		return nil
	}
	handler := httpapi.NewHandler(httpapi.Config{
		DB:                       db,
		Service:                  pdmService,
		BootstrapToken:           cfg.BootstrapToken,
		RunnerToken:              cfg.RunnerToken,
		BootstrapUser:            bootstrapUser,
		Logger:                   slog.Default(),
		Readiness:                readiness,
		StorageCheck:             storageReady,
		SetupCode:                setupCode,
		MaxRequestBodyBytes:      cfg.MaxRequestBodyBytes,
		RateLimitPerMinute:       cfg.RateLimitPerMinute,
		RateLimitBurst:           cfg.RateLimitBurst,
		CORSAllowedOrigins:       cfg.CORSAllowedOrigins,
		DisableRunnerLegacyToken: !cfg.RunnerLegacyTokenEnabled,
	})
	server := newHTTPServer(cfg, handler)
	listener, err := net.Listen("tcp", cfg.Addr)
	if err != nil {
		return fmt.Errorf("listen on %s: %w", cfg.Addr, err)
	}
	if setupCode != "" {
		_, _ = fmt.Fprint(os.Stdout, httpapi.SetupCodeBanner(setupCode))
	}
	slog.Info("parametron-pdm listening",
		"addr", listener.Addr().String(),
		"dataDir", cfg.DataDir,
		"deploymentMode", cfg.DeploymentMode,
		"bootstrapUser", bootstrapUser.Username,
		"readTimeout", cfg.ReadTimeout.String(),
		"writeTimeout", cfg.WriteTimeout.String(),
		"idleTimeout", cfg.IdleTimeout.String(),
		"maxRequestBodyBytes", cfg.MaxRequestBodyBytes,
		"rateLimitPerMinute", cfg.RateLimitPerMinute,
		"corsOrigins", len(cfg.CORSAllowedOrigins),
		"objectStore", cfg.ObjectStoreBackend,
		"runnerLegacyToken", cfg.RunnerLegacyTokenEnabled,
		"runnerStaleAfter", cfg.RunnerStaleAfter.String(),
		"runnerOfflineAfter", cfg.RunnerOfflineAfter.String(),
		"jobLeaseDuration", cfg.JobLeaseDuration.String(),
		"staleJobPolicy", cfg.StaleJobPolicy,
	)
	return serveHTTPServer(ctx, server, listener, cfg.ShutdownTimeout, slog.Default())
}

func newObjectStore(cfg config.Config, localObjectsDir string) (objstore.Store, objstore.URLSigner, error) {
	switch cfg.ObjectStoreBackend {
	case "", "local":
		return objstore.NewLocal(localObjectsDir), nil, nil
	case "s3":
		store, err := objstore.NewS3(objstore.S3Config{
			Endpoint:        cfg.S3Endpoint,
			Bucket:          cfg.S3Bucket,
			Region:          cfg.S3Region,
			AccessKeyID:     cfg.S3AccessKeyID,
			SecretAccessKey: cfg.S3SecretAccessKey,
			SessionToken:    cfg.S3SessionToken,
			PathStyle:       cfg.S3PathStyle,
			UseTLS:          cfg.S3UseTLS,
			Timeout:         cfg.S3Timeout,
			Retries:         cfg.S3Retries,
			PresignTTL:      cfg.S3PresignTTL,
		})
		if err != nil {
			return nil, nil, err
		}
		return store, objstore.NewS3Presigner(store, cfg.S3PresignTTL), nil
	default:
		return nil, nil, fmt.Errorf("unsupported object store backend %q", cfg.ObjectStoreBackend)
	}
}

func newHTTPServer(cfg config.Config, handler http.Handler) *http.Server {
	return &http.Server{
		Addr:              cfg.Addr,
		Handler:           handler,
		ReadHeaderTimeout: cfg.ReadHeaderTimeout,
		ReadTimeout:       cfg.ReadTimeout,
		WriteTimeout:      cfg.WriteTimeout,
		IdleTimeout:       cfg.IdleTimeout,
	}
}

func serveHTTPServer(ctx context.Context, server *http.Server, listener net.Listener, shutdownTimeout time.Duration, logger *slog.Logger) error {
	if logger == nil {
		logger = slog.Default()
	}
	errCh := make(chan error, 1)
	go func() { errCh <- server.Serve(listener) }()
	select {
	case <-ctx.Done():
		if shutdownTimeout <= 0 {
			shutdownTimeout = config.DefaultShutdownTimeout
		}
		shutdownCtx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
		shutdownErr := server.Shutdown(shutdownCtx)
		cancel()
		if shutdownErr != nil {
			logger.Warn("HTTP server graceful shutdown timed out", "error", shutdownErr)
			_ = server.Close()
		}
		serveErr := <-errCh
		if serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			return serveErr
		}
		if shutdownErr != nil {
			return fmt.Errorf("HTTP server shutdown: %w", shutdownErr)
		}
		logger.Info("HTTP server stopped gracefully")
		return nil
	case err := <-errCh:
		if err != nil && !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	}
}

func logRecoveryResult(result service.RecoveryResult) {
	if result.ExpiredLocks > 0 || result.IntentsCommitted > 0 || result.IntentsFailed > 0 || result.OrphanObjectsDeleted > 0 ||
		result.RunnersMarkedStale > 0 || result.RunnersMarkedOffline > 0 || result.JobsRequeued > 0 || result.JobsFailed > 0 ||
		result.MergesRecovered > 0 || result.MergesCancelled > 0 || result.MergesFailed > 0 {
		slog.Info("recovery pass",
			"expiredLocks", result.ExpiredLocks,
			"intentsCommitted", result.IntentsCommitted,
			"intentsFailed", result.IntentsFailed,
			"orphanObjectsDeleted", result.OrphanObjectsDeleted,
			"runnersMarkedStale", result.RunnersMarkedStale,
			"runnersMarkedOffline", result.RunnersMarkedOffline,
			"jobsRequeued", result.JobsRequeued,
			"jobsFailed", result.JobsFailed,
			"mergesRecovered", result.MergesRecovered,
			"mergesCancelled", result.MergesCancelled,
			"mergesFailed", result.MergesFailed,
		)
	}
}

func runInitialRecovery(ctx context.Context, svc *service.Service) {
	result, err := svc.RunRecovery(ctx, service.RecoveryOptions{
		Now:              time.Now().UTC(),
		IntentStaleAfter: staleIntentAge,
		OrphanGrace:      orphanObjectGrace,
	})
	if err != nil {
		slog.Warn("initial recovery pass failed", "error", err)
		return
	}
	logRecoveryResult(result)
}

func runRecoveryLoop(ctx context.Context, svc *service.Service) {
	ticker := time.NewTicker(recoveryInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			result, err := svc.RunRecovery(ctx, service.RecoveryOptions{
				Now:              now.UTC(),
				IntentStaleAfter: staleIntentAge,
				OrphanGrace:      orphanObjectGrace,
			})
			if err != nil {
				slog.Warn("recovery pass failed", "error", err)
				continue
			}
			logRecoveryResult(result)
		}
	}
}

func runNotificationLoop(ctx context.Context, svc *service.Service) {
	ticker := time.NewTicker(notificationInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case now := <-ticker.C:
			result, err := svc.DispatchNotifications(ctx, now.UTC(), 100)
			if err != nil {
				slog.Warn("notification dispatch failed", "error", err)
				continue
			}
			if result.Dispatched > 0 || result.Failed > 0 {
				slog.Info("notification dispatch pass",
					"due", result.Due, "dispatched", result.Dispatched,
					"notifications", result.Notifications, "failed", result.Failed)
			}
		}
	}
}
