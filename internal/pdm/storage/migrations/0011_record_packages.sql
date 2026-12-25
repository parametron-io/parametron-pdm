-- Durable ingestion of Engine record packages and normalized record queries.

CREATE TABLE record_packages (
    id INTEGER PRIMARY KEY,
    project_id INTEGER NOT NULL REFERENCES projects(id),
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    commit_sha TEXT NOT NULL,
    job_id INTEGER NOT NULL UNIQUE REFERENCES jobs(id),
    runner_id INTEGER REFERENCES runners(id),
    schema_version TEXT NOT NULL,
    layout_version TEXT NOT NULL,
    package_key TEXT NOT NULL,
    manifest_sha256 TEXT NOT NULL,
    manifest_json TEXT NOT NULL,
    ownership_json TEXT NOT NULL DEFAULT '{}',
    record_count INTEGER NOT NULL CHECK (record_count >= 0),
    raw_evidence_count INTEGER NOT NULL CHECK (raw_evidence_count >= 0),
    artifact_file_count INTEGER NOT NULL CHECK (artifact_file_count >= 0),
    created_at TEXT NOT NULL
);

CREATE INDEX idx_record_packages_repo_commit ON record_packages (repo_id, commit_sha, id);
CREATE INDEX idx_record_packages_project ON record_packages (project_id, id);

CREATE TABLE normalized_records (
    id INTEGER PRIMARY KEY,
    package_id INTEGER NOT NULL REFERENCES record_packages(id),
    project_id INTEGER NOT NULL REFERENCES projects(id),
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    commit_sha TEXT NOT NULL,
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    sequence INTEGER NOT NULL CHECK (sequence >= 0),
    family TEXT NOT NULL CHECK (family IN ('execution', 'artifact', 'observation', 'reference', 'failure', 'verification')),
    outcome_key TEXT NOT NULL DEFAULT '',
    record_key TEXT NOT NULL,
    identity_id TEXT NOT NULL,
    identity_algorithm TEXT NOT NULL,
    contract_path TEXT NOT NULL,
    payload_json TEXT NOT NULL,
    payload_sha256 TEXT NOT NULL,
    provenance_json TEXT NOT NULL DEFAULT '{}',
    source_revision_id TEXT NOT NULL DEFAULT '',
    plan_id TEXT NOT NULL DEFAULT '',
    plan_hash TEXT NOT NULL DEFAULT '',
    input_kinds_json TEXT NOT NULL DEFAULT '[]',
    input_identities_json TEXT NOT NULL DEFAULT '[]',
    verification_outcome TEXT NOT NULL DEFAULT '',
    failure_class TEXT NOT NULL DEFAULT '',
    artifact_path TEXT NOT NULL DEFAULT '',
    artifact_filename TEXT NOT NULL DEFAULT '',
    artifact_checksum_sha256 TEXT NOT NULL DEFAULT '',
    created_at TEXT NOT NULL,
    UNIQUE (package_id, identity_id),
    UNIQUE (package_id, contract_path)
);

CREATE INDEX idx_normalized_records_repo_commit ON normalized_records (repo_id, commit_sha, package_id, sequence);
CREATE INDEX idx_normalized_records_project ON normalized_records (project_id, package_id, sequence);
CREATE INDEX idx_normalized_records_job ON normalized_records (job_id, sequence);
CREATE INDEX idx_normalized_records_family ON normalized_records (family, package_id, sequence);
CREATE INDEX idx_normalized_records_identity ON normalized_records (identity_id);
CREATE INDEX idx_normalized_records_record_key ON normalized_records (record_key);
CREATE INDEX idx_normalized_records_outcome ON normalized_records (outcome_key);
CREATE INDEX idx_normalized_records_plan ON normalized_records (plan_hash, plan_id);
CREATE INDEX idx_normalized_records_source_revision ON normalized_records (source_revision_id);
CREATE INDEX idx_normalized_records_verification ON normalized_records (verification_outcome);
CREATE INDEX idx_normalized_records_failure ON normalized_records (failure_class);

CREATE TABLE normalized_record_inputs (
    id INTEGER PRIMARY KEY,
    record_id INTEGER NOT NULL REFERENCES normalized_records(id),
    sequence INTEGER NOT NULL CHECK (sequence >= 0),
    kind TEXT NOT NULL DEFAULT '',
    identity TEXT NOT NULL DEFAULT '',
    digest_sha256 TEXT NOT NULL DEFAULT ''
);

CREATE INDEX idx_normalized_record_inputs_record ON normalized_record_inputs (record_id, sequence);
CREATE INDEX idx_normalized_record_inputs_kind_identity ON normalized_record_inputs (kind, identity);

CREATE TABLE normalized_record_artifact_links (
    id INTEGER PRIMARY KEY,
    record_id INTEGER NOT NULL REFERENCES normalized_records(id),
    artifact_id INTEGER NOT NULL REFERENCES artifacts(id),
    created_at TEXT NOT NULL,
    UNIQUE (record_id, artifact_id)
);

CREATE INDEX idx_record_artifact_links_record ON normalized_record_artifact_links (record_id, artifact_id);
CREATE INDEX idx_record_artifact_links_artifact ON normalized_record_artifact_links (artifact_id);

CREATE TABLE record_package_raw_evidence (
    id INTEGER PRIMARY KEY,
    package_id INTEGER NOT NULL REFERENCES record_packages(id),
    project_id INTEGER NOT NULL REFERENCES projects(id),
    repo_id INTEGER NOT NULL REFERENCES repositories(id),
    commit_sha TEXT NOT NULL,
    job_id INTEGER NOT NULL REFERENCES jobs(id),
    contract_path TEXT NOT NULL,
    outcome_key TEXT NOT NULL DEFAULT '',
    sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    created_at TEXT NOT NULL,
    UNIQUE (package_id, contract_path)
);

CREATE INDEX idx_record_package_raw_evidence_package ON record_package_raw_evidence (package_id, contract_path);
CREATE INDEX idx_record_package_raw_evidence_sha ON record_package_raw_evidence (sha256);

CREATE TABLE record_package_artifact_files (
    id INTEGER PRIMARY KEY,
    package_id INTEGER NOT NULL REFERENCES record_packages(id),
    contract_path TEXT NOT NULL,
    sha256 TEXT NOT NULL,
    size_bytes INTEGER NOT NULL CHECK (size_bytes >= 0),
    created_at TEXT NOT NULL,
    UNIQUE (package_id, contract_path)
);

CREATE INDEX idx_record_package_artifact_files_package ON record_package_artifact_files (package_id, contract_path);
