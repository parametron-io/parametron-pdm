-- Native in-app notification inbox and outbox queue.

CREATE TABLE notifications (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    repo_id INTEGER REFERENCES repositories(id),
    recipient_user_id INTEGER NOT NULL REFERENCES users(id),
    event_type TEXT NOT NULL,
    actor_id INTEGER REFERENCES users(id),
    target_type TEXT NOT NULL,
    target_id TEXT NOT NULL,
    summary_payload_json TEXT NOT NULL,
    is_read INTEGER NOT NULL DEFAULT 0 CHECK (is_read IN (0, 1)),
    read_at TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_notifications_recipient_id ON notifications (recipient_user_id, id);
CREATE INDEX idx_notifications_project_recipient ON notifications (project_id, recipient_user_id, is_read, id);

CREATE TABLE notification_outbox (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    event_type TEXT NOT NULL,
    dedup_key TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    debounce_until TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('pending', 'dispatched', 'failed')) DEFAULT 'pending',
    retry_count INTEGER NOT NULL DEFAULT 0,
    last_error TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    dispatched_at TEXT
);

CREATE INDEX idx_notification_outbox_due ON notification_outbox (status, debounce_until, id);
CREATE INDEX idx_notification_outbox_dedup ON notification_outbox (dedup_key, status);
CREATE UNIQUE INDEX idx_notification_outbox_pending_dedup ON notification_outbox (dedup_key) WHERE status = 'pending';
