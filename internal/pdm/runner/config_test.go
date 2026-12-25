package runner

import (
	"bytes"
	"runtime"
	"testing"
	"time"
)

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse([]string{"--token", "runner-token"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.PDMURL != DefaultPDMURL || cfg.Token != "runner-token" || cfg.Name == "" ||
		cfg.OS != runtime.GOOS || cfg.EngineVersion != DefaultEngineVersion ||
		len(cfg.Adapters) != 1 || cfg.Adapters[0] != "freecad" ||
		cfg.LicenseSlots != DefaultLicenseSlots || cfg.Scope != DefaultScope ||
		cfg.EngineBin != DefaultEngineBin || cfg.WorkDir != DefaultWorkDir ||
		cfg.PollInterval != DefaultPollInterval || cfg.HeartbeatInterval != DefaultHeartbeatInterval ||
		cfg.JobTimeout != DefaultJobTimeout || cfg.Once {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseOverrides(t *testing.T) {
	cfg, err := Parse([]string{
		"--pdm-url", "http://127.0.0.1:9090",
		"--token", "secret",
		"--name", "runner-2",
		"--os", "windows",
		"--engine-version", "1.2.3",
		"--adapters", " solidworks, freecad ,, ",
		"--license-slots", "3",
		"--scope", "project:7",
		"--engine-bin", "/opt/parametron",
		"--work-dir", "/tmp/runner-work",
		"--poll-interval", "100ms",
		"--heartbeat-interval", "5s",
		"--job-timeout", "2m",
		"--once",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.PDMURL != "http://127.0.0.1:9090" || cfg.Token != "secret" || cfg.Name != "runner-2" ||
		cfg.OS != "windows" || cfg.EngineVersion != "1.2.3" ||
		len(cfg.Adapters) != 2 || cfg.Adapters[0] != "solidworks" || cfg.Adapters[1] != "freecad" ||
		cfg.LicenseSlots != 3 || cfg.Scope != "project:7" || cfg.EngineBin != "/opt/parametron" ||
		cfg.WorkDir != "/tmp/runner-work" || cfg.PollInterval != 100*time.Millisecond ||
		cfg.HeartbeatInterval != 5*time.Second || cfg.JobTimeout != 2*time.Minute || !cfg.Once {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
}

func TestParseRejectsInvalidConfig(t *testing.T) {
	cases := [][]string{
		{},
		{"--token", "  "},
		{"--token", "t", "--pdm-url", "not-a-url"},
		{"--token", "t", "--name", "bad name!"},
		{"--token", "t", "--os", " "},
		{"--token", "t", "--engine-version", " "},
		{"--token", "t", "--license-slots", "0"},
		{"--token", "t", "--scope", "org:1"},
		{"--token", "t", "--scope", "project:0"},
		{"--token", "t", "--engine-bin", " "},
		{"--token", "t", "--work-dir", " "},
		{"--token", "t", "--poll-interval", "0s"},
		{"--token", "t", "--heartbeat-interval", "0s"},
		{"--token", "t", "--job-timeout", "0s"},
		{"--token", "t", "extra"},
	}
	for _, args := range cases {
		if _, err := Parse(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}

func TestParseHelp(t *testing.T) {
	cfg, err := Parse([]string{"--help"}, &bytes.Buffer{})
	if err != nil || !cfg.Help {
		t.Fatalf("Parse(--help) = %+v, %v", cfg, err)
	}
}
