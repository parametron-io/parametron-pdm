package service

import (
	"math"
	"sort"
	"strings"
	"sync"
	"time"

	"parametron/internal/pdm/model"
)

const (
	loginFailureThreshold       = 5
	loginBasePause              = 30 * time.Second
	loginMaxPause               = 5 * time.Minute
	loginIdleReset              = 15 * time.Minute
	loginMaxCountedFailures     = 9
	defaultLoginThrottleEntries = 4096
)

type loginThrottleEntry struct {
	failures    int
	waitUntil   time.Time
	lastAttempt time.Time
}

type loginThrottle struct {
	mu         sync.Mutex
	entries    map[string]*loginThrottleEntry
	maxEntries int
}

type loginReservation struct {
	key         string
	startedWait bool
	wait        time.Duration
}

func newLoginThrottle(maxEntries int) *loginThrottle {
	if maxEntries <= 0 {
		maxEntries = defaultLoginThrottleEntries
	}
	return &loginThrottle{entries: map[string]*loginThrottleEntry{}, maxEntries: maxEntries}
}

func loginPauseDuration(failures int) time.Duration {
	if failures < loginFailureThreshold {
		return 0
	}
	if failures >= loginMaxCountedFailures {
		return loginMaxPause
	}
	wait := loginBasePause << (failures - loginFailureThreshold)
	if wait > loginMaxPause {
		return loginMaxPause
	}
	return wait
}

func loginRetrySeconds(remaining time.Duration) int {
	if remaining <= 0 {
		return 1
	}
	seconds := int(math.Ceil(remaining.Seconds()))
	if seconds < 1 {
		return 1
	}
	return seconds
}

func tooManySignInsError(remaining time.Duration) *model.Error {
	return model.NewErrorWithDetails("too_many_sign_ins", "too many sign-in attempts; try again later",
		map[string]any{"retry_after_seconds": loginRetrySeconds(remaining)})
}

func (t *loginThrottle) entryCount() int {
	t.mu.Lock()
	defer t.mu.Unlock()
	return len(t.entries)
}

func (t *loginThrottle) ensureCapacityLocked(now time.Time) {
	if t.maxEntries <= 0 {
		t.maxEntries = defaultLoginThrottleEntries
	}
	for len(t.entries) >= t.maxEntries {
		if len(t.entries) == 0 {
			return
		}
		// Prefer pruning entries idle longer than the reset window.
		pruned := false
		for key, entry := range t.entries {
			if !entry.lastAttempt.IsZero() && now.Sub(entry.lastAttempt) >= loginIdleReset {
				delete(t.entries, key)
				pruned = true
			}
		}
		if pruned {
			continue
		}
		// Unknown names are evicted first (oldest first). Account entries are
		// only evicted when no unknown-name entries remain.
		candidates := make([]string, 0, len(t.entries))
		for key := range t.entries {
			if strings.HasPrefix(key, "name:") {
				candidates = append(candidates, key)
			}
		}
		if len(candidates) == 0 {
			for key := range t.entries {
				candidates = append(candidates, key)
			}
		}
		sort.Slice(candidates, func(i, j int) bool {
			left := t.entries[candidates[i]]
			right := t.entries[candidates[j]]
			if left.lastAttempt.Equal(right.lastAttempt) {
				return candidates[i] < candidates[j]
			}
			return left.lastAttempt.Before(right.lastAttempt)
		})
		delete(t.entries, candidates[0])
	}
}

// begin counts one attempt before the password is checked. If the account is in
// a wait it increments nothing and returns remaining wait time. Otherwise it
// reserves a failure count (reserved[0..4] can still succeed and reset) and
// starts a new wait on the fifth and later counted failures.
func (t *loginThrottle) begin(key string, now time.Time) (reservation loginReservation, blocked bool, retryAfter time.Duration) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry := t.entries[key]
	if entry != nil && !entry.lastAttempt.IsZero() && now.Sub(entry.lastAttempt) >= loginIdleReset {
		delete(t.entries, key)
		entry = nil
	}
	if entry == nil {
		t.ensureCapacityLocked(now)
		entry = &loginThrottleEntry{}
		t.entries[key] = entry
	}
	entry.lastAttempt = now
	if !entry.waitUntil.IsZero() && entry.waitUntil.After(now) {
		remaining := entry.waitUntil.Sub(now)
		return loginReservation{key: key}, true, remaining
	}
	entry.waitUntil = time.Time{}
	if entry.failures < loginMaxCountedFailures {
		entry.failures++
	}
	reservation = loginReservation{key: key}
	if entry.failures >= loginFailureThreshold {
		reservation.startedWait = true
		reservation.wait = loginPauseDuration(entry.failures)
		entry.waitUntil = now.Add(reservation.wait)
	}
	return reservation, false, 0
}

func (t *loginThrottle) reset(key string) {
	t.mu.Lock()
	delete(t.entries, key)
	t.mu.Unlock()
}

func (t *loginThrottle) entryForTest(key string) (loginThrottleEntry, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	entry, ok := t.entries[key]
	if !ok {
		return loginThrottleEntry{}, false
	}
	return *entry, true
}
