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

func TestMigration0025BackfillsRolesAndPreservesExistingProjectLimits(t *testing.T) {
	ctx := context.Background()
	db, err := Open(filepath.Join(t.TempDir(), "upgrade-0025.db"))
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
		if !entry.IsDir() && strings.HasSuffix(entry.Name(), ".sql") && entry.Name() < "0025_" {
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
			(1, 'root', 'root@example.test', 'hash', 1, ?),
			(2, 'regular', 'regular@example.test', 'hash', 0, ?),
			(3, 'disabled', 'disabled@example.test', 'hash', 0, ?);
		UPDATE users SET disabled_at = ? WHERE id = 3;
		INSERT INTO projects (id, slug, name, owner_id, visibility, storage_quota_bytes, created_at) VALUES
			(1, 'limited', 'Limited', 2, 'private', 12345, ?),
			(2, 'unlimited', 'Unlimited', 2, 'private', NULL, ?);
	`, now, now, now, now, now, now); err != nil {
		t.Fatalf("seed pre-0025 rows: %v", err)
	}

	if err := db.Migrate(ctx); err != nil {
		t.Fatalf("Migrate: %v", err)
	}

	roleRows, err := db.QueryContext(ctx, `SELECT id, role, project_limit, project_limit_own FROM users ORDER BY id`)
	if err != nil {
		t.Fatalf("query users: %v", err)
	}
	defer roleRows.Close()
	roles := map[int64]string{}
	for roleRows.Next() {
		var id int64
		var role string
		var projectLimit sql.NullInt64
		var own int
		if err := roleRows.Scan(&id, &role, &projectLimit, &own); err != nil {
			t.Fatalf("scan user: %v", err)
		}
		if projectLimit.Valid || own != 0 {
			t.Fatalf("user %d project limit = %v own=%d, want unset", id, projectLimit, own)
		}
		roles[id] = role
	}
	if roles[1] != "admin" || roles[2] != "manager" || roles[3] != "manager" {
		t.Fatalf("migrated roles = %v", roles)
	}

	projectRows, err := db.QueryContext(ctx, `SELECT id, storage_quota_bytes, max_repositories FROM projects ORDER BY id`)
	if err != nil {
		t.Fatalf("query projects: %v", err)
	}
	defer projectRows.Close()
	for projectRows.Next() {
		var id int64
		var quota, maxRepos sql.NullInt64
		if err := projectRows.Scan(&id, &quota, &maxRepos); err != nil {
			t.Fatalf("scan project: %v", err)
		}
		if maxRepos.Valid {
			t.Fatalf("existing project %d gained repository limit %d", id, maxRepos.Int64)
		}
		if id == 1 && (!quota.Valid || quota.Int64 != 12345) {
			t.Fatalf("existing project quota changed: %v", quota)
		}
		if id == 2 && quota.Valid {
			t.Fatalf("unlimited project quota changed: %v", quota.Int64)
		}
	}
	var newUserIsAdmin int
	if _, err := db.ExecContext(ctx,
		`INSERT INTO users (username, email, password_hash, created_at) VALUES ('fresh', 'fresh@example.test', 'hash', ?)`, now,
	); err != nil {
		t.Fatalf("insert fresh user: %v", err)
	}
	if err := db.QueryRowContext(ctx, `SELECT is_instance_admin FROM users WHERE username = 'fresh'`).Scan(&newUserIsAdmin); err != nil {
		t.Fatalf("load fresh user: %v", err)
	}
	var freshRole string
	if err := db.QueryRowContext(ctx, `SELECT role FROM users WHERE username = 'fresh'`).Scan(&freshRole); err != nil {
		t.Fatalf("load fresh role: %v", err)
	}
	if freshRole != "member" || newUserIsAdmin != 0 {
		t.Fatalf("fresh raw role=%q admin=%d, want member/0", freshRole, newUserIsAdmin)
	}
}
