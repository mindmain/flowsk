// Package language implements Flowsk's GitHub/Linear-style structured search
// parser (`ParseSearchQuery`), the Cloudflare Code Mode JavaScript SDK method
// catalog (`CodeModeSDKCatalog` / `SearchCodeModeSDK`), and the self-describing
// Code Mode TypeScript `.d.ts` specification & runnable ES6 examples (`GuideProvider`).
package language

import (
	"context"
	"fmt"
	"strings"

	flowsk_language_pb "github.com/mindmain/flowsk/gen/go/flowsk/language/v1"
)

// Example represents a curated, copy-pasteable Cloudflare Code Mode ES6
// JavaScript workflow snippet exposed to AI agents via MCP resources/tools and
// ConnectRPC discovery endpoints.
type Example struct {
	// Slug is the stable identifier of the example (for example, "sync-external-and-claim").
	Slug string

	// Category groups related Code Mode recipes (for example, "planning", "claiming", "sync").
	Category string

	// Title summarizes the agent workflow demonstrated.
	Title string

	// Description explains when an autonomous agent should use this pattern.
	Description string

	// Script contains a valid, runnable ES6 JavaScript snippet targeting `flowsk.*`.
	Script string
}

// ToProto converts an Example into its ConnectRPC `flowsk.language.v1.LanguageExample` wire message.
func (e Example) ToProto() *flowsk_language_pb.LanguageExample {
	cat := e.Category
	if cat == "" {
		cat = "codemode"
	}
	return &flowsk_language_pb.LanguageExample{
		Slug:        e.Slug,
		Title:       e.Title,
		Category:    cat,
		Description: e.Description,
		Script:      e.Script,
	}
}

// GuideProvider serves self-documenting Cloudflare Code Mode TypeScript `.d.ts`
// SDK specifications, search qualifiers, and runnable ES6 JavaScript examples to
// MCP clients, ConnectRPC callers, and LLM harnesses.
type GuideProvider interface {
	// MarkdownSpec returns the authoritative English Markdown specification of the
	// Flowsk Code Mode JavaScript SDK (`flowsk.*`) and search query qualifiers.
	MarkdownSpec(ctx context.Context) (string, error)

	// Examples returns defensive copies of canonical JavaScript Code Mode examples.
	Examples(ctx context.Context) ([]Example, error)
}

// StaticGuideProvider implements GuideProvider using the compiled-in
// DefaultLanguageGuideMarkdown specification and canonical examples so agents can
// always retrieve the Code Mode SDK manual offline with zero database or network I/O.
type StaticGuideProvider struct{}

// Compile-time check ensuring *StaticGuideProvider satisfies GuideProvider.
var _ GuideProvider = (*StaticGuideProvider)(nil)

// NewGuideProvider returns an immutable StaticGuideProvider backed by DefaultLanguageGuideMarkdown.
func NewGuideProvider() *StaticGuideProvider {
	return &StaticGuideProvider{}
}

// MarkdownSpec returns DefaultLanguageGuideMarkdown after checking context cancellation.
func (g *StaticGuideProvider) MarkdownSpec(ctx context.Context) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("language.GuideProvider.MarkdownSpec: %w", err)
	}
	return DefaultLanguageGuideMarkdown, nil
}

// SectionMarkdown returns the requested section ("overview", "syntax", "verbs",
// "filters", or "examples", or the full guide when section is empty/"all") from
// DefaultLanguageGuideMarkdown after checking context cancellation.
func (g *StaticGuideProvider) SectionMarkdown(ctx context.Context, section string) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("language.GuideProvider.SectionMarkdown: %w", err)
	}
	extracted := ExtractGuideSection(DefaultLanguageGuideMarkdown, section)
	if extracted == "" {
		return DefaultLanguageGuideMarkdown, nil
	}
	return extracted, nil
}

