package policy

import (
	"bytes"
	"testing"
)

func TestDefaultTemplateFilesWithApprovals(t *testing.T) {
	base, err := DefaultTemplateFiles()
	if err != nil {
		t.Fatalf("DefaultTemplateFiles: %v", err)
	}
	withOne, err := DefaultTemplateFilesWithApprovals(1)
	if err != nil {
		t.Fatalf("DefaultTemplateFilesWithApprovals(1): %v", err)
	}
	if len(base) != len(withOne) {
		t.Fatalf("template file count differs: %d vs %d", len(base), len(withOne))
	}
	for path, data := range base {
		if !bytes.Equal(data, withOne[path]) {
			t.Fatalf("approvals 1 changed template file %s", path)
		}
	}
	for _, approvals := range []int{0, 2, 3} {
		files, err := DefaultTemplateFilesWithApprovals(approvals)
		if err != nil {
			t.Fatalf("DefaultTemplateFilesWithApprovals(%d): %v", approvals, err)
		}
		compiled, result := Compile(files)
		if !result.Valid {
			t.Fatalf("approvals %d diagnostics = %+v", approvals, result.Diagnostics)
		}
		if compiled.Workflows.Approval == nil || compiled.Workflows.Approval.Needed == nil || *compiled.Workflows.Approval.Needed != approvals {
			t.Fatalf("approvals %d compiled approval = %+v", approvals, compiled.Workflows.Approval)
		}
		if !bytes.Contains(files["workflows/repo-lifecycle.yaml"], []byte("  needed: "+string(rune('0'+approvals))+"\n")) {
			t.Fatalf("approvals %d template missing needed line", approvals)
		}
		for path, data := range files {
			if path != "workflows/repo-lifecycle.yaml" && !bytes.Equal(data, base[path]) {
				t.Fatalf("approvals %d changed unrelated file %s", approvals, path)
			}
		}
	}
	filesFalse, err := DefaultTemplateFilesWithApprovalSettings(1, false)
	if err != nil {
		t.Fatalf("DefaultTemplateFilesWithApprovalSettings(1,false): %v", err)
	}
	compiledFalse, resultFalse := Compile(filesFalse)
	if !resultFalse.Valid || compiledFalse.Workflows.Approval == nil ||
		compiledFalse.Workflows.Approval.AskAgain == nil || *compiledFalse.Workflows.Approval.AskAgain {
		t.Fatalf("ask_again false compiled approval = %+v diagnostics=%+v", compiledFalse.Workflows.Approval, resultFalse.Diagnostics)
	}
	if !bytes.Contains(filesFalse["workflows/repo-lifecycle.yaml"], []byte("  ask_again: false\n")) {
		t.Fatal("ask_again false template missing false line")
	}
	for _, invalid := range []int{-1, 4} {
		if _, err := DefaultTemplateFilesWithApprovals(invalid); err == nil {
			t.Fatalf("expected error for approvals %d", invalid)
		}
	}
}
