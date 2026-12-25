package model

import "testing"

func TestValidateBranchName(t *testing.T) {
	valid := []string{"main", "feature/x", "release-1.0", "fix_123", "a/b/c", "UPPER"}
	for _, name := range valid {
		if err := ValidateBranchName(name); err != nil {
			t.Fatalf("ValidateBranchName(%q): unexpected error %v", name, err)
		}
	}
	invalid := []string{
		"", "-bad", "/leading", "trailing/", "a..b", "a//b", "feature/", "/",
		"HEAD", "@", "bad name", "bad~1", "bad^1", "bad:1", "bad?1", "bad*1",
		"bad[1", "bad\\1", "@{upstream}", ".hidden", "dir/.hidden", "foo.lock",
		"dir/foo.lock", "ends.", string(make([]byte, 256)),
	}
	for _, name := range invalid {
		if err := ValidateBranchName(name); Code(err) != "invalid_branch_name" {
			t.Fatalf("ValidateBranchName(%q) code = %q, want invalid_branch_name (err=%v)", name, Code(err), err)
		}
	}
}
