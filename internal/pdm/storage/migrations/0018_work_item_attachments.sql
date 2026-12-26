-- WorkItem attachments with immutable content-addressed object references,
-- project/repository linkage, and attachment quota reservation owner kind.

CREATE TABLE work_item_attachments (
    id INTEGER PRIMARY KEY,
    work_item_id INTEGER NOT NULL REFERENCES work_items(id) ON DELETE CASCADE,
    repo_id INTEGER NOT NULL REFERENCES repositories(id) ON DELETE CASCADE,
    project_id INTEGER NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    path TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes > 0),
    sha256 TEXT NOT NULL CHECK (length(sha256) = 64),
    uploaded_by INTEGER NOT NULL REFERENCES users(id),
    created_at TEXT NOT NULL,
    UNIQUE (work_item_id, path)
);

CREATE INDEX idx_work_item_attachments_item ON work_item_attachments (work_item_id, path, id);
CREATE INDEX idx_work_item_attachments_repo ON work_item_attachments (repo_id, id);
CREATE INDEX idx_work_item_attachments_project_sha ON work_item_attachments (project_id, sha256);
CREATE INDEX idx_work_item_attachments_sha ON work_item_attachments (sha256);

-- Rebuild quota reservations to allow the dedicated 'attachment' owner kind
-- while preserving existing reservation rows and indexes.
CREATE TABLE storage_quota_reservations_v2 (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    owner_kind TEXT NOT NULL CHECK (owner_kind IN ('upload', 'artifact', 'checkin', 'fork', 'restore', 'attachment')),
    owner_key TEXT NOT NULL,
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (project_id, sha256)
);

INSERT INTO storage_quota_reservations_v2
    (id, project_id, repo_id, sha256, size_bytes, owner_kind, owner_key, expires_at, created_at)
SELECT id, project_id, repo_id, sha256, size_bytes, owner_kind, owner_key, expires_at, created_at
FROM storage_quota_reservations;

DROP TABLE storage_quota_reservations;
ALTER TABLE storage_quota_reservations_v2 RENAME TO storage_quota_reservations;

CREATE INDEX idx_storage_quota_reservations_project ON storage_quota_reservations (project_id, expires_at);
CREATE INDEX idx_storage_quota_reservations_owner ON storage_quota_reservations (project_id, owner_key);
