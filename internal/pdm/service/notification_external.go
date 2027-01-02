package service

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/smtp"
	"strconv"
	"strings"
	"time"

	"parametron/internal/pdm/model"
	"parametron/internal/pdm/store"
)

const (
	maxNotificationDeliveryAttempts = 3
	notificationDeliveryBaseDelay   = 30 * time.Second
)

// CreateWebhookEndpointInput is the API input for creating an external endpoint.
type CreateWebhookEndpointInput struct {
	Slug       string         `json:"slug"`
	TargetType string         `json:"target_type"`
	Config     map[string]any `json:"config"`
	Secret     string         `json:"secret,omitempty"`
	Enabled    *bool          `json:"enabled,omitempty"`
}

// UpdateWebhookEndpointInput is the API input for patching an endpoint.
type UpdateWebhookEndpointInput struct {
	Config  map[string]any `json:"config,omitempty"`
	Secret  *string        `json:"secret,omitempty"`
	Enabled *bool          `json:"enabled,omitempty"`
}

// WebhookEndpointListResult is the bounded endpoint list response.
type WebhookEndpointListResult struct {
	Endpoints []model.WebhookEndpoint `json:"endpoints"`
	Total     int                     `json:"total"`
	Limit     int                     `json:"limit"`
	Offset    int                     `json:"offset"`
}

// WebhookDeliveryRequest is one outbound webhook HTTP request.
type WebhookDeliveryRequest struct {
	EndpointID          int64
	Slug                string
	URL                 string
	Headers             map[string]string
	Body                []byte
	Timeout             time.Duration
	AllowHTTP           bool
	AllowPrivateTargets bool
	MaxRedirects        int
}

// WebhookTransport delivers one webhook request and returns the HTTP status.
type WebhookTransport interface {
	Deliver(ctx context.Context, request WebhookDeliveryRequest) (int, error)
}

// EmailMessage is one outbound email delivery.
type EmailMessage struct {
	Host     string
	Port     int
	From     string
	To       string
	Username string
	Password string
	UseTLS   bool
	Subject  string
	Body     string
	Timeout  time.Duration
	RootCAs  *x509.CertPool
}

// EmailTransport sends one email message.
type EmailTransport interface {
	Send(ctx context.Context, message EmailMessage) error
}

type httpWebhookTransport struct{}

func newDefaultWebhookTransport() WebhookTransport { return httpWebhookTransport{} }

func (httpWebhookTransport) Deliver(ctx context.Context, request WebhookDeliveryRequest) (int, error) {
	timeout := request.Timeout
	if timeout <= 0 {
		timeout = defaultWebhookTimeout
	}
	policy := NotificationDeliveryPolicy{
		WebhookAllowHTTP: request.AllowHTTP, WebhookAllowPrivateTargets: request.AllowPrivateTargets,
		WebhookMaxRedirects: request.MaxRedirects,
	}
	parsed, err := validateWebhookURLPolicy(request.URL, policy)
	if err != nil {
		return 0, err
	}
	transport := &http.Transport{
		Proxy:                 nil,
		DialContext:           validatedDialContext(policy, timeout),
		TLSClientConfig:       &tls.Config{MinVersion: tls.VersionTLS12},
		TLSHandshakeTimeout:   timeout,
		ResponseHeaderTimeout: timeout,
		DisableKeepAlives:     true,
	}
	defer transport.CloseIdleConnections()
	client := &http.Client{
		Timeout:   timeout,
		Transport: transport,
		CheckRedirect: func(next *http.Request, via []*http.Request) error {
			if request.MaxRedirects <= 0 {
				return deliveryError("webhook_redirect_denied", "webhook redirects are not allowed")
			}
			if len(via) > request.MaxRedirects {
				return deliveryError("webhook_redirect_limit", "webhook redirect limit exceeded")
			}
			if _, err := validateWebhookURLPolicy(next.URL.String(), policy); err != nil {
				return err
			}
			return nil
		},
	}
	httpRequest, err := http.NewRequestWithContext(ctx, http.MethodPost, parsed.String(), bytes.NewReader(request.Body))
	if err != nil {
		return 0, deliveryError("webhook_url_invalid", "webhook request could not be built")
	}
	for key, value := range request.Headers {
		httpRequest.Header.Set(key, value)
	}
	response, err := client.Do(httpRequest)
	if err != nil {
		if response != nil && response.Body != nil {
			response.Body.Close()
		}
		classified := classifyWebhookNetError(err)
		return 0, classified
	}
	defer response.Body.Close()
	_, _ = io.Copy(io.Discard, io.LimitReader(response.Body, 4096))
	return response.StatusCode, nil
}

type smtpEmailTransport struct{}

func newDefaultEmailTransport() EmailTransport { return smtpEmailTransport{} }

