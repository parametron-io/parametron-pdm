-- Hard-fork sync plans and two-stage intentional sync state.

CREATE TABLE repo_sync_plans (
    id INTEGER PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    source_repo_id INTEGER NOT NULL REFERENCES repositories(id),
    source_branch TEXT NOT NULL,
    target_branch TEXT NOT NULL,
    base_sha TEXT NOT NULL,
    source_sha TEXT NOT NULL,
    target_sha TEXT NOT NULL,
    plan_hash TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('previewed', 'applied', 'stale', 'failed')) DEFAULT 'previewed',
    commits_json TEXT NOT NULL DEFAULT '[]',
    changed_files_json TEXT NOT NULL DEFAULT '[]',
    conflicts_json TEXT NOT NULL DEFAULT '[]',
    record_packages_json TEXT NOT NULL DEFAULT '[]',
    created_by INTEGER NOT NULL REFERENCES users(id),
    created_at TEXT NOT NULL,
    applied_at TEXT,
    result_branch TEXT NOT NULL DEFAULT '',
    result_commit_sha TEXT NOT NULL DEFAULT '',
    snapshot_ref TEXT NOT NULL DEFAULT '',
    result_pr_number INTEGER,
    resolution TEXT NOT NULL DEFAULT ''
);

CREATE INDEX idx_repo_sync_plans_repo_status ON repo_sync_plans (repo_id, status, id);
CREATE INDEX idx_repo_sync_plans_source ON repo_sync_plans (source_repo_id, source_branch, status, id);
