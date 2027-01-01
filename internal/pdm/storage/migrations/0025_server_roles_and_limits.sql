-- Server-wide user roles, per-user project limits, and per-project repository limits.

ALTER TABLE users ADD COLUMN role TEXT NOT NULL DEFAULT 'member' CHECK (role IN ('admin', 'manager', 'member'));
ALTER TABLE users ADD COLUMN project_limit INTEGER CHECK (project_limit IS NULL OR project_limit >= 1);
ALTER TABLE users ADD COLUMN project_limit_own INTEGER NOT NULL DEFAULT 0 CHECK (project_limit_own IN (0, 1));

UPDATE users SET role = CASE WHEN is_instance_admin = 1 THEN 'admin' ELSE 'manager' END;

ALTER TABLE projects ADD COLUMN max_repositories INTEGER CHECK (max_repositories IS NULL OR max_repositories >= 1);
