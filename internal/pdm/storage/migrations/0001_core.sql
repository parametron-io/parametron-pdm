-- Phase 1 core PDM schema.
-- Ids are database-local integers; cross-system identities use logical names,
-- repository slugs, commit SHAs, and content SHA-256 digests.

CREATE TABLE users (
    id INTEGER PRIMARY KEY,
    username TEXT NOT NULL UNIQUE,
    email TEXT NOT NULL UNIQUE,
    password_hash TEXT NOT NULL,
    is_instance_admin INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL
);

CREATE TABLE projects (
    id INTEGER PRIMARY KEY,
    slug TEXT NOT NULL UNIQUE,
    name TEXT NOT NULL,
    owner_id INTEGER NOT NULL REFERENCES users(id),
    visibility TEXT NOT NULL CHECK (visibility IN ('private', 'internal', 'public')) DEFAULT 'private',
    config_repo_id INTEGER,
    storage_quota_bytes INTEGER CHECK (storage_quota_bytes IS NULL OR storage_quota_bytes >= 0),
    created_at TEXT NOT NULL
);

CREATE TABLE repositories (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    slug TEXT NOT NULL,
    default_branch TEXT NOT NULL DEFAULT 'main',
    visibility TEXT NOT NULL CHECK (visibility IN ('private', 'internal', 'public')) DEFAULT 'private',
    forked_from_repo_id INTEGER REFERENCES repositories(id),
    forked_from_label TEXT,
    forked_from_sha TEXT,
    is_config_repo INTEGER NOT NULL DEFAULT 0,
    created_at TEXT NOT NULL,
    UNIQUE (project_id, slug)
);

CREATE TABLE lfs_objects (
    id INTEGER PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    storage_key TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (repo_id, sha256)
);

-- Locks are repository-global: there is intentionally no branch column.
CREATE TABLE file_locks (
    id INTEGER PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    owner_id INTEGER NOT NULL REFERENCES users(id),
    lock_group_id TEXT NOT NULL,
    scope TEXT NOT NULL CHECK (scope IN ('file', 'dependencies', 'repo')),
    path TEXT NOT NULL,
    expires_at TEXT,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_file_locks_repo_path ON file_locks (repo_id, path);
CREATE INDEX idx_file_locks_group ON file_locks (repo_id, lock_group_id);

-- Write-ahead check-in intent: Prepare -> Git Commit -> Finalize -> Recovery.
CREATE TABLE checkin_intents (
    idempotency_key TEXT PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    request_hash TEXT NOT NULL,
    base_commit_sha TEXT NOT NULL,
    commit_sha TEXT,
    changes_json TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('prepared', 'committed', 'failed')),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL
);

CREATE INDEX idx_checkin_intents_status ON checkin_intents (status, updated_at);

CREATE TABLE audit_events (
    id INTEGER PRIMARY KEY,
    action TEXT NOT NULL,
    actor_id INTEGER,
    actor_credential TEXT,
    impersonator_id INTEGER,
    scope_type TEXT NOT NULL CHECK (scope_type IN ('system', 'project', 'repo')),
    scope_id INTEGER,
    origin TEXT NOT NULL CHECK (origin IN ('studio', 'runner', 'api')),
    ip_address TEXT,
    metadata_json TEXT NOT NULL DEFAULT '{}',
    created_at TEXT NOT NULL
);

CREATE INDEX idx_audit_events_scope ON audit_events (scope_type, scope_id, id);

-- audit_events is append-only: UPDATE and DELETE are rejected at the database layer.
CREATE TRIGGER audit_events_no_update
BEFORE UPDATE ON audit_events
BEGIN
    SELECT RAISE(ABORT, 'audit_events is append-only');
END;

CREATE TRIGGER audit_events_no_delete
BEFORE DELETE ON audit_events
BEGIN
    SELECT RAISE(ABORT, 'audit_events is append-only');
END;
