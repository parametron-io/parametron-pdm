CREATE TABLE merge_intents (
    id INTEGER PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    work_item_id INTEGER NOT NULL REFERENCES work_items(id),
    work_item_number INTEGER NOT NULL,
    source_branch TEXT NOT NULL,
    target_branch TEXT NOT NULL,
    source_head_sha TEXT NOT NULL,
    target_head_sha TEXT NOT NULL,
    base_head_sha TEXT NOT NULL,
    merge_commit_sha TEXT NOT NULL,
    merge_type TEXT NOT NULL CHECK (merge_type IN ('fast_forward', 'three_way', 'already_merged')),
    needs_ref_update INTEGER NOT NULL DEFAULT 1 CHECK (needs_ref_update IN (0, 1)),
    conflict_resolution TEXT NOT NULL DEFAULT '',
    objects_json TEXT NOT NULL DEFAULT '[]',
    sole_policy_admin_exception INTEGER NOT NULL DEFAULT 0 CHECK (sole_policy_admin_exception IN (0, 1)),
    actor_id INTEGER NOT NULL REFERENCES users(id),
    origin TEXT NOT NULL,
    ip_address TEXT NOT NULL DEFAULT '',
    merged_at TEXT NOT NULL,
    workflow_outcome_json TEXT NOT NULL DEFAULT '{}',
    repo_workflow_applied INTEGER NOT NULL DEFAULT 0 CHECK (repo_workflow_applied IN (0, 1)),
    repo_before_json TEXT NOT NULL DEFAULT '{}',
    repo_working_json TEXT NOT NULL DEFAULT '{}',
    repo_rule_events_json TEXT NOT NULL DEFAULT '[]',
    status TEXT NOT NULL CHECK (status IN ('prepared', 'completed', 'cancelled')) DEFAULT 'prepared',
    policy_committed INTEGER NOT NULL DEFAULT 0 CHECK (policy_committed IN (0, 1)),
    metadata_committed INTEGER NOT NULL DEFAULT 0 CHECK (metadata_committed IN (0, 1)),
    workflow_applied INTEGER NOT NULL DEFAULT 0 CHECK (workflow_applied IN (0, 1)),
    notification_enqueued INTEGER NOT NULL DEFAULT 0 CHECK (notification_enqueued IN (0, 1)),
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    completed_at TEXT
);

CREATE INDEX idx_merge_intents_status ON merge_intents (status, id);
CREATE UNIQUE INDEX idx_merge_intents_pending_work_item ON merge_intents (work_item_id) WHERE status = 'prepared';
CREATE INDEX idx_merge_intents_pending_branch ON merge_intents (repo_id, source_branch, status);
