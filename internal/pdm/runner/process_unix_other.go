//go:build unix && !linux

package runner

func enableChildSubreaper() error {
	return nil
}

func cleanupJobProcesses(user *jobUser) error {
	return nil
}
