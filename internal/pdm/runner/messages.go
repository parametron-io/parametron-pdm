package runner

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"syscall"
	"time"
)

const (
	msgNoJoinKey        = "This runner has no join key. Create a command in Studio, Admin, Runners."
	msgKeyInvalidOrUsed = "Key was already used or is not valid. Create a new command in Studio."
	msgKeyExpired       = "Key has expired. Create a new command in Studio."
	msgTokenRefused     = "This runner was removed or got a new command in Studio."
	msgNotRoot          = "Runner is not running as root; jobs run as the same user as the runner."
	msgRestartingForDNS = "Runner will start again to read the DNS settings."
	defaultMsgRepeat    = 10 * time.Minute
	defaultRefusedRetry = 1 * time.Minute
	defaultMaxBackoff   = 1 * time.Minute
)

func formatNoConnection(rawURL string) string {
	host, port := hostPortFromURL(rawURL)
	return fmt.Sprintf("Cannot reach %s: this computer must be able to open port %s on the server.", host, port)
}

func formatUntrustedCert(rawURL string) string {
	host, _ := hostPortFromURL(rawURL)
	return fmt.Sprintf("The certificate of %s is not trusted.", host)
}

func formatStorageUnreachable(rawURL string) string {
	host, port := hostPortFromURL(rawURL)
	return fmt.Sprintf("Cannot reach %s: this computer must also reach the file storage on port %s.", host, port)
}

func formatNameNotFound(host string) string {
	return fmt.Sprintf("Cannot find %s: this computer does not know that name.", host)
}

func nameNotFoundError(err error) (string, bool) {
	if err == nil {
		return "", false
	}
	var dnsErr *net.DNSError
	if !errors.As(err, &dnsErr) {
		return "", false
	}
	if !dnsErr.IsNotFound && dnsErr.Err != "no such host" {
		return "", false
	}
	return strings.TrimSpace(dnsErr.Name), true
}

func nameNotFoundHost(err error, rawURL string) (string, bool) {
	name, ok := nameNotFoundError(err)
	if !ok {
		return "", false
	}
	if name != "" {
		return name, true
	}
	host, _ := hostPortFromURL(rawURL)
	return host, true
}

func formatReady(rawURL, name string) string {
	host, _ := hostPortFromURL(rawURL)
	return fmt.Sprintf("Connected to %s as %s. Ready for work.", host, name)
}

func hostPortFromURL(rawURL string) (string, string) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Hostname() == "" {
		return strings.TrimSpace(rawURL), "443"
	}
	host := parsed.Hostname()
	port := parsed.Port()
	if port == "" {
		switch strings.ToLower(parsed.Scheme) {
		case "http":
			port = "80"
		default:
			port = "443"
		}
	}
	return host, port
}

func isCertError(err error) bool {
	if err == nil {
		return false
	}
	var certVerify *tls.CertificateVerificationError
	var unknownAuth x509.UnknownAuthorityError
	var certInvalid x509.CertificateInvalidError
	var hostErr x509.HostnameError
	var sysRoots x509.SystemRootsError
	return errors.As(err, &certVerify) ||
		errors.As(err, &unknownAuth) ||
		errors.As(err, &certInvalid) ||
		errors.As(err, &hostErr) ||
		errors.As(err, &sysRoots)
}

func isConnectionError(err error) bool {
	if err == nil {
		return false
	}
	if errors.Is(err, syscall.ECONNREFUSED) ||
		errors.Is(err, syscall.EHOSTUNREACH) ||
		errors.Is(err, syscall.ENETUNREACH) ||
		errors.Is(err, syscall.ECONNRESET) ||
		errors.Is(err, syscall.ETIMEDOUT) {
		return true
	}
	var netErr net.Error
	if errors.As(err, &netErr) {
		return true
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return true
	}
	return false
}

func isTokenRefusedError(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.Status == http.StatusUnauthorized ||
		(apiErr.Status == http.StatusForbidden && apiErr.Code == "runner_revoked")
}

func classifyJoinOrServerError(serverURL string, err error) (msg string, refused bool) {
	if err == nil {
		return "", false
	}
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		switch apiErr.Code {
		case "join_key_used", "invalid_join_key":
			return msgKeyInvalidOrUsed, true
		case "join_key_expired":
			return msgKeyExpired, true
		}
		if isTokenRefusedError(err) {
			return msgTokenRefused, true
		}
		return fmt.Sprintf("Server returned an error (%d).", apiErr.Status), false
	}
	if host, ok := nameNotFoundHost(err, serverURL); ok {
		return formatNameNotFound(host), false
	}
	if isCertError(err) {
		return formatUntrustedCert(serverURL), false
	}
	if isConnectionError(err) {
		return formatNoConnection(serverURL), false
	}
	return "", false
}

type messageLog struct {
	mu       sync.Mutex
	lastMsg  string
	lastTime time.Time
	now      func() time.Time
	emit     func(msg string)
	repeat   time.Duration
}

func newMessageLog() *messageLog {
	return &messageLog{
		now:    time.Now,
		emit:   func(msg string) { slog.Info(msg) },
		repeat: defaultMsgRepeat,
	}
}

// Say logs msg as a single line once, and again only when the message changes
// or the repeat interval (10 minutes by default) has elapsed.
func (m *messageLog) Say(msg string) {
	if m == nil || msg == "" {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	nowFn := m.now
	if nowFn == nil {
		nowFn = time.Now
	}
	repeat := m.repeat
	if repeat <= 0 {
		repeat = defaultMsgRepeat
	}
	now := nowFn()
	if msg == m.lastMsg && !m.lastTime.IsZero() && now.Sub(m.lastTime) < repeat {
		return
	}
	m.lastMsg = msg
	m.lastTime = now
	if m.emit != nil {
		m.emit(msg)
	} else {
		slog.Info(msg)
	}
}

func nextBackoff(current, max time.Duration) time.Duration {
	if max <= 0 {
		max = defaultMaxBackoff
	}
	if current <= 0 {
		if time.Second < max {
			return time.Second
		}
		return max
	}
	next := current * 2
	if next > max {
		return max
	}
	return next
}
