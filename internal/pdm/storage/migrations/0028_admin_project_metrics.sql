-- Admin project observability: stored repository sizes and last change timestamps.

ALTER TABLE projects ADD COLUMN last_change_at TEXT;
ALTER TABLE repositories ADD COLUMN size_bytes INTEGER NOT NULL DEFAULT 0 CHECK (size_bytes >= 0);
ALTER TABLE repositories ADD COLUMN size_git_bytes INTEGER;
ALTER TABLE repositories ADD COLUMN last_change_at TEXT;

-- Backfill repository file-storage size (deduplicated by sha256 within each repository).
UPDATE repositories SET size_bytes = (
    SELECT COALESCE(SUM(size_bytes), 0) FROM (
        SELECT sha256, MAX(size_bytes) AS size_bytes FROM (
            SELECT l.sha256 AS sha256, l.size_bytes AS size_bytes
            FROM lfs_objects l WHERE l.repo_id = repositories.id
            UNION ALL
            SELECT a.sha256 AS sha256, a.size_bytes AS size_bytes
            FROM artifacts a WHERE a.repo_id = repositories.id
            UNION ALL
            SELECT p.manifest_sha256 AS sha256, length(CAST(p.manifest_json AS BLOB)) AS size_bytes
            FROM record_packages p WHERE p.repo_id = repositories.id
            UNION ALL
            SELECT n.payload_sha256 AS sha256, length(CAST(n.payload_json AS BLOB)) AS size_bytes
            FROM normalized_records n WHERE n.repo_id = repositories.id
            UNION ALL
            SELECT e.sha256 AS sha256, e.size_bytes AS size_bytes
            FROM record_package_raw_evidence e WHERE e.repo_id = repositories.id
            UNION ALL
            SELECT f.sha256 AS sha256, f.size_bytes AS size_bytes
            FROM record_package_artifact_files f
            JOIN record_packages p ON p.id = f.package_id
            WHERE p.repo_id = repositories.id
            UNION ALL
            SELECT w.sha256 AS sha256, w.size_bytes AS size_bytes
            FROM work_item_attachments w WHERE w.repo_id = repositories.id
        ) GROUP BY sha256
    )
);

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
