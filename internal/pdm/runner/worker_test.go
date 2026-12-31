package runner_test

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http/httptest"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/audit"
	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/httpapi"
	"parametron/internal/pdm/model"
	"parametron/internal/pdm/objstore"
	"parametron/internal/pdm/runner"
	"parametron/internal/pdm/service"
	"parametron/internal/pdm/storage"
	"parametron/internal/pdm/store"
)

type pdmEnv struct {
	server         *httptest.Server
	db             *storage.DB
	service        *service.Service
	user           model.User
	objects        *objstore.Local
	repoID         int64
	commitSHA      string
	bootstrapToken string
	runnerToken    string
}

func apiMeta() service.RequestMeta {
	return service.RequestMeta{Origin: audit.OriginAPI, IPAddress: "127.0.0.1"}
}

func newPDMEnv(t *testing.T) *pdmEnv {
	t.Helper()
	dataDir := t.TempDir()
	db, err := storage.Open(filepath.Join(dataDir, "pdm.db"))
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(func() { _ = db.Close() })
	if err := db.Migrate(context.Background()); err != nil {
		t.Fatalf("Migrate: %v", err)
	}
	st := store.New(db)
	user, err := st.EnsureBootstrapUser(context.Background(), "admin", "admin@parametron.local")
	if err != nil {
		t.Fatalf("EnsureBootstrapUser: %v", err)
	}
	objects := objstore.NewLocal(filepath.Join(dataDir, "objects"))
	presigner := objstore.NewPresigner([]byte("0123456789abcdef0123456789abcdef"), objstore.DefaultPresignTTL)
	gitRoot := filepath.Join(dataDir, "git")
	svc := service.New(st, gitRoot, objects, presigner)
	bootstrapToken := "test-token"
	runnerToken := "runner-token"
	handler := httpapi.NewHandler(httpapi.Config{
		DB: db, Service: svc, BootstrapToken: bootstrapToken, RunnerToken: runnerToken, BootstrapUser: user,
	})
	server := httptest.NewServer(handler)
	t.Cleanup(server.Close)

	ctx := context.Background()
	if _, err := svc.CreateProject(ctx, user, service.CreateProjectInput{Slug: "project-a", Name: "Project A"}, apiMeta()); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	repo, err := svc.CreateRepository(ctx, user, "project-a", service.CreateRepositoryInput{Slug: "repo-a"}, apiMeta())
	if err != nil {
		t.Fatalf("CreateRepository: %v", err)
	}

	files := map[string][]byte{
		"prm.project.json": []byte(`{"version":"1.0"}`),
		"src/input.txt":    []byte("input-content\n"),
	}
	paths := make([]string, 0, len(files))
	for path := range files {
		paths = append(paths, path)
	}
	sort.Strings(paths)
	changes := make([]gitstore.CommitChange, 0, len(paths))
	for _, path := range paths {
		content := files[path]
		sum := sha256.Sum256(content)
		digest := hex.EncodeToString(sum[:])
		if _, err := objects.Put(ctx, digest, bytes.NewReader(content)); err != nil {
			t.Fatalf("upload %s: %v", path, err)
		}
		changes = append(changes, gitstore.CommitChange{Path: path, Action: "add", Content: content, SHA256: digest})
	}
	repoDir := gitstore.BarePath(gitRoot, repo.ID)
	commit, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir: repoDir, Parent: "", IdempotencyKey: "seed-commit", AuthorDate: time.Now().UTC().Truncate(time.Second), Changes: changes,
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	if err := gitstore.UpdateRefCAS(ctx, repoDir, "main", commit, ""); err != nil {
		t.Fatalf("UpdateRefCAS: %v", err)
	}

	return &pdmEnv{
		server: server, db: db, service: svc, user: user, objects: objects,
		repoID: repo.ID, commitSHA: commit, bootstrapToken: bootstrapToken, runnerToken: runnerToken,
	}
}

func writeFakeEngine(t *testing.T) string {
	t.Helper()
	return writeFakeEngineMode(t, "success", "")
}