// ExtractGuideSection extracts a logical Markdown section ("overview", "syntax",
// "verbs", "filters", or "examples") from a Flowsk language guide Markdown document.
// When section is empty, "all", or "full", markdown is returned unchanged; when no
// section matches, an empty string is returned.
func ExtractGuideSection(markdown, section string) string {
	sec := strings.ToLower(strings.TrimSpace(section))
	if sec == "" || sec == "all" || sec == "full" {
		return markdown
	}

	type mdBlock struct {
		heading string
		content string
	}

	lines := strings.Split(markdown, "\n")
	var preambleLines []string
	var blocks []mdBlock
	curIdx := -1

	cleanLines := func(raw []string) string {
		start := 0
		for start < len(raw) && strings.TrimSpace(raw[start]) == "" {
			start++
		}
		end := len(raw)
		for end > start {
			t := strings.TrimSpace(raw[end-1])
			if t == "" || t == "---" {
				end--
				continue
			}
			break
		}
		if start >= end {
			return ""
		}
		return strings.Join(raw[start:end], "\n") + "\n"
	}

	var curLines []string
	for _, line := range lines {
		if strings.HasPrefix(line, "## ") {
			if curIdx >= 0 {
				blocks[curIdx].content = cleanLines(curLines)
			}
			blocks = append(blocks, mdBlock{
				heading: strings.ToLower(strings.TrimSpace(strings.TrimPrefix(line, "## "))),
			})
			curIdx = len(blocks) - 1
			curLines = []string{line}
			continue
		}
		if curIdx < 0 {
			preambleLines = append(preambleLines, line)
		} else {
			curLines = append(curLines, line)
		}
	}
	if curIdx >= 0 {
		blocks[curIdx].content = cleanLines(curLines)
	}
	preamble := cleanLines(preambleLines)

	var matchKeywords []string
	includePreamble := false
	switch sec {
	case "overview", "intro", "introduction", "guarantees":
		includePreamble = true
		matchKeywords = []string{"overview", "core guarantees", "introduction"}
	case "filters", "filter", "search", "qualifiers":
		matchKeywords = []string{"search qualifiers", "filters", "qualifiers"}
	case "syntax", "typescript", "declaration", "spec", "grammar":
		matchKeywords = []string{"syntax", "typescript declaration", "javascript sdk"}
	case "verbs", "sdk", "methods", "actions", "operations", "api":
		matchKeywords = []string{"verbs", "sdk", "methods", "typescript declaration"}
	case "examples", "example", "recipes", "cookbook":
		matchKeywords = []string{"examples", "recipes"}
	default:
		matchKeywords = []string{sec}
	}

	var matched []string
	if includePreamble && preamble != "" {
		matched = append(matched, strings.TrimSuffix(preamble, "\n"))
	}
	for _, b := range blocks {
		for _, kw := range matchKeywords {
			if strings.Contains(b.heading, kw) {
				if b.content != "" {
					matched = append(matched, strings.TrimSuffix(b.content, "\n"))
				}
				break
			}
		}
	}
	if len(matched) == 0 {
		return ""
	}
	return strings.Join(matched, "\n\n") + "\n"
}

// Examples returns defensive copies of built-in canonical Code Mode JavaScript examples.
func (g *StaticGuideProvider) Examples(ctx context.Context) ([]Example, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("language.GuideProvider.Examples: %w", err)
	}
	out := make([]Example, len(defaultExamples))
	copy(out, defaultExamples)
	return out, nil
}

