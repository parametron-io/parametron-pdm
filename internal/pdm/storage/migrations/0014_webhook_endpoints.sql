-- Optional project-scoped external notification endpoints and durable deliveries.

CREATE TABLE webhook_endpoints (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    slug TEXT NOT NULL,
    target_type TEXT NOT NULL CHECK (target_type IN ('webhook', 'email')),
    url_or_config_encrypted TEXT NOT NULL,
    secret_encrypted TEXT NOT NULL DEFAULT '',
    is_enabled INTEGER NOT NULL DEFAULT 1 CHECK (is_enabled IN (0, 1)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    UNIQUE (project_id, slug)
);

CREATE INDEX idx_webhook_endpoints_project ON webhook_endpoints (project_id, id);

CREATE TABLE notification_deliveries (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    outbox_id INTEGER NOT NULL REFERENCES notification_outbox(id),
    endpoint_id INTEGER NOT NULL REFERENCES webhook_endpoints(id) ON DELETE CASCADE,
    recipient_user_id INTEGER REFERENCES users(id),
    event_type TEXT NOT NULL,
    rule_name TEXT NOT NULL DEFAULT '',
    payload_json TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending', 'delivered', 'failed')) DEFAULT 'pending',
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TEXT NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    delivered_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_notification_deliveries_due ON notification_deliveries (status, next_attempt_at, id);
CREATE INDEX idx_notification_deliveries_project ON notification_deliveries (project_id, endpoint_id, id);
CREATE INDEX idx_notification_deliveries_outbox ON notification_deliveries (outbox_id, id);
