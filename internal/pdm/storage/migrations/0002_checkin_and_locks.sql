-- Check-in intent metadata for recovery finalization and single active lock
-- enforcement per repository path (locks are repository-global).

ALTER TABLE checkin_intents ADD COLUMN actor_id INTEGER;
ALTER TABLE checkin_intents ADD COLUMN origin TEXT;
ALTER TABLE checkin_intents ADD COLUMN ip_address TEXT;

CREATE UNIQUE INDEX idx_file_locks_repo_path_unique ON file_locks (repo_id, path);
