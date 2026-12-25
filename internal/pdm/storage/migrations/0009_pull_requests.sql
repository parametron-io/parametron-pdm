-- Pull request reviews storage.

CREATE TABLE work_item_reviews (
    id INTEGER PRIMARY KEY,
    work_item_id INTEGER NOT NULL REFERENCES work_items(id),
    reviewer_id INTEGER NOT NULL REFERENCES users(id),
    status TEXT NOT NULL CHECK (status IN ('approved', 'changes_requested', 'commented')),
    commit_sha TEXT NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL
);

CREATE INDEX idx_work_item_reviews_item ON work_item_reviews (work_item_id, id);
