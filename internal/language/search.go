// File search.go implements a zero-dependency GitHub/Linear-style structured
// search query parser (`ParseSearchQuery`), conjunctive text matching, and the
// Cloudflare Code Mode progressive SDK catalog (`CodeModeSDKCatalog` /
// `SearchCodeModeSDK`) so AI agents and CLI users can filter tasks, goals, and
// SDK methods effortlessly without memorizing custom DSL syntax.
package language

import (
	"slices"
	"strings"
	"unicode"

	"github.com/mindmain/flowsk/internal/domain/gitref"
	"github.com/mindmain/flowsk/internal/domain/task"
)

// SearchScope identifies the entity domain targeted by a search query.
type SearchScope string

const (
	// SearchScopeAll searches across tasks and strategic objectives/goals.
	SearchScopeAll SearchScope = "all"

	// SearchScopeTasks restricts search results to tasks.
	SearchScopeTasks SearchScope = "tasks"

	// SearchScopeGoals restricts search results to strategic objectives/goals.
	SearchScopeGoals SearchScope = "goals"

	// SearchScopeQuestions restricts search results to clarification questions.
	SearchScopeQuestions SearchScope = "questions"

	// SearchScopeSDK searches the Flowsk Code Mode JavaScript SDK method catalog
	// (Cloudflare Code Mode progressive discovery).
	SearchScopeSDK SearchScope = "sdk"
)

// SearchQuery represents a normalized structured filter and free-text query
// parsed from natural GitHub/Linear-style expressions such as:
// `state:done #storage @claude obj:v1 prio:high is:blocked "sqlite wal"`.
type SearchQuery struct {
	// Raw preserves the original query string passed by the caller.
	Raw string

	// Scope selects whether to search tasks, goals, questions, SDK methods, or all entities.
	Scope SearchScope

	// Statuses restricts tasks to one or more canonical workflow states.
	Statuses []task.Status

	// QuestionStatuses restricts questions to one or more lifecycle statuses ("open", "submitted", "answered", "dismissed").
	QuestionStatuses []string

	// HasTaskOnlyStatus reports whether a task-only state filter (done, in_progress, todo, blocked, etc.) was specified.
	HasTaskOnlyStatus bool

	// Tags requires all listed capability tags/labels to be present on a task.
	Tags []string

	// Actor filters tasks by active lease holder or assignee handle.
	Actor string

	// Objective filters tasks, objectives, or questions by objective slug, key, or UUID.
	Objective string

	// Task filters questions by linked task key or UUID.
	Task string

	// Parent filters tasks by parent task key or UUID.
	Parent string

	// ExternalID filters tasks by exact project-scoped external tracker ID (e.g., "CU-869abc").
	ExternalID string

	// Branch filters tasks, goals, or questions by normalized logical Git branch name.
	Branch string

	// AllBranches disables default feature-branch isolation (`branch:all` / `branch:*`).
	AllBranches bool

	// UnbranchedOnly restricts results to items with no assigned or inherited branch (`branch:none` / `is:unbranched`).
	UnbranchedOnly bool

	// Priority optionally filters tasks by canonical urgency rank.
	Priority *task.Priority

	// Blocked optionally filters tasks by blocked (`true`) or unblocked (`false`) state.
	Blocked *bool

	// Claimed optionally filters tasks by active claim lease presence (`true` / `false`).
	Claimed *bool

	// HasMarkdownDoc optionally filters tasks by extended Markdown document presence (`is:md` / `has:md`).
	HasMarkdownDoc *bool

	// Terms holds lowercase free-text keywords and quoted phrases that must all
	// appear across the candidate entity's searchable text fields.
	Terms []string
}

// SDKMethodDoc describes a single method on the sandboxed `flowsk` JavaScript
// SDK exposed to autonomous agents in Cloudflare Code Mode (`flowsk_execute`).
type SDKMethodDoc struct {
	// Name is the fully qualified JavaScript method path (for example, "flowsk.tasks.claim").
	Name string

	// Category groups related SDK methods ("tasks", "goals", "projects", "questions", "integrations", "snapshots", "board", "search").
	Category string

	// Signature gives the concise TypeScript signature for LLM consumption.
	Signature string

	// Summary explains what the method does in one sentence.
	Summary string

	// Example provides a one-line copy-pasteable JavaScript call.
	Example string
}

// ParseSearchQuery parses a natural GitHub/Linear-style search expression into
// a normalized SearchQuery. Unknown `key:value` qualifiers fall back safely to
// literal text search terms so user queries never fail with syntax errors.
func ParseSearchQuery(raw string) SearchQuery {
	q := SearchQuery{
		Raw:   raw,
		Scope: SearchScopeAll,
	}
	tokens := tokenizeSearch(raw)
	for _, tok := range tokens {
		if tok.quoted {
			if t := strings.ToLower(strings.TrimSpace(tok.value)); t != "" {
				q.Terms = append(q.Terms, t)
			}
			continue
		}
		v := strings.TrimSpace(tok.value)
		if v == "" {
			continue
		}
		if strings.HasPrefix(v, "#") && len(v) > 1 {
			addUniqueString(&q.Tags, strings.ToLower(strings.TrimPrefix(v, "#")))
			continue
		}
		if strings.HasPrefix(v, "@") && len(v) > 1 {
			q.Actor = strings.TrimPrefix(v, "@")
			continue
		}
		colonIdx := strings.IndexByte(v, ':')
		if colonIdx > 0 && colonIdx < len(v)-1 {
			key := strings.ToLower(v[:colonIdx])
			val := strings.Trim(v[colonIdx+1:], `"'`)
			if applyQualifier(&q, key, val) {
				continue
			}
		}
		q.Terms = append(q.Terms, strings.ToLower(v))
	}
	return q
}

// MatchesText reports whether every free-text term in q.Terms appears
// case-insensitively across the concatenation of fields. Returns true when
// q.Terms is empty.
func (q SearchQuery) MatchesText(fields ...string) bool {
	if len(q.Terms) == 0 {
		return true
	}
	var b strings.Builder
	for _, f := range fields {
		if f == "" {
			continue
		}
		b.WriteString(strings.ToLower(f))
		b.WriteByte('\n')
	}
	haystack := b.String()
	for _, term := range q.Terms {
		if !strings.Contains(haystack, term) {
			return false
		}
	}
	return true
}

