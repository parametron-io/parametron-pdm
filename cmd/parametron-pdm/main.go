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

	"parametron/internal/pdm/config"
	"parametron/internal/pdm/httpapi"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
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
	pdmService := service.New(pdmStore, filepath.Join(cfg.DataDir, "git"))

	server := &http.Server{
		Addr: cfg.Addr,
		Handler: httpapi.NewHandler(httpapi.Config{
			DB:             db,
			Service:        pdmService,
			BootstrapToken: cfg.BootstrapToken,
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
