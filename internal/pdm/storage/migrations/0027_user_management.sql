-- User management: last sign-in tracking and temporary password change state.

ALTER TABLE users ADD COLUMN last_sign_in_at TEXT;
ALTER TABLE users ADD COLUMN must_change_password INTEGER NOT NULL DEFAULT 0
    CHECK (must_change_password IN (0, 1));

UPDATE users
SET last_sign_in_at = (
    SELECT MAX(s.created_at) FROM user_sessions s WHERE s.user_id = users.id
)
WHERE EXISTS (
    SELECT 1 FROM user_sessions s WHERE s.user_id = users.id
);
