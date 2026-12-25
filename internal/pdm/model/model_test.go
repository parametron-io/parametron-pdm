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
