// Package refbarrier coordinates a short Git-ref capture barrier with all PDM
// Git ref mutations. Mutations hold a shared lock only while performing the
// ref-changing operation; online backup takes the exclusive lock briefly to pin
// the SQLite snapshot and capture all repository refs.
package refbarrier

import (
	"path/filepath"
	"sync"
)

var (
	registryMu sync.Mutex
	barriers   = map[string]*sync.RWMutex{}
)

func barrierFor(key string) *sync.RWMutex {
	clean := absoluteKey(key)
	registryMu.Lock()
	defer registryMu.Unlock()
	barrier := barriers[clean]
	if barrier == nil {
		barrier = &sync.RWMutex{}
		barriers[clean] = barrier
	}
	return barrier
}

// RLock enters the shared ref-mutation section and returns its release func.
func RLock(key string) func() {
	barrier := barrierFor(key)
	barrier.RLock()
	return barrier.RUnlock
}

// Lock takes the exclusive barrier (used only around snapshot + ref capture)
// and returns its release func.
func Lock(key string) func() {
	barrier := barrierFor(key)
	barrier.Lock()
	return barrier.Unlock
}

func absoluteKey(key string) string {
	if !filepath.IsAbs(key) {
		if abs, err := filepath.Abs(key); err == nil {
			key = abs
		}
	}
	return filepath.Clean(key)
}