// NormalizeStatusToken maps natural human/AI state aliases ("done", "wip",
// "in-progress", "todo", "review", "blocked", "backlog", "canceled") to
// canonical domain task.Status values.
func NormalizeStatusToken(raw string) (task.Status, bool) {
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "-", "_")) {
	case "backlog", "triage":
		return task.StatusBacklog, true
	case "ready", "todo", "unstarted", "queued":
		return task.StatusReady, true
	case "in_progress", "inprogress", "wip", "active", "doing", "started":
		return task.StatusInProgress, true
	case "in_review", "review", "qa":
		return task.StatusInReview, true
	case "blocked":
		return task.StatusBlocked, true
	case "done", "completed", "complete", "closed", "shipped":
		return task.StatusDone, true
	case "cancelled", "canceled", "dropped":
		return task.StatusCancelled, true
	case "archived", "archive":
		return task.StatusArchived, true
	default:
		return "", false
	}
}

// NormalizePriorityToken maps human/AI priority names or numbers ("none"/"p0"/"0",
// "urgent"/"critical"/"p1"/"1", "high"/"p2"/"2", "medium"/"normal"/"p3"/"3",
// "low"/"p4"/"4") to canonical unified domain task.Priority values (0..4).
func NormalizePriorityToken(raw string) (task.Priority, bool) {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "none", "unprioritized", "p0", "0":
		return task.PriorityNone, true
	case "critical", "urgent", "p1", "1":
		return task.PriorityUrgent, true
	case "high", "p2", "2":
		return task.PriorityHigh, true
	case "medium", "normal", "p3", "3":
		return task.PriorityMedium, true
	case "low", "p4", "4":
		return task.PriorityLow, true
	default:
		return 0, false
	}
}

// CodeModeTypeScriptSpec returns the ultra-compact (~250 tokens) TypeScript
// declaration summary of the `flowsk` JavaScript SDK injected into `goja` so
// AI agents can inspect the entire programmable surface in a single glance.
func CodeModeTypeScriptSpec() string {
	return `// Flowsk Code Mode SDK (ES6 JavaScript — runs inside a single ACID transaction)
declare const flowsk: {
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
    create(in: { title: string; project?: string; kind?: "goal" | "milestone" | "cycle"; status?: "planned" | "active" | "at_risk"; slug?: string; summary?: string; branch?: string | null; priority?: 0 | 1 | 2 | 3 | 4 | "none" | "urgent" | "high" | "medium" | "low"; targetDate?: string; successCriteria?: string[] }): Goal;
    update(slugOrId: string, patch: { title?: string; kind?: "goal" | "milestone" | "cycle"; status?: "planned" | "active" | "at_risk" | "achieved" | "dropped"; summary?: string; branch?: string | null; priority?: number | string; targetDate?: string | null; successCriteria?: string[] }): Goal;
    close(slugOrId: string, note?: string): Goal;
  };
  tasks: {
    list(filter?: string | { state?: string; tag?: string; objective?: string; externalId?: string; actor?: string; blocked?: boolean; branch?: string; allBranches?: boolean; limit?: number }): Task[];
    search(query: string): Task[]; // e.g. "state:done #storage ext:CU-123 branch:feat/ui" or "is:open is:unclaimed is:md"
    ready(limitOrOpts?: number | { limit?: number; branch?: string; allBranches?: boolean }): Task[];
    next(opts?: { claim?: boolean; ttlSeconds?: number; branch?: string; allBranches?: boolean }): TaskDetail | null;
    get(keyOrId: string): TaskDetail;
    getByExternal(externalId: string, project?: string): TaskDetail | null;
    create(in: { title: string; project?: string; kind?: "epic" | "feature" | "bug" | "chore" | "research"; externalId?: string; externalProvider?: string; externalUrl?: string; externalStatus?: string; description?: string; markdown?: string; branch?: string | null; priority?: 0 | 1 | 2 | 3 | 4 | "none" | "urgent" | "high" | "medium" | "low"; state?: string; objective?: string; parent?: string; tags?: string[]; dependsOn?: string[]; acceptance?: string | string[] }): TaskDetail;
    upsertExternal(in: { externalId: string; externalProvider?: string; externalUrl?: string; externalStatus?: string; acknowledgeExternalDrift?: boolean; project?: string; kind?: "epic" | "feature" | "bug" | "chore" | "research"; title: string; description?: string; markdown?: string; branch?: string | null; priority?: 0 | 1 | 2 | 3 | 4 | "none" | "urgent" | "high" | "medium" | "low"; state?: string; objective?: string; parent?: string; tags?: string[]; dependsOn?: string[]; acceptance?: string | string[] }): TaskDetail;
    update(keyOrId: string, patch: { title?: string; kind?: string; externalId?: string; externalProvider?: string; externalUrl?: string; externalStatus?: string; acknowledgeExternalDrift?: boolean; description?: string; markdown?: string; branch?: string | null; priority?: number | string; tags?: string[]; acceptance?: string | string[]; objective?: string; parent?: string }): TaskDetail;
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
    ask(in: { title: string; context?: string; mode?: "text" | "single_select" | "multi_select"; options?: Array<string | { id?: string; label: string; description?: string; recommended?: boolean }>; allowCustom?: boolean; priority?: 0 | 1 | 2 | 3 | 4 | "none" | "urgent" | "high" | "medium" | "low"; project?: string; objective?: string; task?: string; tasks?: string[]; branch?: string | null; force?: boolean }): Question;
    create(in: { title: string; context?: string; mode?: "text" | "single_select" | "multi_select"; options?: Array<string | { id?: string; label: string; description?: string; recommended?: boolean }>; allowCustom?: boolean; priority?: 0 | 1 | 2 | 3 | 4 | "none" | "urgent" | "high" | "medium" | "low"; project?: string; objective?: string; task?: string; tasks?: string[]; branch?: string | null; force?: boolean }): Question;
    search(query: string, opts?: { project?: string; objective?: string; task?: string; status?: "open" | "submitted" | "answered" | "dismissed"; branch?: string; allBranches?: boolean; limit?: number }): Question[];
    get(idOrKey: string): Question;
    list(filter?: { project?: string; objective?: string; task?: string; status?: "open" | "submitted" | "answered" | "dismissed"; branch?: string; allBranches?: boolean; query?: string; limit?: number }): Question[];
    update(idOrKey: string, patch: { title?: string; context?: string; priority?: number | string; objective?: string | null; task?: string | null; tasks?: string[]; addTasks?: string[]; removeTasks?: string[]; branch?: string | null; mode?: "text" | "single_select" | "multi_select"; options?: Array<string | { id?: string; label: string; description?: string; recommended?: boolean }>; allowCustom?: boolean }): Question;
    linkTask(idOrKey: string, taskOrTasks: string | string[]): Question;
    unlinkTask(idOrKey: string, taskOrTasks: string | string[]): Question;
    answer(idOrKey: string, answerOrInput: string | { selected?: string | string[]; selectedOptionIds?: string[]; answer?: string; note?: string }): Question;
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
// TrackerConnection returns redacted metadata only (hasApiToken, apiTokenHint) and NEVER exposes raw API tokens; outer dry_run: true forces flowsk.integrations.sync({ dryRun: true }). TrackerProjectBinding exposes scopeKind ("list" | "folder") and autoArchiveUpstream; TrackerSyncRunSummary exposes archived.
// Task & TaskDetail expose gitBranch, externalId, externalProvider, externalUrl, externalStatus, externalUpdatedAt, lastSyncedAt, externalUpstreamDrifted, markdown (when hasMarkdownDoc is true), and questions (linked non-dismissed Question[] on TaskDetail).
// Goal exposes gitBranch; Question exposes gitBranch alongside id, key, identifier, sequenceNumber, project, projectId, objective, objectiveId, task, taskId, tasks, taskIds, title, context, status ("open" | "submitted" | "answered" | "dismissed"), priority (0..4), mode ("text" | "single_select" | "multi_select"), options, allowCustom, selectedOptionIds, answer, submittedAt, submittedNote, externalProvider, externalTaskId, externalCommentId, externalCommentUrl, externalReplies (read-only synced thread replies: {id, authorId, authorName, body, createdAt, isSelf}[]), externalLastSyncedAt, askedByActorId, answeredByActorId, answeredAt, createdAt, updatedAt.
// Snapshot exposes id, filename, sizeBytes, checksumSha256, createdAt (zero host filesystem paths).`
}