// DefaultLanguageGuideMarkdown is the token-compact English Cloudflare Code Mode
// Reference Manual teaching LLM agents and developers how to filter entities with
// `flowsk_search` and execute multi-step ACID JavaScript workflows in `flowsk_execute`.
const DefaultLanguageGuideMarkdown = "# Flowsk Cloudflare Code Mode — JavaScript SDK & Search Reference\n\n" +
	"Flowsk implements **Cloudflare Code Mode**: instead of making dozens of sequential CRUD tool calls, filter tasks/goals/SDK signatures with `flowsk_search` (`flowsk search`) and run standard **ES6 JavaScript** against the global `flowsk` SDK inside `flowsk_execute` (`flowsk code -e '...'`).\n\n" +
	"## Core Guarantees\n" +
	"1. **Single-Transaction ACID Atomicity**: Every read and write in a JavaScript snippet runs inside **one outer database transaction** with atomic audit logging. Any runtime exception or domain validation failure rolls back the entire script cleanly, and `dry_run: true` simulates execution without committing changes.\n" +
	"2. **Hermetic Pure-Go Sandbox (`dop251/goja`)**: Zero filesystem, network, environment variable, or OS process access, with preemptive watchdog timeout cancellation.\n" +
	"3. **Zero Host Paths**: Projects are referenced exclusively by key (`CORE`), slug (`core-platform`), or UUID — never pass local filesystem paths.\n" +
	"4. **External Tracker Sync (`externalId`)**: Link ClickUp, Linear, Jira, or GitHub tickets deterministically per project via `flowsk.tasks.upsertExternal`, `flowsk.tasks.getByExternal`, and `ext:<id>` search filters.\n\n" +
	"---\n\n" +
	"## 1. Search Qualifiers (`flowsk_search` / `flowsk search`)\n" +
	"- **State filters**: `state:done`, `state:in_progress`, `state:todo`, `state:review`, `state:blocked`, `state:archived`, `status:open|submitted|answered|dismissed`, `is:open`, `is:submitted`, `is:done`, `is:claimed`, `is:unclaimed`, `is:blocked`, `is:archived`, `is:md`, `is:unbranched`\n" +
	"- **Metadata**: `#tag` / `label:rpc`, `@actor` / `assignee:claude`, `obj:v1`, `parent:FLW-1`, `task:FLW-1`, `ext:CU-869abc`, `branch:<name>` / `branch:all` / `branch:*` / `branch:none`, `prio:urgent|high|medium|low`\n" +
	"- **Entity scope**: `type:questions` (`scope=\"questions\"` checks open, submitted & answered clarification questions via FTS5/GIN), `type:tasks`, `type:goals`, `type:sdk`\n" +
	"- **Branch Isolation**: On feature branches (non-base branches; base branches are `main`, `master`, `dev`, `develop`), reads default to strict branch isolation and writes auto-tag `gitBranch` unless overridden with `branch: null` or `allBranches: true` (`branch:all`). Question deduplication always searches project-wide.\n\n" +
	"---\n\n" +
	"## 2. JavaScript SDK Syntax & Verbs (`flowsk_execute` / `flowsk code`)\n\n" +
	"```ts\n" +
	`declare const flowsk: {
  branch(): string;
  search(query: string): { tasks: Task[]; goals: Goal[]; questions?: Question[] };
  board(opts?: { includeCompleted?: boolean; objective?: string; project?: string; branch?: string; allBranches?: boolean }): Board;
  projects: {
    list(): Project[];
    get(slugOrKey?: string): Project;
    create(in: { key?: string; name: string; slug?: string; description?: string }): Project;
    bind(parentKey: string, childKey: string, scopeSubpath?: string): ProjectBinding;
    unbind(parentKey: string, childKey: string): { parentKey: string; childKey: string; removed: boolean };
    bindings(): ProjectBinding[];
    getDoc(slugOrKey?: string): { id: string; key: string; slug: string; markdown: string; hasMarkdownDoc: boolean };
    setDoc(markdown: string): Project;
    setDoc(slugOrKey: string, markdown: string): Project;
    deleteDoc(slugOrKey?: string): Project;
    bundle(slugOrKeyOrOpts?: string | { project?: string; includeDone?: boolean; includeProjectDoc?: boolean; includeComments?: boolean; includeQuestions?: boolean }, opts?: { includeDone?: boolean; includeProjectDoc?: boolean; includeComments?: boolean; includeQuestions?: boolean }): ProjectBundle;
  };
  goals: { // alias: flowsk.objectives
    list(filter?: string | { status?: string; kind?: string; branch?: string; allBranches?: boolean }): Goal[];
    get(slugOrId: string, opts?: { project?: string }): Goal;
    bundle(slugOrId: string, opts?: { project?: string; includeDone?: boolean; includeProjectDoc?: boolean; includeComments?: boolean; includeQuestions?: boolean }): GoalBundle;
    getDoc(slugOrId: string, opts?: { project?: string; includeDone?: boolean; includeProjectDoc?: boolean; includeComments?: boolean; includeQuestions?: boolean }): GoalBundle;
    create(in: {
      title: string;
      project?: string;
      kind?: "goal" | "milestone" | "cycle";
      status?: "planned" | "active" | "at_risk";
      slug?: string;
      summary?: string;
      branch?: string | null;
      priority?: 0 | 1 | 2 | 3 | 4 | "none" | "urgent" | "high" | "medium" | "low";
      targetDate?: string; // YYYY-MM-DD or RFC3339
      successCriteria?: string[];
    }): Goal;
    update(slugOrId: string, patch: {
      title?: string;
      kind?: "goal" | "milestone" | "cycle";
      status?: "planned" | "active" | "at_risk" | "achieved" | "dropped";
      summary?: string;
      branch?: string | null;
      priority?: number | string;
      targetDate?: string | null; // "" or null clears targetDate
      successCriteria?: string[];
    }): Goal;
    close(slugOrId: string, note?: string): Goal;
    markPlanCompleted(slugOrId: string, note?: string | { note?: string; project?: string }): Goal; // alias: completePlan
  };
  tasks: {
    list(filter?: string | { state?: string; tag?: string; objective?: string; externalId?: string; actor?: string; blocked?: boolean; branch?: string; allBranches?: boolean; limit?: number }): Task[];
    search(query: string): Task[];
    ready(limitOrOpts?: number | { limit?: number; branch?: string; allBranches?: boolean }): Task[];
    next(opts?: { claim?: boolean; ttlSeconds?: number; branch?: string; allBranches?: boolean }): TaskDetail | null;
    get(keyOrId: string): TaskDetail;
    getByExternal(externalId: string, project?: string): TaskDetail | null;
    create(in: {
      title: string;
      project?: string;
      externalId?: string;
      externalProvider?: string;
      externalUrl?: string;
      externalStatus?: string;
      kind?: "epic" | "feature" | "bug" | "chore" | "research";
      description?: string;
      markdown?: string; // Extended .md specification saved in ~/.flowsk/tasks/
      branch?: string | null;
      priority?: number | "urgent" | "high" | "medium" | "low";
      state?: string;
      objective?: string;
      parent?: string;
      tags?: string[];
      dependsOn?: string[];
      acceptance?: string | string[];
    }): TaskDetail;
    upsertExternal(in: {
      externalId: string;
      externalProvider?: string;
      externalUrl?: string;
      externalStatus?: string;
      acknowledgeExternalDrift?: boolean;
      project?: string;
      kind?: "epic" | "feature" | "bug" | "chore" | "research";
      title: string;
      description?: string;
      markdown?: string;
      branch?: string | null;
      priority?: number | "urgent" | "high" | "medium" | "low";
      state?: string;
      objective?: string;
      parent?: string;
      tags?: string[];
      dependsOn?: string[];
      acceptance?: string | string[];
    }): TaskDetail;
    update(keyOrId: string, patch: { title?: string; kind?: string; externalId?: string; externalProvider?: string; externalUrl?: string; externalStatus?: string; acknowledgeExternalDrift?: boolean; description?: string; markdown?: string; branch?: string | null; objective?: string; parent?: string; priority?: number | string; tags?: string[]; acceptance?: string | string[] }): TaskDetail;
    claim(keyOrId: string, ttlSeconds?: number): TaskDetail;
    release(keyOrId: string, opts?: { state?: string; note?: string }): TaskDetail;
    move(keyOrId: string, state: string, note?: string): TaskDetail;
    done(keyOrId: string, note?: string): TaskDetail;
    block(keyOrId: string, reasonOrOpts: string | { by?: string[]; reason?: string }, by?: string[]): TaskDetail;
    unblock(keyOrId: string, clearedBy?: string[]): TaskDetail;
    comment(keyOrId: string, body: string, kind?: "note" | "progress" | "decision" | "handoff" | "blocker"): Comment;
    getDoc(keyOrId: string): { id: string; key: string; markdown: string; hasMarkdownDoc: boolean };
    setDoc(keyOrId: string, markdown: string): TaskDetail;
    deleteDoc(keyOrId: string): TaskDetail;
  };
  questions: {
    ask(in: {
      title: string;
      context?: string; // Keep ultra-compact (0-4 factual bullets, NO prose preambles)
      mode?: "text" | "single_select" | "multi_select";
      options?: Array<string | { id?: string; label: string; description?: string; recommended?: boolean }>;
      allowCustom?: boolean; // default true
      priority?: 0 | 1 | 2 | 3 | 4 | "none" | "urgent" | "high" | "medium" | "low";
      project?: string;
      objective?: string;
      task?: string;
      tasks?: string[]; // Attach multiple tasks to one shared question
      branch?: string | null;
      force?: boolean; // Bypass soft duplicate check only when truly distinct
    }): Question;
    create(in: {
      title: string;
      context?: string;
      mode?: "text" | "single_select" | "multi_select";
      options?: Array<string | { id?: string; label: string; description?: string; recommended?: boolean }>;
      allowCustom?: boolean;
      priority?: 0 | 1 | 2 | 3 | 4 | "none" | "urgent" | "high" | "medium" | "low";
      project?: string;
      objective?: string;
      task?: string;
      tasks?: string[];
      branch?: string | null;
      force?: boolean;
    }): Question;
    search(query: string, opts?: {
      project?: string;
      objective?: string;
      task?: string;
      status?: "open" | "submitted" | "answered" | "dismissed";
      branch?: string;
      allBranches?: boolean;
      limit?: number;
    }): Question[];
    get(idOrKey: string): Question;
    list(filter?: {
      project?: string;
      objective?: string;
      task?: string;
      status?: "open" | "submitted" | "answered" | "dismissed";
      branch?: string;
      allBranches?: boolean;
      query?: string;
      limit?: number;
    }): Question[];
    update(idOrKey: string, patch: {
      title?: string;
      context?: string;
      priority?: number | string;
      objective?: string | null; // "" or null clears objective link
      task?: string | null; // "" or null clears task link(s)
      tasks?: string[];
      addTasks?: string[];
      removeTasks?: string[];
      branch?: string | null; // "" or null clears branch
      mode?: "text" | "single_select" | "multi_select";
      options?: Array<string | { id?: string; label: string; description?: string; recommended?: boolean }>;
      allowCustom?: boolean;
    }): Question;
    linkTask(idOrKey: string, taskOrTasks: string | string[]): Question;
    unlinkTask(idOrKey: string, taskOrTasks: string | string[]): Question;
    answer(idOrKey: string, answer: string | { selected?: string | string[]; selectedOptionIds?: string[]; answer?: string; note?: string }): Question;
    submit(idOrKey: string, note?: string): Question;
    reopen(idOrKey: string, note?: string): Question;
    dismiss(idOrKey: string, reason?: string): Question;
    delete(idOrKey: string): { id: string; key: string; identifier: string; deleted: boolean };
  };
  integrations: {
    status(opts?: { provider?: "clickup"; project?: string }): { provider: string; connection: TrackerConnection | null; bindings: TrackerProjectBinding[] };
    sync(opts?: { provider?: "clickup"; project?: string; bindingId?: string; dryRun?: boolean }): { provider: string; summary: TrackerSyncRunSummary; bindings: TrackerSyncRunSummary[] };
  };
  webhooks: { // zero outbound HTTP egress (no test/rotateToken in sandbox); config() & create() return visible project signingToken
    events(): WebhookEventDescriptor[];
    config(opts?: string | { project?: string }): { projectId: string; workspaceId: string; signingToken: string; createdAt: string; updatedAt: string };
    list(opts?: string | { project?: string }): ProjectWebhook[];
    get(webhookId: string): ProjectWebhook;
    create(in: { project?: string; name?: string; targetUrl?: string; url?: string; events: string[]; enabled?: boolean }): ProjectWebhook & { signingToken: string };
    update(webhookId: string, patch: { name?: string; targetUrl?: string; url?: string; events?: string[]; enabled?: boolean }): ProjectWebhook;
    delete(webhookId: string): { id: string; deleted: boolean };
    deliveries(opts?: { project?: string; webhookId?: string; limit?: number }): WebhookDelivery[];
  };
  snapshots: {
    create(label?: string): Snapshot;
    list(): Snapshot[];
    verify(snapshotId: string): SnapshotVerification;
    restore(snapshotId: string): SnapshotRestore;
    prune(keepLatest?: number): { kept: number; removed: number; dryRun: boolean };
  };
};
// Task & TaskDetail expose gitBranch, externalId, externalProvider, externalUrl, externalStatus, externalUpdatedAt, lastSyncedAt, externalUpstreamDrifted, markdown (when hasMarkdownDoc is true), questions (linked non-dismissed Question[] on TaskDetail), and lastSignalAt.
// TrackerConnection returns redacted metadata only (hasApiToken, apiTokenHint) and NEVER exposes raw API tokens; outer dry_run: true forces flowsk.integrations.sync({ dryRun: true }). TrackerProjectBinding exposes scopeKind ("list" | "folder") and autoArchiveUpstream; TrackerSyncRunSummary exposes archived.
// Goal exposes gitBranch; Question exposes gitBranch alongside id, key, identifier, sequenceNumber, project, projectId, objective, objectiveId, task, taskId, tasks, taskIds, title, context, status ("open" | "submitted" | "answered" | "dismissed"), priority (0..4), mode ("text" | "single_select" | "multi_select"), options, allowCustom, selectedOptionIds, answer, submittedAt, submittedNote, externalProvider, externalTaskId, externalCommentId, externalCommentUrl, externalReplies (read-only synced thread replies: {id, authorId, authorName, body, createdAt, isSelf}[]), externalLastSyncedAt, askedByActorId, answeredByActorId, answeredAt, createdAt, updatedAt.
// Snapshot exposes id, filename, sizeBytes, checksumSha256, createdAt (zero host filesystem paths).` + "\n```\n\n---\n\n## 3. Multi-Step Atomic JavaScript Recipes & Examples\n\n### Plan a Goal with Self-Contained Task `.md` Specifications (`flowsk-plan`)\n```js\nconst goal = flowsk.goals.create({\n  title: \"Ship Storage & MCP v1\",\n  slug: \"storage-mcp-v1\",\n  priority: \"urgent\",\n  targetDate: \"2026-12-31\",\n  successCriteria: [\"Zero lock contention under -race\", \"Cross-tenant isolation verified\"]\n});\nconst t1 = flowsk.tasks.create({\n  title: \"Implement SQLite WAL pool & Goose runner\",\n  objective: goal.slug,\n  priority: \"urgent\",\n  tags: [\"db\", \"golang\"],\n  markdown: \"# SQLite WAL & Goose\\n\\n## Target Files & Symbols\\n- `internal/adapter/db/sqlite/adapter.go`\\n\\n## Verification\\n- `go test -race ./internal/adapter/db/sqlite/...`\"\n});\nconst t2 = flowsk.tasks.create({\n  title: \"Add cross-tenant isolation integration tests\",\n  objective: goal.slug,\n  priority: \"high\",\n  dependsOn: [t1.key],\n  markdown: \"# Cross-Tenant Isolation Tests\\n\\n## Target Files & Symbols\\n- `internal/adapter/db/sqlite/adapter_test.go`\\n\\n## Verification\\n- `go test -race ./internal/adapter/db/...`\"\n});\nreturn flowsk.goals.bundle(goal.slug).markdown;\n```\n\n### Validate Goal Blueprint, Claim Ready Task & Complete (`flowsk-dev`)\n```js\n// 1. Download composed Goal blueprint (charter + criteria + DAG + all task .md specs) before coding:\nconst blueprint = flowsk.goals.bundle(\"storage-mcp-v1\");\n// 2. Claim ready task (returns TaskDetail with inline `markdown`):\nconst active = flowsk.tasks.claim(\"FLW-1\", 1800);\nreturn { blueprintMarkdown: blueprint.markdown, taskSpec: active.markdown };\n```\n\n### Search-Before-Ask, Link & Structured Option Questions (`flowsk.questions.*`)\n```js\n// 1. ALWAYS search project-wide questions (open + answered) before asking:\nconst existing = flowsk.questions.search(\"refresh token grace\");\nif (existing.length > 0) {\n  // Reuse open question by attaching this task instead of creating a duplicate:\n  return flowsk.questions.linkTask(existing[0].key, \"FLW-2\");\n}\n// 2. Ask ONE compact decision with option box (zero preambles):\nconst q = flowsk.questions.ask({\n  title: \"Refresh token rotation grace window?\",\n  mode: \"single_select\",\n  options: [\n    { id: \"60s\", label: \"60s grace window\", description: \"Handles parallel tabs\", recommended: true },\n    { id: \"immediate\", label: \"Immediate expiry\", description: \"Strictest revocation\" }\n  ],\n  objective: \"storage-mcp-v1\",\n  tasks: [\"FLW-1\", \"FLW-2\"],\n  priority: \"urgent\"\n});\nreturn flowsk.questions.answer(q.key, { selected: \"60s\" });\n```\n"

