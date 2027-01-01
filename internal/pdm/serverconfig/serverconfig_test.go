package serverconfig

import (
	"bytes"
	"context"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"parametron/internal/pdm/gitstore"
	"parametron/internal/pdm/model"
)

func testPNG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 10, G: 20, B: 30, A: 255})
	var buffer bytes.Buffer
	if err := png.Encode(&buffer, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buffer.Bytes()
}

func testHugePNGHeader(t *testing.T) []byte {
	t.Helper()
	data := append([]byte(nil), testPNG(t)...)
	if len(data) < 33 {
		t.Fatal("png fixture too short")
	}
	// Rewrite the IHDR dimensions to 40000x40000 and fix the IHDR CRC so
	// DecodeConfig accepts the header while full decoding would allocate gigabytes.
	binary.BigEndian.PutUint32(data[16:20], 40000)
	binary.BigEndian.PutUint32(data[20:24], 40000)
	binary.BigEndian.PutUint32(data[29:33], crc32.ChecksumIEEE(data[12:29]))
	return data
}

func testJPEG(t *testing.T) []byte {
	t.Helper()
	img := image.NewRGBA(image.Rect(0, 0, 2, 2))
	img.Set(0, 0, color.RGBA{R: 30, G: 20, B: 10, A: 255})
	var buffer bytes.Buffer
	if err := jpeg.Encode(&buffer, img, nil); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buffer.Bytes()
}

func testActor() model.User {
	return model.User{ID: 7, Username: "elif.kaya", Email: "elif@acme.example"}
}

func testSettings() Settings {
	return Settings{
		Company:  &Company{Name: "  Acme Machinery  ", TimeZone: "Europe/Istanbul"},
		Defaults: Defaults{Project: ProjectDefaults{Approvals: 2}},
	}
}

func discardLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelError + 100}))
}

func TestValidateSettings(t *testing.T) {
	valid, err := ValidateSettings(testSettings())
	if err != nil {
		t.Fatalf("ValidateSettings valid: %v", err)
	}
	if valid.Company.Name != "Acme Machinery" || valid.Company.TimeZone != "Europe/Istanbul" || valid.Defaults.Project.Approvals != 2 {
		t.Fatalf("unexpected normalized settings: %+v", valid)
	}
	if _, err := ValidateSettings(Settings{Defaults: Defaults{Project: ProjectDefaults{Approvals: 1}}}); err != nil {
		t.Fatalf("company must be optional: %v", err)
	}
	cases := []struct {
		name     string
		settings Settings
		field    string
	}{
		{"empty name", Settings{Company: &Company{Name: "   ", TimeZone: "UTC"}}, "company.name"},
		{"long name", Settings{Company: &Company{Name: strings.Repeat("a", 81), TimeZone: "UTC"}}, "company.name"},
		{"newline name", Settings{Company: &Company{Name: "Acme\nCorp", TimeZone: "UTC"}}, "company.name"},
		{"empty zone", Settings{Company: &Company{Name: "Acme", TimeZone: ""}}, "company.time_zone"},
		{"local zone", Settings{Company: &Company{Name: "Acme", TimeZone: "Local"}}, "company.time_zone"},
		{"bad zone", Settings{Company: &Company{Name: "Acme", TimeZone: "Mars/Olympus"}}, "company.time_zone"},
		{"path zone", Settings{Company: &Company{Name: "Acme", TimeZone: "/etc/localtime"}}, "company.time_zone"},
		{"approvals low", Settings{Defaults: Defaults{Project: ProjectDefaults{Approvals: -1}}}, "defaults.project.approvals"},
		{"approvals high", Settings{Defaults: Defaults{Project: ProjectDefaults{Approvals: 4}}}, "defaults.project.approvals"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := ValidateSettings(tc.settings)
			if model.Code(err) != "invalid_request" {
				t.Fatalf("code = %q, err=%v", model.Code(err), err)
			}
			details, _ := err.(*model.Error).Details["field"].(string)
			if details != tc.field {
				t.Fatalf("details.field = %q, want %q", details, tc.field)
			}
		})
	}
}

