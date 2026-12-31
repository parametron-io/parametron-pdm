package runner

import (
	"errors"
	"flag"
	"io"
	"net/url"
	"os"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

var capabilityPattern = regexp.MustCompile(`^[a-z0-9]+(?:-[a-z0-9]+)*$`)

const (
	DefaultPDMURL            = "http://127.0.0.1:8080"
	DefaultEngineVersion     = "dev"
	DefaultAdapters          = "freecad"
	DefaultCapabilities      = "engine,shell"
	DefaultLicenseSlots      = 1
	DefaultScope             = "global"
	DefaultEngineBin         = "parametron"
	DefaultShellInterpreter  = "/bin/sh"
	DefaultContainerRuntime  = "docker"
	DefaultWorkDir           = "./runner-work"
	DefaultDataDir           = "./runner-data"
	DefaultPollInterval      = 2 * time.Second
	DefaultHeartbeatInterval = 30 * time.Second
	DefaultJobTimeout        = 10 * time.Minute
)

// Config holds the runner worker configuration.
type Config struct {
	PDMURL            string
	Token             string
	JoinKey           string
	DataDir           string
	JobUser           string
	Name              string
	OS                string
	EngineVersion     string
	Adapters          []string
	Capabilities      []string
	LicenseSlots      int
	Scope             string
	EngineBin         string
	ShellInterpreter  string
	ContainerRuntime  string
	WorkDir           string
	PollInterval      time.Duration
	HeartbeatInterval time.Duration
	JobTimeout        time.Duration
	// TransferIdleTimeout bounds no-progress periods during workspace downloads
	// and artifact uploads; zero uses DefaultTransferIdleTimeout (60s).
	TransferIdleTimeout time.Duration
	// SuppressResultOnShutdown skips the job completion report when the worker
	// context is canceled; the entrypoint uses it for SIGTERM/Ctrl+C so the
	// server returns the interrupted job to waiting.
	SuppressResultOnShutdown bool
	// ExitOnNameNotFound makes the worker exit with an error after the server
	// or file storage name cannot be resolved for two minutes without a break,
	// so a container runtime can restart it with fresh DNS settings. It is off
	// by default and the Docker runner entrypoint turns it on.
	ExitOnNameNotFound bool
	Once               bool
	Help               bool

	// usesJoinMode is true when the runner was started without --token (using
	// PARAMETRON_JOIN_KEY and/or saved state in DataDir).
	usesJoinMode bool
}

// Parse parses runner command-line arguments and environment variables.
// Command-line flags win over environment variables.
func Parse(args []string, output io.Writer) (Config, error) {
	defaultName, err := os.Hostname()
	if err != nil || strings.TrimSpace(defaultName) == "" {
		defaultName = "runner"
	}
	adaptersDefault := DefaultAdapters
	capabilitiesDefault := DefaultCapabilities
	cfg := Config{
		PDMURL:              DefaultPDMURL,
		DataDir:             DefaultDataDir,
		Name:                defaultName,
		OS:                  runtime.GOOS,
		EngineVersion:       DefaultEngineVersion,
		LicenseSlots:        DefaultLicenseSlots,
		Scope:               DefaultScope,
		EngineBin:           DefaultEngineBin,
		ShellInterpreter:    DefaultShellInterpreter,
		ContainerRuntime:    DefaultContainerRuntime,
		WorkDir:             DefaultWorkDir,
		PollInterval:        DefaultPollInterval,
		HeartbeatInterval:   DefaultHeartbeatInterval,
		JobTimeout:          DefaultJobTimeout,
		TransferIdleTimeout: DefaultTransferIdleTimeout,
	}

	flags := flag.NewFlagSet("parametron-runner", flag.ContinueOnError)
	flags.SetOutput(output)
	flags.StringVar(&cfg.PDMURL, "pdm-url", cfg.PDMURL, "PDM server base URL")
	flags.StringVar(&cfg.Token, "token", "", "Runner bearer token")
	flags.StringVar(&cfg.JobUser, "job-user", "", "Unix user to run jobs as when runner starts as root")
	flags.StringVar(&cfg.Name, "name", cfg.Name, "Runner worker name")
	flags.StringVar(&cfg.OS, "os", cfg.OS, "Runner operating system label")
	flags.StringVar(&cfg.EngineVersion, "engine-version", cfg.EngineVersion, "Installed Engine version")
	flags.StringVar(&adaptersDefault, "adapters", adaptersDefault, "Comma-separated installed adapter names")
	flags.StringVar(&capabilitiesDefault, "capabilities", capabilitiesDefault, "Comma-separated executor capabilities (engine,shell,container,...)")
	flags.IntVar(&cfg.LicenseSlots, "license-slots", cfg.LicenseSlots, "Concurrent CAD license slots")
	flags.StringVar(&cfg.Scope, "scope", cfg.Scope, "Runner scope: global or project:<id>")
	flags.StringVar(&cfg.EngineBin, "engine-bin", cfg.EngineBin, "Engine CLI executable")
	flags.StringVar(&cfg.ShellInterpreter, "shell-interpreter", cfg.ShellInterpreter, "Shell script interpreter executable")
	flags.StringVar(&cfg.ContainerRuntime, "container-runtime", cfg.ContainerRuntime, "Container runtime command (used only when container capability is enabled)")
	flags.StringVar(&cfg.WorkDir, "work-dir", cfg.WorkDir, "Runner workspace directory")
	flags.DurationVar(&cfg.PollInterval, "poll-interval", cfg.PollInterval, "Task polling interval")
	flags.DurationVar(&cfg.HeartbeatInterval, "heartbeat-interval", cfg.HeartbeatInterval, "Heartbeat interval")
	flags.DurationVar(&cfg.JobTimeout, "job-timeout", cfg.JobTimeout, "Maximum time per job")
	flags.BoolVar(&cfg.ExitOnNameNotFound, "exit-on-name-not-found", false, "Exit with an error after two minutes without resolving the server or storage name so the container runtime can restart with fresh DNS settings")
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

	explicit := map[string]bool{}
	flags.Visit(func(f *flag.Flag) {
		explicit[f.Name] = true
	})

	envServer := strings.TrimSpace(os.Getenv("PARAMETRON_SERVER"))
	envJoinKey := strings.TrimSpace(os.Getenv("PARAMETRON_JOIN_KEY"))
	envAllowCommands := strings.TrimSpace(os.Getenv("PARAMETRON_ALLOW_COMMANDS"))
	envDataDir := strings.TrimSpace(os.Getenv("PARAMETRON_RUNNER_DATA"))

	if envDataDir != "" {
		cfg.DataDir = envDataDir
	}

	if explicit["token"] {
		cfg.usesJoinMode = false
		if !explicit["pdm-url"] && envServer != "" {
			cfg.PDMURL = envServer
		}
		if !explicit["capabilities"] && envAllowCommands != "" {
			if strings.EqualFold(envAllowCommands, "true") {
				capabilitiesDefault = "engine,shell"
			} else {
				capabilitiesDefault = "engine"
			}
		}
	} else {
		cfg.usesJoinMode = true
		cfg.JoinKey = envJoinKey
		if !explicit["pdm-url"] {
			cfg.PDMURL = envServer
		}
		if !explicit["capabilities"] {
			if strings.EqualFold(envAllowCommands, "true") {
				capabilitiesDefault = "engine,shell"
			} else {
				capabilitiesDefault = "engine"
			}
		}
	}

	cfg.Adapters = parseAdapters(adaptersDefault)
	cfg.Capabilities = parseAdapters(capabilitiesDefault)
	if err := validateConfig(cfg, explicit["token"]); err != nil {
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

func validateConfig(cfg Config, tokenExplicit bool) error {
	if tokenExplicit && strings.TrimSpace(cfg.Token) == "" {
		return errors.New("token must not be empty")
	}
	if !cfg.usesJoinMode || strings.TrimSpace(cfg.PDMURL) != "" {
		parsedURL, err := url.Parse(strings.TrimSpace(cfg.PDMURL))
		if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
			return errors.New("pdm-url must be an http or https URL")
		}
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
	if strings.TrimSpace(cfg.ShellInterpreter) == "" {
		return errors.New("shell-interpreter must not be empty")
	}
	if strings.TrimSpace(cfg.ContainerRuntime) == "" {
		return errors.New("container-runtime must not be empty")
	}
	if len(cfg.Capabilities) == 0 {
		return errors.New("capabilities must not be empty")
	}
	seenCapabilities := map[string]struct{}{}
	for _, capability := range cfg.Capabilities {
		if !capabilityPattern.MatchString(capability) {
			return errors.New("capability must match ^[a-z0-9]+(?:-[a-z0-9]+)*$")
		}
		if _, exists := seenCapabilities[capability]; exists {
			return errors.New("capability must not be duplicated")
		}
		seenCapabilities[capability] = struct{}{}
	}
	if strings.TrimSpace(cfg.WorkDir) == "" {
		return errors.New("work-dir must not be empty")
	}
	if cfg.usesJoinMode && strings.TrimSpace(cfg.DataDir) == "" {
		return errors.New("data directory must not be empty")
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