var defaultExamples = []Example{
	{
		Slug:        "claim-complete-and-next",
		Category:    "claiming",
		Title:       "Complete Current Task & Claim Next Unblocked Task Atomically",
		Description: "Closes an active leased task with a verification note and claims the next highest-priority unblocked ready task in one transaction.",
		Script: `flowsk.tasks.done("FLW-1", "Implemented and verified with go test -race");
return flowsk.tasks.next({ claim: true, ttlSeconds: 1800 });
`,
	},
	{
		Slug:        "epic-dag-decomposition",
		Category:    "planning",
		Title:       "Decompose Goal & Epic with Directed Blocker Graph and Immediate Lease",
		Description: "Creates a strategic goal, parent epic, ordered subtasks with DAG blocker edges, and claims the root unblocked subtask atomically.",
		Script: `const goal = flowsk.goals.create({ title: "Strict Tenant Ownership Isolation", priority: "urgent" });
const epic = flowsk.tasks.create({ kind: "epic", objective: goal.key, priority: "urgent", title: "Tenant Isolation Rollout" });
const t1 = flowsk.tasks.create({ parent: epic.key, objective: goal.key, priority: "urgent", title: "Add authctx.RequireWorkspaceOwnership" });
const t2 = flowsk.tasks.create({ parent: epic.key, objective: goal.key, priority: "high", title: "Enforce workspace_id in sqlc queries", dependsOn: [t1.key] });
return flowsk.tasks.claim(t1.key, 1800);
`,
	},
	{
		Slug:        "external-tracker-sync",
		Category:    "sync",
		Title:       "Idempotently Upsert External Ticket & Decompose Subtasks",
		Description: "Syncs a ClickUp/Linear/Jira/GitHub issue by project-unique externalId and creates an actionable child task.",
		Script: `const parent = flowsk.tasks.upsertExternal({
  externalId: "CU-869abc",
  title: "Implement webhook HMAC verifier",
  priority: "high",
  tags: ["security", "api"]
});
const sub = flowsk.tasks.create({
  title: "Write replay-protection unit tests",
  parent: parent.key,
  priority: "high"
});
return { parent: parent.key, subtask: sub.key };
`,
	},
	{
		Slug:        "clarification-questions-lifecycle",
		Category:    "questions",
		Title:       "Log Clarification Question, List Open Queue & Persist Answer",
		Description: "Records a specification ambiguity against a goal and task, lists unresolved questions, and commits the authoritative decision.",
		Script: `const q = flowsk.questions.ask({
  title: "Clarify refresh token grace window",
  context: "Specify whether superseded refresh tokens fail immediately or after a 60s window.",
  objective: "storage-mcp-v1",
  task: "FLW-1",
  priority: "urgent"
});
const open = flowsk.questions.list({ objective: "storage-mcp-v1", status: "open" });
const answered = flowsk.questions.answer(q.key, "Allow a 60s rotation grace window for concurrent requests.");
return { key: answered.key, status: answered.status, openCount: open.length };
`,
	},
}
