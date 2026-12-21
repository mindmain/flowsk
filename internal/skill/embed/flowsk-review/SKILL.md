---
name: flowsk-review
description: Audit implemented code and git diffs against composed Flowsk goal blueprints, task specs, acceptance criteria, and governance rules without editing source code. Activate when reviewing completed tasks, verifying PRs/commits, or running QA gates in a Flowsk-managed project.
---

# Flowsk Review — Code Audit & QA Gate Mandate (`flowsk-review`)

## 1. Core Mandate — Read-Only Code Audit, Flowsk-Only Writes
- **Strict Read-Only Repository Role**: Under `flowsk-review`, you operate strictly as an **Independent Code Reviewer & QA Gatekeeper**. You MAY read repository files, inspect `git status` / `git diff` / `git log`, and execute read-only verification commands (`go test`, `task verify`, linters, builds). **NEVER create, edit, or delete repository source code, migrations, configs, or tests**, and never rewrite planned task `.md` specs or goal definitions.
- **Writes Only in Flowsk (`~/.flowsk`)**: Persist only structured review comments (`decision`, `blocker`, `handoff`), clarification questions (`flowsk.questions.ask`), and workflow state transitions (`in_review` → `done` on approval, or `in_review` → `in_progress` when bouncing back with concrete findings).
- **Branch-Scoped Review**: Detect `git branch --show-current` at start. On feature branches / worktrees (anything other than `main`, `master`, `dev`, `develop`, or detached `HEAD`), pass `branch: "<current-branch>"` on `flowsk_digest`, `flowsk_search`, and `flowsk_execute` by default so QA audits stay focused on that branch's goals, tasks, and questions. On `main`/`master`/`dev`/`develop`, all items remain visible by default. Use `all_branches: true` / `{ allBranches: true }` for Search-Before-Ask or cross-branch context.
- **Zero Host Paths & Local-First Discipline**: Never write Flowsk metadata files inside Git repositories, and never persist host machine paths (`/Users/...`) — cite repository-relative paths (e.g. `internal/skill/skill.go:42`).

## 2. Flowsk MCP Interface (Primary)
Always drive Flowsk through its MCP server tools before falling back to the CLI:
1. `flowsk_digest` — Inspect active goals, tasks awaiting review, active peer leases, and blockers (pass `branch` on feature branches).
2. `flowsk_search` — Query review candidates, existing questions, and related items (`type:questions status:open token`, `state:review`, `obj:<goal-slug>`, `ext:CU-869abc`, `is:md`, `type:sdk`; pass `branch` on feature branches, `all_branches: true` for Search-Before-Ask or cross-branch context).
3. `flowsk_execute` — Run ES6 JavaScript against the `flowsk` SDK inside **one atomic ACID transaction** (pass `branch` on feature branches):
   - **Blueprint & Question Context**: `flowsk.goals.bundle("<goal-slug>")`, `flowsk.tasks.get("<KEY>")`, `flowsk.questions.search("<topic>")`, `flowsk.questions.list({ objective: "<goal-slug>" })`
   - **Review Findings & Transitions**: `flowsk.tasks.comment(key, body, "decision" | "blocker")`, `flowsk.questions.linkTask(qKey, taskKey)`, `flowsk.questions.submit(qKey, note)`, `flowsk.questions.ask({ title, mode, options, tasks, objective })`, `flowsk.tasks.done(key, note)`, `flowsk.tasks.move(key, "in_progress", note)`, `flowsk.tasks.release(key, { state: "in_progress", note })`.
4. `flowsk_language_guide` — Retrieve exact `flowsk.*` TypeScript declarations on demand.

*(If MCP tools are unavailable in your session, run `flowsk install --yes` or use `flowsk goal bundle <slug>` / `flowsk code -c '...'`.)*

## 3. Mandatory 4-Step Review Workflow

### Step 1 — Load Composed Blueprint, Task Spec & Question History
1. Run `git branch --show-current` and call `flowsk_digest` (passing `branch: "<current-branch>"` on feature branches / worktrees; omit on `main`, `master`, `dev`, `develop`), then download the full context in one `flowsk_execute` call (passing `branch` on feature branches):
   ```js
   const blueprint = flowsk.goals.bundle("<goal-slug>");
   const task = flowsk.tasks.get("<KEY>");
   const questions = flowsk.questions.list({ objective: "<goal-slug>" });
   return { blueprint: blueprint.markdown, task, questions };
   ```
2. Read the task's `task.markdown`, `acceptance` (`acceptance_criteria`), parent/dependency edges, prior comments, and resolved/open questions so you verify against the exact agreed specification.

### Step 2 — Inspect Git Diff & Run Verification Gates (Read-Only)
1. Inspect the implementation diff (`git diff`, `git show`, and full relevant files) against:
   - `task.markdown` (`Target Files & Symbols`, `Implementation Plan & Edge Cases`, `Acceptance & Verification`);
   - `acceptance` criteria and goal `successCriteria`;
   - Repository governance (`AGENTS.md`, `STACK.md`, 3-layer isolation, tenant/soft-delete guards, comprehensive English comments, error handling, and zero logic duplication).
