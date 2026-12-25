-- Phase 2 declarative RBAC membership and repository metadata state storage.

CREATE TABLE project_team_members (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    team_slug TEXT NOT NULL,
    user_id INTEGER NOT NULL REFERENCES users(id),
    assigned_by INTEGER REFERENCES users(id),
    created_at TEXT NOT NULL,
    UNIQUE (project_id, team_slug, user_id)
);

CREATE INDEX idx_project_team_members_team ON project_team_members (project_id, team_slug, user_id);
CREATE INDEX idx_project_team_members_user ON project_team_members (project_id, user_id);

CREATE TABLE repo_metadata_values (
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    field_key TEXT NOT NULL,
    value_json TEXT NOT NULL,
    updated_by INTEGER REFERENCES users(id),
    updated_at TEXT NOT NULL,
    PRIMARY KEY (repo_id, field_key)
);