func TestParseServerYAMLRejectsUnknownKeysAndWrongValues(t *testing.T) {
	valid := "version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 3\n"
	parsed, logo, err := parseServerYAML([]byte(valid))
	if err != nil || logo != "" || parsed.Defaults.Project.Approvals != 3 || parsed.Company.Name != "Acme" {
		t.Fatalf("parse valid = %+v logo=%q err=%v", parsed, logo, err)
	}
	cases := []string{
		"",
		"version: 2\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 1\n",
		"version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 4\n",
		"version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 1\n  extra: true\n",
		"version: 1\ncompany:\n  name: Acme\n  time_zone: Local\ndefaults:\n  project:\n    approvals: 1\n",
		"version: 1\ncompany:\n  name: Acme\n  logo: logo.gif\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 1\n",
		"version: 1\ncompany:\n  name: Acme\ndefaults:\n  project:\n    approvals: 1\n",
		"version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: one\n",
		"version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 1\nunknown: x\n",
		"version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 1\n---\nversion: 1\n",
	}
	for _, content := range cases {
		if _, _, err := parseServerYAML([]byte(content)); err == nil {
			t.Fatalf("expected parse error for %q", content)
		}
	}
}

func TestValidateLogo(t *testing.T) {
	if name, contentType, err := ValidateLogo(testPNG(t)); err != nil || name != LogoPNGFile || contentType != "image/png" {
		t.Fatalf("png = %q %q %v", name, contentType, err)
	}
	if name, contentType, err := ValidateLogo(testJPEG(t)); err != nil || name != LogoJPEGFile || contentType != "image/jpeg" {
		t.Fatalf("jpeg = %q %q %v", name, contentType, err)
	}
	if _, _, err := ValidateLogo([]byte("not an image")); err == nil {
		t.Fatal("expected invalid logo error")
	}
	if _, _, err := ValidateLogo(testHugePNGHeader(t)); err == nil {
		t.Fatal("expected oversized-dimension logo error from header check")
	}
	if _, _, err := ValidateLogo(make([]byte, MaxLogoBytes+1)); err == nil {
		t.Fatal("expected oversized logo error")
	}
}