// CodeModeSDKCatalog returns defensive copies of all JavaScript methods exposed
// on `flowsk` inside the Code Mode sandbox.
func CodeModeSDKCatalog() []SDKMethodDoc {
	return []SDKMethodDoc{
		{
			Name:      "flowsk.branch",
			Category:  "board",
			Signature: "flowsk.branch(): string",
			Summary:   "Returns the active normalized feature Git branch scoping this Code Mode execution, or empty string when on a base branch (main/master/dev/develop) or unscoped.",
			Example:   `return flowsk.branch();`,
		},
		{
			Name:      "flowsk.search",
			Category:  "search",
			Signature: "flowsk.search(query: string): { tasks: Task[], goals: Goal[], questions?: Question[] }",
			Summary:   "Searches tasks, strategic goals, and clarification questions using GitHub-style filters (state:done, #tag, @actor, is:blocked, branch:<name>|all|none) and free text.",
			Example:   `return flowsk.search("state:done #storage branch:all sqlite");`,
		},
		{
			Name:      "flowsk.board",
			Category:  "board",
			Signature: "flowsk.board(opts?: { includeCompleted?: boolean, objective?: string, project?: string, branch?: string, allBranches?: boolean }): Board",
			Summary:   "Returns the active project board snapshot with goals, completion progress, and filtered open/completed tasks (scoped to the active feature branch unless allBranches is true).",
			Example:   `return flowsk.board({ includeCompleted: false, allBranches: true });`,
		},
		{
			Name:      "flowsk.projects.list",
			Category:  "projects",
			Signature: "flowsk.projects.list(): Project[]",
			Summary:   "Lists all non-deleted logical projects in the active workspace.",
			Example:   `return flowsk.projects.list();`,
		},
		{
			Name:      "flowsk.projects.get",
			Category:  "projects",
			Signature: "flowsk.projects.get(slugOrKey?: string): Project",
			Summary:   "Resolves a logical project by key prefix, slug, or UUID (defaulting to the active project when omitted).",
			Example:   `return flowsk.projects.get("CORE");`,
		},
		{
			Name:      "flowsk.projects.create",
			Category:  "projects",
			Signature: "flowsk.projects.create({ key?, name, slug?, description? }): Project",
			Summary:   "Creates a logical multi-tenant project inside the active workspace.",
			Example:   `const p = flowsk.projects.create({ key: "API", name: "API Gateway" });`,
		},
		{
			Name:      "flowsk.projects.bind",
			Category:  "projects",
			Signature: "flowsk.projects.bind(parentKey: string, childKey: string, scopeSubpath?: string): ProjectBinding",
			Summary:   "Binds a sub-project under a parent project in the workspace hierarchy DAG with an optional relative scope subpath.",
			Example:   `flowsk.projects.bind("CORE", "WEB", "apps/web");`,
		},
		{
			Name:      "flowsk.projects.unbind",
			Category:  "projects",
			Signature: "flowsk.projects.unbind(parentKey: string, childKey: string): { parentKey: string, childKey: string, removed: boolean }",
			Summary:   "Removes a parent-to-child sub-project binding without deleting either project.",
			Example:   `flowsk.projects.unbind("CORE", "WEB");`,
		},
		{
			Name:      "flowsk.projects.bindings",
			Category:  "projects",
			Signature: "flowsk.projects.bindings(): ProjectBinding[]",
			Summary:   "Lists all parent-child sub-project DAG bindings in the active workspace.",
			Example:   `return flowsk.projects.bindings();`,
		},
		{
			Name:      "flowsk.projects.getDoc",
			Category:  "projects",
			Signature: "flowsk.projects.getDoc(slugOrKey?: string): { id: string, key: string, slug: string, markdown: string, hasMarkdownDoc: boolean }",
			Summary:   "Reads the extended Markdown charter (<project_id>.md) attached to a project inside ~/.flowsk/projects.",
			Example:   `return flowsk.projects.getDoc("CORE");`,
		},
		{
			Name:      "flowsk.projects.setDoc",
			Category:  "projects",
			Signature: "flowsk.projects.setDoc(markdown: string): Project | flowsk.projects.setDoc(slugOrKey: string, markdown: string): Project",
			Summary:   "Creates or updates the extended Markdown charter (<project_id>.md) for the active session project (1 arg) or an explicit project key/slug (2 args).",
			Example:   `flowsk.projects.setDoc("# Core Platform Charter\n\nStrict 3-layer architecture.");`,
		},
		{
			Name:      "flowsk.projects.deleteDoc",
			Category:  "projects",
			Signature: "flowsk.projects.deleteDoc(slugOrKey?: string): Project",
			Summary:   "Deletes the extended Markdown charter (<project_id>.md) attached to a project.",
			Example:   `flowsk.projects.deleteDoc("CORE");`,
		},
		{
			Name:      "flowsk.projects.bundle",
			Category:  "projects",
			Signature: "flowsk.projects.bundle(slugOrKeyOrOpts?: string | { project?, includeDone?, includeProjectDoc?, includeComments?, includeQuestions? }, opts?): ProjectBundle",
			Summary:   "Composes the complete Project Markdown blueprint (project charter, open/submitted/answered questions, all goals & success criteria, DAG dependency table, and every task's .md specification) in one call.",
			Example:   `return flowsk.projects.bundle("CORE", { includeDone: false }).markdown;`,
		},
		{
			Name:      "flowsk.goals.list",
			Category:  "goals",
			Signature: "flowsk.goals.list(filter?: string): Goal[]",
			Summary:   "Lists strategic goals/objectives with live task completion progress counts.",
			Example:   `return flowsk.goals.list();`,
		},
		{
			Name:      "flowsk.goals.get",
			Category:  "goals",
			Signature: "flowsk.goals.get(slugOrId: string, opts?: { project?: string }): Goal",
			Summary:   "Fetches a single strategic goal/milestone/cycle with live total, completed, and blocked task counts.",
			Example:   `return flowsk.goals.get("launch-v1");`,
		},
		{
			Name:      "flowsk.goals.bundle",
			Category:  "goals",
			Signature: "flowsk.goals.bundle(slugOrId: string, opts?: { project?, includeDone?, includeProjectDoc?, includeComments?, includeQuestions? }): GoalBundle",
			Summary:   "Composes a supervisor-ready Markdown blueprint for a goal (project charter + goal criteria + goal- and task-linked open/submitted/answered questions + task execution table + DAG blockers + every task's .md spec & handoff notes) in one call.",
			Example:   `return flowsk.goals.bundle("launch-v1").markdown;`,
		},
		{
			Name:      "flowsk.goals.getDoc",
			Category:  "goals",
			Signature: "flowsk.goals.getDoc(slugOrId: string, opts?: { project?, includeDone?, includeProjectDoc?, includeComments?, includeQuestions? }): GoalBundle",
			Summary:   "Alias for flowsk.goals.bundle returning the composed Markdown blueprint and hydrated tasks for a goal.",
			Example:   `return flowsk.goals.getDoc("launch-v1").markdown;`,
		},
		{
			Name:      "flowsk.goals.create",
			Category:  "goals",
			Signature: "flowsk.goals.create({ title, project?, kind?, status?, slug?, summary?, priority?, targetDate?, successCriteria? }): Goal",
			Summary:   "Creates a strategic goal, milestone, or cycle within the active project.",
			Example:   `const g = flowsk.goals.create({ title: "Launch v1.0", priority: "urgent", targetDate: "2026-12-31" });`,
		},
		{
			Name:      "flowsk.goals.update",
			Category:  "goals",
			Signature: "flowsk.goals.update(slugOrId: string, { title?, kind?, status?, summary?, priority?, targetDate?, successCriteria? }): Goal",
			Summary:   "Updates metadata, status (planned, active, at_risk, achieved, dropped), targetDate, or success criteria of a goal/milestone.",
			Example:   `flowsk.goals.update("launch-v1", { status: "at_risk", summary: "Waiting on security review" });`,
		},
		{
			Name:      "flowsk.goals.close",
			Category:  "goals",
			Signature: "flowsk.goals.close(slugOrId: string, note?: string): Goal",
			Summary:   "Transitions a goal/objective to achieved status and optionally records a completion note.",
			Example:   `flowsk.goals.close("launch-v1", "All release milestones verified");`,
		},
		{
			Name:      "flowsk.goals.markPlanCompleted",
			Category:  "goals",
			Signature: "flowsk.goals.markPlanCompleted(slugOrId: string, note?: string | { note?, project? }): Goal",
			Summary:   "Marks planning complete on a draft or active goal (promoting draft -> active) and emits a plan.completed webhook event. Alias: completePlan.",
			Example:   `flowsk.goals.markPlanCompleted("launch-v1", "All tasks specified and verified");`,
		},
		{
			Name:      "flowsk.tasks.list",
			Category:  "tasks",
			Signature: "flowsk.tasks.list(filter?: string | { state?, tag?, objective?, externalId?, actor?, blocked?, limit? }): Task[]",
			Summary:   "Lists tasks in the project matching a structured filter object or GitHub-style search string.",
			Example:   `return flowsk.tasks.list({ state: "ready", limit: 20 });`,
		},
		{
			Name:      "flowsk.tasks.search",
			Category:  "tasks",
			Signature: "flowsk.tasks.search(query: string): Task[]",
			Summary:   "Filters tasks by state (state:done, state:in_progress, state:archived, is:open, is:unclaimed), #label, @actor, obj:slug, and keywords.",
			Example:   `return flowsk.tasks.search("state:in_progress @claude");`,
		},
		{
			Name:      "flowsk.tasks.ready",
			Category:  "tasks",
			Signature: "flowsk.tasks.ready(limit?: number): Task[]",
			Summary:   "Lists unclaimed, unblocked actionable tasks ordered by priority.",
			Example:   `return flowsk.tasks.ready(10);`,
		},
		{
			Name:      "flowsk.tasks.next",
			Category:  "tasks",
			Signature: "flowsk.tasks.next({ claim?: boolean, ttlSeconds?: number }?): TaskDetail | null",
			Summary:   "Returns (and optionally claims with an exclusive lease) the highest-priority unblocked ready task, including inline non-dismissed linked questions.",
			Example:   `const next = flowsk.tasks.next({ claim: true, ttlSeconds: 1800 });`,
		},
		{
			Name:      "flowsk.tasks.get",
			Category:  "tasks",
			Signature: "flowsk.tasks.get(keyOrId: string): TaskDetail",
			Summary:   "Fetches full task details including description, acceptance criteria, lease holder, blocker status, markdown spec, and inline non-dismissed linked questions.",
			Example:   `return flowsk.tasks.get("FLW-1");`,
		},
		{
			Name:      "flowsk.tasks.getByExternal",
			Category:  "tasks",
			Signature: "flowsk.tasks.getByExternal(externalId: string, project?: string): TaskDetail | null",
			Summary:   "Resolves a task in the project by its external tracker ID (ClickUp/Linear/GitHub), returning null when absent.",
			Example:   `const existing = flowsk.tasks.getByExternal("CU-42");`,
		},
		{
			Name:      "flowsk.tasks.create",
			Category:  "tasks",
			Signature: "flowsk.tasks.create({ title, project?, kind?, externalId?, externalProvider?, externalUrl?, externalStatus?, description?, markdown?, priority?, state?, objective?, parent?, tags?, dependsOn?, acceptance? }): TaskDetail",
			Summary:   "Creates a task (with optional external tracker metadata, markdown doc, and upstream dependsOn blocker edges) inside the active ACID transaction.",
			Example:   `const t = flowsk.tasks.create({ title: "Add search index", externalId: "CU-42", externalProvider: "clickup", priority: "high", tags: ["db"] });`,
		},
		{
			Name:      "flowsk.tasks.upsertExternal",
			Category:  "tasks",
			Signature: "flowsk.tasks.upsertExternal({ externalId, externalProvider?, externalUrl?, externalStatus?, acknowledgeExternalDrift?, project?, kind?, title, description?, markdown?, priority?, state?, objective?, parent?, tags?, dependsOn?, acceptance? }): TaskDetail",
			Summary:   "Idempotently creates or updates an external tracker task scoped to (projectId, externalId).",
			Example:   `const t = flowsk.tasks.upsertExternal({ externalId: "CU-42", externalProvider: "clickup", kind: "bug", title: "Sync billing webhook", priority: "high" });`,
		},
		{
			Name:      "flowsk.tasks.update",
			Category:  "tasks",
			Signature: "flowsk.tasks.update(keyOrId: string, { title?, kind?, externalId?, externalProvider?, externalUrl?, externalStatus?, acknowledgeExternalDrift?, description?, markdown?, objective?, parent?, priority?, tags?, acceptance? }): TaskDetail",
			Summary:   "Applies partial metadata, external sync acknowledgement, objective/parent linkage, tag/acceptance slice updates, or Markdown doc changes to a task.",
			Example:   `flowsk.tasks.update("FLW-1", { priority: "urgent", acknowledgeExternalDrift: true });`,
		},
		{
			Name:      "flowsk.tasks.claim",
			Category:  "tasks",
			Signature: "flowsk.tasks.claim(keyOrId: string, ttlSeconds?: number): TaskDetail",
			Summary:   "Acquires or renews an exclusive time-bounded agent ClaimLease on a task.",
			Example:   `flowsk.tasks.claim("FLW-1", 1800);`,
		},
		{
			Name:      "flowsk.tasks.release",
			Category:  "tasks",
			Signature: "flowsk.tasks.release(keyOrId: string, { state?, note? }?): TaskDetail",
			Summary:   "Releases an active ClaimLease and optionally transitions task state.",
			Example:   `flowsk.tasks.release("FLW-2", { state: "in_review", note: "Ready for review" });`,
		},
		{
			Name:      "flowsk.tasks.move",
			Category:  "tasks",
			Signature: "flowsk.tasks.move(keyOrId: string, state: string, note?: string): TaskDetail",
			Summary:   "Transitions a task to backlog, todo/ready, in_progress, in_review, blocked, done, cancelled, or archived.",
			Example:   `flowsk.tasks.move("FLW-2", "in_progress", "Starting implementation");`,
		},
		{
			Name:      "flowsk.tasks.done",
			Category:  "tasks",
			Signature: "flowsk.tasks.done(keyOrId: string, note?: string): TaskDetail",
			Summary:   "Marks a task Done, records an optional completion note, and releases any active claim lease.",
			Example:   `flowsk.tasks.done("FLW-1", "All tests passing");`,
		},
		{
			Name:      "flowsk.tasks.block",
			Category:  "tasks",
			Signature: "flowsk.tasks.block(keyOrId: string, reasonOrOpts: string | { by?: string[], reason?: string }, by?: string[]): TaskDetail",
			Summary:   "Adds DAG-validated upstream blocker dependencies (keeping the task in its workflow column with blocked=true) or transitions to blocked when no 'by' tasks are given.",
			Example:   `flowsk.tasks.block("FLW-3", { by: ["FLW-2"], reason: "Needs RPC handler" });`,
		},
		{
			Name:      "flowsk.tasks.unblock",
			Category:  "tasks",
			Signature: "flowsk.tasks.unblock(keyOrId: string, clearedBy?: string[]): TaskDetail",
			Summary:   "Removes specified (or all) upstream blocker dependencies and transitions the task back to ready once unblocked.",
			Example:   `flowsk.tasks.unblock("FLW-3", ["FLW-2"]);`,
		},
		{
			Name:      "flowsk.tasks.comment",
			Category:  "tasks",
			Signature: "flowsk.tasks.comment(keyOrId: string, body: string, kind?: string): Comment",
			Summary:   "Appends an immutable progress, decision, handoff, blocker, or note comment to a task.",
			Example:   `flowsk.tasks.comment("FLW-1", "Verified WAL checkpointing", "progress");`,
		},
		{
			Name:      "flowsk.tasks.getDoc",
			Category:  "tasks",
			Signature: "flowsk.tasks.getDoc(keyOrId: string): { id: string, key: string, markdown: string, hasMarkdownDoc: boolean }",
			Summary:   "Reads the extended Markdown document (<task_id>.md) attached to a task inside ~/.flowsk/tasks.",
			Example:   `return flowsk.tasks.getDoc("FLW-1");`,
		},
		{
			Name:      "flowsk.tasks.setDoc",
			Category:  "tasks",
			Signature: "flowsk.tasks.setDoc(keyOrId: string, markdown: string): TaskDetail",
			Summary:   "Creates or updates the extended Markdown specification file (<task_id>.md) attached to a task atomically.",
			Example:   `flowsk.tasks.setDoc("FLW-1", "# Design Spec\n\n- Zero host paths");`,
		},
		{
			Name:      "flowsk.tasks.deleteDoc",
			Category:  "tasks",
			Signature: "flowsk.tasks.deleteDoc(keyOrId: string): TaskDetail",
			Summary:   "Deletes the extended Markdown specification file (<task_id>.md) attached to a task atomically.",
			Example:   `flowsk.tasks.deleteDoc("FLW-1");`,
		},
		{
			Name:      "flowsk.questions.ask",
			Category:  "questions",
			Signature: "flowsk.questions.ask({ title, context?, mode?, options?, allowCustom?, priority?, project?, objective?, task?, tasks?, force? }): Question",
			Summary:   "Opens a compact clarification question (rejecting near-duplicates unless force=true), optionally linking multiple tasks and using single_select/multi_select option modes.",
			Example:   `const q = flowsk.questions.ask({ title: "Token rotation grace window?", mode: "single_select", options: [{ label: "60s grace", recommended: true }, { label: "Immediate expiry" }], objective: "auth-v1", tasks: ["FLW-1", "FLW-2"] });`,
		},
		{
			Name:      "flowsk.questions.create",
			Category:  "questions",
			Signature: "flowsk.questions.create({ title, context?, mode?, options?, allowCustom?, priority?, project?, objective?, task?, tasks?, force? }): Question",
			Summary:   "Alias for flowsk.questions.ask that opens a new project-scoped clarification question.",
			Example:   `const q = flowsk.questions.create({ title: "Choose retry backoff", mode: "single_select", options: ["Exponential", "Linear"] });`,
		},
		{
			Name:      "flowsk.questions.search",
			Category:  "questions",
			Signature: "flowsk.questions.search(query: string, opts?: { project?, objective?, task?, status?, limit? }): Question[]",
			Summary:   "Runs full-text search (FTS5/GIN) across open, submitted, answered, and dismissed questions to avoid duplicates before asking.",
			Example:   `return flowsk.questions.search("token rotation");`,
		},
		{
			Name:      "flowsk.questions.get",
			Category:  "questions",
			Signature: "flowsk.questions.get(idOrKey: string): Question",
			Summary:   "Fetches an active clarification question by UUID or compact key (for example, FLW-Q1).",
			Example:   `return flowsk.questions.get("FLW-Q1");`,
		},
		{
			Name:      "flowsk.questions.list",
			Category:  "questions",
			Signature: "flowsk.questions.list(filter?: { project?, objective?, task?, status?, query?, limit? }): Question[]",
			Summary:   "Lists clarification questions filtered by project, goal/objective, task, status (open, submitted, answered, dismissed), and search text.",
			Example:   `return flowsk.questions.list({ objective: "auth-v1", status: "open" });`,
		},
		{
			Name:      "flowsk.questions.update",
			Category:  "questions",
			Signature: "flowsk.questions.update(idOrKey: string, { title?, context?, priority?, objective?: string | null, task?: string | null, tasks?, addTasks?, removeTasks?, mode?, options?, allowCustom? }): Question",
			Summary:   "Applies partial metadata, multi-task link, or option/mode updates on a non-dismissed question (mode/options require open status).",
			Example:   `flowsk.questions.update("FLW-Q1", { priority: "high", addTasks: ["FLW-3"] });`,
		},
		{
			Name:      "flowsk.questions.linkTask",
			Category:  "questions",
			Signature: "flowsk.questions.linkTask(idOrKey: string, taskOrTasks: string | string[]): Question",
			Summary:   "Attaches one or more additional tasks to an existing shared question instead of opening a duplicate.",
			Example:   `flowsk.questions.linkTask("FLW-Q1", ["FLW-2", "FLW-3"]);`,
		},
		{
			Name:      "flowsk.questions.unlinkTask",
			Category:  "questions",
			Signature: "flowsk.questions.unlinkTask(idOrKey: string, taskOrTasks: string | string[]): Question",
			Summary:   "Detaches one or more tasks from a shared question without deleting the question.",
			Example:   `flowsk.questions.unlinkTask("FLW-Q1", "FLW-3");`,
		},
		{
			Name:      "flowsk.questions.answer",
			Category:  "questions",
			Signature: "flowsk.questions.answer(idOrKey: string, answer: string | { selected?, selectedOptionIds?, answer?, note? }): Question",
			Summary:   "Records an authoritative Markdown or structured option answer and transitions an open, submitted, or answered question to answered status.",
			Example:   `flowsk.questions.answer("FLW-Q1", { selected: ["opt-1"], note: "Apply to mobile too" });`,
		},
		{
			Name:      "flowsk.questions.submit",
			Category:  "questions",
			Signature: "flowsk.questions.submit(idOrKey: string, note?: string): Question",
			Summary:   "Marks a question as externally submitted (for example, posted on ClickUp and awaiting a client reply) with an optional tracking note.",
			Example:   `flowsk.questions.submit("FLW-Q1", "Posted on ClickUp #CU-881");`,
		},
		{
			Name:      "flowsk.questions.reopen",
			Category:  "questions",
			Signature: "flowsk.questions.reopen(idOrKey: string, note?: string): Question",
			Summary:   "Reopens an answered or dismissed question back to open status with an optional explanatory note.",
			Example:   `flowsk.questions.reopen("FLW-Q1", "Needs follow-up for mobile clients");`,
		},
		{
			Name:      "flowsk.questions.dismiss",
			Category:  "questions",
			Signature: "flowsk.questions.dismiss(idOrKey: string, reason?: string): Question",
			Summary:   "Closes a question as dismissed with an optional rationale when superseded or no longer applicable.",
			Example:   `flowsk.questions.dismiss("FLW-Q1", "Superseded by ADR-04");`,
		},
		{
			Name:      "flowsk.questions.delete",
			Category:  "questions",
			Signature: "flowsk.questions.delete(idOrKey: string): { id: string, key: string, identifier: string, deleted: boolean }",
			Summary:   "Soft-deletes a clarification question atomically inside the active transaction.",
			Example:   `return flowsk.questions.delete("FLW-Q1");`,
		},
		{
			Name:      "flowsk.integrations.status",
			Category:  "integrations",
			Signature: "flowsk.integrations.status({ provider?, project? }?): { provider, connection, bindings }",
			Summary:   "Inspects redacted external tracker connection health (never returning API tokens) and active project bindings.",
			Example:   `return flowsk.integrations.status({ provider: "clickup", project: "CORE" });`,
		},
		{
			Name:      "flowsk.integrations.sync",
			Category:  "integrations",
			Signature: "flowsk.integrations.sync({ provider?, project?, bindingId?, dryRun? }?): { provider, summary, bindings }",
			Summary:   "Runs ClickUp pull import + drift detection (+ optional 2-way status push) for bound workspace lists, honoring dryRun.",
			Example:   `return flowsk.integrations.sync({ project: "CORE", dryRun: true });`,
		},
		{
			Name:      "flowsk.webhooks.events",
			Category:  "webhooks",
			Signature: "flowsk.webhooks.events(): WebhookEventDescriptor[]",
			Summary:   "Lists all supported outbound webhook event types (zero network egress).",
			Example:   `return flowsk.webhooks.events();`,
		},
		{
			Name:      "flowsk.webhooks.config",
			Category:  "webhooks",
			Signature: "flowsk.webhooks.config(opts?: string | { project? }): { projectId, workspaceId, signingToken, createdAt, updatedAt }",
			Summary:   "Returns (lazily creating if absent) the project's shared visible webhook signingToken configuration.",
			Example:   `return flowsk.webhooks.config({ project: "CORE" });`,
		},
		{
			Name:      "flowsk.webhooks.list",
			Category:  "webhooks",
			Signature: "flowsk.webhooks.list(opts?: string | { project? }): ProjectWebhook[]",
			Summary:   "Lists active outbound webhook subscriptions for the workspace or one project (without repeating signingToken).",
			Example:   `return flowsk.webhooks.list({ project: "CORE" });`,
		},
		{
			Name:      "flowsk.webhooks.get",
			Category:  "webhooks",
			Signature: "flowsk.webhooks.get(webhookId: string): ProjectWebhook",
			Summary:   "Retrieves a single active outbound webhook subscription by UUID.",
			Example:   `return flowsk.webhooks.get("019...");`,
		},
		{
			Name:      "flowsk.webhooks.create",
			Category:  "webhooks",
			Signature: "flowsk.webhooks.create({ project?, name?, targetUrl, events, enabled? }): ProjectWebhook & { signingToken: string }",
			Summary:   "Creates an outbound HTTP POST webhook subscription atomically (honoring dryRun) and returns it alongside the project's visible signingToken.",
			Example:   `return flowsk.webhooks.create({ name: "CI Trigger", targetUrl: "https://hooks.internal/flowsk", events: ["plan.completed", "question.all_answered"] });`,
		},
		{
			Name:      "flowsk.webhooks.update",
			Category:  "webhooks",
			Signature: "flowsk.webhooks.update(webhookId: string, { name?, targetUrl?, events?, enabled? }): ProjectWebhook",
			Summary:   "Updates mutable fields (name, targetUrl, events, enabled) of an active webhook subscription atomically.",
			Example:   `return flowsk.webhooks.update("019...", { enabled: false });`,
		},
		{
			Name:      "flowsk.webhooks.delete",
			Category:  "webhooks",
			Signature: "flowsk.webhooks.delete(webhookId: string): { id: string, deleted: boolean }",
			Summary:   "Soft-deletes an active outbound webhook subscription atomically inside the active transaction.",
			Example:   `return flowsk.webhooks.delete("019...");`,
		},
		{
			Name:      "flowsk.webhooks.deliveries",
			Category:  "webhooks",
			Signature: "flowsk.webhooks.deliveries(opts?: { project?, webhookId?, limit? }): WebhookDelivery[]",
			Summary:   "Lists recent outbound webhook delivery log entries for a project (zero signingToken exposure).",
			Example:   `return flowsk.webhooks.deliveries({ project: "CORE", limit: 20 });`,
		},
		{
			Name:      "flowsk.snapshots.create",
			Category:  "snapshots",
			Signature: "flowsk.snapshots.create(label?: string): Snapshot",
			Summary:   "Creates a consistent online SQLite backup snapshot via VACUUM INTO with SHA-256 checksum and zero host paths.",
			Example:   `const snap = flowsk.snapshots.create("pre-refactor");`,
		},
		{
			Name:      "flowsk.snapshots.list",
			Category:  "snapshots",
			Signature: "flowsk.snapshots.list(): Snapshot[]",
			Summary:   "Lists finalized SQLite snapshots ordered newest-first without exposing host filesystem paths.",
			Example:   `return flowsk.snapshots.list();`,
		},
		{
			Name:      "flowsk.snapshots.verify",
			Category:  "snapshots",
			Signature: "flowsk.snapshots.verify(snapshotId: string): SnapshotVerification",
			Summary:   "Verifies a snapshot's SHA-256 digest and read-only SQLite PRAGMA integrity_check status.",
			Example:   `return flowsk.snapshots.verify("20261216T120000.000000000Z-manual-abcd1234");`,
		},
		{
			Name:      "flowsk.snapshots.restore",
			Category:  "snapshots",
			Signature: "flowsk.snapshots.restore(snapshotId: string): SnapshotRestore",
			Summary:   "Verifies a snapshot and schedules atomic post-transaction SQLite replacement with an automatic pre-restore backup.",
			Example:   `return flowsk.snapshots.restore("20261216T120000.000000000Z-manual-abcd1234");`,
		},
		{
			Name:      "flowsk.snapshots.prune",
			Category:  "snapshots",
			Signature: "flowsk.snapshots.prune(keepLatest?: number): { kept: number, removed: number, dryRun: boolean }",
			Summary:   "Deletes older SQLite snapshots exceeding keepLatest (default 10) and returns kept and removed counts.",
			Example:   `return flowsk.snapshots.prune(5);`,
		},
	}
}

