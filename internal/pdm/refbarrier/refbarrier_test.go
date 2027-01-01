package refbarrier

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestRelativeAndAbsoluteKeysUseSameBarrier(t *testing.T) {
	root := t.TempDir()
	t.Chdir(root)
	if err := os.MkdirAll(filepath.Join(root, "data", "git"), 0o755); err != nil {
		t.Fatal(err)
	}
	abs := filepath.Join(root, "data", "git")
	release := RLock(abs)
	locked := make(chan func(), 1)
	go func() {
		locked <- Lock("./data/git")
	}()
	select {
	case <-locked:
		release()
		t.Fatal("exclusive lock acquired while relative path shared lock was held")
	case <-time.After(150 * time.Millisecond):
	}
	release()
	select {
	case unlock := <-locked:
		unlock()
	case <-time.After(2 * time.Second):
		t.Fatal("exclusive lock did not proceed after shared lock release")
	}
}