func TestSaveCreatesCommitWithAuthorAndHistory(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	manager := Load(ctx, dataDir, discardLogger())
	if manager.Settings().Company != nil || manager.Settings().Defaults.Project.Approvals != DefaultApprovals {
		t.Fatalf("unexpected builtin settings: %+v", manager.Settings())
	}
	if _, err := os.Stat(RepoPath(dataDir)); !os.IsNotExist(err) {
		t.Fatalf("repository must not exist before first save: %v", err)
	}

	pngBytes := testPNG(t)
	actor := testActor()
	if err := manager.Save(ctx, actor, testSettings(), pngBytes); err != nil {
		t.Fatalf("Save: %v", err)
	}
	repoDir := RepoPath(dataDir)
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists {
		t.Fatalf("Head = %q exists=%v err=%v", head, exists, err)
	}
	meta, err := gitstore.GetCommit(ctx, repoDir, head)
	if err != nil {
		t.Fatalf("GetCommit: %v", err)
	}
	if meta.AuthorName != actor.Username || meta.AuthorEmail != actor.Email {
		t.Fatalf("author = %q <%s>, want %q <%s>", meta.AuthorName, meta.AuthorEmail, actor.Username, actor.Email)
	}
	if meta.CommitterName != gitstore.CommitAuthorName || meta.CommitterEmail != gitstore.CommitAuthorEmail {
		t.Fatalf("committer = %q <%s>", meta.CommitterName, meta.CommitterEmail)
	}
	if len(meta.Parents) != 0 {
		t.Fatalf("first commit parents = %v", meta.Parents)
	}
	content, err := gitstore.FileContentAtCommit(ctx, repoDir, head, SettingsFile)
	if err != nil {
		t.Fatalf("read server.yaml: %v", err)
	}
	wantYAML := "version: 1\ncompany:\n  name: Acme Machinery\n  logo: logo.png\n  time_zone: Europe/Istanbul\ndefaults:\n  project:\n    approvals: 2\n    storage_limit_gb: 20\n    max_repositories: 50\n    visibility: private\n    ask_again: true\n  user:\n    role: member\n    max_projects: 5\n    min_password_length: 8\n    session_hours: 12\n    change_temporary_password: true\n  repository:\n    visibility: project\n    main_branch: main\n    max_file_mb: 500\n    delete_merged_branch: true\ntasks:\n  backup:\n    every: never\n    at: \"02:30\"\n    keep: 7\n  check_files:\n    every: never\n    at: \"03:00\"\n  clear_notifications:\n    every: never\n    at: \"04:00\"\n"
	if string(content) != wantYAML {
		t.Fatalf("server.yaml = %q, want %q", string(content), wantYAML)
	}
	logo, err := gitstore.FileContentAtCommit(ctx, repoDir, head, LogoPNGFile)
	if err != nil || !bytes.Equal(logo, pngBytes) {
		t.Fatalf("logo content mismatch: err=%v len=%d", err, len(logo))
	}
	if got := manager.Settings(); got.Company == nil || got.Company.Name != "Acme Machinery" || got.Defaults.Project.Approvals != 2 {
		t.Fatalf("in-memory settings = %+v", got)
	}
	if snap := manager.Snapshot(); !snap.HasLogo() || snap.LogoContentType != "image/png" || !bytes.Equal(snap.Logo, pngBytes) {
		t.Fatalf("in-memory logo snapshot = %+v", snap)
	}

	actor2 := model.User{ID: 8, Username: "mehmet", Email: "mehmet@acme.example"}
	noLogo := Settings{Company: &Company{Name: "Acme Machinery", TimeZone: "UTC"}, Defaults: Defaults{Project: ProjectDefaults{Approvals: 3}}}
	if err := manager.Save(ctx, actor2, noLogo, nil); err != nil {
		t.Fatalf("second Save: %v", err)
	}
	head2, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists || head2 == head {
		t.Fatalf("second Head = %q exists=%v err=%v", head2, exists, err)
	}
	meta2, err := gitstore.GetCommit(ctx, repoDir, head2)
	if err != nil || len(meta2.Parents) != 1 || meta2.Parents[0] != head || meta2.AuthorName != actor2.Username {
		t.Fatalf("second commit meta = %+v err=%v", meta2, err)
	}
	paths, err := gitstore.ListTreePaths(ctx, repoDir, head2)
	if err != nil {
		t.Fatalf("ListTreePaths: %v", err)
	}
	if len(paths) != 1 || paths[0] != SettingsFile {
		t.Fatalf("tree paths after logo removal = %v", paths)
	}
	if manager.Snapshot().HasLogo() {
		t.Fatal("logo snapshot must be cleared after saving without logo")
	}
	content2, _ := gitstore.FileContentAtCommit(ctx, repoDir, head2, SettingsFile)
	if strings.Contains(string(content2), "logo:") {
		t.Fatalf("server.yaml still has logo key: %s", content2)
	}

	jpegBytes := testJPEG(t)
	if err := manager.Save(ctx, actor2, noLogo, jpegBytes); err != nil {
		t.Fatalf("jpeg Save: %v", err)
	}
	head3, _, _ := gitstore.Head(ctx, repoDir, "main")
	paths3, err := gitstore.ListTreePaths(ctx, repoDir, head3)
	if err != nil {
		t.Fatalf("ListTreePaths jpeg: %v", err)
	}
	if len(paths3) != 2 || paths3[0] != LogoJPEGFile || paths3[1] != SettingsFile {
		t.Fatalf("tree paths with jpeg = %v", paths3)
	}
}