func (smtpEmailTransport) Send(ctx context.Context, message EmailMessage) error {
	if strings.TrimSpace(message.Host) == "" || strings.TrimSpace(message.From) == "" || strings.TrimSpace(message.To) == "" {
		return deliveryError("smtp_config_invalid", "email transport configuration is incomplete")
	}
	port := message.Port
	if port <= 0 {
		port = 587
	}
	timeout := message.Timeout
	if timeout <= 0 {
		timeout = defaultSMTPTimeout
	}
	dialCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	address := net.JoinHostPort(message.Host, strconv.Itoa(port))
	dialer := &net.Dialer{Timeout: timeout}
	conn, err := dialer.DialContext(dialCtx, "tcp", address)
	if err != nil {
		return classifySMTPError(err, "smtp_connection_failed", "email transport connection failed")
	}
	defer conn.Close()
	if deadline, ok := dialCtx.Deadline(); ok {
		_ = conn.SetDeadline(deadline)
	}
	tlsConfig := &tls.Config{ServerName: message.Host, MinVersion: tls.VersionTLS12, RootCAs: message.RootCAs}
	if message.UseTLS && port == 465 {
		tlsConn := tls.Client(conn, tlsConfig)
		if err := tlsConn.HandshakeContext(dialCtx); err != nil {
			return classifySMTPError(err, "smtp_tls_failed", "email transport TLS verification failed")
		}
		conn = tlsConn
	}
	client, err := smtp.NewClient(conn, message.Host)
	if err != nil {
		return classifySMTPError(err, "smtp_handshake_failed", "email transport handshake failed")
	}
	defer client.Close()
	if message.UseTLS && port != 465 {
		if ok, _ := client.Extension("STARTTLS"); !ok {
			return deliveryError("smtp_tls_required", "smtp server does not support STARTTLS")
		}
		if err := client.StartTLS(tlsConfig); err != nil {
			return classifySMTPError(err, "smtp_tls_failed", "email transport TLS verification failed")
		}
	}
	if strings.TrimSpace(message.Username) != "" {
		auth := smtp.PlainAuth("", message.Username, message.Password, message.Host)
		if err := client.Auth(auth); err != nil {
			return classifySMTPError(err, "smtp_auth_failed", "email transport authentication failed")
		}
	}
	if err := client.Mail(message.From); err != nil {
		return classifySMTPError(err, "smtp_sender_rejected", "email transport sender rejected")
	}
	if err := client.Rcpt(message.To); err != nil {
		return classifySMTPError(err, "smtp_recipient_rejected", "email transport recipient rejected")
	}
	writer, err := client.Data()
	if err != nil {
		return classifySMTPError(err, "smtp_data_failed", "email transport data failed")
	}
	var content bytes.Buffer
	fmt.Fprintf(&content, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/plain; charset=utf-8\r\n\r\n%s\r\n",
		message.From, message.To, message.Subject, message.Body)
	if _, err := writer.Write(content.Bytes()); err != nil {
		_ = writer.Close()
		return classifySMTPError(err, "smtp_data_failed", "email transport write failed")
	}
	if err := writer.Close(); err != nil {
		return classifySMTPError(err, "smtp_data_failed", "email transport write failed")
	}
	_ = client.Quit()
	return nil
}

// SetNotificationWebhookTransport injects a webhook transport (tests/fakes);
// passing nil restores the default HTTP transport.
func (s *Service) SetNotificationWebhookTransport(transport WebhookTransport) {
	if transport == nil {
		transport = newDefaultWebhookTransport()
	}
	s.webhookTransport = transport
}

// SetNotificationEmailTransport injects an email transport (tests/fakes);
// passing nil restores the default SMTP transport.
func (s *Service) SetNotificationEmailTransport(transport EmailTransport) {
	if transport == nil {
		transport = newDefaultEmailTransport()
	}
	s.emailTransport = transport
}

func (s *Service) encryptNotificationValue(plaintext string) (string, error) {
	if s.notificationKeyring == nil {
		return "", errors.New("notification keyring is not configured")
	}
	return s.notificationKeyring.Encrypt(plaintext)
}

func (s *Service) decryptNotificationValue(encoded string) (string, error) {
	if s.notificationKeyring == nil {
		return "", errors.New("notification keyring is not configured")
	}
	return s.notificationKeyring.Decrypt(encoded)
}

func (s *Service) loadProjectWebhookAccess(ctx context.Context, actor model.User, projectSlug string) (model.Project, projectAccess, error) {
	project, access, err := s.getProjectForActor(ctx, actor, projectSlug)
	if err != nil {
		return model.Project{}, projectAccess{}, err
	}
	if access.Archived {
		return model.Project{}, projectAccess{}, model.ErrProjectArchived
	}
	if !access.Visible || !access.allows(PermissionNotificationsManage) {
		return model.Project{}, projectAccess{}, model.ErrForbidden
	}
	return project, access, nil
}

