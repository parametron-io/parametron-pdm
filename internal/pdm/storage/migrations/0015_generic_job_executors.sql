-- Generic shell/container runner executor declarations and eligibility.

ALTER TABLE runners ADD COLUMN capabilities_json TEXT NOT NULL DEFAULT '["engine"]';

ALTER TABLE jobs ADD COLUMN executor TEXT NOT NULL DEFAULT 'engine';
ALTER TABLE jobs ADD COLUMN job_definition_json TEXT NOT NULL DEFAULT '{"executor":"engine"}';
ALTER TABLE jobs ADD COLUMN required_capabilities_json TEXT NOT NULL DEFAULT '["engine"]';

CREATE INDEX idx_jobs_executor_status ON jobs (executor, status, created_at, id);
