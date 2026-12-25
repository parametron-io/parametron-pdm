-- Durable quota reservations for pending upload targets and check-in intents.

CREATE TABLE storage_quota_reservations (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    owner_kind TEXT NOT NULL CHECK (owner_kind IN ('upload', 'artifact', 'checkin', 'fork', 'restore')),
    owner_key TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (project_id, sha256)
);

CREATE INDEX idx_storage_quota_reservations_project ON storage_quota_reservations (project_id, expires_at);
CREATE INDEX idx_storage_quota_reservations_owner ON storage_quota_reservations (project_id, owner_key);
