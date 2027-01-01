package serverconfig

import (
	"context"
	"strings"
	"testing"

	"parametron/internal/pdm/gitstore"
)

func TestServerYAMLRepositoryDefaultsParseSerializeAndStrictValues(t *testing.T) {
	oldFile := "version: 1\ncompany:\n  name: Acme\n  time_zone: UTC\ndefaults:\n  project:\n    approvals: 1\n"
	parsed, _, err := parseServerYAML([]byte(oldFile))
	if err != nil {
		t.Fatalf("parse old file: %v", err)
	}
	repo := parsed.Defaults.Repository
	if repo.Visibility != DefaultRepositoryVisibility || repo.MainBranch != DefaultMainBranch ||
		repo.MaxFileMB.Value == nil || *repo.MaxFileMB.Value != DefaultMaxFileMB ||
		repo.DeleteMergedBranch == nil || *repo.DeleteMergedBranch != DefaultDeleteMergedBranch {
		t.Fatalf("old file repository defaults = %+v", repo)
	}

	full := "version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    visibility: private\n    main_branch: trunk\n    max_file_mb: none\n    delete_merged_branch: false\n"
	fullParsed, _, err := parseServerYAML([]byte(full))
	if err != nil {
		t.Fatalf("parse full repository defaults: %v", err)
	}
	repo = fullParsed.Defaults.Repository
	if repo.Visibility != "private" || repo.MainBranch != "trunk" || repo.MaxFileMB.Value != nil ||
		repo.DeleteMergedBranch == nil || *repo.DeleteMergedBranch {
		t.Fatalf("full repository defaults = %+v", repo)
	}
	serialized, err := serializeServerYAML(fullParsed, "")
	if err != nil {
		t.Fatalf("serialize repository defaults: %v", err)
	}
	text := string(serialized)
	for _, want := range []string{"repository:", "visibility: private", "main_branch: trunk", "max_file_mb: none", "delete_merged_branch: false"} {
		if !strings.Contains(text, want) {
			t.Fatalf("serialized missing %q: %s", want, text)
		}
	}
	reparsed, _, err := parseServerYAML(serialized)
	if err != nil || reparsed.Defaults.Repository.MainBranch != "trunk" || reparsed.Defaults.Repository.MaxFileMB.Value != nil {
		t.Fatalf("reparse repository defaults = %+v err=%v", reparsed.Defaults.Repository, err)
	}

	invalid := []string{
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    visibility: internal\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    visibility: public\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    visibility: \"\"\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    main_branch: bad branch\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    max_file_mb: 0\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    max_file_mb: 1.5\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    max_file_mb: null\n",
		"version: 1\ndefaults:\n  project:\n    approvals: 1\n  repository:\n    delete_merged_branch: nope\n",
	}
	for _, content := range invalid {
		if _, _, err := parseServerYAML([]byte(content)); err == nil {
			t.Fatalf("invalid repository default accepted: %q", content)
		}
	}
}

func TestInvalidServerYAMLIsRewrittenBySavingBuiltinValues(t *testing.T) {
	ctx := context.Background()
	dataDir := t.TempDir()
	writeRawSettingsCommit(t, ctx, dataDir, "version: 1\ncompany:\n  name: Acme\n  time_zone: Bad/Zone\ndefaults:\n  project:\n    approvals: 2\n", nil)

	manager, _ := captureLoad(t, ctx, dataDir)
	if manager.Settings().Company != nil || manager.Settings().Defaults.Project.Approvals != DefaultApprovals {
		t.Fatalf("invalid file must load builtins: %+v", manager.Settings())
	}
	result, err := manager.UpdateSettings(ctx, testActor(), nil, BuiltinSettings())
	if err != nil {
		t.Fatalf("UpdateSettings builtins after invalid file: %v", err)
	}
	if !result.Changed || result.Snapshot.Revision == nil {
		t.Fatalf("saving builtins over invalid file = %+v, want commit", result)
	}
	head, exists, err := gitstore.Head(ctx, RepoPath(dataDir), "main")
	if err != nil || !exists || head != *result.Snapshot.Revision {
		t.Fatalf("Head = %q exists=%v err=%v want %s", head, exists, err, *result.Snapshot.Revision)
	}
	content, err := gitstore.FileContentAtCommit(ctx, RepoPath(dataDir), head, SettingsFile)
	if err != nil {
		t.Fatalf("read rewritten server.yaml: %v", err)
	}
	if _, _, err := parseServerYAML(content); err != nil {
		t.Fatalf("rewritten server.yaml is still invalid: %v\n%s", err, content)
	}
	reloaded := Load(ctx, dataDir, discardLogger())
	if !settingsEqual(reloaded.Settings(), BuiltinSettings()) {
		t.Fatalf("reloaded settings = %+v, want builtins", reloaded.Settings())
	}
	same, err := reloaded.UpdateSettings(ctx, testActor(), result.Snapshot.Revision, BuiltinSettings())
	if err != nil || same.Changed {
		t.Fatalf("identical save after rewrite = %+v err=%v, want no-op", same, err)
	}
}
