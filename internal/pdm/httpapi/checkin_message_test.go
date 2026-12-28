package httpapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"

	"parametron/internal/pdm/model"
)

func TestCheckinMessageHTTPCommitHistoryAndInvalidRejection(t *testing.T) {
	env := newTestEnv(t)
	repoID := createRepoForAPI(t, env)
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	mainCommit := seedHTTPMainCommit(t, env, repoID, "docs/a.txt", "http-msg-main", []byte("alpha\n"))
	if rec := env.request(t, http.MethodPost, repoPath+"/branches", env.token, map[string]any{"name": "feature"}); rec.Code != http.StatusCreated {
		t.Fatalf("create feature branch status=%d body=%s", rec.Code, rec.Body.String())
	}
	content := []byte("message file\n")
	digest := shaHexHTTP(content)
	rec := env.request(t, http.MethodPost, repoPath+"/objects", env.token, map[string]any{
		"sha256": digest, "size_bytes": len(content),
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("upload target status=%d body=%s", rec.Code, rec.Body.String())
	}
	var target uploadTargetHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &target); err != nil {
		t.Fatalf("decode upload target: %v", err)
	}
	uploadURL, err := url.Parse(target.UploadURL)
	if err != nil {
		t.Fatalf("parse upload url: %v", err)
	}
	if put := rawRequest(env, http.MethodPut, uploadURL.RequestURI(), content); put.Code != http.StatusOK {
		t.Fatalf("presigned PUT status=%d body=%s", put.Code, put.Body.String())
	}
	rec = env.request(t, http.MethodPost, repoPath+"/checkout", env.token, map[string]any{
		"branch": "feature", "paths": []string{"docs/message.txt"},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("checkout status=%d body=%s", rec.Code, rec.Body.String())
	}
	message := "HTTP Türkçe mesajı\r\nİkinci satır"
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", env.token, map[string]any{
		"branch": "feature", "base_commit_sha": mainCommit, "idempotency_key": "http-msg-1",
		"message": message,
		"changes": []map[string]any{{"path": "docs/message.txt", "action": "add", "sha256": digest}},
	})
	if rec.Code != http.StatusOK {
		t.Fatalf("message checkin status=%d body=%s", rec.Code, rec.Body.String())
	}
	var checkin checkinResponseHTTP
	if err := json.Unmarshal(rec.Body.Bytes(), &checkin); err != nil {
		t.Fatalf("decode checkin: %v", err)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/commits/"+checkin.CommitSHA, env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("get commit status=%d body=%s", rec.Code, rec.Body.String())
	}
	var commit model.RepoCommit
	if err := json.Unmarshal(rec.Body.Bytes(), &commit); err != nil {
		t.Fatalf("decode commit: %v", err)
	}
	wantMessage := "HTTP Türkçe mesajı\nİkinci satır\n\nParametron-Intent: http-msg-1"
	if commit.Message != wantMessage {
		t.Fatalf("commit message = %q, want %q", commit.Message, wantMessage)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/commits?branch=feature&limit=10", env.token, nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("commit history status=%d body=%s", rec.Code, rec.Body.String())
	}
	var history model.RepoCommitList
	if err := json.Unmarshal(rec.Body.Bytes(), &history); err != nil || len(history.Commits) == 0 || !strings.Contains(history.Commits[0].Message, "HTTP Türkçe mesajı") {
		t.Fatalf("commit history = %+v err=%v", history, err)
	}

	// Invalid reserved trailer line is rejected over HTTP without moving head.
	rec = env.request(t, http.MethodPost, repoPath+"/checkin", env.token, map[string]any{
		"branch": "feature", "base_commit_sha": mainCommit, "idempotency_key": "http-msg-bad",
		"message": "body\n  parametron-intent: spoof",
		"changes": []map[string]any{{"path": "docs/message.txt", "action": "add", "sha256": digest}},
	})
	if rec.Code != http.StatusBadRequest || decodeErrorCode(t, rec) != "invalid_message" {
		t.Fatalf("invalid message status=%d body=%s", rec.Code, rec.Body.String())
	}
	branch, err := env.service.GetBranch(t.Context(), env.user, repoID, "feature")
	if err != nil || branch.HeadCommitSHA != checkin.CommitSHA {
		t.Fatalf("invalid message moved branch head: %+v err=%v", branch, err)
	}
}
