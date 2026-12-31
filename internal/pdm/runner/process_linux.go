//go:build linux

package runner

import (
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"
)

const (
	prSetChildSubreaper       = 36
	jobProcessCleanupTimeout  = 2 * time.Second
	jobProcessCleanupPollTime = 10 * time.Millisecond
)

// enableChildSubreaper makes this runner process the child subreaper for Linux
// orphaned job descendants, including setsid/double-fork/env-cleared ones.
func enableChildSubreaper() error {
	return setChildSubreaper(true)
}

func setChildSubreaper(enabled bool) error {
	value := uintptr(0)
	if enabled {
		value = 1
	}
	_, _, errno := syscall.Syscall6(syscall.SYS_PRCTL, prSetChildSubreaper, value, 0, 0, 0, 0)
	if errno != 0 {
		return fmt.Errorf("prctl set child subreaper: %w", errno)
	}
	return nil
}

type jobProcessEntry struct {
	PID   int
	PPID  int
	UID   uint32
	State string
}

// cleanupJobProcesses kills and reaps every process below this runner process
// in the Linux process tree that runs with the job user's UID, repeating until
// none remain. Processes of the same user outside the runner tree are never
// touched. Ended processes are collected with wait4 on their exact PID so
// os/exec results are not stolen.
func cleanupJobProcesses(user *jobUser) error {
	if user == nil {
		return nil
	}
	rootPID := os.Getpid()
	deadline := time.Now().Add(jobProcessCleanupTimeout)
	for {
		descendants, err := jobDescendants(rootPID, user.UID)
		if err != nil {
			return fmt.Errorf("scan job processes: %w", err)
		}
		if len(descendants) == 0 {
			return nil
		}
		for _, process := range descendants {
			if process.State == "Z" {
				continue
			}
			if err := syscall.Kill(process.PID, syscall.SIGKILL); err != nil && err != syscall.ESRCH {
				return fmt.Errorf("kill job process %d: %w", process.PID, err)
			}
		}
		for _, process := range descendants {
			if process.PPID != rootPID {
				continue
			}
			var waitStatus syscall.WaitStatus
			_, _ = syscall.Wait4(process.PID, &waitStatus, syscall.WNOHANG, nil)
		}
		if time.Now().After(deadline) {
			remaining, scanErr := jobDescendants(rootPID, user.UID)
			if scanErr != nil {
				return fmt.Errorf("scan remaining job processes: %w", scanErr)
			}
			if len(remaining) == 0 {
				return nil
			}
			return fmt.Errorf("%d job processes remained after cleanup timeout", len(remaining))
		}
		time.Sleep(jobProcessCleanupPollTime)
	}
}

func jobDescendants(rootPID int, uid uint32) ([]jobProcessEntry, error) {
	entries, err := os.ReadDir("/proc")
	if err != nil {
		return nil, err
	}
	processes := make(map[int]jobProcessEntry)
	children := make(map[int][]int)
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		pid, err := strconv.Atoi(entry.Name())
		if err != nil || pid <= 0 {
			continue
		}
		process, err := readJobProcess(entry.Name(), pid)
		if err != nil {
			continue
		}
		processes[pid] = process
		children[process.PPID] = append(children[process.PPID], pid)
	}
	descendants := make([]jobProcessEntry, 0)
	queue := append([]int(nil), children[rootPID]...)
	seen := map[int]bool{rootPID: true}
	for len(queue) > 0 {
		pid := queue[0]
		queue = queue[1:]
		if seen[pid] {
			continue
		}
		seen[pid] = true
		process, ok := processes[pid]
		if !ok {
			continue
		}
		if process.UID == uid {
			descendants = append(descendants, process)
		}
		queue = append(queue, children[pid]...)
	}
	return descendants, nil
}

func readJobProcess(pidName string, pid int) (jobProcessEntry, error) {
	data, err := os.ReadFile(filepath.Join("/proc", pidName, "status"))
	if err != nil {
		return jobProcessEntry{}, err
	}
	entry := jobProcessEntry{PID: pid}
	for _, line := range strings.Split(string(data), "\n") {
		switch {
		case strings.HasPrefix(line, "PPid:"):
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if ppid, err := strconv.Atoi(fields[1]); err == nil {
					entry.PPID = ppid
				}
			}
		case strings.HasPrefix(line, "State:"):
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				entry.State = fields[1]
			}
		case strings.HasPrefix(line, "Uid:"):
			fields := strings.Fields(line)
			if len(fields) >= 2 {
				if uid, err := strconv.ParseUint(fields[1], 10, 32); err == nil {
					entry.UID = uint32(uid)
				}
			}
		}
	}
	return entry, nil
}
