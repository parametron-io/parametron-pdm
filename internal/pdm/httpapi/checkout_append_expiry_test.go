package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"
)

type checkoutExpiryHTTP struct {
	LockGroupID   string  `json:"lock_group_id"`
	LockScope     string  `json:"lock_scope"`
	LockExpiresAt *string `json:"lock_expires_at"`
}

type heartbeatExpiryHTTP struct {
	ExpiresAt *string `json:"expires_at"`
}

func TestCheckoutAndAppendReturnLockExpiryHTTP(t *testing.T) {
	env := newTestEnv(t)
	ctx := context.Background()
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	_ = seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "http-append-expiry-main", []byte("alpha\n"))

	rec := env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"paths": []string{"docs/a.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	var base checkoutExpiryHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &base); err != nil {
		t.Fatalf("decode checkout: %v", err)
	}
	if base.LockGroupID == "" || base.LockExpiresAt == nil || *base.LockExpiresAt == "" {
		t.Fatalf("checkout lock expiry missing: %+v", base)
	}
	var stored string
	if err := env.db.QueryRowContext(ctx,
		`SELECT expires_at FROM file_locks WHERE repo_id = ? AND lock_group_id = ? AND path = 'docs/a.txt'`,
		repoID, base.LockGroupID,
	).Scan(&stored); err != nil || stored != *base.LockExpiresAt {
		t.Fatalf("checkout stored expiry=%q want %q err=%v", stored, *base.LockExpiresAt, err)
	}

	rec = env.request(t, http.MethodPost, repoPath+"/checkout/append", env.token, map[string]any{
		"lock_group_id": base.LockGroupID, "paths": []string{"docs/not-yet.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("append status=%d body=%s", rec.Code, rec.Body.String())
	}
	var appended checkoutExpiryHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &appended); err != nil {
		t.Fatalf("decode append: %v", err)
	}
	if appended.LockScope != "file" || appended.LockExpiresAt == nil || *appended.LockExpiresAt != *base.LockExpiresAt {
		t.Fatalf("append expiry/scope mismatch: %+v want expiry %s", appended, *base.LockExpiresAt)
	}
	if err := env.db.QueryRowContext(ctx,
		`SELECT expires_at FROM file_locks WHERE repo_id = ? AND lock_group_id = ? AND path = 'docs/not-yet.txt'`,
		repoID, base.LockGroupID,
	).Scan(&stored); err != nil || stored != *base.LockExpiresAt {
		t.Fatalf("appended stored expiry=%q want %q err=%v", stored, *base.LockExpiresAt, err)
	}

	rec = env.request(t, http.MethodPost, repoPath+"/locks/heartbeat", env.token, map[string]any{
		"lock_group_id": base.LockGroupID,
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}
	var heartbeat heartbeatExpiryHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &heartbeat); err != nil || heartbeat.ExpiresAt == nil {
		t.Fatalf("decode heartbeat: %+v err=%v", heartbeat, err)
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout/append", env.token, map[string]any{
		"lock_group_id": base.LockGroupID, "paths": []string{"docs/after-heartbeat.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("append after heartbeat status=%d body=%s", rec.Code, rec.Body.String())
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &appended); err != nil || appended.LockExpiresAt == nil || *appended.LockExpiresAt != *heartbeat.ExpiresAt {
		t.Fatalf("append after heartbeat expiry=%+v want %s err=%v", appended.LockExpiresAt, *heartbeat.ExpiresAt, err)
	}
	rows, err := env.db.QueryContext(ctx,
		`SELECT path, expires_at FROM file_locks WHERE repo_id = ? AND lock_group_id = ? ORDER BY path`, repoID, base.LockGroupID)
	if err != nil {
		t.Fatalf("query group locks: %v", err)
	}
	defer rows.Close()
	count := 0
	for rows.Next() {
		var path, expiry string
		if err := rows.Scan(&path, &expiry); err != nil {
			t.Fatalf("scan group lock: %v", err)
		}
		if expiry != *heartbeat.ExpiresAt {
			t.Fatalf("group lock %s expiry=%q want %q", path, expiry, *heartbeat.ExpiresAt)
		}
		count++
	}
	if count != 3 {
		t.Fatalf("group lock count=%d want 3", count)
	}
	if rec = env.request(t, http.MethodDelete, repoPath+"/locks/"+base.LockGroupID, env.token, nil); rec.Code != http.StatusOK {
		t.Fatalf("release status=%d body=%s", rec.Code, rec.Body.String())
	}
}
