package service

import "time"

// SetMergeCrashHookForTest installs a test-only crash seam on the service.
func SetMergeCrashHookForTest(s *Service, hook func(stage string) error) {
	s.mergeCrashHook = hook
}

// SetCheckoutBranchHookForTest installs a test-only checkout branch seam.
func SetCheckoutBranchHookForTest(s *Service, hook func(stage string) error) {
	s.checkoutBranchHook = hook
}

// SetCheckoutAppendPreStoreHookForTest installs a test-only hook invoked after
// checkout-append reads the group and before the store append transaction.
func SetCheckoutAppendPreStoreHookForTest(s *Service, hook func()) {
	s.checkoutAppendPreStoreHook = hook
}

// WaitProjectDeliveryRunForTest waits until the background project delivery run
// is idle so tests can assert project webhook/email outcomes deterministically.
func WaitProjectDeliveryRunForTest(s *Service, timeout time.Duration) bool {
	deadline := time.Now().Add(timeout)
	rt := s.projectDeliveryRuntime()
	for time.Now().Before(deadline) {
		rt.mu.Lock()
		running := rt.running
		rt.mu.Unlock()
		if !running {
			return true
		}
		time.Sleep(5 * time.Millisecond)
	}
	return false
}


// SetAuthNowForTest controls the service auth clock in tests.
func SetAuthNowForTest(s *Service, now func() time.Time) {
	s.authNow = now
}

// SetLoginThrottleMaxEntriesForTest resets the in-memory sign-in counter size.
func SetLoginThrottleMaxEntriesForTest(s *Service, maxEntries int) {
	s.loginThrottle = newLoginThrottle(maxEntries)
}

// SetVerifyPasswordHookForTest replaces password verification for tests.
func SetVerifyPasswordHookForTest(s *Service, hook func(encoded, password string) (bool, error)) {
	s.verifyPasswordHook = hook
}
