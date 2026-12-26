-- Per-runner credentials, runner lifecycle state, and job retry metadata.

ALTER TABLE runners ADD COLUMN state TEXT NOT NULL DEFAULT 'online';
ALTER TABLE runners ADD COLUMN revoked_at TEXT;
ALTER TABLE runners ADD COLUMN state_changed_at TEXT;

UPDATE runners SET state = status, state_changed_at = COALESCE(last_heartbeat_at, created_at);

CREATE TABLE runner_credentials (
    id INTEGER PRIMARY KEY,
    runner_id INTEGER NOT NULL REFERENCES runners(id) ON DELETE CASCADE,
    token_hash TEXT NOT NULL UNIQUE,
    token_prefix TEXT NOT NULL DEFAULT '',
    label TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    expires_at TEXT,
    revoked_at TEXT,
    last_used_at TEXT
);

CREATE INDEX idx_runner_credentials_runner ON runner_credentials (runner_id, id);
CREATE INDEX idx_runner_credentials_hash ON runner_credentials (token_hash);

ALTER TABLE jobs ADD COLUMN attempt_count INTEGER NOT NULL DEFAULT 0;