2. Run the required verification commands (e.g., `go test -race ./...`, `task verify`, linters, builds) directly and inspect exact pass/fail counts and skipped tests. Never approve from memory or unverified claims.

### Step 3 — Log Structured Findings or Open Questions
Record objective, file-referenced evidence in Flowsk before transitioning state:
- **Verified Pass**: Log `"decision"` with audited scope and exact commands passed:
  ```js
  flowsk.tasks.comment("<KEY>", "Audited diff against spec; go test -race and task verify passed with 0 failures.", "decision");
  ```
- **Code Defect / Failed Gate / Missing Criterion**: Log `"blocker"` citing exact `path:line`, expected vs actual behavior, and failed command output:
  ```js
  flowsk.tasks.comment("<KEY>", "internal/skill/skill.go:180 missing catalog hash check; go test failed: ...", "blocker");
  ```
- **Spec Ambiguity or Missing Product/Architecture Decision**: Do not guess or edit `task.markdown` — run Search-Before-Ask, reuse/link existing questions, or open ONE compact structured question for `flowsk-plan` / the user:
  ```js
  const hits = flowsk.questions.search("partial skill set", { allBranches: true });
  if (hits.length > 0) return flowsk.questions.linkTask(hits[0].key, "<KEY>");
  flowsk.questions.ask({
    title: "Should partial skill installs report Installed=true?",
    mode: "single_select",
    options: [
      { id: "partial_true", label: "Yes, Installed=true / UpToDate=false", recommended: true },
      { id: "all_or_nothing", label: "No, Installed=false until all 3 exist" }
    ],
    tasks: ["<KEY>"],
    objective: "<goal-slug>"
  });
  ```

### Clarification Question Discipline (Zero Duplicates, Zero Preambles)
- **Mandatory Search-Before-Ask**: Before calling `flowsk.questions.ask(...)`, ALWAYS search across all branches (`open`, `submitted`, AND `answered`) using `flowsk_search({ scope: "questions", all_branches: true, query: "<topic keywords>" })` or `flowsk.questions.search("<topic keywords>", { allBranches: true })`.
- **Reuse & Link — Zero Duplicates**: Apply **answered** decisions directly; attach the reviewed task to an existing **open** or **submitted** (externally asked, e.g., ClickUp) question via `flowsk.questions.linkTask("<KEY-Q#>", "<TASK-KEY>")`; record externally-posted questions via `flowsk.questions.submit("<KEY-Q#>", "<external ref/note>")`; pass `tasks: ["KEY-1", "KEY-2"]` for shared questions. Server soft duplicate guard returns `ErrConflict` unless `force: true` is passed.
- **Compact, Precise, Zero Preambles**: One decision per question; single-sentence `title`; omit `context` unless needed (max 2–4 terse factual bullets, never restate options or `"Covers TASK-1..."` walls of text).
- **Structured Answer Modes by Default**: Default to `mode: "single_select"` (option box) or `mode: "multi_select"` (checkboxes) with 2–6 concise `options: [{ id, label, description?, recommended? }]`; reserve `mode: "text"` strictly for open-ended answers.

### Step 4 — Approve (`done`) or Bounce Back (`in_progress`)
- **Approve** (all acceptance criteria, governance rules, and verification commands pass with zero unresolved blocking questions):
  ```js
  flowsk.tasks.comment("<KEY>", "QA review passed: spec, governance, and verification gates verified.", "decision");
  return flowsk.tasks.done("<KEY>", "QA review approved");
  ```
- **Bounce Back** (defects found, verification failed, or a blocking question requires rework/clarification):
  ```js
  flowsk.tasks.comment("<KEY>", "Bounce back: fix missing edge-case test in internal/skill/skill_test.go.", "blocker");
  // Use move() when unleased (or when reviewing another actor's in_review handoff);
  // use release({ state: "in_progress", note }) if releasing an active claim lease you hold:
  return flowsk.tasks.move("<KEY>", "in_progress", "Returned to in_progress with review findings");
  ```

## 4. CLI Fallback Reference
```sh
flowsk status --branch <current-branch>                         # Branch-scoped board, in_review tasks & leases
flowsk search "state:review" --branch <current-branch>         # List tasks awaiting review on branch
flowsk search "type:questions token" --all-branches            # Cross-branch Search-Before-Ask dedup
flowsk goal bundle <goal-slug>                                 # Download composed goal .md blueprint
flowsk task doc <KEY>                                          # Read task .md specification
flowsk code -c 'return flowsk.questions.list({ objective: "my-goal" });'
flowsk task done <KEY> --note "QA review approved"             # Approve & close reviewed task
```
