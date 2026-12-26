-- Project/repository lifecycle metadata: display fields, archive state, and
-- soft-delete retention state (rows, Git, objects, audit and provenance kept;
-- slugs released for reuse).

ALTER TABLE projects ADD COLUMN description TEXT NOT NULL DEFAULT '';
ALTER TABLE projects ADD COLUMN archived_at TEXT;
ALTER TABLE projects ADD COLUMN deleted_at TEXT;
CREATE INDEX idx_projects_deleted ON projects (deleted_at, slug);

ALTER TABLE repositories ADD COLUMN name TEXT NOT NULL DEFAULT '';
ALTER TABLE repositories ADD COLUMN description TEXT NOT NULL DEFAULT '';
ALTER TABLE repositories ADD COLUMN archived_at TEXT;
ALTER TABLE repositories ADD COLUMN deleted_at TEXT;
ALTER TABLE repositories ADD COLUMN forked_from_source_deleted_at TEXT;
UPDATE repositories SET name = slug WHERE name = '';
CREATE INDEX idx_repositories_project_deleted ON repositories (project_id, deleted_at, slug);
