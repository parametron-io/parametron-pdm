-- Runners, jobs, artifacts, and job-scoped tokens for the Phase 1 runner protocol.

CREATE TABLE runners (
    id INTEGER PRIMARY KEY,
    project_id INTEGER REFERENCES projects(id),
    name TEXT NOT NULL UNIQUE,
    token_hash TEXT NOT NULL,
    os TEXT NOT NULL,
    engine_version TEXT NOT NULL,
    adapters_json TEXT NOT NULL,
    license_slots_json TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('online', 'offline')) DEFAULT 'online',
    last_heartbeat_at TEXT,
    created_at TEXT NOT NULL
);

CREATE TABLE jobs (
    id INTEGER PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    commit_sha TEXT NOT NULL,
    work_item_id INTEGER,
    trigger_event TEXT NOT NULL,
    workflow_name TEXT NOT NULL,
    required_engine_version TEXT NOT NULL DEFAULT '',
    required_adapters_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL CHECK (status IN ('queued', 'running', 'passed', 'failed', 'canceled')) DEFAULT 'queued',
    runner_id INTEGER REFERENCES runners(id),
    normalized_record_json TEXT,
    failure_json TEXT,
    exit_code INTEGER,
    created_at TEXT NOT NULL,
    started_at TEXT,
    finished_at TEXT
);

CREATE INDEX idx_jobs_status_created ON jobs (status, created_at, id);
CREATE INDEX idx_jobs_runner_status ON jobs (runner_id, status);

CREATE TABLE artifacts (
    id INTEGER PRIMARY KEY,
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    commit_sha TEXT NOT NULL,
    name TEXT NOT NULL,
    content_type TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    storage_key TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    created_at TEXT NOT NULL,
    UNIQUE (job_id, name)
);

CREATE INDEX idx_artifacts_job ON artifacts (job_id, name);

CREATE TABLE job_tokens (
    token_hash TEXT PRIMARY KEY,
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    runner_id INTEGER NOT NULL REFERENCES runners(id),
    expires_at TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_job_tokens_job ON job_tokens (job_id);