func (s *Service) validateWebhookEndpointConfig(targetType string, config map[string]any) (map[string]any, error) {
	if config == nil {
		return nil, model.NewError("invalid_webhook_endpoint", "endpoint config is required")
	}
	normalized := map[string]any{}
	switch targetType {
	case "webhook":
		for key, value := range config {
			if key != "url" && key != "timeout_seconds" {
				return nil, model.NewErrorWithDetails("invalid_webhook_endpoint", "unknown webhook config field", map[string]any{"field": key})
			}
			normalized[key] = value
		}
		rawURL, ok := normalized["url"].(string)
		if !ok || strings.TrimSpace(rawURL) == "" {
			return nil, model.NewError("invalid_webhook_endpoint", "webhook config requires a non-empty url")
		}
		parsed, err := validateWebhookURLPolicy(rawURL, s.notificationPolicy)
		if err != nil {
			code := deliveryFailureCode(err)
			return nil, model.NewErrorWithDetails("invalid_webhook_endpoint", "webhook url is not allowed by egress policy", map[string]any{"failure_code": code})
		}
		normalized["url"] = parsed.String()
		if timeout, exists := normalized["timeout_seconds"]; exists {
			seconds, ok := intFromJSON(timeout)
			if !ok || seconds < 1 || seconds > 300 {
				return nil, model.NewError("invalid_webhook_endpoint", "webhook timeout_seconds must be an integer between 1 and 300")
			}
			normalized["timeout_seconds"] = seconds
		}
	case "email":
		for key, value := range config {
			switch key {
			case "host", "port", "from", "username", "use_tls", "timeout_seconds":
			default:
				return nil, model.NewErrorWithDetails("invalid_webhook_endpoint", "unknown email config field", map[string]any{"field": key})
			}
			normalized[key] = value
		}
		host, ok := normalized["host"].(string)
		if !ok || strings.TrimSpace(host) == "" {
			return nil, model.NewError("invalid_webhook_endpoint", "email config requires a non-empty host")
		}
		normalized["host"] = strings.TrimSpace(host)
		from, ok := normalized["from"].(string)
		if !ok || !strings.Contains(strings.TrimSpace(from), "@") {
			return nil, model.NewError("invalid_webhook_endpoint", "email config requires a from address")
		}
		normalized["from"] = strings.TrimSpace(from)
		if port, exists := normalized["port"]; exists {
			value, ok := intFromJSON(port)
			if !ok || value < 1 || value > 65535 {
				return nil, model.NewError("invalid_webhook_endpoint", "email port must be an integer between 1 and 65535")
			}
			normalized["port"] = value
		}
		if username, exists := normalized["username"]; exists {
			text, ok := username.(string)
			if !ok {
				return nil, model.NewError("invalid_webhook_endpoint", "email username must be a string")
			}
			normalized["username"] = text
		}
		useTLSValue := true
		if useTLS, exists := normalized["use_tls"]; exists {
			flag, ok := useTLS.(bool)
			if !ok {
				return nil, model.NewError("invalid_webhook_endpoint", "email use_tls must be a boolean")
			}
			useTLSValue = flag
		}
		if !useTLSValue && !s.notificationPolicy.SMTPAllowInsecure {
			return nil, model.NewError("invalid_webhook_endpoint", "email use_tls must be true unless smtp_allow_insecure is enabled")
		}
		normalized["use_tls"] = useTLSValue
		if timeout, exists := normalized["timeout_seconds"]; exists {
			seconds, ok := intFromJSON(timeout)
			if !ok || seconds < 1 || seconds > 300 {
				return nil, model.NewError("invalid_webhook_endpoint", "email timeout_seconds must be an integer between 1 and 300")
			}
			normalized["timeout_seconds"] = seconds
		}
	default:
		return nil, model.NewError("invalid_webhook_endpoint", "target_type must be webhook or email")
	}
	return normalized, nil
}

func intFromJSON(value any) (int, bool) {
	switch typed := value.(type) {
	case int:
		return typed, true
	case int64:
		return int(typed), true
	case float64:
		if typed != float64(int(typed)) {
			return 0, false
		}
		return int(typed), true
	case json.Number:
		parsed, err := typed.Int64()
		return int(parsed), err == nil
	default:
		return 0, false
	}
}

func (s *Service) sanitizeWebhookEndpoint(endpoint model.WebhookEndpoint) (model.WebhookEndpoint, error) {
	configJSON, err := s.decryptNotificationValue(endpoint.ConfigEncrypted)
	if err != nil {
		return model.WebhookEndpoint{}, model.NewError("storage_failed", "decrypt endpoint config failed")
	}
	config := map[string]any{}
	if strings.TrimSpace(configJSON) != "" {
		if err := json.Unmarshal([]byte(configJSON), &config); err != nil {
			return model.WebhookEndpoint{}, model.NewError("storage_failed", "decode endpoint config failed")
		}
	}
	endpoint.Config = config
	endpoint.HasSecret = endpoint.SecretEncrypted != ""
	endpoint.ConfigEncrypted = ""
	endpoint.SecretEncrypted = ""
	return endpoint, nil
}

func (s *Service) decryptEndpointSettings(endpoint model.WebhookEndpoint) (map[string]any, string, error) {
	configJSON, err := s.decryptNotificationValue(endpoint.ConfigEncrypted)
	if err != nil {
		return nil, "", err
	}
	config := map[string]any{}
	if err := json.Unmarshal([]byte(configJSON), &config); err != nil {
		return nil, "", err
	}
	secret, err := s.decryptNotificationValue(endpoint.SecretEncrypted)
	if err != nil {
		return nil, "", err
	}
	return config, secret, nil
}

