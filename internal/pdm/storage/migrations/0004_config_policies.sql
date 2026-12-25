-- Phase 2 project configuration policy compilation cache and degraded state.

ALTER TABLE projects ADD COLUMN degraded_policy INTEGER NOT NULL DEFAULT 0;

CREATE TABLE compiled_policies (
    project_id INTEGER PRIMARY KEY REFERENCES projects(id),
    config_commit_sha TEXT NOT NULL,
    policy_blob_json TEXT NOT NULL,
    updated_at TEXT NOT NULL
);
