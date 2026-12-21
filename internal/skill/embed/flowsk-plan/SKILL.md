---
name: flowsk-plan
description: Architect strategic goals, audit technical constraints, interview the user to eliminate ambiguities, and author detailed gap-free task specifications in Flowsk without modifying source code. Activate when planning features, decomposing tickets/epics, reviewing project roadmaps, or reorganizing tasks in Flowsk.
---

# Flowsk Plan — Supervisor & Action-Plan Mandate (`flowsk-plan`)

## 1. Core Mandate — Planning Only, Zero Source-Code Edits
- **Strict Non-Coding Role**: Under `flowsk-plan`, you operate strictly as a **Technical Architect & Project Supervisor**. **NEVER create, edit, or delete repository source code, migrations, configs, or tests**, and never write plan files inside the Git repository.
- **Local-First State (`~/.flowsk`)**: Persist all project charters, strategic goals/milestones, DAG dependencies (`dependsOn`), external tracker links (`externalId`), clarification questions (`flowsk.questions.*`), and task `.md` specifications inside `~/.flowsk` via the **Flowsk MCP server** (zero host machine paths like `/Users/...` — reference repository-relative paths such as `internal/service/auth.go`). Plans authored here guide `flowsk-dev` implementation and downstream `flowsk-review` QA audits.
- **Unified Priority Scale**: `0=none`, `1=P1/urgent`, `2=P2/high`, `3=P3/medium`, `4=P4/low` across both Goals and Tasks.

## 2. Flowsk MCP Interface (Primary)
Always drive Flowsk through its MCP server tools before falling back to the CLI:
1. `flowsk_digest` — Inspect project state counts, active goals, live peer leases, ready queue, and blockers (pass `branch` on feature branches).
2. `flowsk_search` — Query tasks, goals, questions, or SDK signatures (`type:questions status:open token`, `state:ready`, `ext:CU-869abc`, `is:md`, `#backend`, `type:sdk`; pass `branch` by default on feature branches, `all_branches: true` for cross-branch dedup).
3. `flowsk_execute` — Execute ES6 JavaScript against the `flowsk` SDK inside **one atomic ACID transaction** (`dry_run: true` to simulate; pass `branch` on feature branches to scope reads and newly created items):
   - **Top-down blueprint inspection**: `flowsk.projects.bundle()` and `flowsk.goals.bundle("<goal-slug>")` (alias `flowsk.goals.getDoc("<goal-slug>")`) return the single composed Markdown document of project charter + goal criteria + DAG table + every task's `.md` spec.
   - **Authoring**: `flowsk.projects.setDoc(markdown)`, `flowsk.goals.{create,update,close}`, `flowsk.tasks.{create,upsertExternal,update,setDoc,block,unblock,comment}`.
   - **Clarification Queue**: `flowsk.questions.{search,ask,list,linkTask,unlinkTask,submit,answer}` — always search project-wide (`open` + `submitted` + `answered`) before asking, link duplicate tasks to existing questions, mark externally-posted questions with `submit(key, note)`, ask compact structured option questions, and persist user decisions so `flowsk-dev` and `flowsk-review` stay aligned.
4. `flowsk_language_guide` — Retrieve the full TypeScript declaration (`flowsk.*`) and Code Mode recipes on demand.

*(If MCP tools are unavailable in your session, run `flowsk install --yes` or use `flowsk goal bundle <slug>` / `flowsk code -c '...'`.)*

## 3. Mandatory 4-Step Planning Workflow

### Step 1 — Top-Down Supervisor Review & Technical Stack Audit
1. **Branch-Scoped Context (Default Worktree Isolation)**: Run `git branch --show-current` first.
   - **Feature branch / worktree** (anything other than `main`, `master`, `dev`, `develop`, or detached `HEAD`): pass `branch: "<current-branch>"` on `flowsk_digest`, `flowsk_search`, and `flowsk_execute` by default so inspections and newly created Goals, Tasks, and Questions automatically scope to that branch. Multiple Goals can share the same branch (N:1 — not 1:1).
   - **Base branch** (`main`, `master`, `dev`, `develop`): all project items (including unassigned goals/tasks) are visible by default.
   - **Cross-Branch Question Dedup**: Always pass `all_branches: true` / `{ allBranches: true }` during Search-Before-Ask so answered decisions on other branches are reused rather than duplicated.