// CreateWebhookEndpoint creates one project-scoped webhook/email endpoint with
// encrypted config and secret.
func (s *Service) CreateWebhookEndpoint(ctx context.Context, actor model.User, projectSlug string, input CreateWebhookEndpointInput, meta RequestMeta) (model.WebhookEndpoint, error) {
	project, _, err := s.loadProjectWebhookAccess(ctx, actor, projectSlug)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	slug := strings.TrimSpace(input.Slug)
	if err := model.ValidateSlug(slug); err != nil {
		return model.WebhookEndpoint{}, model.NewErrorWithDetails("invalid_webhook_endpoint", "endpoint slug must match ^[a-z0-9]+(?:-[a-z0-9]+)*$", map[string]any{"slug": slug})
	}
	targetType := strings.TrimSpace(input.TargetType)
	config, err := s.validateWebhookEndpointConfig(targetType, input.Config)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	if len(input.Secret) > 4096 {
		return model.WebhookEndpoint{}, model.NewError("invalid_webhook_endpoint", "secret must be at most 4096 characters")
	}
	configJSON, err := json.Marshal(config)
	if err != nil {
		return model.WebhookEndpoint{}, model.NewError("invalid_webhook_endpoint", "endpoint config cannot be encoded")
	}
	configEncrypted, err := s.encryptNotificationValue(string(configJSON))
	if err != nil {
		return model.WebhookEndpoint{}, model.NewError("storage_failed", "encrypt endpoint config failed")
	}
	secretEncrypted, err := s.encryptNotificationValue(input.Secret)
	if err != nil {
		return model.WebhookEndpoint{}, model.NewError("storage_failed", "encrypt endpoint secret failed")
	}
	enabled := true
	if input.Enabled != nil {
		enabled = *input.Enabled
	}
	now := time.Now().UTC()
	created, err := s.store.CreateWebhookEndpoint(ctx, store.CreateWebhookEndpointParams{
		ProjectID: project.ID, Slug: slug, TargetType: targetType,
		ConfigEncrypted: configEncrypted, SecretEncrypted: secretEncrypted, Enabled: enabled,
		ActorID: actor.ID, Origin: meta.Origin, IPAddress: meta.IPAddress, Now: now,
	})
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	return s.sanitizeWebhookEndpoint(created)
}

// ListWebhookEndpoints lists project endpoints deterministically.
func (s *Service) ListWebhookEndpoints(ctx context.Context, actor model.User, projectSlug string, limit, offset int) (WebhookEndpointListResult, error) {
	project, _, err := s.loadProjectWebhookAccess(ctx, actor, projectSlug)
	if err != nil {
		return WebhookEndpointListResult{}, err
	}
	if limit < 0 || offset < 0 || limit > 200 {
		return WebhookEndpointListResult{}, model.NewError("invalid_request", "limit must be 0..200 and offset non-negative")
	}
	if limit == 0 {
		limit = 50
	}
	endpoints, total, err := s.store.ListWebhookEndpoints(ctx, project.ID, limit, offset)
	if err != nil {
		return WebhookEndpointListResult{}, model.NewError("storage_failed", "list webhook endpoints failed")
	}
	sanitized := make([]model.WebhookEndpoint, 0, len(endpoints))
	for _, endpoint := range endpoints {
		clean, err := s.sanitizeWebhookEndpoint(endpoint)
		if err != nil {
			return WebhookEndpointListResult{}, err
		}
		sanitized = append(sanitized, clean)
	}
	return WebhookEndpointListResult{Endpoints: sanitized, Total: total, Limit: limit, Offset: offset}, nil
}

// GetWebhookEndpoint loads one project endpoint with decrypted non-secret config.
func (s *Service) GetWebhookEndpoint(ctx context.Context, actor model.User, projectSlug, slug string) (model.WebhookEndpoint, error) {
	project, _, err := s.loadProjectWebhookAccess(ctx, actor, projectSlug)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	endpoint, err := s.store.GetWebhookEndpointBySlug(ctx, project.ID, strings.TrimSpace(slug))
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	return s.sanitizeWebhookEndpoint(endpoint)
}

