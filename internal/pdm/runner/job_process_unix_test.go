//go:build unix

package runner

import (
	"os"
	"os/exec"
	"strconv"
	"syscall"
	"testing"
	"time"
)

func waitGoneForTest(t *testing.T, pid int, deadline time.Duration) {
	t.Helper()
	until := time.Now().Add(deadline)
	for {
		if err := syscall.Kill(pid, 0); err == syscall.ESRCH {
			return
		}
		if time.Now().After(until) {
			t.Fatalf("process %d still alive", pid)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

func TestCleanupJobProcessesKillsOnlyMarkedSameUIDProcesses(t *testing.T) {
	user := &jobUser{Username: "self", UID: uint32(os.Getuid()), GID: uint32(os.Getgid())}
	marker, err := newJobMarker()
	if err != nil {
		t.Fatalf("newJobMarker: %v", err)
	}
	setsidPath, err := exec.LookPath("setsid")
	if err != nil {
		setsidPath = "/usr/bin/setsid"
	}
	sleepPath, err := exec.LookPath("sleep")
	if err != nil {
		sleepPath = "/bin/sleep"
	}
	marked := exec.Command(setsidPath, sleepPath, "60")
	marked.Env = []string{"PATH=/usr/bin:/bin", jobMarkerEnvKey + "=" + marker}
	if err := marked.Start(); err != nil {
		t.Fatalf("start marked setsid process: %v", err)
	}
	markedWaited := make(chan struct{})
	go func() {
		_ = marked.Wait()
		close(markedWaited)
	}()
	t.Cleanup(func() {
		_ = marked.Process.Kill()
		select {
		case <-markedWaited:
		case <-time.After(time.Second):
		}
	})
	unmarked := exec.Command(sleepPath, "60")
	unmarked.Env = []string{"PATH=/usr/bin:/bin"}
	if err := unmarked.Start(); err != nil {
		t.Fatalf("start unrelated same-UID process: %v", err)
	}
	unmarkedWaited := make(chan struct{})
	go func() {
		_ = unmarked.Wait()
		close(unmarkedWaited)
	}()
	t.Cleanup(func() {
		_ = unmarked.Process.Kill()
		select {
		case <-unmarkedWaited:
		case <-time.After(time.Second):
		}
	})

	// Ensure the marker is visible in /proc before cleanup scans.
	deadline := time.Now().Add(2 * time.Second)
	for {
		environ, err := os.ReadFile("/proc/" + strconv.Itoa(marked.Process.Pid) + "/environ")
		if err == nil && environHasEntry(environ, []byte(jobMarkerEnvKey+"="+marker)) {
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("marked process environment was not ready: err=%v", err)
		}
		time.Sleep(10 * time.Millisecond)
	}

	cleanupJobProcesses(user, marker)
	select {
	case <-markedWaited:
	case <-time.After(2 * time.Second):
		t.Fatal("marked setsid process was not killed by cleanup")
	}
	waitGoneForTest(t, marked.Process.Pid, 2*time.Second)
	if err := syscall.Kill(unmarked.Process.Pid, 0); err != nil {
		t.Fatalf("unrelated same-UID process was killed: %v", err)
	}
}
