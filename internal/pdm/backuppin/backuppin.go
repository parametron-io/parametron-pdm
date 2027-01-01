package backuppin

import (
	"path/filepath"
	"sync"
)

var (
	mu     sync.RWMutex
	active = map[string]int{}
)

// Acquire marks a data directory as having an online backup in progress so
// orphan object cleanup skips its delete step before the snapshot is taken.
func Acquire(dataDir string) func() {
	key := absoluteKey(dataDir)
	mu.Lock()
	active[key]++
	mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			mu.Lock()
			active[key]--
			if active[key] <= 0 {
				delete(active, key)
			}
			mu.Unlock()
		})
	}
}

// Active reports whether an online backup currently holds a pin for dataDir.
func Active(dataDir string) bool {
	key := absoluteKey(dataDir)
	mu.RLock()
	defer mu.RUnlock()
	return active[key] > 0
}

func absoluteKey(dataDir string) string {
	if !filepath.IsAbs(dataDir) {
		if abs, err := filepath.Abs(dataDir); err == nil {
			dataDir = abs
		}
	}
	return filepath.Clean(dataDir)
}
