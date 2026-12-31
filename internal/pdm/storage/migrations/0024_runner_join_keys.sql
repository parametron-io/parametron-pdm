-- pragma: foreign_keys=off
-- Rebuild runners to allow reusing a revoked runner's name (partial unique
-- index on active runners) and add one-time join-key, protocol/version, and
-- self-check columns.

CREATE TABLE runners_v2 (
    id INTEGER PRIMARY KEY,
    project_id INTEGER REFERENCES projects(id),
    name TEXT NOT NULL,
    token_hash TEXT NOT NULL,
    os TEXT NOT NULL,
    engine_version TEXT NOT NULL,
    adapters_json TEXT NOT NULL,
    capabilities_json TEXT NOT NULL DEFAULT '["engine"]',
    license_slots_json TEXT NOT NULL,
    status TEXT NOT NULL CHECK (status IN ('online', 'offline')) DEFAULT 'online',
    state TEXT NOT NULL DEFAULT 'online',
    revoked_at TEXT,
    state_changed_at TEXT,
    last_heartbeat_at TEXT,
    created_at TEXT NOT NULL,
    join_key_hash TEXT NOT NULL DEFAULT '',
    join_token_hash TEXT NOT NULL DEFAULT '',
    join_expires_at TEXT,
    joined_at TEXT,
    protocol INTEGER,
    version TEXT NOT NULL DEFAULT '',
    cad_version TEXT NOT NULL DEFAULT '',
    check_status TEXT NOT NULL DEFAULT '' CHECK (check_status IN ('', 'pending', 'passed', 'failed')),
    check_code TEXT NOT NULL DEFAULT '' CHECK (check_code IN ('', 'freecad_failed', 'storage_unreachable')),
    check_detail TEXT NOT NULL DEFAULT '',
    check_requested INTEGER NOT NULL DEFAULT 0 CHECK (check_requested IN (0, 1))
);

INSERT INTO runners_v2 (
    id, project_id, name, token_hash, os, engine_version, adapters_json,
    capabilities_json, license_slots_json, status, state, revoked_at,
    state_changed_at, last_heartbeat_at, created_at
)
SELECT
    id, project_id, name, token_hash, os, engine_version, adapters_json,
    capabilities_json, license_slots_json, status, state, revoked_at,
    state_changed_at, last_heartbeat_at, created_at
FROM runners;

DROP TABLE runners;
ALTER TABLE runners_v2 RENAME TO runners;

CREATE UNIQUE INDEX idx_runners_active_name ON runners (name) WHERE state != 'revoked';
CREATE UNIQUE INDEX idx_runners_join_key_hash ON runners (join_key_hash) WHERE join_key_hash != '';
