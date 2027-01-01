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

func TestMigration0026BackfillsRepositoryDefaultsWithoutMakingPrivateReposMoreVisible(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "upgrade-0026.db"))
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
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") && entry.Name() < "0026_" {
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
		INSERT INTO users (id, username, email, password_hash, is_instance_admin, created_at)
			VALUES (1, 'admin', 'admin@example.test', 'hash', 1, ?);
		INSERT INTO projects (id, slug, name, owner_id, visibility, created_at) VALUES
			(1, 'public-project', 'Public', 1, 'public', ?),
			(2, 'internal-project', 'Internal', 1, 'internal', ?),
			(3, 'private-project', 'Private', 1, 'private', ?);
		INSERT INTO repositories (id, project_id, slug, default_branch, visibility, is_config_repo, created_at) VALUES
			(1, 1, 'public-matching', 'main', 'public', 0, ?),
			(2, 1, 'private-in-public', 'main', 'private', 0, ?),
			(3, 1, 'internal-in-public', 'main', 'internal', 0, ?),
			(4, 2, 'internal-matching', 'main', 'internal', 0, ?),
			(5, 3, 'private-in-private', 'main', 'private', 0, ?),
			(6, 1, '.parametron', 'main', 'public', 1, ?);
	`, now, now, now, now, now, now, now, now, now, now, now, now); err != nil {
		t.Fatalf("seed pre-0026 rows: %v", err)
	}

	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	rows, err := db.QueryContext(ctx, `SELECT id, visibility, visibility_follows_project, max_file_bytes, delete_merged_branch, default_branch FROM repositories ORDER BY id`)
	if err != nil {
		t.Fatalf("query repositories: %v", err)
	}
	defer rows.Close()
	type repoRow struct {
		id            int64
		visibility    string
		follows       int
		maxFileBytes  sql.NullInt64
		deleteMerged  int
		defaultBranch string
	}
	got := map[int64]repoRow{}
	for rows.Next() {
		var row repoRow
		if err := rows.Scan(&row.id, &row.visibility, &row.follows, &row.maxFileBytes, &row.deleteMerged, &row.defaultBranch); err != nil {
			t.Fatalf("scan repository: %v", err)
		}
		got[row.id] = row
	}
	expectedFollows := map[int64]int{1: 1, 2: 0, 3: 0, 4: 1, 5: 0, 6: 1}
	expectedVisibility := map[int64]string{1: "public", 2: "private", 3: "internal", 4: "internal", 5: "private", 6: "public"}
	for id, want := range expectedFollows {
		row, ok := got[id]
		if !ok {
			t.Fatalf("repository %d missing after migration", id)
		}
		if row.follows != want {
			t.Fatalf("repository %d follows=%d want %d", id, row.follows, want)
		}
		if row.visibility != expectedVisibility[id] {
			t.Fatalf("repository %d visibility=%q want %q", id, row.visibility, expectedVisibility[id])
		}
		if row.maxFileBytes.Valid || row.deleteMerged != 1 || row.defaultBranch != "main" {
			t.Fatalf("repository %d defaults=%+v, want no file limit/delete true/main", id, row)
		}
	}
	if got[2].follows != 0 || got[5].follows != 0 {
		t.Fatal("private repositories must not follow project visibility")
	}
}
