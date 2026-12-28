package service

// SetMergeCrashHookForTest installs a test-only crash seam on the service.
func SetMergeCrashHookForTest(s *Service, hook func(stage string) error) {
	s.mergeCrashHook = hook
}
