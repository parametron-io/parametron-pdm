-- Add repo_id to pending notification outbox dedup keys so repository events
-- in different repositories of the same project never coalesce together.
-- Legacy pending rows are rewritten using the repo_id already present in
-- their JSON payload (0 for project-scoped events) and remain pending/due.
UPDATE notification_outbox
SET dedup_key = 'project:' || project_id || ':repo:' ||
    COALESCE(
        CAST(
            CASE WHEN json_valid(payload_json)
                 THEN json_extract(payload_json, '$.repo_id')
            END AS INTEGER
        ),
        0
    ) ||
    substr(dedup_key, instr(dedup_key, ':rule:'))
WHERE status = 'pending'
  AND instr(dedup_key, ':rule:') > 0
  AND instr(dedup_key, ':repo:') = 0;
