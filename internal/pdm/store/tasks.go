package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"time"

	"parametron/internal/pdm/model"
)

const taskHistoryLimit = 30

var mutableTaskIDs = map[string]bool{
	model.TaskBackup:             true,
	model.TaskCheckFiles:         true,
	model.TaskClearNotifications: true,
}

// StartTaskRun records a running task run for one mutable task.
func (s *Store) StartTaskRun(ctx context.Context, taskID string, startedAt time.Time) (int64, error) {
	if !mutableTaskIDs[taskID] {
		return 0, fmt.Errorf("task %q does not store run history", taskID)
	}
	result, err := s.db.ExecContext(ctx,
		`INSERT INTO task_runs (task_id, started_at, summary_json) VALUES (?, ?, '{}')`,
		taskID, formatTimestamp(startedAt),
	)
	if err != nil {
		return 0, fmt.Errorf("insert task run: %w", err)
	}
	id, err := result.LastInsertId()
	if err != nil {
		return 0, fmt.Errorf("read task run id: %w", err)
	}
	return id, nil
}

// FinishTaskRun stores a finished task run result and keeps only the newest
// 30 runs for that task.
func (s *Store) FinishTaskRun(ctx context.Context, id int64, taskID string, finishedAt time.Time, result, errorCode string, summary map[string]any) error {
	if !mutableTaskIDs[taskID] {
		return fmt.Errorf("task %q does not store run history", taskID)
	}
	var encoded []byte
	var err error
	if summary == nil {
		encoded = []byte("null")
	} else {
		encoded, err = json.Marshal(summary)
		if err != nil {
			return fmt.Errorf("encode task run summary: %w", err)
		}
	}
	var errorValue any
	if errorCode != "" {
		errorValue = errorCode
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin finish task run transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE task_runs SET finished_at = ?, result = ?, error = ?, summary_json = ? WHERE id = ?`,
		formatTimestamp(finishedAt), result, errorValue, string(encoded), id,
	); err != nil {
		return fmt.Errorf("update task run: %w", err)
	}
	if err := pruneTaskRunsTx(ctx, tx, taskID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit finish task run: %w", err)
	}
	return nil
}

func pruneTaskRunsTx(ctx context.Context, tx *sql.Tx, taskID string) error {
	if _, err := tx.ExecContext(ctx,
		`DELETE FROM task_runs
		 WHERE task_id = ?
		   AND id NOT IN (SELECT id FROM task_runs WHERE task_id = ? ORDER BY id DESC LIMIT ?)
		   AND id NOT IN (SELECT id FROM task_runs WHERE task_id = ? AND result = 'ok' ORDER BY id DESC LIMIT 1)`,
		taskID, taskID, taskHistoryLimit, taskID,
	); err != nil {
		return fmt.Errorf("prune task runs: %w", err)
	}
	return nil
}

func scanLastTaskRun(row interface{ Scan(...any) error }) (*model.AdminTaskRun, error) {
	var startedAt, finishedAt string
	var result, errorValue, summaryJSON sql.NullString
	err := row.Scan(&startedAt, &finishedAt, &result, &errorValue, &summaryJSON)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var summary map[string]any
	if summaryJSON.Valid && summaryJSON.String != "" && summaryJSON.String != "null" {
		_ = json.Unmarshal([]byte(summaryJSON.String), &summary)
	}
	run := &model.AdminTaskRun{
		StartedAt:  startedAt,
		FinishedAt: finishedAt,
		Result:     result.String,
		Summary:    summary,
	}
	if errorValue.Valid && errorValue.String != "" {
		value := errorValue.String
		run.Error = &value
	}
	return run, nil
}

// MarkInterruptedTaskRuns marks any stored unfinished run as failed with
// error interrupted (startup recovery after a crash/stop).
func (s *Store) MarkInterruptedTaskRuns(ctx context.Context, now time.Time) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("begin interrupted task runs transaction: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if _, err := tx.ExecContext(ctx,
		`UPDATE task_runs SET finished_at = ?, result = 'failed', error = 'interrupted' WHERE finished_at IS NULL`,
		formatTimestamp(now),
	); err != nil {
		return fmt.Errorf("mark interrupted task runs: %w", err)
	}
	for taskID := range mutableTaskIDs {
		if err := pruneTaskRunsTx(ctx, tx, taskID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("commit interrupted task runs: %w", err)
	}
	return nil
}

// GetLastFinishedTaskRun returns the latest completed stored run for a mutable task.
func (s *Store) GetLastFinishedTaskRun(ctx context.Context, taskID string) (*model.AdminTaskRun, error) {
	run, err := scanLastTaskRun(s.db.QueryRowContext(ctx,
		`SELECT started_at, finished_at, result, error, summary_json
		 FROM task_runs WHERE task_id = ? AND result IS NOT NULL ORDER BY id DESC LIMIT 1`,
		taskID,
	))
	if err != nil {
		return nil, fmt.Errorf("load last task run: %w", err)
	}
	return run, nil
}

// GetLastSuccessfulTaskRun returns the newest completed run with result ok.
func (s *Store) GetLastSuccessfulTaskRun(ctx context.Context, taskID string) (*model.AdminTaskRun, error) {
	run, err := scanLastTaskRun(s.db.QueryRowContext(ctx,
		`SELECT started_at, finished_at, result, error, summary_json
		 FROM task_runs WHERE task_id = ? AND result = 'ok' ORDER BY id DESC LIMIT 1`,
		taskID,
	))
	if err != nil {
		return nil, fmt.Errorf("load last successful task run: %w", err)
	}
	return run, nil
}

// ListTaskRuns returns stored runs for a mutable task newest first (used by tests/retention checks).
func (s *Store) ListTaskRuns(ctx context.Context, taskID string) ([]model.AdminTaskRun, error) {
	rows, err := s.db.QueryContext(ctx,
		`SELECT started_at, finished_at, result, error, summary_json
		 FROM task_runs WHERE task_id = ? ORDER BY id DESC`,
		taskID,
	)
	if err != nil {
		return nil, fmt.Errorf("list task runs: %w", err)
	}
	defer rows.Close()
	runs := make([]model.AdminTaskRun, 0)
	for rows.Next() {
		var startedAt string
		var finishedAt, result, errorValue, summaryJSON sql.NullString
		if err := rows.Scan(&startedAt, &finishedAt, &result, &errorValue, &summaryJSON); err != nil {
			return nil, fmt.Errorf("scan task run: %w", err)
		}
		var summary map[string]any
		if summaryJSON.Valid && summaryJSON.String != "" && summaryJSON.String != "null" {
			_ = json.Unmarshal([]byte(summaryJSON.String), &summary)
		}
		run := model.AdminTaskRun{StartedAt: startedAt, FinishedAt: finishedAt.String, Result: result.String, Summary: summary}
		if errorValue.Valid && errorValue.String != "" {
			value := errorValue.String
			run.Error = &value
		}
		runs = append(runs, run)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate task runs: %w", err)
	}
	return runs, nil
}

// GetTaskScheduleState returns the last handled scheduled occurrence for a
// mutable task, or zero/false when no state exists yet.
func (s *Store) GetTaskScheduleState(ctx context.Context, taskID string) (time.Time, bool, error) {
	var raw sql.NullString
	err := s.db.QueryRowContext(ctx,
		`SELECT last_handled_occurrence FROM task_schedule_state WHERE task_id = ?`, taskID,
	).Scan(&raw)
	if err == sql.ErrNoRows {
		return time.Time{}, false, nil
	}
	if err != nil {
		return time.Time{}, false, fmt.Errorf("load task schedule state: %w", err)
	}
	if !raw.Valid || raw.String == "" {
		return time.Time{}, false, nil
	}
	parsed, err := time.Parse(time.RFC3339Nano, raw.String)
	if err != nil {
		return time.Time{}, false, fmt.Errorf("parse task schedule state: %w", err)
	}
	return parsed, true, nil
}

// SetTaskScheduleState persists the last handled scheduled occurrence.
func (s *Store) SetTaskScheduleState(ctx context.Context, taskID string, handled time.Time) error {
	if !mutableTaskIDs[taskID] {
		return fmt.Errorf("task %q has no mutable schedule state", taskID)
	}
	_, err := s.db.ExecContext(ctx,
		`INSERT INTO task_schedule_state (task_id, last_handled_occurrence, updated_at)
		 VALUES (?, ?, ?)
		 ON CONFLICT(task_id) DO UPDATE SET last_handled_occurrence = excluded.last_handled_occurrence, updated_at = excluded.updated_at`,
		taskID, formatTimestamp(handled), formatTimestamp(time.Now().UTC()),
	)
	if err != nil {
		return fmt.Errorf("store task schedule state: %w", err)
	}
	return nil
}

// DeleteReadNotificationsBefore deletes read notifications whose read_at is
// older than cutoff and returns the deleted row count.
func (s *Store) DeleteReadNotificationsBefore(ctx context.Context, cutoff time.Time) (int64, error) {
	result, err := s.db.ExecContext(ctx,
		`DELETE FROM notifications
		 WHERE is_read = 1 AND julianday(created_at) < julianday(?)`,
		formatTimestamp(cutoff),
	)
	if err != nil {
		return 0, fmt.Errorf("delete old read notifications: %w", err)
	}
	deleted, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("read deleted notification count: %w", err)
	}
	return deleted, nil
}
