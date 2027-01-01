-- Admin project observability: stored Git disk usage and last change timestamps.

ALTER TABLE projects ADD COLUMN last_change_at TEXT;
ALTER TABLE repositories ADD COLUMN git_size_bytes INTEGER NOT NULL DEFAULT 0 CHECK (git_size_bytes >= 0);
ALTER TABLE repositories ADD COLUMN size_measure_mark INTEGER NOT NULL DEFAULT 0 CHECK (size_measure_mark >= 0);
ALTER TABLE repositories ADD COLUMN last_change_at TEXT;

-- Existing repositories must be measured once by the background worker.
UPDATE repositories SET size_measure_mark = 1;

UPDATE repositories SET last_change_at = COALESCE((
    SELECT MAX(created_at) FROM audit_events
    WHERE scope_type = 'repo' AND scope_id = repositories.id
      AND action IN ('repo.created','repo.checkin','pr.merged','repo.updated','repo.archived','repo.unarchived','repo.deleted','repo.forked')
), created_at);

UPDATE projects SET last_change_at = COALESCE((
    SELECT MAX(created_at) FROM audit_events
    WHERE action IN ('project.created','project.updated','project.quota_updated','project.archived','project.unarchived','project.deleted','policy_compiled','repo.created','repo.checkin','pr.merged','repo.updated','repo.archived','repo.unarchived','repo.deleted','repo.forked')
      AND (
        (scope_type = 'project' AND scope_id = projects.id)
        OR (scope_type = 'repo' AND scope_id IN (SELECT id FROM repositories WHERE project_id = projects.id))
      )
), created_at);
