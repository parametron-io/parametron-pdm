-- Track when a job most recently entered the queue (created, retried, or
-- requeued after losing its runner); jobs from before this update use created_at.

ALTER TABLE jobs ADD COLUMN queued_at TEXT;

UPDATE jobs SET queued_at = created_at WHERE queued_at IS NULL OR queued_at = '';