func TestSaveRejectsInvalidValuesWithoutCommit(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	manager := Load(ctx, dataDir, discardLogger())
	invalid := testSettings()
	invalid.Defaults.Project.Approvals = 9
	if err := manager.Save(ctx, testActor(), invalid, nil); model.Code(err) != "invalid_request" {
		t.Fatalf("invalid save code = %q err=%v", model.Code(err), err)
	}
	if _, err := os.Stat(RepoPath(dataDir)); !os.IsNotExist(err) {
		t.Fatalf("invalid first save must not create repository: %v", err)
	}
	if err := manager.Save(ctx, testActor(), testSettings(), nil); err != nil {
		t.Fatalf("valid Save: %v", err)
	}
	before, _, _ := gitstore.Head(ctx, RepoPath(dataDir), "main")
	badCases := []struct {
		settings Settings
		logo     []byte
		field    string
	}{
		{Settings{Company: &Company{Name: "", TimeZone: "UTC"}}, nil, "company.name"},
		{Settings{Company: &Company{Name: "Acme", TimeZone: "No/Such"}}, nil, "company.time_zone"},
		{Settings{Defaults: Defaults{Project: ProjectDefaults{Approvals: 4}}}, nil, "defaults.project.approvals"},
		{Settings{Defaults: Defaults{Project: ProjectDefaults{Approvals: 1}}}, []byte("fake png"), "company.logo"},
		{Settings{Defaults: Defaults{Project: ProjectDefaults{Approvals: 1}}}, testPNG(t), "company.logo"},
		{testSettings(), []byte("fake png"), "company.logo"},
		{testSettings(), testHugePNGHeader(t), "company.logo"},
		{testSettings(), make([]byte, MaxLogoBytes+1), "company.logo"},
	}
	for _, tc := range badCases {
		err := manager.Save(ctx, testActor(), tc.settings, tc.logo)
		if model.Code(err) != "invalid_request" {
			t.Fatalf("case %v: code=%q err=%v", tc.field, model.Code(err), err)
		}
		details, _ := err.(*model.Error).Details["field"].(string)
		if details != tc.field {
			t.Fatalf("details.field = %q, want %q", details, tc.field)
		}
	}
	after, _, _ := gitstore.Head(ctx, RepoPath(dataDir), "main")
	if after != before {
		t.Fatalf("invalid saves changed head: %s -> %s", before, after)
	}
	if manager.Settings().Defaults.Project.Approvals != 2 {
		t.Fatal("invalid saves must not change in-memory settings")
	}
}

func TestSaveAuthorEmailWithAngleBracketsKeepsValidCommitHeader(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	manager := Load(ctx, dataDir, discardLogger())
	actor := model.User{ID: 9, Username: "angle.user", Email: "elif<test>@acme.example"}
	if err := manager.Save(ctx, actor, testSettings(), nil); err != nil {
		t.Fatalf("Save: %v", err)
	}
	head, exists, err := gitstore.Head(ctx, RepoPath(dataDir), "main")
	if err != nil || !exists {
		t.Fatalf("Head = %q exists=%v err=%v", head, exists, err)
	}
	meta, err := gitstore.GetCommit(ctx, RepoPath(dataDir), head)
	if err != nil {
		t.Fatalf("commit header with angle brackets must remain readable: %v", err)
	}
	if strings.ContainsAny(meta.AuthorEmail, "<>") || !strings.HasSuffix(meta.AuthorEmail, "@acme.example") {
		t.Fatalf("unexpected sanitized author email %q", meta.AuthorEmail)
	}
}

func writeRawSettingsCommit(t *testing.T, ctx context.Context, dataDir, serverYAML string, extra map[string][]byte) string {
	t.Helper()
	repoDir := RepoPath(dataDir)
	if _, err := gitstore.InitBareAt(ctx, repoDir, "main"); err != nil {
		t.Fatalf("InitBareAt: %v", err)
	}
	changes := []gitstore.CommitChange{{Path: SettingsFile, Action: "add", Content: []byte(serverYAML)}}
	for path, content := range extra {
		changes = append(changes, gitstore.CommitChange{Path: path, Action: "add", Content: content})
	}
	commit, _, err := gitstore.BuildCommit(ctx, gitstore.BuildCommitParams{
		RepoDir: repoDir, IdempotencyKey: "raw", Message: "raw", AuthorDate: time.Now().UTC(),
		Changes: changes, OmitIntentTrailer: true, StoreBinaryVerbatim: true,
	})
	if err != nil {
		t.Fatalf("BuildCommit: %v", err)
	}
	if err := gitstore.UpdateRefCAS(ctx, repoDir, "main", commit, ""); err != nil {
		t.Fatalf("UpdateRefCAS: %v", err)
	}
	return commit
}

func captureLoad(t *testing.T, ctx context.Context, dataDir string) (*Manager, string) {
	t.Helper()
	var buffer bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&buffer, &slog.HandlerOptions{Level: slog.LevelDebug}))
	manager := Load(ctx, dataDir, logger)
	return manager, buffer.String()
}

