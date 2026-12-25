-- Phase 2 dependency lock graph cache.

CREATE TABLE repo_dependency_graph (
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    commit_sha TEXT NOT NULL,
    edges_json TEXT NOT NULL,
    source TEXT NOT NULL CHECK (source IN ('local_checkin', 'runner_engine')),
    updated_at TEXT NOT NULL,
    PRIMARY KEY (repo_id, commit_sha)
);

CREATE INDEX idx_repo_dependency_graph_updated ON repo_dependency_graph (repo_id, updated_at DESC, commit_sha DESC);
