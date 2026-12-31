//go:build unix

package runner

import (
	"bytes"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"os/exec"
	"os/user"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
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

// cleanupJobProcesses kills every remaining process that carries this job's
// unique environment marker and runs as the configured job user. Processes of
// the same user that do not belong to this job are never touched.
func cleanupJobProcesses(user *jobUser, marker string) {
	if user == nil || strings.TrimSpace(marker) == "" {
		return
	}
	markerEntry := []byte(jobMarkerEnvKey + "=" + marker)
	deadline := time.Now().Add(2 * time.Second)
	for {
		pids, err := findJobProcesses(user.UID, markerEntry)
		if err != nil {
			slog.Warn("runner job process cleanup failed", "error", err)
			return
		}
		if len(pids) == 0 {
			return
		}
		self := os.Getpid()
		for _, pid := range pids {
			if pid <= 0 || pid == self {
				continue
			}
			_ = syscall.Kill(pid, syscall.SIGKILL)
		}
		if time.Now().After(deadline) {
			slog.Warn("runner job processes remained after cleanup", "count", len(pids))
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func findJobProcesses(uid uint32, markerEntry []byte) ([]int, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	pids := make([]int, 0)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		name := entry.Name()
		pid, err := strconv.Atoi(name)
		if err != nil || pid <= 0 {
			continue
		}
		statusData, err := os.ReadFile(filepath.Join("/proc", name, "status"))
		if err != nil {
			continue
		}
		if !statusHasUID(statusData, uid) {
			continue
		}
		environ, err := os.ReadFile(filepath.Join("/proc", name, "environ"))
		if err != nil {
			continue
		}
		if environHasEntry(environ, markerEntry) {
			pids = append(pids, pid)
		}
	}
	return pids, nil
}

func statusHasUID(status []byte, uid uint32) bool {
	want := strconv.FormatUint(uint64(uid), 10)
	for _, line := range bytes.Split(status, []byte{'\n'}) {
		if !bytes.HasPrefix(line, []byte("Uid:")) {
			continue
		}
		fields := strings.Fields(string(line))
		if len(fields) >= 2 && fields[1] == want {
			return true
		}
	}
	return false
}

func environHasEntry(environ, entry []byte) bool {
	for _, current := range bytes.Split(environ, []byte{0}) {
		if bytes.Equal(current, entry) {
			return true
		}
	}
	return false
}