func writeFakeEngineMode(t *testing.T, mode, pidFile string) string {
	t.Helper()
	stepContent := []byte("step-bytes\n")
	sum := sha256.Sum256(stepContent)
	digest := hex.EncodeToString(sum[:])
	script := fmt.Sprintf(`#!/bin/sh
set -eu
project=""
out=""
while [ "$#" -gt 0 ]; do
  case "$1" in
    --project) project="$2"; shift 2 ;;
    --out) out="$2"; shift 2 ;;
    *) shift ;;
  esac
done
mode=%q
pid_file=%q
case "$mode" in
  fail) echo "engine failed" >&2; exit 7 ;;
  timeout|slow)
    if [ -n "$pid_file" ]; then echo $$ > "$pid_file"; fi
    echo "engine running"; sleep 5 ;;
  missing_report) echo "no report"; exit 0 ;;
esac
if [ ! -f "$project" ]; then echo "missing project file" >&2; exit 9; fi
root="$(dirname "$project")"
if ! grep -q "input-content" "$root/src/input.txt"; then echo "workspace input missing" >&2; exit 10; fi
mkdir -p "$out/run-fixed/products/Box" "$out/run-fixed/parametron-record-package/records" "$out/run-fixed/parametron-record-package/raw"
printf 'step-bytes\n' > "$out/run-fixed/products/Box/Box.step"
cat > "$out/run-fixed/prm.report.json" <<EOF
{"schemaVersion":"1.0","status":"success","artifacts":[{"productId":"Box","type":"step","filename":"Box.step","path":"products/Box/Box.step","checksumSHA256":"%s","sizeBytes":%d}]}
EOF
cp "$out/run-fixed/prm.report.json" "$out/run-fixed/parametron-record-package/raw/prm.report.json"
printf '{"family":"execution","version":"1.0","recordKey":"engine-run:test","identity":{"ID":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa","Algorithm":"sha256-canonical-json-v1","Family":"execution","Version":"1.0"},"provenance":{},"execution":{"outcome":"succeeded"},"jobs":[],"relatedRecords":{}}\n' > "$out/run-fixed/parametron-record-package/records/prm.execution-record.json"
printf '{"schemaVersion":"1.0","packageKey":"test","layoutVersion":"1.0","ownership":{"producer":"engine","localOutputEmitter":"engine","ingestionTarget":"pdm-server","durableStorageOwner":"pdm-server"},"records":[{"family":"execution","contractPath":"records/prm.execution-record.json","recordKey":"engine-run:test","identityId":"aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"}],"rawEvidence":[{"contractPath":"raw/prm.report.json"}]}\n' > "$out/run-fixed/parametron-record-package/prm.record-package.json"
`, mode, pidFile, digest, len(stepContent))
	path := filepath.Join(t.TempDir(), "fake-engine")
	if err := os.WriteFile(path, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake engine: %v", err)
	}
	return path
}

func workerConfig(env *pdmEnv, engineBin, workDir string) runner.Config {
	return runner.Config{
		PDMURL: env.server.URL, Token: env.runnerToken, Name: "runner-test", OS: "linux",
		EngineVersion: "dev", Adapters: []string{"freecad"}, LicenseSlots: 1, Scope: "global",
		EngineBin: engineBin, WorkDir: workDir,
		PollInterval: 20 * time.Millisecond, HeartbeatInterval: 50 * time.Millisecond,
		JobTimeout: 5 * time.Second, Once: true,
	}
}

func createJob(t *testing.T, env *pdmEnv) model.Job {
	t.Helper()
	job, err := env.service.CreateJob(context.Background(), env.user, env.repoID, service.CreateJobInput{
		CommitSHA: env.commitSHA, RequiredEngineVersion: "dev", RequiredAdapters: []string{"freecad"},
	}, apiMeta())
	if err != nil {
		t.Fatalf("CreateJob: %v", err)
	}
	return job
}