// UpdateWebhookEndpoint patches config (merge), secret rotation/clear, or enabled state.
func (s *Service) UpdateWebhookEndpoint(ctx context.Context, actor model.User, projectSlug, slug string, input UpdateWebhookEndpointInput, meta RequestMeta) (model.WebhookEndpoint, error) {
	project, _, err := s.loadProjectWebhookAccess(ctx, actor, projectSlug)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	existing, err := s.store.GetWebhookEndpointBySlug(ctx, project.ID, strings.TrimSpace(slug))
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	if input.Config == nil && input.Secret == nil && input.Enabled == nil {
		return model.WebhookEndpoint{}, model.NewError("invalid_request", "at least one endpoint field must be updated")
	}
	params := store.UpdateWebhookEndpointParams{
		ProjectID: project.ID, Slug: existing.Slug, ActorID: actor.ID,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	}
	if input.Config != nil {
		oldConfig, _, err := s.decryptEndpointSettings(existing)
		if err != nil {
			return model.WebhookEndpoint{}, model.NewError("storage_failed", "decrypt endpoint config failed")
		}
		merged := map[string]any{}
		for key, value := range oldConfig {
			merged[key] = value
		}
		for key, value := range input.Config {
			if value == nil {
				delete(merged, key)
			} else {
				merged[key] = value
			}
		}
		config, err := s.validateWebhookEndpointConfig(existing.TargetType, merged)
		if err != nil {
			return model.WebhookEndpoint{}, err
		}
		encoded, err := json.Marshal(config)
		if err != nil {
			return model.WebhookEndpoint{}, model.NewError("invalid_webhook_endpoint", "endpoint config cannot be encoded")
		}
		encrypted, err := s.encryptNotificationValue(string(encoded))
		if err != nil {
			return model.WebhookEndpoint{}, model.NewError("storage_failed", "encrypt endpoint config failed")
		}
		params.ConfigEncrypted = &encrypted
	}
	if input.Secret != nil {
		if len(*input.Secret) > 4096 {
			return model.WebhookEndpoint{}, model.NewError("invalid_webhook_endpoint", "secret must be at most 4096 characters")
		}
		encrypted, err := s.encryptNotificationValue(*input.Secret)
		if err != nil {
			return model.WebhookEndpoint{}, model.NewError("storage_failed", "encrypt endpoint secret failed")
		}
		params.SecretEncrypted = &encrypted
	}
	if input.Enabled != nil {
		value := *input.Enabled
		params.Enabled = &value
	}
	updated, err := s.store.UpdateWebhookEndpoint(ctx, params)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	return s.sanitizeWebhookEndpoint(updated)
}

// DeleteWebhookEndpoint removes one endpoint.
func (s *Service) DeleteWebhookEndpoint(ctx context.Context, actor model.User, projectSlug, slug string, meta RequestMeta) (model.WebhookEndpoint, error) {
	project, _, err := s.loadProjectWebhookAccess(ctx, actor, projectSlug)
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	deleted, err := s.store.DeleteWebhookEndpoint(ctx, store.DeleteWebhookEndpointParams{
		ProjectID: project.ID, Slug: strings.TrimSpace(slug), ActorID: actor.ID,
		Origin: meta.Origin, IPAddress: meta.IPAddress, Now: time.Now().UTC(),
	})
	if err != nil {
		return model.WebhookEndpoint{}, err
	}
	return s.sanitizeWebhookEndpoint(deleted)
}

type deliveryDispatchResult struct {
	Deliveries int
	Failures   int
}

func notificationDeliveryRetryDelay(attempt int) time.Duration {
	if attempt < 1 {
		attempt = 1
	}
	delay := notificationDeliveryBaseDelay * time.Duration(attempt)
	if delay > 5*time.Minute {
		delay = 5 * time.Minute
	}
	return delay
}

func sanitizeNotificationError(message string, sensitive ...string) string {
	for _, value := range sensitive {
		if strings.TrimSpace(value) == "" {
			continue
		}
		message = strings.ReplaceAll(message, value, "[REDACTED]")
	}
	message = strings.ReplaceAll(message, "\n", " ")
	message = strings.ReplaceAll(message, "\r", " ")
	if len(message) > 256 {
		message = message[:256]
	}
	if strings.TrimSpace(message) == "" {
		return "delivery failed"
	}
	return message
}

func (s *Service) buildOutboxDeliveries(
	ctx context.Context,
	payload notificationOutboxPayload,
	outboxID int64,
	projectSlug, repoSlug, summaryText string,
	allowed []model.User,
	webhookEligible bool,
	now time.Time,
) ([]store.CreateNotificationDeliveryParams, error) {
	endpoints, err := s.store.ListEnabledWebhookEndpoints(ctx, payload.ProjectID)
	if err != nil {
		return nil, model.NewError("storage_failed", "list enabled notification endpoints failed")
	}
	if len(endpoints) == 0 {
		return nil, nil
	}
	base := map[string]any{
		"event_type": payload.EventType, "rule": payload.RuleName,
		"project_id": payload.ProjectID, "project_slug": projectSlug,
		"repo_id": payload.RepoID, "repo_slug": repoSlug,
		"actor_id": payload.ActorID, "actor_username": "",
		"target_type": payload.TargetType, "target_id": payload.TargetID,
		"work_item_number": payload.WorkItemNumber,
		"summary":          summaryText, "diff": payload.Diff,
		"coalesced_count": payload.CoalescedCount,
		"first_event_at":  payload.FirstEventAt, "latest_event_at": payload.LatestEventAt,
	}
	if payload.ActorID > 0 {
		if actor, err := s.store.GetUserByID(ctx, payload.ActorID); err == nil {
			base["actor_username"] = actor.Username
		}
	}
	recipientUsernames := make([]string, 0, len(allowed))
	for _, user := range allowed {
		recipientUsernames = append(recipientUsernames, user.Username)
	}
	webhookPayload := make(map[string]any, len(base)+1)
	for key, value := range base {
		webhookPayload[key] = value
	}
	webhookPayload["recipients"] = recipientUsernames
	encodedWebhook, err := json.Marshal(webhookPayload)
	if err != nil {
		return nil, model.NewError("storage_failed", "encode webhook notification payload failed")
	}
	encodedEmail, err := json.Marshal(base)
	if err != nil {
		return nil, model.NewError("storage_failed", "encode email notification payload failed")
	}
	deliveries := make([]store.CreateNotificationDeliveryParams, 0)
	for _, endpoint := range endpoints {
		switch endpoint.TargetType {
		case "webhook":
			if !webhookEligible {
				continue
			}
			deliveries = append(deliveries, store.CreateNotificationDeliveryParams{
				ProjectID: payload.ProjectID, OutboxID: outboxID, EndpointID: endpoint.ID,
				EventType: payload.EventType, RuleName: payload.RuleName,
				PayloadJSON: string(encodedWebhook), Now: now,
			})
		case "email":
			for i := range allowed {
				user := allowed[i]
				if strings.TrimSpace(user.Email) == "" {
					continue
				}
				userID := user.ID
				deliveries = append(deliveries, store.CreateNotificationDeliveryParams{
					ProjectID: payload.ProjectID, OutboxID: outboxID, EndpointID: endpoint.ID,
					RecipientUserID: &userID, EventType: payload.EventType, RuleName: payload.RuleName,
					PayloadJSON: string(encodedEmail), Now: now,
				})
			}
		}
	}
	return deliveries, nil
}

