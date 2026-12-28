package service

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
