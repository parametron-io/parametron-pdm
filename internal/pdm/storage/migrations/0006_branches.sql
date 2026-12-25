-- Branch-aware check-in intents: idempotency and recovery are per branch.

ALTER TABLE checkin_intents ADD COLUMN branch TEXT NOT NULL DEFAULT 'main';

CREATE INDEX idx_checkin_intents_branch_status ON checkin_intents (branch, status);
