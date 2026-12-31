package runner

import (
	"net/http"
	"strings"
	"sync"
	"time"
)

const defaultNameNotFoundExitAfter = 2 * time.Minute

// nameNotFoundWatcher tracks independent "name not found" streaks per host and
// calls onExpire when one lasts the configured limit without a successful
// request to that host. While a job runs it is paused so a running job is
// never interrupted.
type nameNotFoundWatcher struct {
	mu         sync.Mutex
	enabled    bool
	limit      time.Duration
	activeJobs int
	stopped    bool
	entries    map[string]*nameFailureEntry
	onExpire   func(host string)
}

type nameFailureEntry struct {
	displayHost string
	timer       *time.Timer
}

func newNameNotFoundWatcher(enabled bool, limit time.Duration, onExpire func(string)) *nameNotFoundWatcher {
	if limit <= 0 {
		limit = defaultNameNotFoundExitAfter
	}
	return &nameNotFoundWatcher{
		enabled:  enabled,
		limit:    limit,
		entries:  map[string]*nameFailureEntry{},
		onExpire: onExpire,
	}
}

func (n *nameNotFoundWatcher) Observe(requestHost string, err error) {
	if n == nil || !n.enabled {
		return
	}
	requestHost = strings.TrimSpace(requestHost)
	dnsName, notFound := nameNotFoundError(err)
	if notFound && dnsName == "" {
		dnsName = requestHost
	}
	key := requestHost
	if key == "" {
		key = dnsName
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	if n.stopped || n.activeJobs > 0 {
		return
	}
	if !notFound {
		if key == "" {
			n.clearLocked()
			return
		}
		if entry, ok := n.entries[key]; ok {
			entry.timer.Stop()
			delete(n.entries, key)
		}
		return
	}
	if key == "" {
		return
	}
	if _, exists := n.entries[key]; exists {
		return
	}
	display := dnsName
	if display == "" {
		display = requestHost
	}
	entry := &nameFailureEntry{displayHost: display}
	entry.timer = time.AfterFunc(n.limit, func() {
		n.expire(key, entry)
	})
	n.entries[key] = entry
}

func (n *nameNotFoundWatcher) expire(key string, entry *nameFailureEntry) {
	n.mu.Lock()
	if n.stopped || n.activeJobs > 0 {
		n.mu.Unlock()
		return
	}
	current, ok := n.entries[key]
	if !ok || current != entry {
		n.mu.Unlock()
		return
	}
	delete(n.entries, key)
	onExpire := n.onExpire
	host := entry.displayHost
	n.mu.Unlock()
	if onExpire != nil {
		onExpire(host)
	}
}

func (n *nameNotFoundWatcher) clearLocked() {
	for key, entry := range n.entries {
		entry.timer.Stop()
		delete(n.entries, key)
	}
}

func (n *nameNotFoundWatcher) BeginJob() {
	if n == nil || !n.enabled {
		return
	}
	n.mu.Lock()
	if !n.stopped {
		n.activeJobs++
		n.clearLocked()
	}
	n.mu.Unlock()
}

func (n *nameNotFoundWatcher) EndJob() {
	if n == nil || !n.enabled {
		return
	}
	n.mu.Lock()
	if n.activeJobs > 0 {
		n.activeJobs--
	}
	n.mu.Unlock()
}

func (n *nameNotFoundWatcher) Stop() {
	if n == nil {
		return
	}
	n.mu.Lock()
	n.stopped = true
	n.clearLocked()
	n.mu.Unlock()
}

// nameNotFoundObservingTransport reports each HTTP outcome (success or error)
// to the watcher, keyed by the request host. HTTP responses count as a
// successful name lookup even when the status code is an error.
type nameNotFoundObservingTransport struct {
	base    http.RoundTripper
	watcher *nameNotFoundWatcher
}

func (t *nameNotFoundObservingTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	base := t.base
	if base == nil {
		base = http.DefaultTransport
	}
	response, err := base.RoundTrip(req)
	if t.watcher != nil {
		t.watcher.Observe(req.URL.Hostname(), err)
	}
	return response, err
}
