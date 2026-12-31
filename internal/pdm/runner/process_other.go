//go:build !unix

package runner

import (
	"errors"
	"os"
	"os/exec"
)

type jobUser struct {
	Username string
	UID      uint32
	GID      uint32
}

func isRoot() bool {
	return false
}

func resolveJobUser(name string) (*jobUser, error) {
	return nil, errors.New("job-user is only supported on Unix systems")
}

func chownTree(root string, u *jobUser) error {
	return nil
}

func prepareProcessGroup(cmd *exec.Cmd) {}

func prepareProcessGroupForUser(cmd *exec.Cmd, u *jobUser) {}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil {
		return
	}
	_ = cmd.Process.Kill()
}

func openJobFile(root *os.Root, relPath string) (*os.File, error) {
	return root.Open(relPath)
}

func openJobFilePath(path string) (*os.File, error) {
	return os.Open(path)
}

func enableChildSubreaper() error {
	return nil
}

func cleanupJobProcesses(user *jobUser) error {
	return nil
}