// SearchCodeModeSDK searches the Flowsk JavaScript SDK method catalog by
// free-text keywords (returning all methods when query is empty).
func SearchCodeModeSDK(query string) []SDKMethodDoc {
	parsed := ParseSearchQuery(query)
	catalog := CodeModeSDKCatalog()
	if len(parsed.Terms) == 0 {
		return catalog
	}
	var out []SDKMethodDoc
	for _, doc := range catalog {
		if parsed.MatchesText(doc.Name, doc.Category, doc.Signature, doc.Summary, doc.Example) {
			out = append(out, doc)
		}
	}
	return out
}

type searchToken struct {
	value  string
	quoted bool
}

func tokenizeSearch(raw string) []searchToken {
	var out []searchToken
	var cur strings.Builder
	var quote rune

	flush := func(quoted bool) {
		if cur.Len() > 0 {
			out = append(out, searchToken{value: cur.String(), quoted: quoted})
			cur.Reset()
		}
	}

	for _, r := range raw {
		if quote != 0 {
			if r == quote {
				flush(true)
				quote = 0
			} else {
				cur.WriteRune(r)
			}
			continue
		}
		if r == '"' || r == '\'' {
			if cur.Len() == 0 {
				quote = r
				continue
			}
		}
		if unicode.IsSpace(r) {
			flush(false)
			continue
		}
		cur.WriteRune(r)
	}
	flush(quote != 0)
	return out
}

