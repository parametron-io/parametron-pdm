CREATE TABLE work_item_review_requests (
    id INTEGER PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    work_item_id INTEGER NOT NULL REFERENCES work_items(id),
    requested_by INTEGER NOT NULL REFERENCES users(id),
    source_head TEXT NOT NULL,
    remaining_current_head_review_ids_json TEXT NOT NULL DEFAULT '[]',
    created_at TEXT NOT NULL
);

CREATE INDEX idx_work_item_review_requests_item ON work_item_review_requests (work_item_id, id);

CREATE TABLE work_item_review_request_dismissals (
    request_id INTEGER NOT NULL REFERENCES work_item_review_requests(id),
    review_id INTEGER NOT NULL REFERENCES work_item_reviews(id),
    PRIMARY KEY (request_id, review_id)
);

CREATE INDEX idx_work_item_review_request_dismissals_review ON work_item_review_request_dismissals (review_id);
