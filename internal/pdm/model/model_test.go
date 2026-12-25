package model

import (
	"strings"
	"testing"
)

func TestParseVisibilityDefaultsAndValidation(t *testing.T) {
	cases := []struct {
		input string
		want  Visibility
		ok    bool
	}{
		{"", VisibilityPrivate, true},
		{"private", VisibilityPrivate, true},
		{"internal", VisibilityInternal, true},
		{"public", VisibilityPublic, true},
		{"secret", "", false},
		{"Private", "", false},
	}
	for _, tc := range cases {
		got, err := ParseVisibility(tc.input)
		if tc.ok {
			if err != nil {
				t.Fatalf("ParseVisibility(%q): %v", tc.input, err)
			}
			if got != tc.want {
				t.Fatalf("ParseVisibility(%q) = %q, want %q", tc.input, got, tc.want)
			}
			continue
		}
		if err == nil {
			t.Fatalf("ParseVisibility(%q): expected error", tc.input)
		}
		if Code(err) != "invalid_visibility" {
			t.Fatalf("ParseVisibility(%q) code = %q, want invalid_visibility", tc.input, Code(err))
		}
	}
}

func TestValidateVisibilityCeilingMatrix(t *testing.T) {
	levels := []Visibility{VisibilityPrivate, VisibilityInternal, VisibilityPublic}
	for _, project := range levels {
		for _, repo := range levels {
			err := ValidateVisibilityCeiling(project, repo)
			projectRank := visibilityRank[project]
			repoRank := visibilityRank[repo]
			if repoRank > projectRank {
				if Code(err) != "visibility_exceeds_project" {
					t.Fatalf("project=%s repo=%s: code = %q, want visibility_exceeds_project", project, repo, Code(err))
				}
			} else if err != nil {
				t.Fatalf("project=%s repo=%s: unexpected error %v", project, repo, err)
			}
		}
	}
}

func TestValidateSlug(t *testing.T) {
	valid := []string{"a", "customer-a", "part-123", "a1-b2-c3"}
	for _, slug := range valid {
		if err := ValidateSlug(slug); err != nil {
			t.Fatalf("ValidateSlug(%q): unexpected error %v", slug, err)
		}
	}
	invalid := []string{"", "A", "Upper-Case", "-leading", "trailing-", "a_b", "a b", "a--b", "a/b"}
	for _, slug := range invalid {
		err := ValidateSlug(slug)
		if err == nil {
			t.Fatalf("ValidateSlug(%q): expected error", slug)
		}
		if Code(err) != "invalid_slug" {
			t.Fatalf("ValidateSlug(%q) code = %q, want invalid_slug", slug, Code(err))
		}
	}
	if err := ValidateSlug(strings.Repeat("a", maxSlugLength+1)); Code(err) != "invalid_slug" {
		t.Fatalf("expected over-length slug rejection")
	}
}

func TestValidateName(t *testing.T) {
	if err := ValidateName("Customer A"); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	for _, name := range []string{"", "   "} {
		if err := ValidateName(name); Code(err) != "invalid_name" {
			t.Fatalf("ValidateName(%q) code = %q, want invalid_name", name, Code(err))
		}
	}
}

func TestValidateRepoPath(t *testing.T) {
	valid := []string{"a.txt", "docs/a.txt", "a/b/c with space.md", "dir/a-b_c.dsl"}
	for _, path := range valid {
		if err := ValidateRepoPath(path); err != nil {
			t.Fatalf("ValidateRepoPath(%q): unexpected error %v", path, err)
		}
	}
	invalid := []string{
		"", "/abs.txt", "dir/", "a//b", "..", "../escape.txt", "a/../b",
		"a\\b.txt", "a\nb", "a\x00b", strings.Repeat("a", maxRepoPathLength+1),
	}
	for _, path := range invalid {
		err := ValidateRepoPath(path)
		if Code(err) != "invalid_path" {
			t.Fatalf("ValidateRepoPath(%q) code = %q (err=%v), want invalid_path", path, Code(err), err)
		}
	}
}

func TestValidateSHA256AndChangeAction(t *testing.T) {
	if err := ValidateSHA256(strings.Repeat("a", 64)); err != nil {
		t.Fatalf("valid sha256 rejected: %v", err)
	}
	for _, value := range []string{"", strings.Repeat("A", 64), strings.Repeat("a", 63), strings.Repeat("g", 64)} {
		if Code(ValidateSHA256(value)) != "invalid_sha256" {
			t.Fatalf("ValidateSHA256(%q) did not return invalid_sha256", value)
		}
	}
	for _, action := range []ChangeAction{ActionAdd, ActionModify, ActionDelete} {
		if err := ValidateChangeAction(action); err != nil {
			t.Fatalf("ValidateChangeAction(%q): %v", action, err)
		}
	}
	for _, action := range []ChangeAction{"", "remove", "update", "ADD"} {
		if Code(ValidateChangeAction(action)) != "invalid_change" {
			t.Fatalf("ValidateChangeAction(%q) did not return invalid_change", action)
		}
	}
}