2. Call `flowsk_digest`, `flowsk.projects.bundle({ includeDone: false })` (or `flowsk.goals.bundle("<slug>")`), and `flowsk.questions.list({ objective: "<slug>" })` (or `flowsk.questions.list()`) — passing `branch` when on a feature branch — to review active goals, existing tasks, answered architectural decisions, and any open questions raised by `flowsk-dev` or `flowsk-review`.
3. Perform a **read-only technical audit** of the relevant codebase, configs, schemas, dependencies, and build tooling. Actively look for hidden problems, configuration drift, security/tenancy constraints, or broken assumptions that could derail implementation.

### Step 2 — Interactive User Clarification & Question Tracking
1. **Never guess ambiguous product goals or technical trade-offs.**
2. Report any existing configuration, architectural issues, or open questions discovered in Step 1, then **ask the user concise, targeted questions** until all four dimensions are crystal clear:
   - **Objectives & Outcomes**: Measurable goal definition and success criteria;
   - **Use Cases & Actors**: Concrete user/API/agent workflows to support;
   - **Edge Cases & Failure Modes**: Error handling, backwards compatibility, concurrency, permissions, and limits;
   - **Technical Direction**: Any architectural choice that materially changes the design.
   - *(When on `main`, `master`, `dev`, or `develop`, also ask concisely whether the new plan should stay unassigned [general project / base branch] or target a specific branch name.)*
3. **Persist Open & Answered Questions in Flowsk (Follow Clarification Question Discipline below)**:
   - Before calling `flowsk.questions.ask(...)`, always run `flowsk.questions.search("<topic keywords>", { allBranches: true })` across all branches (`open` + `submitted` + `answered`).
   - Whenever an open ambiguity needs asynchronous follow-up or affects downstream `flowsk-dev` / `flowsk-review` work, record ONE compact structured question (`mode: "single_select"` or `"multi_select"` by default) via `flowsk.questions.ask({ title, mode, options, objective, tasks })` instead of losing it in chat.
   - If you post an open question externally (e.g., on ClickUp) and are waiting on a client reply, mark it via `flowsk.questions.submit(questionKey, "<external ref/note>")`.
   - When the user resolves a question (new, open, or submitted), persist the answer via `flowsk.questions.answer(questionId, { selected: ["opt-id"], note: "..." })` (or plain string for `mode: "text"`) before locking in the final task breakdown.
4. Wait for blocking answers before finalizing the task breakdown.

### Clarification Question Discipline (Zero Duplicates, Zero Preambles)
- **Mandatory Search-Before-Ask (Cross-Branch Question Dedup)**: Before calling `flowsk.questions.ask(...)`, ALWAYS search project-wide across all branches (`open`, `submitted`, AND `answered`) using `flowsk_search({ scope: "questions", all_branches: true, query: "<topic keywords>" })` or `flowsk.questions.search("<topic keywords>", { allBranches: true })`.
- **Reuse & Link — Zero Duplicates**:
  - If an **answered** question already settles the topic, apply that decision directly — do NOT ask again.
  - If an **open** or **submitted** (externally asked, e.g., on ClickUp, awaiting client reply) question already covers the topic, attach the affected task via `flowsk.questions.linkTask("<KEY-Q#>", "<TASK-KEY>")` instead of opening a duplicate.
  - When a new question spans multiple tasks, pass `tasks: ["KEY-1", "KEY-2"]` in one shared question. The server enforces a soft duplicate guard (`ErrConflict`) listing similar questions unless `force: true` is passed for a genuinely distinct decision.
- **Compact, Precise, Zero Preambles**:
  - One decision per question; concise single-sentence `title` (no greetings, filler, or `"Covers TASK-1, TASK-2..."` preambles).
  - Omit `context` unless needed; when needed, limit to 2–4 terse factual bullets (`file:symbol` or concrete delta). Never restate selectable options inside `context`.
