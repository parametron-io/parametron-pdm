package service

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/url"
	"os"
	"sort"
	"strings"
	"time"

	"parametron/internal/pdm/model"
)

const (
	defaultWebhookTimeout = 10 * time.Second
	defaultSMTPTimeout    = 20 * time.Second
	maxSMTPCAFileBytes    = 4 << 20
)

// NotificationDeliveryPolicy configures webhook egress and SMTP TLS policy.
type NotificationDeliveryPolicy struct {
	WebhookAllowHTTP           bool
	WebhookAllowPrivateTargets bool
	WebhookMaxRedirects        int
	SMTPAllowInsecure          bool
	SMTPCAFile                 string
	SMTPTimeout                time.Duration
}

func defaultNotificationDeliveryPolicy() NotificationDeliveryPolicy {
	return NotificationDeliveryPolicy{WebhookMaxRedirects: 0, SMTPTimeout: defaultSMTPTimeout}
}

// ConfigureNotificationDelivery validates and applies outbound delivery policy
// (webhook egress restrictions and SMTP TLS trust/timeouts).
func (s *Service) ConfigureNotificationDelivery(policy NotificationDeliveryPolicy) error {
	if policy.WebhookMaxRedirects < 0 || policy.WebhookMaxRedirects > 5 {
		return model.NewError("invalid_request", "webhook_max_redirects must be between 0 and 5")
	}
	if policy.SMTPTimeout < 0 {
		return model.NewError("invalid_request", "smtp_timeout must be positive")
	}
	if policy.SMTPTimeout == 0 {
		policy.SMTPTimeout = defaultSMTPTimeout
	}
	var pool *x509.CertPool
	if path := strings.TrimSpace(policy.SMTPCAFile); path != "" {
		info, err := os.Stat(path)
		if err != nil || !info.Mode().IsRegular() || info.Size() > maxSMTPCAFileBytes {
			return model.NewError("invalid_request", "smtp_ca_file could not be read")
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return model.NewError("invalid_request", "smtp_ca_file could not be read")
		}
		pool, _ = x509.SystemCertPool()
		if pool == nil {
			pool = x509.NewCertPool()
		}
		if !pool.AppendCertsFromPEM(data) {
			return model.NewError("invalid_request", "smtp_ca_file contains no valid CA certificates")
		}
	}
	s.notificationPolicy = policy
	s.smtpRootCAs = pool
	return nil
}

// NotificationDeliveryError carries deterministic outbound delivery failure
// classification without including destinations or secret material.
type NotificationDeliveryError struct {
	Code    string
	Message string
}

func (e *NotificationDeliveryError) Error() string {
	if e.Message == "" {
		return e.Code
	}
	return e.Code + ": " + e.Message
}

func deliveryError(code, message string) error {
	return &NotificationDeliveryError{Code: code, Message: message}
}

func deliveryFailureCode(err error) string {
	var classified *NotificationDeliveryError
	if errors.As(err, &classified) {
		return classified.Code
	}
	return ""
}

func terminalDeliveryFailure(code string) bool {
	switch code {
	case "webhook_url_invalid", "webhook_scheme_not_allowed", "webhook_target_denied",
		"webhook_redirect_denied", "webhook_redirect_limit", "webhook_dns_failed",
		"smtp_insecure_transport_denied", "smtp_tls_required", "smtp_tls_failed", "smtp_auth_failed":
		return true
	default:
		return false
	}
}

var metadataIPs = []net.IP{
	net.ParseIP("169.254.169.254"),
	net.ParseIP("169.254.170.2"),
	net.ParseIP("fd00:ec2::254"),
}

var metadataHosts = map[string]struct{}{
	"metadata":                   {},
	"metadata.google.internal":   {},
	"metadata.goog":              {},
	"instance-data":              {},
	"instance-data.ec2.internal": {},
	"metadata.azure.internal":    {},
}

