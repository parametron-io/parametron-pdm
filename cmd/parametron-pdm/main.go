package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"parametron/internal/pdm/backup"
	"parametron/internal/pdm/config"
	"parametron/internal/pdm/httpapi"
	"parametron/internal/pdm/objstore"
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
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	if len(args) > 0 && (args[0] == "backup" || args[0] == "restore") {
		return backup.RunCLI(context.Background(), args, os.Stdout, os.Stderr)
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
	bootstrapUser, err := pdmStore.EnsureBootstrapUser(ctx, config.BootstrapUsername, config.BootstrapEmail)
	if err != nil {
		return fmt.Errorf("ensure bootstrap user: %w", err)
	}
	presignKey, err := objstore.LoadOrCreateKey(filepath.Join(cfg.DataDir, "presign.key"))
	if err != nil {
		return fmt.Errorf("load presign key: %w", err)
	}
	objects := objstore.NewLocal(filepath.Join(cfg.DataDir, "objects"))
	notificationKey, err := objstore.LoadOrCreateKey(filepath.Join(cfg.DataDir, "notification.key"))
	if err != nil {
		return fmt.Errorf("load notification key: %w", err)
	}
	pdmService := service.NewWithNotificationKey(
		pdmStore,
		filepath.Join(cfg.DataDir, "git"),
		objects,
		objstore.NewPresigner(presignKey, objstore.DefaultPresignTTL),
		notificationKey,
	)
	if err := pdmService.EnsureBootstrapCredential(ctx, cfg.BootstrapToken, bootstrapUser); err != nil {
		return fmt.Errorf("initialize bootstrap credential: %w", err)
	}
	go runRecoveryLoop(ctx, pdmService)
	go runNotificationLoop(ctx, pdmService)

	server := &http.Server{
		Addr: cfg.Addr,
		Handler: httpapi.NewHandler(httpapi.Config{
			DB:             db,
			Service:        pdmService,
			BootstrapToken: cfg.BootstrapToken,
			RunnerToken:    cfg.RunnerToken,
			BootstrapUser:  bootstrapUser,
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}

	go func() {
		<-ctx.Done()
		shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		if err := server.Shutdown(shutdownCtx); err != nil {
			slog.Warn("HTTP server shutdown failed", "error", err)
		}
	}()

	slog.Info("parametron-pdm listening", "addr", cfg.Addr, "dataDir", cfg.DataDir, "bootstrapUser", bootstrapUser.Username)
	if err := server.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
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
			if result.ExpiredLocks > 0 || result.IntentsCommitted > 0 || result.IntentsFailed > 0 || result.OrphanObjectsDeleted > 0 {
				slog.Info("recovery pass",
					"expiredLocks", result.ExpiredLocks,
					"intentsCommitted", result.IntentsCommitted,
					"intentsFailed", result.IntentsFailed,
					"orphanObjectsDeleted", result.OrphanObjectsDeleted,
				)
			}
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
