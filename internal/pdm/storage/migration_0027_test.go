package storage

import (
	"context"
	"database/sql"
	"io/fs"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"
)

func TestMigration0027BackfillsLastSignInAndMustChangePassword(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "upgrade-0027.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	defer db.Close()
	if _, err := db.ExecContext(ctx, migrationTable); err != nil {
		t.Fatalf("create schema_migrations: %v", err)
	}
	entries, err := fs.ReadDir(migrationFS, "migrations")
	if err != nil {
		t.Fatalf("read migrations: %v", err)
	}
	var names []string
	for _, entry := range entries {
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") && entry.Name() < "0027_" {
			names = append(names, entry.Name())
		}
	}
	sort.Strings(names)
	now := time.Now().UTC().Format(time.RFC3339Nano)
	for _, name := range names {
		content, readErr := migrationFS.ReadFile("migrations/" + name)
		if readErr != nil {
			t.Fatalf("read %s: %v", name, readErr)
		}
		if _, execErr := db.ExecContext(ctx, string(content)); execErr != nil {
			t.Fatalf("apply %s: %v", name, execErr)
		}
		if _, insertErr := db.ExecContext(ctx, `INSERT INTO schema_migrations (version, applied_at) VALUES (?, ?)`, name, now); insertErr != nil {
			t.Fatalf("record %s: %v", name, insertErr)
		}
	}
	if _, err := db.ExecContext(ctx, `
		INSERT INTO users (id, username, email, password_hash, is_instance_admin, created_at) VALUES
			(1, 'never', 'never@example.test', 'hash', 0, ?),
			(2, 'signedin', 'signedin@example.test', 'hash', 0, ?);
		INSERT INTO user_sessions (id, user_id, token_hash, expires_at, created_at) VALUES
			(1, 2, 'h1', ?, '2027-01-01T10:00:00Z'),
			(2, 2, 'h2', ?, '2027-01-01T12:30:00.123456789Z');
	`, now, now, now, now); err != nil {
		t.Fatalf("seed pre-0027 rows: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	rows, err := db.QueryContext(ctx, `SELECT id, last_sign_in_at, must_change_password FROM users ORDER BY id`)
	if err != nil {
		t.Fatalf("query users: %v", err)
	}
	defer rows.Close()
	seen := map[int64]struct {
		last sql.NullString
		must int
	}{}
	for rows.Next() {
		var id int64
		var last sql.NullString
		var must int
		if err := rows.Scan(&id, &last, &must); err != nil {
			t.Fatalf("scan user: %v", err)
		}
		seen[id] = struct {
			last sql.NullString
			must int
		}{last, must}
	}
	if seen[1].last.Valid || seen[1].must != 0 {
		t.Fatalf("user 1 last=%v must=%d", seen[1].last, seen[1].must)
	}
	if !seen[2].last.Valid || seen[2].last.String != "2027-01-01T12:30:00.123456789Z" || seen[2].must != 0 {
		t.Fatalf("user 2 last=%v must=%d", seen[2].last, seen[2].must)
	}
}