func TestWorkerExecutesEngineJobEndToEnd(t *testing.T) {
	env := newPDMEnv(t)
	job := createJob(t, env)
	engineBin := writeFakeEngine(t)
	workDir := filepath.Join(t.TempDir(), "work")
	cfg := workerConfig(env, engineBin, workDir)
	if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
		t.Fatalf("worker run: %v", err)
	}

	result, err := env.service.GetJob(context.Background(), env.user, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if result.Status != model.JobPassed || result.RunnerID == nil || result.ExitCode == nil || *result.ExitCode != 0 ||
		result.StartedAt == nil || result.FinishedAt == nil || result.CommitSHA != env.commitSHA {
		t.Fatalf("unexpected job result: %+v", result)
	}
	if !strings.Contains(string(result.NormalizedRecord), `"packageKey":"test"`) {
		t.Fatalf("normalized record = %s", result.NormalizedRecord)
	}
	if len(result.Artifacts) != 2 || result.Artifacts[0].Name != "prm.report.json" ||
		result.Artifacts[1].Name != "products/Box/Box.step" {
		t.Fatalf("artifacts = %+v", result.Artifacts)
	}
	stepData, err := env.objects.Read(context.Background(), result.Artifacts[1].SHA256)
	if err != nil || string(stepData) != "step-bytes\n" {
		t.Fatalf("stored step artifact = %q, %v", stepData, err)
	}
	reportData, err := env.objects.Read(context.Background(), result.Artifacts[0].SHA256)
	if err != nil || !strings.Contains(string(reportData), `"status":"success"`) {
		t.Fatalf("stored report = %q, %v", reportData, err)
	}
	if _, err := os.Stat(filepath.Join(workDir, "jobs", strconv.FormatInt(job.ID, 10))); !os.IsNotExist(err) {
		t.Fatalf("job workspace was not cleaned up")
	}

	for action, want := range map[string]int{"job.queued": 1, "job.picked": 1, "job.completed": 1} {
		var count int
		if err := env.db.QueryRowContext(context.Background(),
			`SELECT COUNT(*) FROM audit_events WHERE action = ?`, action).Scan(&count); err != nil || count != want {
			t.Fatalf("%s audit count = %d, %v (want %d)", action, count, err, want)
		}
	}
}

func TestWorkerReportsEngineFailure(t *testing.T) {
	env := newPDMEnv(t)
	job := createJob(t, env)
	cfg := workerConfig(env, writeFakeEngineMode(t, "fail", ""), filepath.Join(t.TempDir(), "work"))
	if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
		t.Fatalf("worker run: %v", err)
	}
	result, err := env.service.GetJob(context.Background(), env.user, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if result.Status != model.JobFailed || result.ExitCode == nil || *result.ExitCode != 7 ||
		result.Failure == nil || result.Failure.Code != "engine_exit_nonzero" ||
		!strings.Contains(result.Failure.Message, "7") ||
		!strings.Contains(result.Failure.LogTail, "engine failed") || len(result.Artifacts) != 0 {
		t.Fatalf("unexpected failed job: %+v", result)
	}
}

func TestWorkerReportsTimeout(t *testing.T) {
	env := newPDMEnv(t)
	job := createJob(t, env)
	cfg := workerConfig(env, writeFakeEngineMode(t, "slow", ""), filepath.Join(t.TempDir(), "work"))
	cfg.JobTimeout = 200 * time.Millisecond
	started := time.Now()
	if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
		t.Fatalf("worker run: %v", err)
	}
	if elapsed := time.Since(started); elapsed > 3*time.Second {
		t.Fatalf("timeout took too long: %v", elapsed)
	}
	result, err := env.service.GetJob(context.Background(), env.user, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if result.Status != model.JobFailed || result.Failure == nil || result.Failure.Code != "job_timeout" {
		t.Fatalf("unexpected timeout job: %+v", result)
	}
}

func TestWorkerReportsInvalidEngineOutput(t *testing.T) {
	env := newPDMEnv(t)
	job := createJob(t, env)
	cfg := workerConfig(env, writeFakeEngineMode(t, "missing_report", ""), filepath.Join(t.TempDir(), "work"))
	if err := runner.NewWorker(cfg).Run(context.Background()); err != nil {
		t.Fatalf("worker run: %v", err)
	}
	result, err := env.service.GetJob(context.Background(), env.user, job.ID)
	if err != nil {
		t.Fatalf("GetJob: %v", err)
	}
	if result.Status != model.JobFailed || result.Failure == nil || result.Failure.Code != "invalid_engine_output" {
		t.Fatalf("unexpected invalid-output job: %+v", result)
	}
}
