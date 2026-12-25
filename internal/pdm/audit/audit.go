// Package audit writes append-only audit events to the PDM database.
// It exposes only INSERT behavior; the database schema rejects UPDATE and
// DELETE on audit_events.
package audit

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"time"
)

// ScopeType identifies the entity category an audit event belongs to.
type ScopeType string

const (
	ScopeSystem  ScopeType = "system"
	ScopeProject ScopeType = "project"
	ScopeRepo    ScopeType = "repo"
)

// Origin identifies which client surface produced the event.
type Origin string

const (
	OriginStudio Origin = "studio"
	OriginRunner Origin = "runner"
	OriginAPI    Origin = "api"
)

// Event is one append-only audit record.
type Event struct {
	Action          string
	ActorID         *int64
	ActorCredential string
	ImpersonatorID  *int64
	ScopeType       ScopeType
	ScopeID         *int64
	Origin          Origin
	IPAddress       string
	Metadata        map[string]any
	CreatedAt       time.Time
}

// Execer is satisfied by *sql.DB and *sql.Tx so audit events can join the same
// transaction as the domain write they describe.
type Execer interface {
	ExecContext(ctx context.Context, query string, args ...any) (sql.Result, error)
}

// Ptr returns a pointer to v for optional audit columns.
func Ptr(v int64) *int64 {
	return &v
}

// Record validates and inserts one audit event. It never updates or deletes.
func Record(ctx context.Context, exec Execer, event Event) error {
	if exec == nil {
		return errors.New("audit: exec is required")
	}
	if err := validate(event); err != nil {
		return err
	}

	createdAt := event.CreatedAt
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}

	metadata := []byte("{}")
	if event.Metadata != nil {
		encoded, err := json.Marshal(event.Metadata)
		if err != nil {
			return fmt.Errorf("audit: encode metadata: %w", err)
		}
		metadata = encoded
	}

	_, err := exec.ExecContext(ctx, `INSERT INTO audit_events
		(action, actor_id, actor_credential, impersonator_id, scope_type, scope_id, origin, ip_address, metadata_json, created_at)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`,
		event.Action,
		nullableInt64(event.ActorID),
		nullableString(event.ActorCredential),
		nullableInt64(event.ImpersonatorID),
		string(event.ScopeType),
		nullableInt64(event.ScopeID),
		string(event.Origin),
		nullableString(event.IPAddress),
		string(metadata),
		createdAt.UTC().Format(time.RFC3339Nano),
	)
	if err != nil {
		return fmt.Errorf("audit: insert event: %w", err)
	}
	return nil
}

func validate(event Event) error {
	if event.Action == "" {
		return errors.New("audit: action is required")
	}
	switch event.ScopeType {
	case ScopeSystem, ScopeProject, ScopeRepo:
	default:
		return fmt.Errorf("audit: unsupported scope type %q", event.ScopeType)
	}
	if event.ScopeType != ScopeSystem && event.ScopeID == nil {
		return fmt.Errorf("audit: scope id is required for scope %q", event.ScopeType)
	}
	switch event.Origin {
	case OriginStudio, OriginRunner, OriginAPI:
	default:
		return fmt.Errorf("audit: unsupported origin %q", event.Origin)
	}
	return nil
}

func nullableInt64(value *int64) any {
	if value == nil {
		return nil
	}
	return *value
}

func nullableString(value string) any {
	if value == "" {
		return nil
	}
	return value
}