func TestLoadFallbacks(t *testing.T) {
	ctx := context.Background()
	t.Run("missing repository", func(t *testing.T) {
		manager, logs := captureLoad(t, ctx, t.TempDir())
		if manager.Settings().Company != nil || manager.Settings().Defaults.Project.Approvals != 1 || logs != "" {
			t.Fatalf("missing repo settings=%+v logs=%q", manager.Settings(), logs)
		}
	})
	t.Run("invalid server.yaml", func(t *testing.T) {
		dataDir := t.TempDir()
		writeRawSettingsCommit(t, ctx, dataDir, "version: 1\ncompany:\n  name: Acme\n  time_zone: Bad/Zone\ndefaults:\n  project:\n    approvals: 2\n", nil)
		manager, logs := captureLoad(t, ctx, dataDir)
		if manager.Settings().Company != nil || manager.Settings().Defaults.Project.Approvals != 1 {
			t.Fatalf("invalid settings must fall back to builtin: %+v", manager.Settings())
		}
		if !strings.Contains(logs, "server.yaml is invalid") {
			t.Fatalf("expected logged error, got %q", logs)
		}
	})
	t.Run("missing logo keeps company and defaults", func(t *testing.T) {
		dataDir := t.TempDir()
		writeRawSettingsCommit(t, ctx, dataDir, "version: 1\ncompany:\n  name: Acme\n  logo: logo.png\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 2\n", nil)
		manager, logs := captureLoad(t, ctx, dataDir)
		settings := manager.Settings()
		if settings.Company == nil || settings.Company.Name != "Acme" || settings.Defaults.Project.Approvals != 2 {
			t.Fatalf("company/defaults must be kept: %+v", settings)
		}
		if manager.Snapshot().HasLogo() || !strings.Contains(logs, "logo") {
			t.Fatalf("logo must be dropped with log, hasLogo=%v logs=%q", manager.Snapshot().HasLogo(), logs)
		}
	})
	t.Run("invalid logo keeps company and defaults", func(t *testing.T) {
		dataDir := t.TempDir()
		writeRawSettingsCommit(t, ctx, dataDir, "version: 1\ncompany:\n  name: Acme\n  logo: logo.png\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 2\n", map[string][]byte{LogoPNGFile: []byte("not a png")})
		manager, logs := captureLoad(t, ctx, dataDir)
		if manager.Settings().Company == nil || manager.Snapshot().HasLogo() || !strings.Contains(logs, "logo") {
			t.Fatalf("invalid logo fallback failed: settings=%+v logs=%q", manager.Settings(), logs)
		}
	})
	t.Run("huge header logo is rejected before decoding", func(t *testing.T) {
		dataDir := t.TempDir()
		writeRawSettingsCommit(t, ctx, dataDir, "version: 1\ncompany:\n  name: Acme\n  logo: logo.png\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 2\n", map[string][]byte{LogoPNGFile: testHugePNGHeader(t)})
		manager, logs := captureLoad(t, ctx, dataDir)
		if manager.Settings().Company == nil || manager.Settings().Defaults.Project.Approvals != 2 || manager.Snapshot().HasLogo() || !strings.Contains(logs, "logo") {
			t.Fatalf("huge header logo fallback failed: settings=%+v hasLogo=%v logs=%q", manager.Settings(), manager.Snapshot().HasLogo(), logs)
		}
	})
	t.Run("repository without commit counts as no repository", func(t *testing.T) {
		dataDir := t.TempDir()
		if _, err := gitstore.InitBareAt(ctx, RepoPath(dataDir), "main"); err != nil {
			t.Fatalf("InitBareAt: %v", err)
		}
		manager, logs := captureLoad(t, ctx, dataDir)
		if manager.Settings().Company != nil || manager.Settings().Defaults.Project.Approvals != 1 || logs != "" {
			t.Fatalf("no-commit repo settings=%+v logs=%q", manager.Settings(), logs)
		}
		if err := manager.Save(ctx, testActor(), testSettings(), nil); err != nil {
			t.Fatalf("Save after no-commit repo: %v", err)
		}
		head, exists, err := gitstore.Head(ctx, RepoPath(dataDir), "main")
		if err != nil || !exists {
			t.Fatalf("Head after first save = %q exists=%v err=%v", head, exists, err)
		}
		meta, err := gitstore.GetCommit(ctx, RepoPath(dataDir), head)
		if err != nil || len(meta.Parents) != 0 {
			t.Fatalf("first commit must be root: %+v err=%v", meta, err)
		}
	})
}

