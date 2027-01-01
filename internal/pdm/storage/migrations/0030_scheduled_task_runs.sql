-- Scheduled task run history and schedule catch-up state.

CREATE TABLE task_runs (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    task_id TEXT NOT NULL CHECK (task_id IN ('backup', 'check_files', 'clear_notifications')),
    started_at TEXT NOT NULL,
    finished_at TEXT,
    result TEXT CHECK (result IS NULL OR result IN ('ok', 'failed')),
    error TEXT,
    summary_json TEXT NOT NULL DEFAULT '{}'
);

CREATE INDEX idx_task_runs_task_id_id ON task_runs (task_id, id DESC);

CREATE TABLE task_schedule_state (
    task_id TEXT PRIMARY KEY CHECK (task_id IN ('backup', 'check_files', 'clear_notifications')),
    last_handled_occurrence TEXT,
    updated_at TEXT NOT NULL
);
