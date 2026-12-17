// File status_map.go implements deterministic bidirectional status translation between
// external tracker workflow labels/categories and canonical Flowsk task statuses.

package tracker

import (
	"slices"
	"strings"

	"github.com/mindmain/flowsk/internal/domain/task"
)

// ParseTaskStatus normalizes user-configured or mapped status labels into canonical `task.Status` values.
func ParseTaskStatus(raw string) (task.Status, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "backlog":
		return task.StatusBacklog, true
	case "ready", "to do", "todo", "open":
		return task.StatusReady, true
	case "in_progress", "in progress", "doing", "active":
		return task.StatusInProgress, true
	case "in_review", "in review", "review", "qa", "testing":
		return task.StatusInReview, true
	case "blocked":
		return task.StatusBlocked, true
	case "done", "complete", "completed", "closed":
		return task.StatusDone, true
	case "cancelled", "canceled", "won't do":
		return task.StatusCancelled, true
	case "archived":
		return task.StatusArchived, true
	default:
		return "", false
	}
}

// ResolvePullStatus resolves an upstream external status label and category into a canonical
// Flowsk workflow `task.Status`. Explicit `mapping.PullMap` entries take precedence (case-insensitive),
// followed by standard status name heuristics and provider status category defaults (`open`, `custom`, `closed`).
func ResolvePullStatus(mapping StatusMapping, upstreamName, upstreamType string) task.Status {
	trimmedName := strings.TrimSpace(upstreamName)
	lowerName := strings.ToLower(trimmedName)

	if len(mapping.PullMap) > 0 {
		if direct, ok := mapping.PullMap[trimmedName]; ok {
			if st, valid := ParseTaskStatus(direct); valid {
				return st
			}
		}
		keys := make([]string, 0, len(mapping.PullMap))
		for k := range mapping.PullMap {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if strings.EqualFold(strings.TrimSpace(k), trimmedName) {
				if st, valid := ParseTaskStatus(mapping.PullMap[k]); valid {
					return st
				}
			}
		}
	}

	if lowerName != "" {
		if st, ok := ParseTaskStatus(lowerName); ok {
			return st
		}
	}

	switch strings.ToLower(strings.TrimSpace(upstreamType)) {
	case "closed", "done":
		return task.StatusDone
	case "open":
		return task.StatusReady
	case "custom":
		return task.StatusInProgress
	default:
		return task.StatusReady
	}
}

// ResolvePushStatus resolves a Flowsk canonical `localStatus` into the corresponding upstream
// list status name when pushing 2-way transitions to an external tracker. Returns "" if no safe
// or unambiguous mapping exists on the target list.
func ResolvePushStatus(mapping StatusMapping, listStatuses []ExternalStatusOption, localStatus task.Status) string {
	canonicalMatch := func(candidate string) (string, bool) {
		trimmed := strings.TrimSpace(candidate)
		if trimmed == "" {
			return "", false
		}
		if len(listStatuses) == 0 {
			return trimmed, true
		}
		for _, opt := range listStatuses {
			if strings.EqualFold(strings.TrimSpace(opt.Name), trimmed) {
				return opt.Name, true
			}
		}
		return "", false
	}

	// 1. Explicit PushMap override (exact key, then case-insensitive key).
	if len(mapping.PushMap) > 0 {
		key := string(localStatus)
		if target, ok := mapping.PushMap[key]; ok {
			if resolved, matched := canonicalMatch(target); matched {
				return resolved
			}
		}
		keys := make([]string, 0, len(mapping.PushMap))
		for k := range mapping.PushMap {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if strings.EqualFold(strings.TrimSpace(k), key) {
				if resolved, matched := canonicalMatch(mapping.PushMap[k]); matched {
					return resolved
				}
			}
		}
	}

	// 2. Deterministic inverse lookup from PullMap if a distinct upstream key maps to localStatus.
	if len(mapping.PullMap) > 0 {
		var keys []string
		for k := range mapping.PullMap {
			keys = append(keys, k)
		}
		slices.Sort(keys)
		for _, k := range keys {
			if mapped, ok := ParseTaskStatus(mapping.PullMap[k]); ok && mapped == localStatus {
				if resolved, matched := canonicalMatch(k); matched {
					return resolved
				}
			}
		}
	}

	// 3. Heuristic name match against the ClickUp list's actual status options.
	var candidates []string
	switch localStatus {
	case task.StatusBacklog:
		candidates = []string{"backlog", "to do", "todo", "open"}
	case task.StatusReady:
		candidates = []string{"to do", "todo", "ready", "open"}
	case task.StatusInProgress:
		candidates = []string{"in progress", "in_progress", "doing", "active"}
	case task.StatusInReview:
		candidates = []string{"in review", "in_review", "review", "qa", "testing"}
	case task.StatusBlocked:
		candidates = []string{"blocked"}
	case task.StatusDone:
		candidates = []string{"complete", "completed", "done", "closed"}
	case task.StatusCancelled:
		candidates = []string{"cancelled", "canceled", "won't do"}
	}
	for _, cand := range candidates {
		if resolved, matched := canonicalMatch(cand); matched {
			return resolved
		}
	}

	// 4. Category fallback only where ClickUp list status types are unambiguous.
	if len(listStatuses) > 0 {
		switch localStatus {
		case task.StatusBacklog, task.StatusReady:
			for _, opt := range listStatuses {
				if strings.EqualFold(opt.Type, "open") {
					return opt.Name
				}
			}
		case task.StatusDone:
			for _, opt := range listStatuses {
				if strings.EqualFold(opt.Type, "closed") || strings.EqualFold(opt.Type, "done") {
					return opt.Name
				}
			}
		case task.StatusInProgress:
			for _, opt := range listStatuses {
				if strings.EqualFold(opt.Type, "custom") && !strings.Contains(strings.ToLower(opt.Name), "review") && !strings.Contains(strings.ToLower(opt.Name), "block") {
					return opt.Name
				}
			}
		}
	}

	return ""
}