func applyQualifier(q *SearchQuery, key, val string) bool {
	switch key {
	case "state", "status":
		for _, part := range strings.Split(val, ",") {
			norm := strings.ToLower(strings.TrimSpace(part))
			switch norm {
			case "open", "submitted", "answered", "dismissed":
				addUniqueString(&q.QuestionStatuses, norm)
			case "sent", "pending_external", "external":
				addUniqueString(&q.QuestionStatuses, "submitted")
			default:
				if st, ok := NormalizeStatusToken(part); ok {
					addUniqueStatus(&q.Statuses, st)
					q.HasTaskOnlyStatus = true
				}
			}
		}
		return true
	case "is":
		for _, part := range strings.Split(strings.ToLower(val), ",") {
			norm := strings.ReplaceAll(strings.TrimSpace(part), "-", "_")
			switch norm {
			case "submitted", "sent", "pending_external", "external":
				addUniqueString(&q.QuestionStatuses, "submitted")
			case "answered", "dismissed":
				addUniqueString(&q.QuestionStatuses, norm)
			case "open", "active", "unfinished":
				addUniqueString(&q.QuestionStatuses, "open")
				for _, st := range []task.Status{task.StatusBacklog, task.StatusReady, task.StatusInProgress, task.StatusInReview, task.StatusBlocked} {
					addUniqueStatus(&q.Statuses, st)
				}
			case "done", "closed", "completed":
				addUniqueStatus(&q.Statuses, task.StatusDone)
				q.HasTaskOnlyStatus = true
			case "in_progress", "wip":
				addUniqueStatus(&q.Statuses, task.StatusInProgress)
				q.HasTaskOnlyStatus = true
			case "todo", "ready":
				addUniqueStatus(&q.Statuses, task.StatusReady)
				q.HasTaskOnlyStatus = true
			case "review", "in_review":
				addUniqueStatus(&q.Statuses, task.StatusInReview)
				q.HasTaskOnlyStatus = true
			case "archived":
				addUniqueStatus(&q.Statuses, task.StatusArchived)
				q.HasTaskOnlyStatus = true
			case "blocked":
				b := true
				q.Blocked = &b
			case "unblocked":
				b := false
				q.Blocked = &b
			case "claimed", "leased":
				c := true
				q.Claimed = &c
			case "unclaimed", "free":
				c := false
				q.Claimed = &c
			case "md", "doc", "markdown":
				md := true
				q.HasMarkdownDoc = &md
			case "unbranched", "no_branch", "nobranch":
				q.UnbranchedOnly = true
				q.Branch = ""
				q.AllBranches = false
			case "all_branches", "allbranches":
				q.AllBranches = true
				q.Branch = ""
				q.UnbranchedOnly = false
			}
		}
		return true
	case "has":
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "md", "doc", "markdown":
			md := true
			q.HasMarkdownDoc = &md
			return true
		}
		return false
	case "label", "tag", "labels", "tags":
		for _, part := range strings.Split(val, ",") {
			if t := strings.ToLower(strings.TrimSpace(part)); t != "" {
				addUniqueString(&q.Tags, t)
			}
		}
		return true
	case "actor", "assignee", "holder", "owner":
		q.Actor = strings.TrimPrefix(strings.TrimSpace(val), "@")
		return true
	case "obj", "objective", "goal", "milestone":
		q.Objective = strings.TrimSpace(val)
		return true
	case "parent":
		q.Parent = strings.TrimSpace(val)
		return true
	case "task":
		q.Task = strings.TrimSpace(val)
		return true
	case "ext", "external", "external_id", "externalid":
		q.ExternalID = strings.TrimSpace(val)
		return true
	case "branch", "git_branch", "gitbranch":
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "all", "*":
			q.AllBranches = true
			q.Branch = ""
			q.UnbranchedOnly = false
			return true
		case "none", "unassigned", "empty", "unbranched":
			q.UnbranchedOnly = true
			q.Branch = ""
			q.AllBranches = false
			return true
		default:
			if norm, violation := gitref.NormalizeBranch(val); violation == nil && norm != "" {
				q.Branch = norm
				q.AllBranches = false
				q.UnbranchedOnly = false
				return true
			}
			return false
		}
	case "prio", "priority":
		if p, ok := NormalizePriorityToken(val); ok {
			q.Priority = &p
			return true
		}
		return false
	case "type", "scope", "kind":
		switch strings.ToLower(strings.TrimSpace(val)) {
		case "sdk", "api", "methods", "code":
			q.Scope = SearchScopeSDK
			return true
		case "task", "tasks", "issue", "issues":
			q.Scope = SearchScopeTasks
			return true
		case "goal", "goals", "objective", "objectives", "milestone", "milestones":
			q.Scope = SearchScopeGoals
			return true
		case "question", "questions", "q":
			q.Scope = SearchScopeQuestions
			return true
		case "all":
			q.Scope = SearchScopeAll
			return true
		}
		return false
	default:
		return false
	}
}

func addUniqueStatus(dst *[]task.Status, st task.Status) {
	if !slices.Contains(*dst, st) {
		*dst = append(*dst, st)
	}
}

func addUniqueString(dst *[]string, s string) {
	if !slices.Contains(*dst, s) {
		*dst = append(*dst, s)
	}
}
