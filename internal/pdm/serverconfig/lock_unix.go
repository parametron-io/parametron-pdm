//go:build unix

package serverconfig

import (
	"context"
	"fmt"
	"os"
	"syscall"
	"time"
)

// AcquireLock takes the data-directory lock that serializes server settings
// saves with backup creation across processes. The returned function releases
// it.
func AcquireLock(ctx context.Context, dataDir string) (func(), error) {
	if dataDir == "" {
		return nil, fmt.Errorf("data directory is required")
	}
	file, err := os.OpenFile(dataDir, os.O_RDONLY, 0)
	if err != nil {
		return nil, fmt.Errorf("open data directory for lock: %w", err)
	}
	for {
		err := syscall.Flock(int(file.Fd()), syscall.LOCK_EX|syscall.LOCK_NB)
		if err == nil {
			return func() {
				_ = syscall.Flock(int(file.Fd()), syscall.LOCK_UN)
				_ = file.Close()
			}, nil
		}
		if err != syscall.EWOULDBLOCK && err != syscall.EAGAIN {
			_ = file.Close()
			return nil, fmt.Errorf("lock data directory: %w", err)
		}
		select {
		case <-ctx.Done():
			_ = file.Close()
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