func (s *Service) dispatchDueNotificationDeliveries(ctx context.Context, now time.Time, limit int) (deliveryDispatchResult, error) {
	result := deliveryDispatchResult{}
	deliveries, err := s.store.ListDueNotificationDeliveries(ctx, now, limit)
	if err != nil {
		return result, model.NewError("storage_failed", "list due notification deliveries failed")
	}
	for _, delivery := range deliveries {
		delivered, err := s.processNotificationDelivery(ctx, delivery, now)
		if err != nil {
			return result, err
		}
		result.Deliveries++
		if !delivered {
			result.Failures++
		}
	}
	return result, nil
}

func (s *Service) processNotificationDelivery(ctx context.Context, delivery model.NotificationDelivery, now time.Time) (bool, error) {
	endpoint, err := s.store.GetWebhookEndpointByID(ctx, delivery.ProjectID, delivery.EndpointID)
	if err != nil {
		return s.failDeliveryAttempt(ctx, delivery, nil, nil, now, "endpoint not found", true)
	}
	if !endpoint.Enabled {
		return s.failDeliveryAttempt(ctx, delivery, &endpoint, nil, now, "endpoint disabled", true)
	}
	config, secret, decryptErr := s.decryptEndpointSettings(endpoint)
	if decryptErr != nil {
		return s.failDeliveryAttempt(ctx, delivery, &endpoint, nil, now, "endpoint configuration unavailable", true)
	}
	attempt := delivery.AttemptCount + 1
	switch endpoint.TargetType {
	case "webhook":
		webhookURL, _ := config["url"].(string)
		timeout := defaultWebhookTimeout
		if configured, ok := intFromJSON(config["timeout_seconds"]); ok && configured > 0 {
			timeout = time.Duration(configured) * time.Second
		}
		sendTime := time.Now().UTC()
		timestamp := sendTime.Unix()
		headers := map[string]string{
			"Content-Type":           "application/json",
			"User-Agent":             "parametron-pdm",
			"X-Parametron-Event":     delivery.EventType,
			"X-Parametron-Delivery":  strconv.FormatInt(delivery.ID, 10),
			"X-Parametron-Timestamp": strconv.FormatInt(timestamp, 10),
		}
		if secret != "" {
			mac := hmac.New(sha256.New, []byte(secret))
			_, _ = fmt.Fprintf(mac, "%d.%s", timestamp, delivery.PayloadJSON)
			headers["X-Parametron-Signature"] = "sha256=" + hex.EncodeToString(mac.Sum(nil))
		}
		var statusCode int
		var deliverErr error
		if _, policyErr := validateWebhookURLPolicy(webhookURL, s.notificationPolicy); policyErr != nil {
			deliverErr = policyErr
		} else {
			statusCode, deliverErr = s.webhookTransport.Deliver(ctx, WebhookDeliveryRequest{
				EndpointID: endpoint.ID, Slug: endpoint.Slug, URL: webhookURL,
				Headers: headers, Body: []byte(delivery.PayloadJSON), Timeout: timeout,
				AllowHTTP:           s.notificationPolicy.WebhookAllowHTTP,
				AllowPrivateTargets: s.notificationPolicy.WebhookAllowPrivateTargets,
				MaxRedirects:        s.notificationPolicy.WebhookMaxRedirects,
			})
		}
		if deliverErr == nil && statusCode >= 200 && statusCode < 300 {
			completedAt := time.Now().UTC()
			deliveredAt := completedAt.Format(time.RFC3339Nano)
			if err := s.store.CompleteNotificationDelivery(ctx, store.CompleteNotificationDeliveryParams{
				DeliveryID: delivery.ID, ProjectID: delivery.ProjectID, Status: "delivered",
				AttemptCount: attempt, NextAttemptAt: completedAt, DeliveredAt: &deliveredAt,
				AuditAction: "notification.webhook_delivered",
				AuditMetadata: map[string]any{
					"deliveryId": delivery.ID, "endpointId": endpoint.ID, "endpointSlug": endpoint.Slug,
					"eventType": delivery.EventType, "rule": delivery.RuleName,
					"attemptCount": attempt, "statusCode": statusCode,
				},
				Now: completedAt,
			}); err != nil {
				return false, err
			}
			return true, nil
		}
		message := "webhook returned non-success status"
		failureCode := deliveryFailureCode(deliverErr)
		if deliverErr != nil {
			message = deliverErr.Error()
		} else {
			message = fmt.Sprintf("webhook returned status %d", statusCode)
		}
		message = sanitizeNotificationError(message, secret, webhookURL)
		completedAt := time.Now().UTC()
		return s.failDeliveryAttempt(ctx, delivery, &endpoint, func(terminal bool, attempt int, next time.Time, lastError string) store.CompleteNotificationDeliveryParams {
			metadata := map[string]any{
				"deliveryId": delivery.ID, "endpointId": endpoint.ID, "endpointSlug": endpoint.Slug,
				"eventType": delivery.EventType, "rule": delivery.RuleName,
				"attemptCount": attempt, "terminal": terminal, "error": lastError,
			}
			if failureCode != "" {
				metadata["failureCode"] = failureCode
			}
			return store.CompleteNotificationDeliveryParams{
				DeliveryID: delivery.ID, ProjectID: delivery.ProjectID, Status: statusForDeliveryAttempt(terminal),
				AttemptCount: attempt, NextAttemptAt: next, LastError: lastError,
				AuditAction:   "notification.webhook_failed",
				AuditMetadata: metadata,
				Now:           completedAt,
			}
		}, completedAt, message, terminalDeliveryFailure(failureCode))
	case "email":
		var recipient *model.User
		if delivery.RecipientUserID != nil {
			if loaded, err := s.store.GetUserByID(ctx, *delivery.RecipientUserID); err == nil {
				recipient = &loaded
			}
		}
		if recipient == nil || strings.TrimSpace(recipient.Email) == "" {
			return s.failDeliveryAttempt(ctx, delivery, &endpoint, func(terminal bool, attempt int, next time.Time, lastError string) store.CompleteNotificationDeliveryParams {
				return store.CompleteNotificationDeliveryParams{
					DeliveryID: delivery.ID, ProjectID: delivery.ProjectID, Status: "failed",
					AttemptCount: attempt, NextAttemptAt: next, LastError: lastError,
					AuditAction: "notification.email_failed",
					AuditMetadata: map[string]any{
						"deliveryId": delivery.ID, "endpointId": endpoint.ID, "endpointSlug": endpoint.Slug,
						"eventType": delivery.EventType, "rule": delivery.RuleName,
						"attemptCount": attempt, "terminal": true, "error": lastError,
					},
					Now: now,
				}
			}, now, "recipient email unavailable", true)
		}
		host, _ := config["host"].(string)
		from, _ := config["from"].(string)
		username, _ := config["username"].(string)
		port, _ := intFromJSON(config["port"])
		useTLS := true
		if configured, ok := config["use_tls"].(bool); ok {
			useTLS = configured
		}
		if !useTLS && !s.notificationPolicy.SMTPAllowInsecure {
			insecureErr := deliveryError("smtp_insecure_transport_denied", "insecure SMTP transport is not allowed")
			return s.failDeliveryAttempt(ctx, delivery, &endpoint, func(terminal bool, attempt int, next time.Time, lastError string) store.CompleteNotificationDeliveryParams {
				return store.CompleteNotificationDeliveryParams{
					DeliveryID: delivery.ID, ProjectID: delivery.ProjectID, Status: "failed",
					AttemptCount: attempt, NextAttemptAt: next, LastError: lastError,
					AuditAction: "notification.email_failed",
					AuditMetadata: map[string]any{
						"deliveryId": delivery.ID, "endpointId": endpoint.ID, "endpointSlug": endpoint.Slug,
						"eventType": delivery.EventType, "rule": delivery.RuleName,
						"recipientUserId": recipient.ID, "attemptCount": attempt,
						"terminal": true, "error": lastError, "failureCode": "smtp_insecure_transport_denied",
					},
					Now: now,
				}
			}, now, sanitizeNotificationError(insecureErr.Error(), secret, host, from, username, recipient.Email), true)
		}
		timeout := s.notificationPolicy.SMTPTimeout
		if timeout <= 0 {
			timeout = defaultSMTPTimeout
		}
		if configured, ok := intFromJSON(config["timeout_seconds"]); ok && configured > 0 {
			timeout = time.Duration(configured) * time.Second
		}
		subject := "[Parametron] " + delivery.EventType
		body := delivery.PayloadJSON
		var payloadMap map[string]any
		if err := json.Unmarshal([]byte(delivery.PayloadJSON), &payloadMap); err == nil {
			if summary, ok := payloadMap["summary"].(string); ok && strings.TrimSpace(summary) != "" {
				subject += ": " + summary
				if len(subject) > 200 {
					subject = subject[:200]
				}
				body = summary + "\n\n" + delivery.PayloadJSON
			}
		}
		sendErr := s.emailTransport.Send(ctx, EmailMessage{
			Host: host, Port: port, From: from, To: recipient.Email,
			Username: username, Password: secret, UseTLS: useTLS, Subject: subject, Body: body,
			Timeout: timeout, RootCAs: s.smtpRootCAs,
		})
		if sendErr == nil {
			completedAt := time.Now().UTC()
			deliveredAt := completedAt.Format(time.RFC3339Nano)
			if err := s.store.CompleteNotificationDelivery(ctx, store.CompleteNotificationDeliveryParams{
				DeliveryID: delivery.ID, ProjectID: delivery.ProjectID, Status: "delivered",
				AttemptCount: attempt, NextAttemptAt: completedAt, DeliveredAt: &deliveredAt,
				AuditAction: "notification.email_delivered",
				AuditMetadata: map[string]any{
					"deliveryId": delivery.ID, "endpointId": endpoint.ID, "endpointSlug": endpoint.Slug,
					"eventType": delivery.EventType, "rule": delivery.RuleName,
					"recipientUserId": recipient.ID, "attemptCount": attempt,
				},
				Now: completedAt,
			}); err != nil {
				return false, err
			}
			return true, nil
		}
		failureCode := deliveryFailureCode(sendErr)
		message := sanitizeNotificationError(sendErr.Error(), secret, host, from, username, recipient.Email)
		completedAt := time.Now().UTC()
		return s.failDeliveryAttempt(ctx, delivery, &endpoint, func(terminal bool, attempt int, next time.Time, lastError string) store.CompleteNotificationDeliveryParams {
			metadata := map[string]any{
				"deliveryId": delivery.ID, "endpointId": endpoint.ID, "endpointSlug": endpoint.Slug,
				"eventType": delivery.EventType, "rule": delivery.RuleName,
				"recipientUserId": recipient.ID, "attemptCount": attempt,
				"terminal": terminal, "error": lastError,
			}
			if failureCode != "" {
				metadata["failureCode"] = failureCode
			}
			return store.CompleteNotificationDeliveryParams{
				DeliveryID: delivery.ID, ProjectID: delivery.ProjectID, Status: statusForDeliveryAttempt(terminal),
				AttemptCount: attempt, NextAttemptAt: next, LastError: lastError,
				AuditAction:   "notification.email_failed",
				AuditMetadata: metadata,
				Now:           completedAt,
			}
		}, completedAt, message, terminalDeliveryFailure(failureCode))
	default:
		return s.failDeliveryAttempt(ctx, delivery, &endpoint, nil, now, "unsupported endpoint target type", true)
	}
}

