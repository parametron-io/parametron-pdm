//go:build unix

package runner

import (
	"errors"
	"fmt"
	"io/fs"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
)

type jobUser struct {
	Username string
	UID      uint32
	GID      uint32
}

func isRoot() bool {
	return os.Geteuid() == 0
}

func resolveJobUser(name string) (*jobUser, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return nil, errors.New("job-user must not be empty")
	}
	u, err := user.Lookup(trimmed)
	if err != nil {
		return nil, fmt.Errorf("lookup job-user %q: %w", trimmed, err)
	}
	uid, err := strconv.ParseUint(u.Uid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid uid for job-user %q: %w", trimmed, err)
	}
	if uid > math.MaxInt32 {
		return nil, fmt.Errorf("uid for job-user %q exceeds maximum supported value", trimmed)
	}
	if uid == 0 {
		return nil, errors.New("job-user must not be root")
	}
	gid, err := strconv.ParseUint(u.Gid, 10, 32)
	if err != nil {
		return nil, fmt.Errorf("invalid gid for job-user %q: %w", trimmed, err)
	}
	if gid > math.MaxInt32 {
		return nil, fmt.Errorf("gid for job-user %q exceeds maximum supported value", trimmed)
	}
	return &jobUser{
		Username: u.Username,
		UID:      uint32(uid),
		GID:      uint32(gid),
	}, nil
}

func chownTree(root string, u *jobUser) error {
	if u == nil {
		return nil
	}
	if u.UID > math.MaxInt32 || u.GID > math.MaxInt32 {
		return fmt.Errorf("job-user %q uid/gid out of range", u.Username)
	}
	return filepath.WalkDir(root, func(path string, entry fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}
		if entry.Type()&os.ModeSymlink != 0 {
			return nil
		}
		return os.Lchown(path, int(u.UID), int(u.GID))
	})
}

func prepareProcessGroup(cmd *exec.Cmd) {
	prepareProcessGroupForUser(cmd, nil)
}

func prepareProcessGroupForUser(cmd *exec.Cmd, u *jobUser) {
	attr := &syscall.SysProcAttr{Setpgid: true}
	if u != nil {
		attr.Credential = &syscall.Credential{
			Uid:    u.UID,
			Gid:    u.GID,
			Groups: []uint32{},
		}
	}
	cmd.SysProcAttr = attr
}

func killProcessGroup(cmd *exec.Cmd) {
	if cmd == nil || cmd.Process == nil || cmd.Process.Pid <= 0 {
		return
	}
	_ = syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL)
	_ = cmd.Process.Kill()
}

// openJobFile opens a job-written path through root without ever waiting on a
// FIFO (O_NONBLOCK). Callers must reject non-regular files after fstat.
func openJobFile(root *os.Root, relPath string) (*os.File, error) {
	return root.OpenFile(relPath, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}

func openJobFilePath(path string) (*os.File, error) {
	return os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
}
