-- Repository creation defaults and per-repository settings:
-- visibility_follows_project, max_file_bytes (NULL = no limit), and
-- delete_merged_branch. Existing repositories keep no file limit and delete
-- merged source branches; only non-private repositories whose visibility
-- already equals their project's visibility follow the project from now on,
-- so private repositories never become more visible.

ALTER TABLE repositories ADD COLUMN visibility_follows_project INTEGER NOT NULL DEFAULT 0
    CHECK (visibility_follows_project IN (0, 1));
ALTER TABLE repositories ADD COLUMN max_file_bytes INTEGER
    CHECK (max_file_bytes IS NULL OR max_file_bytes >= 1);
ALTER TABLE repositories ADD COLUMN delete_merged_branch INTEGER NOT NULL DEFAULT 1
    CHECK (delete_merged_branch IN (0, 1));

UPDATE repositories
SET visibility_follows_project = 1
WHERE visibility IN ('internal', 'public')
  AND visibility = (
      SELECT p.visibility FROM projects p WHERE p.id = repositories.project_id
  );