type deliveryParamsBuilder func(terminal bool, attempt int, next time.Time, lastError string) store.CompleteNotificationDeliveryParams

func statusForDeliveryAttempt(terminal bool) string {
	if terminal {
		return "failed"
	}
	return "pending"
}

func (s *Service) failDeliveryAttempt(
	ctx context.Context,
	delivery model.NotificationDelivery,
	endpoint *model.WebhookEndpoint,
	builder deliveryParamsBuilder,
	now time.Time,
	message string,
	forceTerminal bool,
) (bool, error) {
	attempt := delivery.AttemptCount + 1
	terminal := forceTerminal || attempt >= maxNotificationDeliveryAttempts
	next := now
	var params store.CompleteNotificationDeliveryParams
	if builder != nil {
		// Builder receives terminal/attempt/next/lastError; call after next is computed below.
		next = now.Add(notificationDeliveryRetryDelay(attempt))
		if terminal {
			next = now
		}
		params = builder(terminal, attempt, next, message)
	} else {
		if !terminal {
			next = now.Add(notificationDeliveryRetryDelay(attempt))
		}
		endpointID := int64(0)
		endpointSlug := ""
		if endpoint != nil {
			endpointID = endpoint.ID
			endpointSlug = endpoint.Slug
		}
		action := "notification.email_failed"
		if endpoint != nil && endpoint.TargetType == "webhook" {
			action = "notification.webhook_failed"
		}
		if endpoint == nil {
			action = "notification.delivery_failed"
		}
		params = store.CompleteNotificationDeliveryParams{
			DeliveryID: delivery.ID, ProjectID: delivery.ProjectID,
			Status: statusForDeliveryAttempt(terminal), AttemptCount: attempt, NextAttemptAt: next, LastError: message,
			AuditAction: action,
			AuditMetadata: map[string]any{
				"deliveryId": delivery.ID, "endpointId": endpointID, "endpointSlug": endpointSlug,
				"eventType": delivery.EventType, "rule": delivery.RuleName,
				"attemptCount": attempt, "terminal": terminal, "error": message,
			},
			Now: now,
		}
	}
	if err := s.store.CompleteNotificationDelivery(ctx, params); err != nil {
		return false, model.NewError("storage_failed", "update notification delivery failed")
	}
	return false, nil
}
