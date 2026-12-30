-- Setup completed marker plus upgrade backfill for servers that already have an
-- active instance administrator with a non-empty password hash.
CREATE TABLE server_setup (
    id INTEGER PRIMARY KEY CHECK (id = 1),
    completed_at TEXT NOT NULL
);

INSERT OR IGNORE INTO server_setup (id, completed_at)
SELECT 1, strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE EXISTS (
    SELECT 1 FROM users
    WHERE is_instance_admin = 1
      AND disabled_at IS NULL
      AND password_hash <> ''
);
