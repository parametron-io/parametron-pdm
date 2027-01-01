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

func TestMigration0028BackfillsProjectRepositorySizesAndLastChange(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "upgrade-0028.db"))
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
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") && entry.Name() < "0028_" {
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
			(1, 'admin', 'admin@parametron.local', '', 1, '2027-01-01T08:00:00Z');
		INSERT INTO projects (id, slug, name, owner_id, visibility, created_at) VALUES
			(1, 'work', 'Work', 1, 'private', '2027-01-01T09:00:00Z');
		INSERT INTO repositories (id, project_id, slug, name, default_branch, visibility, created_at) VALUES
			(1, 1, 'part-a', 'part-a', 'main', 'private', '2027-01-01T09:00:00Z'),
			(2, 1, 'part-b', 'part-b', 'main', 'private', '2027-01-01T09:30:00Z');
		INSERT INTO lfs_objects (repo_id, sha256, size_bytes, storage_key, created_at) VALUES
			(1, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 100, 'aa/a', '2027-01-01T10:00:00Z'),
			(2, 'aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa', 100, 'aa/a', '2027-01-01T10:00:00Z'),
			(2, 'bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb', 50, 'bb/b', '2027-01-01T10:00:00Z');
		INSERT INTO audit_events (action, actor_id, scope_type, scope_id, origin, metadata_json, created_at) VALUES
			('repo.checkin', 1, 'repo', 1, 'api', '{}', '2027-01-01T10:00:00Z'),
			('repo.lock_acquired', 1, 'repo', 1, 'api', '{}', '2027-01-01T15:00:00Z'),
			('project.updated', 1, 'project', 1, 'api', '{}', '2027-01-01T12:00:00Z');
	`); err != nil {
		t.Fatalf("seed pre-0028 rows: %v", err)
	}
	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	type repoMetrics struct {
		gitSize    int64
		mark       int64
		lastChange sql.NullString
	}
	repos := map[int64]repoMetrics{}
	rows, err := db.QueryContext(ctx, `SELECT id, git_size_bytes, size_measure_mark, last_change_at FROM repositories ORDER BY id`)
	if err != nil {
		t.Fatalf("query repositories: %v", err)
	}
	for rows.Next() {
		var id int64
		var m repoMetrics
		if err := rows.Scan(&id, &m.gitSize, &m.mark, &m.lastChange); err != nil {
			t.Fatalf("scan repository: %v", err)
		}
		repos[id] = m
	}
	rows.Close()
	for _, id := range []int64{1, 2} {
		if repos[id].gitSize != 0 || repos[id].mark != 1 {
			t.Fatalf("repo %d metrics = %+v, want git size 0 and one measurement mark", id, repos[id])
		}
	}
	if !repos[1].lastChange.Valid || repos[1].lastChange.String != "2027-01-01T10:00:00Z" {
		t.Fatalf("repo 1 last_change = %v", repos[1].lastChange)
	}
	if !repos[2].lastChange.Valid || repos[2].lastChange.String != "2027-01-01T09:30:00Z" {
		t.Fatalf("repo 2 last_change = %v", repos[2].lastChange)
	}
	var projectLast sql.NullString
	if err := db.QueryRowContext(ctx, `SELECT last_change_at FROM projects WHERE id = 1`).Scan(&projectLast); err != nil {
		t.Fatalf("query project last_change_at: %v", err)
	}
	if !projectLast.Valid || projectLast.String != "2027-01-01T12:00:00Z" {
		t.Fatalf("project last_change_at = %v, want latest relevant project/repo audit (lock ignored)", projectLast)
	}
}
