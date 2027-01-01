-- Admin jobs and activity pagination indexes.

CREATE INDEX idx_jobs_status_id ON jobs (status, id);
CREATE INDEX idx_audit_events_action_id ON audit_events (action, id);