func unmapIP(ip net.IP) net.IP {
	if v4 := ip.To4(); v4 != nil {
		return v4
	}
	return ip.To16()
}

func isMetadataIP(ip net.IP) bool {
	unmapped := unmapIP(ip)
	for _, candidate := range metadataIPs {
		if candidate != nil && unmapped.Equal(candidate) {
			return true
		}
	}
	return false
}

func isMetadataHost(host string) bool {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if _, denied := metadataHosts[host]; denied {
		return true
	}
	return strings.HasSuffix(host, ".metadata.google.internal")
}

func isCGNATOrBenchmark(ip net.IP) bool {
	ip = unmapIP(ip)
	// 100.64.0.0/10 (carrier-grade NAT) and 198.18.0.0/15 (benchmark).
	if v4 := ip.To4(); v4 != nil {
		if v4[0] == 100 && v4[1] >= 64 && v4[1] <= 127 {
			return true
		}
		if v4[0] == 198 && (v4[1] == 18 || v4[1] == 19) {
			return true
		}
	}
	return false
}

func webhookIPAllowed(ip net.IP, policy NotificationDeliveryPolicy) bool {
	if ip == nil {
		return false
	}
	ip = unmapIP(ip)
	if isMetadataIP(ip) {
		return false
	}
	if ip.IsUnspecified() || ip.IsMulticast() || ip.IsInterfaceLocalMulticast() {
		return false
	}
	if policy.WebhookAllowPrivateTargets {
		return true
	}
	if ip.IsLoopback() || ip.IsPrivate() || ip.IsLinkLocalUnicast() || ip.IsLinkLocalMulticast() || isCGNATOrBenchmark(ip) {
		return false
	}
	return true
}

func webhookHostnameDenied(host string, policy NotificationDeliveryPolicy) error {
	host = strings.ToLower(strings.TrimSuffix(strings.TrimSpace(host), "."))
	if host == "" {
		return deliveryError("webhook_url_invalid", "webhook host is empty")
	}
	if isMetadataHost(host) {
		return deliveryError("webhook_target_denied", "webhook target host is not allowed")
	}
	if host == "localhost" || strings.HasSuffix(host, ".localhost") {
		if !policy.WebhookAllowPrivateTargets {
			return deliveryError("webhook_target_denied", "webhook target host is not allowed")
		}
	}
	if ip := net.ParseIP(host); ip != nil && !webhookIPAllowed(ip, policy) {
		return deliveryError("webhook_target_denied", "webhook target address is not allowed")
	}
	return nil
}

func validateWebhookURLPolicy(rawURL string, policy NotificationDeliveryPolicy) (*url.URL, error) {
	trimmed := strings.TrimSpace(rawURL)
	if trimmed == "" || len(trimmed) > 2048 {
		return nil, deliveryError("webhook_url_invalid", "webhook url is invalid")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || parsed.Host == "" || parsed.Hostname() == "" {
		return nil, deliveryError("webhook_url_invalid", "webhook url must be a valid absolute URL")
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return nil, deliveryError("webhook_scheme_not_allowed", "webhook url scheme must be http or https")
	}
	if parsed.Scheme == "http" && !policy.WebhookAllowHTTP {
		return nil, deliveryError("webhook_scheme_not_allowed", "webhook http scheme is not allowed")
	}
	if parsed.User != nil {
		return nil, deliveryError("webhook_url_invalid", "webhook url userinfo is not allowed")
	}
	if parsed.Fragment != "" {
		return nil, deliveryError("webhook_url_invalid", "webhook url fragments are not allowed")
	}
	if port := parsed.Port(); port != "" {
		var numeric int
		if _, scanErr := fmt.Sscanf(port, "%d", &numeric); scanErr != nil || numeric < 1 || numeric > 65535 {
			return nil, deliveryError("webhook_url_invalid", "webhook url port is invalid")
		}
	}
	if err := webhookHostnameDenied(parsed.Hostname(), policy); err != nil {
		return nil, err
	}
	return parsed, nil
}

func classifyWebhookNetError(err error) error {
	if err == nil {
		return nil
	}
	var classified *NotificationDeliveryError
	if errors.As(err, &classified) {
		return classified
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return deliveryError("webhook_timeout", "webhook request timed out")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return deliveryError("webhook_timeout", "webhook request timed out")
	}
	var certVerification *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var certificateInvalid x509.CertificateInvalidError
	if errors.As(err, &certVerification) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameErr) || errors.As(err, &certificateInvalid) {
		return deliveryError("webhook_tls_failed", "webhook TLS verification failed")
	}
	return deliveryError("webhook_connection_failed", "webhook connection failed")
}

