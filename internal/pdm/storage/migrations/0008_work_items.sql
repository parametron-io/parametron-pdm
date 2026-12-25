-- WorkItem core for Issues: work items, typed metadata values, relations,
-- linked repository paths, and comments.

CREATE TABLE work_items (
    id INTEGER PRIMARY KEY,
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    number INTEGER NOT NULL CHECK (number > 0),
    kind TEXT NOT NULL CHECK (kind IN ('issue', 'pr')),
    issue_type_slug TEXT NOT NULL DEFAULT '',
    title TEXT NOT NULL,
    body TEXT NOT NULL DEFAULT '',
    state TEXT NOT NULL CHECK (state IN ('open', 'closed', 'released')) DEFAULT 'open',
    author_id INTEGER NOT NULL REFERENCES users(id),
    source_branch TEXT NOT NULL DEFAULT '',
    target_branch TEXT NOT NULL DEFAULT '',
    head_sha TEXT NOT NULL DEFAULT '',
    labels_json TEXT NOT NULL DEFAULT '[]',
    created_at TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    closed_at TEXT,
    UNIQUE (repo_id, number)
);

CREATE INDEX idx_work_items_repo_kind_state ON work_items (repo_id, kind, state, number);

CREATE TABLE work_item_metadata_values (
    work_item_id INTEGER NOT NULL REFERENCES work_items(id),
    field_key TEXT NOT NULL,
    value_json TEXT NOT NULL,
    updated_at TEXT NOT NULL,
    PRIMARY KEY (work_item_id, field_key)
);

CREATE TABLE work_item_relations (
    id INTEGER PRIMARY KEY,
    src_item_id INTEGER NOT NULL REFERENCES work_items(id),
    dst_item_id INTEGER NOT NULL REFERENCES work_items(id),
    relation_type TEXT NOT NULL CHECK (relation_type IN ('sub_issue', 'blocks')),
    created_at TEXT NOT NULL,
    UNIQUE (src_item_id, dst_item_id, relation_type),
    CHECK (src_item_id <> dst_item_id)
);

CREATE INDEX idx_work_item_relations_src ON work_item_relations (src_item_id, relation_type);
CREATE INDEX idx_work_item_relations_dst ON work_item_relations (dst_item_id, relation_type);

CREATE TABLE work_item_linked_paths (
    work_item_id INTEGER NOT NULL REFERENCES work_items(id),
    file_path TEXT NOT NULL,
    PRIMARY KEY (work_item_id, file_path)
);

CREATE TABLE work_item_comments (
    id INTEGER PRIMARY KEY,
    work_item_id INTEGER NOT NULL REFERENCES work_items(id),
    author_id INTEGER NOT NULL REFERENCES users(id),
    body TEXT NOT NULL,
    created_at TEXT NOT NULL
);

CREATE INDEX idx_work_item_comments_item ON work_item_comments (work_item_id, id);
