package httpapi

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/store"
)

func browseSHA(content []byte) string {
	sum := sha256.Sum256(content)
	return hex.EncodeToString(sum[:])
}

func seedBrowseCommitHTTP(t *testing.T, env testEnv, actor model.User, repoID int64, base, key string, files map[string][]byte, deletes []string, newPaths map[string]bool) string {
	t.Helper()
	ctx := context.Background()
	paths := make([]string, 0, len(files)+len(deletes))
	for path := range files {
		paths = append(paths, path)
	}
	paths = append(paths, deletes...)
	checkout, err := env.service.Checkout(ctx, actor, repoID, service.CheckoutInput{Paths: paths}, service.RequestMeta{Origin: "api"})
	if err != nil {
		t.Fatalf("checkout %s: %v", key, err)
	}
	changes := make([]model.CheckinChange, 0, len(paths))
	for path, content := range files {
		digest := browseSHA(content)
		if _, err := env.objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
			t.Fatalf("put object %s: %v", path, err)
		}
		action := "modify"
		if base == "" || newPaths[path] {
			action = "add"
		}
		changes = append(changes, model.CheckinChange{Path: path, Action: action, SHA256: digest})
	}
	for _, path := range deletes {
		changes = append(changes, model.CheckinChange{Path: path, Action: "delete"})
	}
	result, err := env.service.Checkin(ctx, actor, repoID, service.CheckinInput{
		BaseCommitSHA: base, IdempotencyKey: key, Changes: changes,
	}, service.RequestMeta{Origin: "api"})
	if err != nil {
		t.Fatalf("checkin %s: %v", key, err)
	}
	if checkout.LockGroupID != "" {
		if _, err := env.service.ReleaseLockGroup(ctx, actor, repoID, checkout.LockGroupID, service.RequestMeta{Origin: "api"}); err != nil {
			t.Fatalf("release locks %s: %v", key, err)
		}
	}
	return result.CommitSHA
}