func TestEmptyDirectoryCountsAsNoRepositoryAndFirstSaveRecovers(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := RepoPath(dataDir)
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll empty repo dir: %v", err)
	}
	manager, logs := captureLoad(t, ctx, dataDir)
	if manager.Settings().Company != nil || manager.Settings().Defaults.Project.Approvals != 1 || logs != "" {
		t.Fatalf("empty directory load settings=%+v logs=%q", manager.Settings(), logs)
	}
	if err := manager.Save(ctx, testActor(), testSettings(), nil); err != nil {
		t.Fatalf("Save after empty directory: %v", err)
	}
	head, exists, err := gitstore.Head(ctx, repoDir, "main")
	if err != nil || !exists {
		t.Fatalf("Head after recovery = %q exists=%v err=%v", head, exists, err)
	}
	entries, err := os.ReadDir(dataDir)
	if err != nil {
		t.Fatalf("ReadDir dataDir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), RepoDirName+".tmp-") {
			t.Fatalf("leftover temporary repository directory: %s", entry.Name())
		}
	}
}

func TestSaveCreatesFreshRepositoryEvenWithLeftoverTempDirectory(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	staleTemp := RepoPath(dataDir) + ".tmp-stale"
	if err := os.MkdirAll(staleTemp, 0o755); err != nil {
		t.Fatalf("create stale temp dir: %v", err)
	}
	if err := os.WriteFile(filepath.Join(staleTemp, "partial"), []byte("x"), 0o644); err != nil {
		t.Fatalf("write stale temp file: %v", err)
	}
	manager := Load(ctx, dataDir, discardLogger())
	if err := manager.Save(ctx, testActor(), testSettings(), nil); err != nil {
		t.Fatalf("Save with leftover temp dir: %v", err)
	}
	head, exists, err := gitstore.Head(ctx, RepoPath(dataDir), "main")
	if err != nil || !exists {
		t.Fatalf("Head = %q exists=%v err=%v", head, exists, err)
	}
}

func TestSaveRefusesToReplaceNonEmptyServerConfigPath(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	repoDir := RepoPath(dataDir)
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("MkdirAll: %v", err)
	}
	keepPath := filepath.Join(repoDir, "keep.txt")
	if err := os.WriteFile(keepPath, []byte("do not delete"), 0o644); err != nil {
		t.Fatalf("write keep file: %v", err)
	}
	manager := Load(ctx, dataDir, discardLogger())
	err := manager.Save(ctx, testActor(), testSettings(), nil)
	if model.Code(err) != "storage_failed" {
		t.Fatalf("Save non-empty dir code = %q err=%v", model.Code(err), err)
	}
	content, readErr := os.ReadFile(keepPath)
	if readErr != nil || string(content) != "do not delete" {
		t.Fatalf("non-empty server-config directory was modified: content=%q err=%v", content, readErr)
	}
	if _, statErr := os.Stat(filepath.Join(repoDir, "HEAD")); !os.IsNotExist(statErr) {
		t.Fatalf("non-empty directory was replaced by a repository: %v", statErr)
	}
}

func TestSaveWaitsForDataDirLock(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	manager := Load(ctx, dataDir, discardLogger())
	release, err := AcquireLock(ctx, dataDir)
	if err != nil {
		t.Fatalf("AcquireLock: %v", err)
	}
	done := make(chan error, 1)
	go func() {
		done <- manager.Save(ctx, testActor(), testSettings(), nil)
	}()
	select {
	case err := <-done:
		release()
		t.Fatalf("Save finished while data-dir lock was held: %v", err)
	case <-time.After(100 * time.Millisecond):
	}
	release()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("Save after unlock: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("Save did not complete after lock release")
	}
}
