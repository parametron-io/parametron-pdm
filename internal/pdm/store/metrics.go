package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"time"

	"parametron/internal/pdm/model"
)

// TotalStorageUsedBytes returns the total durable object bytes referenced by
// the database across all repositories and record/attachment data. It never
// lists object storage.
func (s *Store) TotalStorageUsedBytes(ctx context.Context) (int64, error) {
	query := `SELECT COALESCE(SUM(size_bytes), 0) FROM (
		SELECT sha256, MAX(size_bytes) AS size_bytes FROM (
			SELECT sha256, size_bytes FROM lfs_objects
			UNION ALL
			SELECT sha256, size_bytes FROM artifacts
			UNION ALL
			SELECT manifest_sha256 AS sha256, length(CAST(manifest_json AS BLOB)) AS size_bytes FROM record_packages
			UNION ALL
			SELECT payload_sha256 AS sha256, length(CAST(payload_json AS BLOB)) AS size_bytes FROM normalized_records
			UNION ALL
			SELECT sha256, size_bytes FROM record_package_raw_evidence
			UNION ALL
			SELECT sha256, size_bytes FROM record_package_artifact_files
			UNION ALL
			SELECT sha256, size_bytes FROM work_item_attachments
		) GROUP BY sha256
	)`
	var used int64
	if err := s.db.QueryRowContext(ctx, query).Scan(&used); err != nil {
		return 0, fmt.Errorf("sum durable storage usage: %w", err)
	}
	return used, nil
}

// GetOperationalMetrics returns bounded queue, lock, and storage counts for
// operator observability without exposing row contents or secret data.
func (s *Store) GetOperationalMetrics(ctx context.Context, now time.Time) (model.OperationalMetrics, error) {
	if now.IsZero() {
		now = timeNow()
	}
	metrics := model.OperationalMetrics{}
	if err := s.db.QueryRowContext(ctx, `SELECT 1`).Scan(new(int)); err != nil {
		return metrics, fmt.Errorf("database health check: %w", err)
	}
	metrics.DatabaseReady = true
	count := func(query string, args ...any) (int, error) {
		var value int
		if err := s.db.QueryRowContext(ctx, query, args...).Scan(&value); err != nil {
			return 0, err
		}
		return value, nil
	}
	var err error
	if metrics.Projects, err = count(`SELECT COUNT(*) FROM projects WHERE deleted_at IS NULL`); err != nil {
		return metrics, fmt.Errorf("count projects: %w", err)
	}
	if metrics.Repositories, err = count(`SELECT COUNT(*) FROM repositories WHERE deleted_at IS NULL`); err != nil {
		return metrics, fmt.Errorf("count repositories: %w", err)
	}
	lockRows, err := s.db.QueryContext(ctx, `SELECT expires_at FROM file_locks ORDER BY id ASC`)
	if err != nil {
		return metrics, fmt.Errorf("load lock metrics: %w", err)
	}
	for lockRows.Next() {
		var expires sql.NullString
		if err := lockRows.Scan(&expires); err != nil {
			lockRows.Close()
			return metrics, fmt.Errorf("scan lock metric: %w", err)
		}
		if lockExpired(expires, now) {
			metrics.LocksExpired++
		} else {
			metrics.LocksActive++
		}
	}
	if err := lockRows.Err(); err != nil {
		lockRows.Close()
		return metrics, fmt.Errorf("iterate lock metrics: %w", err)
	}
	lockRows.Close()

	jobRows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM jobs GROUP BY status ORDER BY status ASC`)
	if err != nil {
		return metrics, fmt.Errorf("load job metrics: %w", err)
	}
	for jobRows.Next() {
		var status string
		var value int
		if err := jobRows.Scan(&status, &value); err != nil {
			jobRows.Close()
			return metrics, fmt.Errorf("scan job metric: %w", err)
		}
		switch status {
		case "queued":
			metrics.JobsQueued = value
		case "running":
			metrics.JobsRunning = value
		case "passed":
			metrics.JobsPassed = value
		case "failed":
			metrics.JobsFailed = value
		case "canceled":
			metrics.JobsCanceled = value
		}
	}
	if err := jobRows.Err(); err != nil {
		jobRows.Close()
		return metrics, fmt.Errorf("iterate job metrics: %w", err)
	}
	jobRows.Close()

	outboxRows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM notification_outbox GROUP BY status ORDER BY status ASC`)
	if err != nil {
		return metrics, fmt.Errorf("load outbox metrics: %w", err)
	}
	for outboxRows.Next() {
		var status string
		var value int
		if err := outboxRows.Scan(&status, &value); err != nil {
			outboxRows.Close()
			return metrics, fmt.Errorf("scan outbox metric: %w", err)
		}
		switch status {
		case "pending":
			metrics.NotificationOutboxPending = value
		case "dispatched":
			metrics.NotificationOutboxDispatched = value
		case "failed":
			metrics.NotificationOutboxFailed = value
		}
	}
	if err := outboxRows.Err(); err != nil {
		outboxRows.Close()
		return metrics, fmt.Errorf("iterate outbox metrics: %w", err)
	}
	outboxRows.Close()

	deliveryRows, err := s.db.QueryContext(ctx, `SELECT status, COUNT(*) FROM notification_deliveries GROUP BY status ORDER BY status ASC`)
	if err != nil {
		return metrics, fmt.Errorf("load delivery metrics: %w", err)
	}
	for deliveryRows.Next() {
		var status string
		var value int
		if err := deliveryRows.Scan(&status, &value); err != nil {
			deliveryRows.Close()
			return metrics, fmt.Errorf("scan delivery metric: %w", err)
		}
		switch status {
		case "pending":
			metrics.NotificationDeliveriesPending = value
		case "delivered":
			metrics.NotificationDeliveriesDelivered = value
		case "failed":
			metrics.NotificationDeliveriesFailed = value
		}
	}
	if err := deliveryRows.Err(); err != nil {
		deliveryRows.Close()
		return metrics, fmt.Errorf("iterate delivery metrics: %w", err)
	}
	deliveryRows.Close()

	if metrics.PreparedCheckinIntents, err = count(`SELECT COUNT(*) FROM checkin_intents WHERE status = 'prepared'`); err != nil {
		return metrics, fmt.Errorf("count prepared intents: %w", err)
	}
	if metrics.StorageQuotaReservations, err = count(`SELECT COUNT(*) FROM storage_quota_reservations WHERE expires_at > ?`, formatTimestamp(now)); err != nil {
		return metrics, fmt.Errorf("count quota reservations: %w", err)
	}
	var lastRestore sql.NullString
	if err := s.db.QueryRowContext(ctx, `SELECT MAX(created_at) FROM audit_events WHERE action = 'restore.completed'`).Scan(&lastRestore); err != nil && !errors.Is(err, sql.ErrNoRows) {
		return metrics, fmt.Errorf("load restore timestamp: %w", err)
	}
	if lastRestore.Valid && lastRestore.String != "" {
		value := lastRestore.String
		metrics.LastRestoreCompletedAt = &value
	}
	return metrics, nil
}
