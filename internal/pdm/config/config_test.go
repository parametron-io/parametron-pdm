package config

import (
	"bytes"
	"testing"
)

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse([]string{"--bootstrap-token", "test-token", "--runner-token", "runner-token"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Addr != DefaultAddr || cfg.DataDir != DefaultDataDir ||
		cfg.BootstrapToken != "test-token" || cfg.RunnerToken != "runner-token" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseOverrides(t *testing.T) {
	cfg, err := Parse([]string{
		"--addr", "127.0.0.1:9090",
		"--data-dir", "/tmp/pdm-data",
		"--bootstrap-token", "secret",
		"--runner-token", "runner-secret",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9090" || cfg.DataDir != "/tmp/pdm-data" ||
		cfg.BootstrapToken != "secret" || cfg.RunnerToken != "runner-secret" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
}

func TestParseRejectsUnexpectedArgumentsAndEmptyValues(t *testing.T) {
	cases := [][]string{
		{},
		{"--bootstrap-token", "token"},
		{"--bootstrap-token", "token", "--runner-token", "  "},
		{"--bootstrap-token", "  ", "--runner-token", "runner"},
		{"--bootstrap-token", "token", "--runner-token", "runner", "extra"},
		{"--bootstrap-token", "token", "--runner-token", "runner", "--addr", "  "},
		{"--bootstrap-token", "token", "--runner-token", "runner", "--data-dir", ""},
	}
	for _, args := range cases {
		if _, err := Parse(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}
