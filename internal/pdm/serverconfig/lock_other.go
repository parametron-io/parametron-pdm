//go:build !unix

package serverconfig

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"time"
)

// AcquireLock takes a best-effort data-directory lock on non-Unix platforms.
func AcquireLock(ctx context.Context, dataDir string) (func(), error) {
	if dataDir == "" {
		return nil, fmt.Errorf("data directory is required")
	}
	lockPath := filepath.Join(dataDir, ".server-config.lock")
	for {
		file, err := os.OpenFile(lockPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err == nil {
			_ = file.Close()
			return func() { _ = os.Remove(lockPath) }, nil
		}
		if !os.IsExist(err) {
			return nil, fmt.Errorf("lock data directory: %w", err)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(10 * time.Millisecond):
		}
	}
}
