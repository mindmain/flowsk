// Package gitref provides pure, transport-agnostic validation, normalization,
// base-branch classification, and effective branch resolution helpers for
// logical Git branch names shared across Flowsk Goals, Tasks, Questions,
// CLI, MCP, Code Mode, and database adapters.
//
// Security & Zero Host-Path Invariant:
//   - Only logical Git branch names (for example, "feat/branch-views") are
//     accepted. Host filesystem paths, file:// URIs, Windows drive prefixes,
//     backslashes, and traversal sequences are strictly rejected.
package gitref

import (
	"strings"
	"unicode/utf8"

	"github.com/mindmain/flowsk/internal/domain/errs"
)

const (
	// MaxBranchLength caps normalized logical Git branch names in Unicode runes.
	MaxBranchLength = 255

	refsHeadsPrefix = "refs/heads/"
)

// NormalizeBranch trims whitespace, strips an optional leading "refs/heads/"
// prefix, and validates that raw is either empty (meaning unassigned/no branch)
// or a safe logical Git branch name with zero host filesystem path syntax.
func NormalizeBranch(raw string) (string, *errs.FieldViolation) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if strings.HasPrefix(trimmed, refsHeadsPrefix) {
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, refsHeadsPrefix))
	}
	if trimmed == "" {
		return "", nil
	}

	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "file://") || strings.HasPrefix(trimmed, "/") || strings.HasPrefix(trimmed, "~/") {
		return "", &errs.FieldViolation{
			Field:       "git_branch",
			Description: "git_branch must be a logical branch name, not a host filesystem path or file URI",
		}
	}
	if len(trimmed) >= 2 && ((trimmed[0] >= 'A' && trimmed[0] <= 'Z') || (trimmed[0] >= 'a' && trimmed[0] <= 'z')) && trimmed[1] == ':' {
		return "", &errs.FieldViolation{
			Field:       "git_branch",
			Description: "git_branch must not contain a Windows drive prefix",
		}
	}
	if utf8.RuneCountInString(trimmed) > MaxBranchLength {
		return "", &errs.FieldViolation{
			Field:       "git_branch",
			Description: "git_branch must not exceed 255 characters",
		}
	}

	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f || r == ' ' || r == '\t' || r == '\n' || r == '\r' {
			return "", &errs.FieldViolation{
				Field:       "git_branch",
				Description: "git_branch must not contain control characters or whitespace",
			}
		}
		switch r {
		case '~', '^', ':', '?', '*', '[', '\\':
			return "", &errs.FieldViolation{
				Field:       "git_branch",
				Description: "git_branch contains invalid Git ref character",
			}
		}
	}

	if strings.HasPrefix(trimmed, ".") ||
		strings.HasPrefix(trimmed, "/") ||
		strings.HasSuffix(trimmed, "/") ||
		strings.HasSuffix(trimmed, ".") ||
		strings.Contains(trimmed, "..") ||
		strings.Contains(trimmed, "//") ||
		strings.Contains(trimmed, "@{") ||
		strings.HasSuffix(lower, ".lock") {
		return "", &errs.FieldViolation{
			Field:       "git_branch",
			Description: "git_branch is not a valid logical Git branch name",
		}
	}

	return trimmed, nil
}

// IsBaseBranch reports whether branch represents an empty, detached, or
// shared base/integration branch ("main", "master", "dev", "develop", "HEAD",
// "detached") on which Flowsk displays all project items by default rather than
// applying strict feature-branch isolation.
func IsBaseBranch(branch string) bool {
	trimmed := strings.TrimSpace(branch)
	if strings.HasPrefix(trimmed, refsHeadsPrefix) {
		trimmed = strings.TrimSpace(strings.TrimPrefix(trimmed, refsHeadsPrefix))
	}
	switch strings.ToLower(trimmed) {
	case "", "main", "master", "dev", "develop", "head", "detached":
		return true
	default:
		return false
	}
}

// EffectiveFilter normalizes branch and returns "" when branch is invalid or a
// base branch (main, master, dev, develop, HEAD, detached, empty), meaning no
// feature-branch isolation filter should be applied by default.
func EffectiveFilter(branch string) string {
	norm, violation := NormalizeBranch(branch)
	if violation != nil || IsBaseBranch(norm) {
		return ""
	}
	return norm
}

// EffectiveTaskBranch resolves the effective logical branch for a task,
// preferring an explicit task-level branch and otherwise inheriting the linked
// objective's branch (empty string when both are unassigned).
func EffectiveTaskBranch(taskBranch, objectiveBranch string) string {
	if tb := strings.TrimSpace(taskBranch); tb != "" {
		return tb
	}
	return strings.TrimSpace(objectiveBranch)
}