func TestRepositoryBrowseHTTPTreeFilesCommitsDiffsAndAccess(t *testing.T) {
	tokens := map[string]model.User{}
	env := newTestEnvWithAuthenticator(t, func(token string) (model.User, bool) {
		user, ok := tokens[token]
		return user, ok
	})
	ctx := context.Background()
	alice, err := env.st.CreateUser(ctx, "alice", "alice@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser alice: %v", err)
	}
	bob, err := env.st.CreateUser(ctx, "bob", "bob@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser bob: %v", err)
	}
	dave, err := env.st.CreateUser(ctx, "dave", "dave@example.test", false)
	if err != nil {
		t.Fatalf("CreateUser dave: %v", err)
	}
	tokens["alice"] = alice
	tokens["bob"] = bob
	tokens["dave"] = dave
	repoID := createRepoForAPI(t, env)
	allowDirectDefaultBranchForAPI(t, env, "customer-a")
	repoPath := "/api/v1/repos/" + strconv.FormatInt(repoID, 10)
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/mechanical/members", env.token, map[string]any{
		"user_ids": []int64{alice.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign alice: %d %s", rec.Code, rec.Body.String())
	}
	if rec := env.request(t, http.MethodPut, "/api/v1/projects/customer-a/teams/product-team/members", env.token, map[string]any{
		"user_ids": []int64{bob.ID},
	}); rec.Code != http.StatusOK {
		t.Fatalf("assign bob: %d %s", rec.Code, rec.Body.String())
	}
	readme1 := []byte("line one\nline two\n")
	readme2 := []byte("line one\nline two changed\n")
	logo1 := []byte{0x89, 'P', 'N', 'G', 0x00, 0x01}
	logo2 := []byte{0x89, 'P', 'N', 'G', 0x00, 0x02}
	commit1 := seedBrowseCommitHTTP(t, env, alice, repoID, "", "http-browse-1", map[string][]byte{
		"docs/readme.md": readme1, "assets/logo.bin": logo1, "src/main.txt": []byte("main\n"),
	}, nil, nil)
	commit2 := seedBrowseCommitHTTP(t, env, alice, repoID, commit1, "http-browse-2", map[string][]byte{
		"docs/readme.md": readme2, "assets/logo.bin": logo2, "docs/new.txt": []byte("new file\n"),
	}, []string{"src/main.txt"}, map[string]bool{"docs/new.txt": true})

	// Tree browsing, directory/recursive/path/pagination, deterministic ordering.
	rec := env.request(t, http.MethodGet, repoPath+"/tree", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("tree status=%d body=%s", rec.Code, rec.Body.String())
	}
	var tree model.RepoTreeResult
	if err := json.Unmarshal(rec.Body.Bytes(), &tree); err != nil || tree.Total != 2 || tree.CommitSHA != commit2 ||
		len(tree.Entries) != 2 || tree.Entries[0].Path != "assets" || tree.Entries[1].Path != "docs" {
		t.Fatalf("tree = %+v err=%v", tree, err)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/tree?recursive=true", "bob", nil)
	var recursive model.RepoTreeResult
	_ = json.Unmarshal(rec.Body.Bytes(), &recursive)
	if rec.Code != http.StatusOK || recursive.Total != 3 || recursive.Entries[0].Path != "assets/logo.bin" {
		t.Fatalf("recursive tree = %+v status=%d body=%s", recursive, rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/tree?path=docs&limit=1&offset=1", "bob", nil)
	var docsTree model.RepoTreeResult
	_ = json.Unmarshal(rec.Body.Bytes(), &docsTree)
	if rec.Code != http.StatusOK || docsTree.Total != 2 || len(docsTree.Entries) != 1 || docsTree.Entries[0].Path != "docs/readme.md" {
		t.Fatalf("docs tree page = %+v status=%d body=%s", docsTree, rec.Code, rec.Body.String())
	}

	// File metadata/download endpoints and presigned object content.
	rec = env.request(t, http.MethodGet, repoPath+"/files/docs/readme.md", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("file metadata status=%d body=%s", rec.Code, rec.Body.String())
	}
	var fileMeta model.RepoFileMetadata
	if err := json.Unmarshal(rec.Body.Bytes(), &fileMeta); err != nil || fileMeta.Path != "docs/readme.md" ||
		fileMeta.SHA256 != browseSHA(readme2) || fileMeta.SizeBytes != int64(len(readme2)) || fileMeta.Binary ||
		fileMeta.DownloadURL == "" || fileMeta.Branch != "main" || fileMeta.CommitSHA != commit2 {
		t.Fatalf("file metadata = %+v err=%v", fileMeta, err)
	}
	downloadURL, err := url.Parse(fileMeta.DownloadURL)
	if err != nil {
		t.Fatalf("parse file download url: %v", err)
	}
	contentRec := rawRequest(env, http.MethodGet, downloadURL.RequestURI(), nil)
	if contentRec.Code != http.StatusOK || !bytes.Equal(contentRec.Body.Bytes(), readme2) {
		t.Fatalf("presigned file GET status=%d body=%q", contentRec.Code, contentRec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/files/docs/readme.md?commit="+commit1, "bob", nil)
	var oldFileMeta model.RepoFileMetadata
	_ = json.Unmarshal(rec.Body.Bytes(), &oldFileMeta)
	if rec.Code != http.StatusOK || oldFileMeta.SHA256 != browseSHA(readme1) || oldFileMeta.CommitSHA != commit1 {
		t.Fatalf("historical file metadata = %+v status=%d", oldFileMeta, rec.Code)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/files/assets/logo.bin", "bob", nil)
	var binaryMeta model.RepoFileMetadata
	_ = json.Unmarshal(rec.Body.Bytes(), &binaryMeta)
	if rec.Code != http.StatusOK || !binaryMeta.Binary || binaryMeta.SHA256 != browseSHA(logo2) {
		t.Fatalf("binary file metadata = %+v status=%d", binaryMeta, rec.Code)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/file-download?path=docs/readme.md", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("file-download status=%d body=%s", rec.Code, rec.Body.String())
	}
	var downloadTarget model.RepoFileDownloadTarget
	if err := json.Unmarshal(rec.Body.Bytes(), &downloadTarget); err != nil || downloadTarget.Path != "docs/readme.md" ||
		downloadTarget.SHA256 != browseSHA(readme2) || downloadTarget.DownloadURL == "" || downloadTarget.ExpiresAt == "" || downloadTarget.Binary {
		t.Fatalf("file download target = %+v err=%v", downloadTarget, err)
	}
	targetURL, _ := url.Parse(downloadTarget.DownloadURL)
	targetRec := rawRequest(env, http.MethodGet, targetURL.RequestURI(), nil)
	if targetRec.Code != http.StatusOK || !bytes.Equal(targetRec.Body.Bytes(), readme2) {
		t.Fatalf("presigned download target GET status=%d body=%q", targetRec.Code, targetRec.Body.String())
	}

	// Commit list/get/changes/diff/compare schemas and pagination.
	rec = env.request(t, http.MethodGet, repoPath+"/commits", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("commits status=%d body=%s", rec.Code, rec.Body.String())
	}
	var commits model.RepoCommitList
	if err := json.Unmarshal(rec.Body.Bytes(), &commits); err != nil || commits.Total != 2 || len(commits.Commits) != 2 ||
		commits.Commits[0].SHA != commit2 || commits.Commits[1].SHA != commit1 ||
		commits.Commits[0].Parents[0] != commit1 || len(commits.Commits[1].Parents) != 0 ||
		commits.Commits[0].AuthorName != "Parametron PDM" || commits.Commits[0].AuthoredAt == "" ||
		commits.Branch != "main" || commits.StartCommitSHA != commit2 {
		t.Fatalf("commits = %+v err=%v", commits, err)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/commits?limit=1&offset=1", "bob", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &commits)
	if rec.Code != http.StatusOK || commits.Total != 2 || len(commits.Commits) != 1 || commits.Commits[0].SHA != commit1 {
		t.Fatalf("commits page = %+v status=%d", commits, rec.Code)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/commits/"+commit2, "bob", nil)
	var commitMeta model.RepoCommit
	_ = json.Unmarshal(rec.Body.Bytes(), &commitMeta)
	if rec.Code != http.StatusOK || commitMeta.SHA != commit2 || len(commitMeta.Parents) != 1 || commitMeta.TreeSHA == "" ||
		!strings.Contains(commitMeta.Message, "http-browse-2") {
		t.Fatalf("commit get = %+v status=%d body=%s", commitMeta, rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/commits/"+commit2+"/changes", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("changes status=%d body=%s", rec.Code, rec.Body.String())
	}
	var changes model.RepoCommitChanges
	if err := json.Unmarshal(rec.Body.Bytes(), &changes); err != nil || changes.Total != 4 || len(changes.Changes) != 4 ||
		changes.BaseSHA != commit1 || changes.Changes[0].Path != "assets/logo.bin" || !changes.Changes[0].Binary ||
		changes.Changes[1].Path != "docs/new.txt" || changes.Changes[1].ChangeType != "added" ||
		changes.Changes[3].Path != "src/main.txt" || changes.Changes[3].ChangeType != "deleted" {
		t.Fatalf("changes = %+v err=%v", changes, err)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/commits/"+commit2+"/changes?path=docs/readme.md&base="+commit1, "bob", nil)
	_ = json.Unmarshal(rec.Body.Bytes(), &changes)
	if rec.Code != http.StatusOK || changes.Total != 1 || changes.Changes[0].Path != "docs/readme.md" {
		t.Fatalf("filtered changes = %+v status=%d", changes, rec.Code)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/commits/"+commit2+"/diff?limit=2&offset=1", "bob", nil)
	if rec.Code != http.StatusOK {
		t.Fatalf("commit diff status=%d body=%s", rec.Code, rec.Body.String())
	}
	var diff model.RepoDiffResult
	if err := json.Unmarshal(rec.Body.Bytes(), &diff); err != nil || diff.Total != 4 || len(diff.Files) != 2 ||
		diff.BaseSHA != commit1 || diff.Files[0].Path != "docs/new.txt" || !strings.Contains(diff.Files[0].Diff, "+new file") {
		t.Fatalf("commit diff page = %+v err=%v", diff, err)
	}
	rec = env.request(t, http.MethodGet, repoPath+"/commits/"+commit2+"/diff", "bob", nil)
	diff = model.RepoDiffResult{}
	_ = json.Unmarshal(rec.Body.Bytes(), &diff)
	if rec.Code != http.StatusOK || diff.Total != 4 || diff.Files[0].Path != "assets/logo.bin" || !diff.Files[0].Binary ||
		diff.Files[0].BinarySummary != "binary files differ" || diff.Files[0].Diff != "" ||
		!strings.Contains(diff.Files[1].Diff, "+new file") ||
		!strings.Contains(diff.Files[2].Diff, "-line two") || !strings.Contains(diff.Files[2].Diff, "+line two changed") {
		t.Fatalf("commit diff = %+v status=%d body=%s", diff, rec.Code, rec.Body.String())
	}
	rec = env.request(t, http.MethodGet, repoPath+"/diff?base="+commit1+"&head="+commit2+"&path=docs/readme.md", "bob", nil)
	var compare model.RepoDiffResult
	_ = json.Unmarshal(rec.Body.Bytes(), &compare)
	if rec.Code != http.StatusOK || compare.Total != 1 || compare.CommitSHA != commit2 || compare.BaseSHA != commit1 ||
		compare.Files[0].Path != "docs/readme.md" || !strings.Contains(compare.Files[0].Diff, "+line two changed") {
		t.Fatalf("compare diff = %+v status=%d body=%s", compare, rec.Code, rec.Body.String())
	}

	// Validation and not-found errors (invalid paths, commits, branches, queries).
	for _, tc := range []struct {
		path string
		code int
		err  string
	}{
		{repoPath + "/tree?path=..%2Fescape", http.StatusBadRequest, "invalid_path"},
		{repoPath + "/tree?path=%2Fetc%2Fpasswd", http.StatusBadRequest, "invalid_path"},
		{repoPath + "/tree?recursive=maybe", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/tree?branch=main&commit=" + commit1, http.StatusBadRequest, "invalid_request"},
		{repoPath + "/tree?commit=bad", http.StatusBadRequest, "invalid_commit"},
		{repoPath + "/tree?commit=" + strings.Repeat("a", 40), http.StatusNotFound, "commit_not_found"},
		{repoPath + "/tree?branch=no-such-branch", http.StatusNotFound, "branch_not_found"},
		{repoPath + "/tree?branch=bad..name", http.StatusBadRequest, "invalid_branch_name"},
		{repoPath + "/tree?limit=501", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/tree?limit=-1", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/tree?offset=-1", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/tree?bogus=1", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/file-download?path=..%2Fescape", http.StatusBadRequest, "invalid_path"},
		{repoPath + "/file-download", http.StatusBadRequest, "invalid_path"},
		{repoPath + "/files/docs/missing.txt", http.StatusNotFound, "file_not_found"},
		{repoPath + "/files/docs", http.StatusNotFound, "file_not_found"},
		{repoPath + "/files/docs%5c..%5csecret", http.StatusBadRequest, "invalid_path"},
		{repoPath + "/files/docs/readme.md?bogus=1", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/commits?limit=201", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/commits?bogus=1", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/commits/bad", http.StatusBadRequest, "invalid_commit"},
		{repoPath + "/commits/" + strings.Repeat("b", 40), http.StatusNotFound, "commit_not_found"},
		{repoPath + "/commits/" + commit2 + "/changes?path=..%2Fbad", http.StatusBadRequest, "invalid_path"},
		{repoPath + "/commits/" + commit2 + "/changes?bogus=1", http.StatusBadRequest, "invalid_request"},
		{repoPath + "/commits/" + commit2 + "/diff?path=..%2Fbad", http.StatusBadRequest, "invalid_path"},
		{repoPath + "/diff?base=bad&head=" + commit2, http.StatusBadRequest, "invalid_commit"},
		{repoPath + "/diff?base=" + strings.Repeat("c", 40) + "&head=" + commit2, http.StatusNotFound, "commit_not_found"},
		{repoPath + "/diff?base=" + commit1 + "&head=" + commit2 + "&bogus=1", http.StatusBadRequest, "invalid_request"},
	} {
		rec = env.request(t, http.MethodGet, tc.path, "bob", nil)
		if rec.Code != tc.code || decodeErrorCode(t, rec) != tc.err {
			t.Fatalf("browse invalid %s status=%d want=%d body=%s", tc.path, rec.Code, tc.code, rec.Body.String())
		}
	}

	// Unauthorized/outsider/hidden-repo enforcement; browsing creates no locks/audit/git changes.
	var locks, auditsBefore int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE repo_id = ?`, repoID).Scan(&locks); err != nil || locks != 0 {
		t.Fatalf("seed locks count=%d err=%v", locks, err)
	}
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events`).Scan(&auditsBefore); err != nil {
		t.Fatalf("audit count: %v", err)
	}
	browsePaths := []string{
		repoPath + "/tree?recursive=true",
		repoPath + "/files/docs/readme.md",
		repoPath + "/commits",
		repoPath + "/commits/" + commit2 + "/diff",
	}
	for _, path := range browsePaths {
		if rec := env.request(t, http.MethodGet, path, "", nil); rec.Code != http.StatusUnauthorized {
			t.Fatalf("unauth %s status=%d", path, rec.Code)
		}
		if rec := env.request(t, http.MethodGet, path, "dave", nil); rec.Code != http.StatusForbidden {
			t.Fatalf("dave %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
		if rec := env.request(t, http.MethodGet, path, "alice", nil); rec.Code != http.StatusOK {
			t.Fatalf("alice %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	var auditsAfter int
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM audit_events`).Scan(&auditsAfter); err != nil || auditsAfter != auditsBefore {
		t.Fatalf("browsing emitted audit events: before=%d after=%d err=%v", auditsBefore, auditsAfter, err)
	}
	if err := env.db.QueryRowContext(ctx, `SELECT COUNT(*) FROM file_locks WHERE repo_id = ?`, repoID).Scan(&locks); err != nil || locks != 0 {
		t.Fatalf("browsing created file locks: count=%d err=%v", locks, err)
	}
	head, exists, err := gitstore.Head(ctx, gitstore.BarePath(env.gitRoot, repoID), "main")
	if err != nil || !exists || head != commit2 {
		t.Fatalf("browsing mutated branch head: head=%q exists=%v err=%v", head, exists, err)
	}
	// Set repo to hidden in-revision state: product-team member bob is forbidden; mechanical alice stays allowed.
	if err := env.st.SetRepoMetadataValue(ctx, store.SetRepoMetadataValueParams{
		RepoID: repoID, FieldKey: "status", ValueJSON: `"in-revision"`,
		UpdatedBy: env.user.ID, Origin: audit.OriginAPI, IPAddress: "127.0.0.1", Now: time.Now().UTC(),
	}); err != nil {
		t.Fatalf("set in-revision metadata: %v", err)
	}
	for _, path := range browsePaths {
		if rec := env.request(t, http.MethodGet, path, "bob", nil); rec.Code != http.StatusForbidden {
			t.Fatalf("hidden bob %s status=%d body=%s", path, rec.Code, rec.Body.String())
		}
	}
	if rec := env.request(t, http.MethodGet, repoPath+"/tree", "alice", nil); rec.Code != http.StatusOK {
		t.Fatalf("alice hidden repo tree status=%d body=%s", rec.Code, rec.Body.String())
	}
}
