//go:build !windows

package runner_test

import (
	"context"
	"testing"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/runner"
)

func TestNoJobUserDoesNotInjectJobMarker(t *testing.T) {
	executor := &runner.ShellExecutor{Client: &runner.Client{Token: "jt"}}
	completion := executor.RunJob(context.Background(), &runner.PickedJob{
		ID: 680, Executor: "shell", JobToken: "jt",
		JobDefinition: model.JobDefinition{
			Executor: "shell",
			Script:   `if [ -n "${PARAMETRON_JOB_MARKER:-}" ]; then echo marker-present >&2; exit 9; fi`,
		},
	}, t.TempDir(), 5*time.Second)
	if completion.Status != "passed" {
		t.Fatalf("no-job-user shell job saw a job marker or failed: %+v", completion)
	}
}
