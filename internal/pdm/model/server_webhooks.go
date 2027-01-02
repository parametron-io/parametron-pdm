package model

// Server-wide webhook event names accepted in endpoint configurations.
const (
	ServerWebhookEventPROpened    = "pr.opened"
	ServerWebhookEventPRMerged    = "pr.merged"
	ServerWebhookEventIssueOpened = "issue.opened"
	ServerWebhookEventJobFailed   = "job.failed"
	ServerWebhookEventTest        = "test"
)

// AllowedServerWebhookEvents returns the fixed allowed event list.
func AllowedServerWebhookEvents() []string {
	return []string{ServerWebhookEventPROpened, ServerWebhookEventPRMerged, ServerWebhookEventIssueOpened, ServerWebhookEventJobFailed}
}

// IsAllowedServerWebhookEvent reports whether event is one of the four events.
func IsAllowedServerWebhookEvent(event string) bool {
	switch event {
	case ServerWebhookEventPROpened, ServerWebhookEventPRMerged, ServerWebhookEventIssueOpened, ServerWebhookEventJobFailed:
		return true
	default:
		return false
	}
}

// ServerWebhookLastDelivery describes the newest delivery row of a webhook.
type ServerWebhookLastDelivery struct {
	At     string  `json:"at"`
	Status string  `json:"status"`
	Error  *string `json:"error"`
}

// ServerWebhook is the admin representation of one server-wide webhook.
type ServerWebhook struct {
	ID           int64                      `json:"id"`
	Name         string                     `json:"name"`
	URL          string                     `json:"url"`
	Events       []string                   `json:"events"`
	Enabled      bool                       `json:"enabled"`
	HasSecret    bool                       `json:"has_secret"`
	LastDelivery *ServerWebhookLastDelivery `json:"last_delivery"`

	// Internal storage fields, never serialized.
	URLEncrypted    string `json:"-"`
	SecretEncrypted string `json:"-"`
	CreatedAt       string `json:"-"`
	UpdatedAt       string `json:"-"`
}

// AdminWebhookList is the GET /api/v1/admin/webhooks response.
type AdminWebhookList struct {
	Webhooks []ServerWebhook `json:"webhooks"`
}

// ServerWebhookDelivery is one durable queue row processed by the dispatcher.
type ServerWebhookDelivery struct {
	ID            int64  `json:"id"`
	WebhookID     int64  `json:"webhook_id"`
	EventID       *int64 `json:"event_id,omitempty"`
	EventType     string `json:"event_type"`
	PayloadJSON   string `json:"payload_json"`
	Status        string `json:"status"`
	AttemptCount  int    `json:"attempt_count"`
	LastError     string `json:"last_error"`
	NextAttemptAt string `json:"next_attempt_at"`
	CreatedAt     string `json:"created_at"`
	UpdatedAt     string `json:"updated_at"`
}

// AdminWebhookTestError is the safe error object returned by webhook test.
type AdminWebhookTestError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
}

// AdminWebhookTestResult is the POST /api/v1/admin/webhooks/{id}/test response.
type AdminWebhookTestResult struct {
	OK    bool                   `json:"ok"`
	Error *AdminWebhookTestError `json:"error,omitempty"`
}
