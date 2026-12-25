package config

import (
	"bytes"
	"testing"
)

func TestParseDefaults(t *testing.T) {
	cfg, err := Parse([]string{"--bootstrap-token", "test-token"}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Addr != DefaultAddr || cfg.DataDir != DefaultDataDir || cfg.BootstrapToken != "test-token" {
		t.Fatalf("unexpected defaults: %+v", cfg)
	}
}

func TestParseOverrides(t *testing.T) {
	cfg, err := Parse([]string{
		"--addr", "127.0.0.1:9090",
		"--data-dir", "/tmp/pdm-data",
		"--bootstrap-token", "secret",
	}, &bytes.Buffer{})
	if err != nil {
		t.Fatalf("Parse: %v", err)
	}
	if cfg.Addr != "127.0.0.1:9090" || cfg.DataDir != "/tmp/pdm-data" || cfg.BootstrapToken != "secret" {
		t.Fatalf("overrides not applied: %+v", cfg)
	}
}

func TestParseRejectsUnexpectedArgumentsAndEmptyValues(t *testing.T) {
	cases := [][]string{
		{},
		{"--bootstrap-token", "  "},
		{"--bootstrap-token", "token", "extra"},
		{"--bootstrap-token", "token", "--addr", "  "},
		{"--bootstrap-token", "token", "--data-dir", ""},
	}
	for _, args := range cases {
		if _, err := Parse(args, &bytes.Buffer{}); err == nil {
			t.Fatalf("expected error for args %v", args)
		}
	}
}