func validatedDialContext(policy NotificationDeliveryPolicy, timeout time.Duration) func(context.Context, string, string) (net.Conn, error) {
	if timeout <= 0 {
		timeout = defaultWebhookTimeout
	}
	return func(ctx context.Context, network, address string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(address)
		if err != nil || strings.TrimSpace(host) == "" {
			return nil, deliveryError("webhook_url_invalid", "webhook target address is invalid")
		}
		if err := webhookHostnameDenied(host, policy); err != nil {
			return nil, err
		}
		var candidates []net.IP
		if literal := net.ParseIP(host); literal != nil {
			candidates = []net.IP{literal}
		} else {
			addresses, lookupErr := net.DefaultResolver.LookupIPAddr(ctx, host)
			if lookupErr != nil {
				if ctx.Err() != nil && (errors.Is(ctx.Err(), context.DeadlineExceeded) || errors.Is(ctx.Err(), context.Canceled)) {
					return nil, deliveryError("webhook_timeout", "webhook DNS resolution timed out")
				}
				return nil, deliveryError("webhook_dns_failed", "webhook host could not be resolved")
			}
			seen := map[string]struct{}{}
			for _, addr := range addresses {
				if addr.IP == nil {
					continue
				}
				key := addr.IP.String()
				if _, exists := seen[key]; exists {
					continue
				}
				seen[key] = struct{}{}
				candidates = append(candidates, addr.IP)
			}
			sort.Slice(candidates, func(i, j int) bool { return candidates[i].String() < candidates[j].String() })
		}
		allowed := make([]net.IP, 0, len(candidates))
		for _, ip := range candidates {
			if webhookIPAllowed(ip, policy) {
				allowed = append(allowed, ip)
			}
		}
		if len(allowed) == 0 {
			return nil, deliveryError("webhook_target_denied", "webhook target address is not allowed")
		}
		dialer := &net.Dialer{Timeout: timeout}
		var lastErr error
		for _, ip := range allowed {
			conn, dialErr := dialer.DialContext(ctx, network, net.JoinHostPort(ip.String(), port))
			if dialErr == nil {
				return conn, nil
			}
			lastErr = dialErr
		}
		return nil, classifyWebhookNetError(lastErr)
	}
}

func classifySMTPError(err error, fallbackCode, fallbackMessage string) error {
	if err == nil {
		return nil
	}
	var classified *NotificationDeliveryError
	if errors.As(err, &classified) {
		return classified
	}
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, context.Canceled) {
		return deliveryError("smtp_timeout", "smtp delivery timed out")
	}
	var netErr net.Error
	if errors.As(err, &netErr) && netErr.Timeout() {
		return deliveryError("smtp_timeout", "smtp delivery timed out")
	}
	var certVerification *tls.CertificateVerificationError
	var unknownAuthority x509.UnknownAuthorityError
	var hostnameErr x509.HostnameError
	var certificateInvalid x509.CertificateInvalidError
	if errors.As(err, &certVerification) || errors.As(err, &unknownAuthority) ||
		errors.As(err, &hostnameErr) || errors.As(err, &certificateInvalid) {
		return deliveryError("smtp_tls_failed", "smtp TLS verification failed")
	}
	return deliveryError(fallbackCode, fallbackMessage)
}
