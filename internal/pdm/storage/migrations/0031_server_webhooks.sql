-- Server-wide admin webhooks and durable per-webhook delivery queue.

CREATE TABLE server_webhooks (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    name TEXT NOT NULL,
    url_encrypted TEXT NOT NULL,
    events_json TEXT NOT NULL,
    secret_encrypted TEXT NOT NULL DEFAULT '',
    is_enabled INTEGER NOT NULL DEFAULT 1 CHECK (is_enabled IN (0, 1)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE TABLE server_webhook_events (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    event_type TEXT NOT NULL,
    dedup_key TEXT NOT NULL UNIQUE,
    payload_json TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE TABLE server_webhook_deliveries (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    webhook_id INTEGER NOT NULL REFERENCES server_webhooks(id) ON DELETE CASCADE,
    event_id INTEGER REFERENCES server_webhook_events(id) ON DELETE CASCADE,
    event_type TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending', 'delivered', 'failed', 'canceled')) DEFAULT 'pending',
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    next_attempt_at TEXT NOT NULL,
    last_error TEXT NOT NULL DEFAULT '',
    delivered_at TEXT,
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE UNIQUE INDEX idx_server_webhook_deliveries_webhook_event
    ON server_webhook_deliveries (webhook_id, event_id) WHERE event_id IS NOT NULL;
CREATE INDEX idx_server_webhook_deliveries_due
    ON server_webhook_deliveries (status, next_attempt_at, id);
CREATE INDEX idx_server_webhook_deliveries_webhook
    ON server_webhook_deliveries (webhook_id, id);
