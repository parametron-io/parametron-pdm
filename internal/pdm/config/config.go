package config

import (
	"errors"
	"flag"
	"io"
	"strings"
)

const (
	DefaultAddr    = ":8080"
	DefaultDataDir = "./data"

	// BootstrapUsername and BootstrapEmail define the fixed Phase 1 bootstrap
	// identity. The bootstrap identity is created idempotently at server start.
	BootstrapUsername = "admin"
	BootstrapEmail    = "admin@parametron.local"
)

// Config holds the PDM server startup configuration.
type Config struct {
	Addr           string
	DataDir        string
	BootstrapToken string
	RunnerToken    string
	Help           bool
}

// Parse parses PDM server command-line arguments.
func Parse(args []string, output io.Writer) (Config, error) {
	cfg := Config{Addr: DefaultAddr, DataDir: DefaultDataDir}

	flags := flag.NewFlagSet("parametron-pdm", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&cfg.Addr, "addr", DefaultAddr, "HTTP listen address")
	flags.StringVar(&cfg.DataDir, "data-dir", DefaultDataDir, "PDM data directory (SQLite database, bare Git repositories, object storage)")
	flags.StringVar(&cfg.BootstrapToken, "bootstrap-token", "", "Initial break-glass bootstrap bearer token (seeded once; rotate/disable via admin API)")
	flags.StringVar(&cfg.RunnerToken, "runner-token", "", "Bearer token for Parametron-Native Runner protocol endpoints (required)")
	flags.BoolVar(&cfg.Help, "help", false, "Print help and exit")

	if err := flags.Parse(args); err != nil {
		return Config{}, err
	}
	if cfg.Help {
		flags.Usage()
		return cfg, nil
	}
	if flags.NArg() > 0 {
		return Config{}, errors.New("unexpected arguments: " + strings.Join(flags.Args(), " "))
	}
	if strings.TrimSpace(cfg.Addr) == "" {
		return Config{}, errors.New("addr must not be empty")
	}
	if strings.TrimSpace(cfg.DataDir) == "" {
		return Config{}, errors.New("data-dir must not be empty")
	}
	if strings.TrimSpace(cfg.BootstrapToken) == "" {
		return Config{}, errors.New("bootstrap-token must not be empty")
	}
	if strings.TrimSpace(cfg.RunnerToken) == "" {
		return Config{}, errors.New("runner-token must not be empty")
	}

	return cfg, nil
}
