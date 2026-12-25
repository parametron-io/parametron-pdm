package runner

import (
	"errors"
	"flag"
	"io"
	"net/url"
	"os"
	"runtime"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

const (
	DefaultPDMURL            = "http://127.0.0.1:8080"
	DefaultEngineVersion     = "dev"
	DefaultAdapters          = "freecad"
	DefaultLicenseSlots      = 1
	DefaultScope             = "global"
	DefaultEngineBin         = "parametron"
	DefaultWorkDir           = "./runner-work"
	DefaultPollInterval      = 2 * time.Second
	DefaultHeartbeatInterval = 30 * time.Second
	DefaultJobTimeout        = 10 * time.Minute
)

// Config holds the runner worker configuration.
type Config struct {
	PDMURL            string
	Token             string
	Name              string
	OS                string
	EngineVersion     string
	Adapters          []string
	LicenseSlots      int
	Scope             string
	EngineBin         string
	WorkDir           string
	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	JobTimeout        time.Duration
	Once              bool
	Help              bool
}

// Parse parses runner command-line arguments.
func Parse(args []string, output io.Writer) (Config, error) {
	defaultName, err := os.Hostname()
	if err != nil || strings.TrimSpace(defaultName) == "" {
		defaultName = "runner"
	}
	adaptersDefault := DefaultAdapters
	cfg := Config{
		PDMURL:            DefaultPDMURL,
		Name:              defaultName,
		OS:                runtime.GOOS,
		EngineVersion:     DefaultEngineVersion,
		LicenseSlots:      DefaultLicenseSlots,
		Scope:             DefaultScope,
		EngineBin:         DefaultEngineBin,
		WorkDir:           DefaultWorkDir,
		PollInterval:      DefaultPollInterval,
		HeartbeatInterval: DefaultHeartbeatInterval,
		JobTimeout:        DefaultJobTimeout,
	}

	flags := flag.NewFlagSet("parametron-runner", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&cfg.PDMURL, "pdm-url", cfg.PDMURL, "PDM server base URL")
	flags.StringVar(&cfg.Token, "token", "", "Runner bearer token (required)")
	flags.StringVar(&cfg.Name, "name", cfg.Name, "Runner worker name")
	flags.StringVar(&cfg.OS, "os", cfg.OS, "Runner operating system label")
	flags.StringVar(&cfg.EngineVersion, "engine-version", cfg.EngineVersion, "Installed Engine version")
	flags.StringVar(&adaptersDefault, "adapters", adaptersDefault, "Comma-separated installed adapter names")
	flags.IntVar(&cfg.LicenseSlots, "license-slots", cfg.LicenseSlots, "Concurrent CAD license slots")
	flags.StringVar(&cfg.Scope, "scope", cfg.Scope, "Runner scope: global or project:<id>")
	flags.StringVar(&cfg.EngineBin, "engine-bin", cfg.EngineBin, "Engine CLI executable")
	flags.StringVar(&cfg.WorkDir, "work-dir", cfg.WorkDir, "Runner workspace directory")
	flags.DurationVar(&cfg.PollInterval, "poll-interval", cfg.PollInterval, "Task polling interval")
	flags.DurationVar(&cfg.HeartbeatInterval, "heartbeat-interval", cfg.HeartbeatInterval, "Heartbeat interval")
	flags.DurationVar(&cfg.JobTimeout, "job-timeout", cfg.JobTimeout, "Maximum time per job")
	flags.BoolVar(&cfg.Once, "once", false, "Run one register/heartbeat/pick cycle and exit")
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

	cfg.Adapters = parseAdapters(adaptersDefault)
	if err := validateConfig(cfg); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

func parseAdapters(raw string) []string {
	adapters := make([]string, 0)
	for _, part := range strings.Split(raw, ",") {
		trimmed := strings.TrimSpace(part)
		if trimmed != "" {
			adapters = append(adapters, trimmed)
		}
	}
	return adapters
}

func validateConfig(cfg Config) error {
	if strings.TrimSpace(cfg.Token) == "" {
		return errors.New("token must not be empty")
	}
	parsedURL, err := url.Parse(strings.TrimSpace(cfg.PDMURL))
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return errors.New("pdm-url must be an http or https URL")
	}
	if err := model.ValidateRunnerName(cfg.Name); err != nil {
		return errors.New("name must match ^[A-Za-z0-9][A-Za-z0-9._-]{0,127}$")
	}
	if strings.TrimSpace(cfg.OS) == "" {
		return errors.New("os must not be empty")
	}
	if strings.TrimSpace(cfg.EngineVersion) == "" {
		return errors.New("engine-version must not be empty")
	}
	if cfg.LicenseSlots < 1 {
		return errors.New("license-slots must be at least 1")
	}
	if err := validateScope(cfg.Scope); err != nil {
		return err
	}
	if strings.TrimSpace(cfg.EngineBin) == "" {
		return errors.New("engine-bin must not be empty")
	}
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return errors.New("work-dir must not be empty")
	}
	if cfg.PollInterval <= 0 || cfg.HeartbeatInterval <= 0 || cfg.JobTimeout <= 0 {
		return errors.New("poll-interval, heartbeat-interval, and job-timeout must be positive")
	}
	return nil
}

func validateScope(scope string) error {
	trimmed := strings.TrimSpace(scope)
	if trimmed == "" || trimmed == "global" {
		return nil
	}
	if strings.HasPrefix(trimmed, "project:") {
		id, err := strconv.ParseInt(strings.TrimPrefix(trimmed, "project:"), 10, 64)
		if err == nil && id > 0 {
			return nil
		}
	}
	return errors.New("scope must be global or project:<id>")
}
