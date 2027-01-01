package service

import (
	"testing"
	"time"

	"parametron/internal/pdm/store"
)

func TestGitSizeRetryDelayGrowsCapsAndResets(t *testing.T) {
	cases := []struct {
		failures int
		want     time.Duration
	}{
		{0, 0},
		{1, time.Minute},
		{2, 2 * time.Minute},
		{3, 4 * time.Minute},
		{4, 8 * time.Minute},
		{5, 16 * time.Minute},
		{6, 32 * time.Minute},
		{7, time.Hour},
		{8, time.Hour},
		{100, time.Hour},
	}
	for _, tc := range cases {
		if got := gitSizeRetryDelay(tc.failures); got != tc.want {
			t.Fatalf("gitSizeRetryDelay(%d) = %v, want %v", tc.failures, got, tc.want)
		}
	}
}

func TestGitSizeRetryTrackerBackoffAndResetWithoutWaiting(t *testing.T) {
	now := time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)
	tracker := newGitSizeRetryTracker(func() time.Time { return now })
	repo := store.MarkedRepositorySize{ID: 7, Mark: 1}
	if !tracker.ready(repo) {
		t.Fatal("first attempt should be ready immediately")
	}
	// Failure one: next try after 1 minute, not before.
	tracker.recordFailure(repo)
	if tracker.ready(repo) {
		t.Fatal("retry must wait after first failure")
	}
	now = now.Add(59 * time.Second)
	if tracker.ready(repo) {
		t.Fatal("retry became ready before 1 minute")
	}
	now = now.Add(time.Second)
	if !tracker.ready(repo) {
		t.Fatal("retry should be ready at 1 minute")
	}
	// Failure two doubles the wait to 2 minutes.
	tracker.recordFailure(repo)
	now = now.Add(119 * time.Second)
	if tracker.ready(repo) {
		t.Fatal("retry became ready before 2 minutes")
	}
	now = now.Add(time.Second)
	if !tracker.ready(repo) {
		t.Fatal("retry should be ready at 2 minutes")
	}
	// Drive the backoff to its one-hour cap.
	for i := 0; i < 12; i++ {
		tracker.recordFailure(repo)
		now = now.Add(time.Hour)
	}
	if !tracker.ready(repo) {
		t.Fatal("capped retry should be ready after one hour")
	}
	tracker.recordFailure(repo)
	now = now.Add(59 * time.Minute)
	if tracker.ready(repo) {
		t.Fatal("capped retry became ready before one hour")
	}
	now = now.Add(time.Minute)
	if !tracker.ready(repo) {
		t.Fatal("capped retry should be ready after one hour")
	}
	// A new repository change (new mark) may try immediately despite backoff.
	changed := store.MarkedRepositorySize{ID: 7, Mark: 2}
	if !tracker.ready(changed) {
		t.Fatal("new change must bypass waiting backoff")
	}
	// After that new mark succeeds, the schedule resets to 1 minute.
	tracker.recordFailure(changed)
	now = now.Add(time.Minute)
	if !tracker.ready(changed) {
		t.Fatal("reset failure schedule should wait 1 minute again")
	}
	tracker.recordSuccess(changed.ID)
	if !tracker.ready(changed) {
		t.Fatal("success must clear backoff")
	}
	// A restarted worker (fresh tracker) tries marked repositories at once.
	restarted := newGitSizeRetryTracker(func() time.Time { return now })
	if !restarted.ready(store.MarkedRepositorySize{ID: 7, Mark: 99}) {
		t.Fatal("restart must try at once")
	}
}
