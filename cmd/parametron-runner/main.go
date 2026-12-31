package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"parametron/internal/pdm/runner"
)

func main() {
	if err := run(os.Args[1:]); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
}

func run(args []string) error {
	cfg, err := runner.Parse(args, os.Stdout)
	if err != nil {
		return err
	}
	if cfg.Help {
		return nil
	}
	ctx := context.Background()
	signals := make(chan os.Signal, 1)
	signal.Notify(signals, os.Interrupt, syscall.SIGTERM)
	go func() {
		sig := <-signals
		slog.Info("parametron-runner stopping", "signal", sig.String())
		os.Exit(0)
	}()
	slog.Info("parametron-runner starting", "pdm", cfg.PDMURL, "name", cfg.Name, "engine", cfg.EngineVersion)
	return runner.NewWorker(cfg).Run(ctx)
}
