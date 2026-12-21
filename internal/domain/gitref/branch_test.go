// Package gitref_test verifies logical Git branch validation, host-path
// rejection, base-branch classification, and effective branch resolution.
package gitref_test

import (
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/domain/gitref"
)

func TestNormalizeBranch(t *testing.T) {
	t.Parallel()

	valid := []struct {
		in   string
		want string
	}{
		{"", ""},
		{"   ", ""},
		{"main", "main"},
		{"refs/heads/main", "main"},
		{"refs/heads/feat/branch-views", "feat/branch-views"},
		{"  feat/payments-v2  ", "feat/payments-v2"},
		{"fix/FLOWSK-78_edge-case", "fix/FLOWSK-78_edge-case"},
		{"release/2026.12", "release/2026.12"},
	}
	for _, tc := range valid {
		got, viol := gitref.NormalizeBranch(tc.in)
		if viol != nil {
			t.Fatalf("NormalizeBranch(%q) unexpected violation: %+v", tc.in, viol)
		}
		if got != tc.want {
			t.Fatalf("NormalizeBranch(%q) = %q, want %q", tc.in, got, tc.want)
		}
	}

	invalid := []string{
		"/Users/mind/repo",
		"~/github.com/org/repo",
		"file:///tmp/repo",
		`C:\repo\branch`,
		`C:/repo/branch`,
		"feat/../main",
		"feat//double",
		"feat/trailing/",
		".hidden",
		"feat/with space",
		"feat/with~tilde",
		"feat/with^caret",
		"feat/with:colon",
		"feat/with?query",
		"feat/with*glob",
		"feat/with[bracket",
		`feat\backslash`,
		"feat@{0}",
		"feat/name.lock",
		"feat/bad.",
		"feat/\x07bell",
		strings.Repeat("a", 256),
	}
	for _, in := range invalid {
		got, viol := gitref.NormalizeBranch(in)
		if viol == nil {
			t.Fatalf("NormalizeBranch(%q) expected violation, got %q", in, got)
		}
	}
}

func TestIsBaseBranchAndEffectiveFilter(t *testing.T) {
	t.Parallel()

	base := []string{"", "  ", "main", "MAIN", "master", "dev", "Develop", "HEAD", "detached", "refs/heads/main", "refs/heads/develop"}
	for _, b := range base {
		if !gitref.IsBaseBranch(b) {
			t.Fatalf("IsBaseBranch(%q) = false, want true", b)
		}
		if eff := gitref.EffectiveFilter(b); eff != "" {
			t.Fatalf("EffectiveFilter(%q) = %q, want empty", b, eff)
		}
	}

	features := []struct {
		in   string
		want string
	}{
		{"feat/branch-views", "feat/branch-views"},
		{"refs/heads/feat/payments", "feat/payments"},
		{"development", "development"},
		{"main-v2", "main-v2"},
		{"bugfix/login", "bugfix/login"},
	}
	for _, tc := range features {
		if gitref.IsBaseBranch(tc.in) {
			t.Fatalf("IsBaseBranch(%q) = true, want false", tc.in)
		}
		if eff := gitref.EffectiveFilter(tc.in); eff != tc.want {
			t.Fatalf("EffectiveFilter(%q) = %q, want %q", tc.in, eff, tc.want)
		}
	}
	if eff := gitref.EffectiveFilter("/Users/bad/path"); eff != "" {
		t.Fatalf("EffectiveFilter(host path) = %q, want empty", eff)
	}
}

func TestEffectiveTaskBranch(t *testing.T) {
	t.Parallel()

	if got := gitref.EffectiveTaskBranch("feat/override", "feat/goal"); got != "feat/override" {
		t.Fatalf("got %q, want feat/override", got)
	}
	if got := gitref.EffectiveTaskBranch("", "feat/goal"); got != "feat/goal" {
		t.Fatalf("got %q, want feat/goal", got)
	}
	if got := gitref.EffectiveTaskBranch("   ", "  feat/goal  "); got != "feat/goal" {
		t.Fatalf("got %q, want feat/goal", got)
	}
	if got := gitref.EffectiveTaskBranch("", ""); got != "" {
		t.Fatalf("got %q, want empty", got)
	}
}