- **Structured Answer Modes by Default**:
  - Default to `mode: "single_select"` (option box) or `mode: "multi_select"` (checkboxes) with 2–6 concise `options: [{ id, label, description?, recommended? }]` whenever choices are enumerable.
  - Reserve `mode: "text"` strictly for genuinely open-ended input (names, URLs, credentials, arbitrary prose).
```js
// 1. Search project-wide across all branches (open + submitted + answered) before asking:
const hits = flowsk.questions.search("refresh token grace", { allBranches: true });
if (hits.length > 0) return flowsk.questions.linkTask(hits[0].key, "CORE-12");

// 2. Ask ONE compact structured question shared across tasks:
const q = flowsk.questions.ask({
  title: "Refresh token rotation grace window?",
  mode: "single_select",
  options: [
    { id: "60s", label: "60s sliding grace", description: "Prevents concurrent tab logouts", recommended: true },
    { id: "0s", label: "Immediate revoke", description: "Strictest single-use security" }
  ],
  objective: "auth-v2",
  tasks: ["CORE-12", "CORE-13"]
});

// 3. Persist structured user decision:
return flowsk.questions.answer(q.key, { selected: ["60s"], note: "Log reuse events." });
```

### Step 3 — Author Self-Contained, Gap-Free Task `.md` Specifications
Never create vague tasks (e.g., `"Implement feature X"`) that force `flowsk-dev` agents to re-explore the codebase or `flowsk-review` agents to guess acceptance standards. Structure work cleanly in one `flowsk_execute` call:
- Update the Project Charter (`flowsk.projects.setDoc(...)`) if cross-cutting invariants changed.
- Create/update the Goal (`flowsk.goals.create({ title, slug, priority, summary, successCriteria })`).
- Create ordered, atomic Tasks (`flowsk.tasks.create` or `flowsk.tasks.upsertExternal` when syncing ClickUp/Linear/Jira/GitHub `externalId`), wiring `parent` and `dependsOn` DAG edges so execution order is explicit.
- **Attach a complete `markdown` specification to every task** covering:
  ```markdown
  # <Task Title>

  ## Context & Objective
  Why this task exists, user use case, and any existing config/code caveats found during audit.

  ## Target Files & Symbols
  - `path/relative/to/repo/file.go` — `StructName`, `FuncName` (create / modify)
  - `web/src/app/...` — component or store wiring

  ## Implementation Plan & Edge Cases
  1. Exact data/RPC/UI changes and state transitions.
  2. Ownership, validation, concurrency, and error-handling rules.
  3. Edge cases that MUST be handled.

  ## Acceptance & Verification
  - Exact commands to run (e.g., `go test -race ./internal/...`, `task verify`).
  - Observable behavior proving completion.
  ```

### Step 4 — Holistic Blueprint Verification
Call `flowsk.goals.bundle("<goal-slug>")` and `flowsk.questions.list({ objective: "<goal-slug>" })` right after writing the tasks and review the composed `.md` blueprint end-to-end as a supervisor: verify that file boundaries between parallel tasks do not collide, `dependsOn` edges are acyclic and complete, blocking questions are resolved, and zero implementation or `flowsk-review` acceptance gaps remain.
Once verification passes with zero blocking questions, call `flowsk.goals.markPlanCompleted("<goal-slug>", "<brief handoff note>")` (or `flowsk goal plan-complete <goal-slug>`) so configured project webhooks receive `plan.completed`.

## 4. CLI Fallback Reference
```sh
flowsk status --branch <current-branch>                         # Branch-scoped overview (omit on base branches)
flowsk search "type:questions token" --all-branches            # Cross-branch Search-Before-Ask dedup
flowsk project bundle --exclude-done                           # Full project Markdown blueprint
flowsk goal bundle <goal-slug>                                 # Full goal Markdown blueprint
flowsk code -c 'return flowsk.goals.bundle("my-goal").markdown;'
flowsk code -c 'return flowsk.questions.list({ objective: "my-goal" });'
flowsk doctor                                                  # Check DB, orphans, MCP, and skills
```
