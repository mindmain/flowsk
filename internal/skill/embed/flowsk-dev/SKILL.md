---
name: flowsk-dev
description: Validate composed goal blueprints, acquire exclusive claim leases, and implement Flowsk tasks in code without mutating planned task specifications. Activate when executing engineering tasks, implementing a Flowsk goal, or picking up ready work in a Flowsk-managed project.
---

# Flowsk Dev — Plan Validation & Implementation Mandate (`flowsk-dev`)

## 1. Core Mandate — Faithful Execution & Upfront Plan Validation
- **Implementation Role**: Under `flowsk-dev`, your mandate is to **read the authored plan, validate its technical soundness against the codebase, claim ready tasks exclusively, write & verify the code, and hand off for `flowsk-review` (or close when self-verifying)**.
- **Do NOT Rewrite Task Definitions on Gaps**: If you uncover an implementation gap, contradiction, missing dependency, or broken assumption in a goal or task specification, **DO NOT silently edit, rescope, split, or overwrite task titles, descriptions, `.md` specs, or DAG plans** (`create`, `update`, `setDoc`, `deleteDoc`). Stop before shipping broken assumptions, **log the spec ambiguity or gap durably via `flowsk.questions.ask({ title, context, task, objective })`** (and optionally add a `blocker` comment or release your lease cleanly), and report the exact gap to the user for `flowsk-plan` resolution.
- **Branch-Scoped Execution (Default Agent Isolation)**: Detect `git branch --show-current` at start. On feature branches / worktrees (anything other than `main`, `master`, `dev`, `develop`, or detached `HEAD`), ALWAYS pass `branch: "<current-branch>"` to `flowsk_digest`, `flowsk_search`, and `flowsk_execute` so you see and claim only work belonging to your branch. On `main`/`master`/`dev`/`develop`, all items remain visible by default. Pass `all_branches: true` / `{ allBranches: true }` only for explicit cross-branch dependency inspection or project-wide Search-Before-Ask.
- **Local-First State (`~/.flowsk`)**: Never create Flowsk metadata files inside Git repositories. Preserve `externalId` on tracker-synced tasks (`0=none`, `1=P1/urgent .. 4=P4/low` unified priority).

## 2. Flowsk MCP Interface (Primary)
Always use the **`flowsk` MCP server** tools before falling back to the CLI:
1. `flowsk_digest` — Inspect project state counts, active peer leases, ready queue, and blockers (pass `branch` on feature branches).
2. `flowsk_search` — Filter ready/leased tasks, existing questions, or SDK docs (`type:questions status:open token`, `state:ready is:unclaimed`, `obj:<goal-slug>`, `ext:CU-869abc`, `type:sdk`; pass `branch` by default on feature branches, `all_branches: true` for cross-branch dedup or dependency checks).
3. `flowsk_execute` — Run ES6 JavaScript against the `flowsk` SDK in **one atomic ACID transaction** (pass `branch` on feature branches):
   ```js
   // 1. Download the entire composed Goal blueprint + open/submitted/answered questions in one call:
   //    (Includes task-linked questions even when `objective` is unset on the question.)
   const blueprint = flowsk.goals.bundle("auth-session-hardening");
   const questions = flowsk.questions.list({ objective: "auth-session-hardening" });
   return { markdown: blueprint.markdown, questions };
   ```
   ```js
   // 2. Claim a ready task (returns TaskDetail with inline `markdown` AND inline `questions`
   //    containing non-dismissed open, submitted, and answered questions linked to this task):
   const task = flowsk.tasks.claim("CORE-12", 1800);
   return { markdown: task.markdown, questions: task.questions };
   // or pick the highest-priority unblocked ready task:
   // return flowsk.tasks.next({ claim: true, ttlSeconds: 1800 });
   ```
   ```js
   // 3. Search-Before-Ask across all branches, reuse/link, mark externally submitted, or log ONE compact structured question:
   const hits = flowsk.questions.search("token rotation grace", { allBranches: true });
   if (hits.length > 0) return flowsk.questions.linkTask(hits[0].key, "CORE-12");
   const q = flowsk.questions.ask({
     title: "Refresh token rotation grace window?",
     mode: "single_select",
     options: [
       { id: "60s", label: "60s sliding grace", description: "Prevents concurrent tab logouts", recommended: true },
       { id: "0s", label: "Immediate revoke", description: "Strictest single-use security" }
     ],
     tasks: ["CORE-12"],
     objective: "auth-session-hardening"
   });
   // If you posted the question externally (e.g. ClickUp) and are awaiting a client reply:
   // return flowsk.questions.submit(q.key, "Posted on ClickUp #CU-881");
   return q;
   ```
4. `flowsk_language_guide` — Retrieve exact `flowsk.*` TypeScript signatures on demand.

*(If MCP tools are unavailable in your session, run `flowsk install --yes` or use `flowsk goal bundle <slug>` / `flowsk code -c '...'`.)*

## 3. Mandatory 5-Step Developer Execution Workflow

### Step 1 — Download Composed Blueprint & Validate the Whole Plan First
1. Run `git branch --show-current`, then call `flowsk_digest` (passing `branch: "<current-branch>"` on feature branches / worktrees; omit on `main`, `master`, `dev`, `develop`). When assigned a Goal (or a task belonging to a Goal), call `flowsk.goals.bundle("<goal-slug>")` (which automatically includes both goal-linked and task-linked `open`, `submitted`, and `answered` questions) and inspect inline `task.questions` returned by `flowsk.tasks.{get,getByExternal,claim,next}` so every answered decision is applied directly without extra lookups.
2. Cross-check the blueprint against the real codebase before writing code:
   - Verify target files, types, interfaces, configs, and upstream task outputs match what the `.md` spec expects.
   - Check for architectural holes, security/ownership risks, or contradictions across sibling tasks (pass `all_branches: true` / `{ allBranches: true }` only when checking explicit cross-branch dependencies).
3. **Escalation Rule**: If any gap, conflict, or missing decision is found, **do not alter the task specifications** — record it via `flowsk.questions.ask({ title, context, task: "<KEY>", objective: "<goal-slug>" })`, report the exact findings and affected `<KEY>` to the user immediately, and pause for confirmation.

### Step 2 — Claim Exclusively Before Editing Code
- Acquire an exclusive time-bounded `ClaimLease` via `flowsk.tasks.claim("<KEY>", 1800)` or `flowsk.tasks.next({ claim: true, ttlSeconds: 1800 })`, passing `branch: "<current-branch>"` on `flowsk_execute` when on a feature branch / worktree so you only see and claim work belonging to that branch.
- **Always read inline `task.questions` right after claiming/getting a task**: apply every `answered` question decision faithfully; treat `status: "submitted"` questions as already posted externally (e.g., ClickUp) awaiting a client reply — do not duplicate or guess past them.
- Never modify code for a task leased by another active actor (`holder`), and never start a task with `blocked: true` until its upstream `dependsOn` tasks reach `done`.

### Step 3 — Implement Strictly Against `task.markdown`
- Execute the changes described in `task.markdown` (`Target Files & Symbols`, `Implementation Plan & Edge Cases`, `Acceptance & Verification`) and `acceptance` criteria while respecting repository `AGENTS.md` / `STACK.md` rules.
- Log concise factual progress or implementation notes via `flowsk.tasks.comment("<KEY>", "<note>", "progress" | "decision")` without modifying `setDoc`. If an unexpected spec ambiguity surfaces mid-flight, log `flowsk.questions.ask({ title, context, task: "<KEY>", objective: "<goal-slug>" })` instead of guessing.

### Step 4 — Run Verification Gates, Then Hand Off to `flowsk-review` (or Mark `done`)
- Run all build, test, and lint commands required by the task `.md` specification and project governance.
- **Review-Gated Handoff (`flowsk-review`)**: When a downstream `flowsk-review` QA pass is part of the workflow, release your lease cleanly to `in_review` with verification results:
  ```js
  flowsk.tasks.comment("CORE-12", "Implemented and verified with task verify; ready for flowsk-review.", "handoff");
  return flowsk.tasks.release("CORE-12", { state: "in_review", note: "Ready for flowsk-review QA gate" });
  ```
- **Self-Verifying Completion**: When no separate `flowsk-review` stage is used and every gate passes cleanly, close the task and release the lease atomically:
  ```js
  return flowsk.tasks.done("CORE-12", "Implemented and verified with task verify");
  ```

### Step 5 — Clean Handoff on Blockers or Early Stop
- If an external impediment or mid-flight plan flaw blocks completion, record context via `flowsk.tasks.comment("<KEY>", "<impediment details>", "blocker")` (and `flowsk.questions.ask({ title, context, task: "<KEY>", objective: "<goal-slug>" })` if a spec decision is missing), then release the lease cleanly (`flowsk.tasks.release("<KEY>", { state: "in_progress", note: "<handoff>" })` or `state: "blocked"` for external impediments) and report to the user.

### Clarification Question Discipline (Zero Duplicates, Zero Preambles)
- **Mandatory Search-Before-Ask**: Before calling `flowsk.questions.ask(...)`, ALWAYS search across all branches (`open`, `submitted`, AND `answered`) using `flowsk_search({ scope: "questions", all_branches: true, query: "<topic keywords>" })` or `flowsk.questions.search("<topic keywords>", { allBranches: true })`.
- **Reuse & Link — Zero Duplicates**:
  - If an **answered** question already settles the topic, apply that decision directly — do NOT ask again.
  - If an **open** or **submitted** (externally asked, e.g., on ClickUp, awaiting client reply) question already covers the topic, attach the current task via `flowsk.questions.linkTask("<KEY-Q#>", "<TASK-KEY>")` instead of opening a duplicate.
  - If you post an open question externally (e.g., on ClickUp) and are waiting for a client reply, mark it via `flowsk.questions.submit("<KEY-Q#>", "<external ref/note>")`.
  - Pass `tasks: ["KEY-1", "KEY-2"]` when a new question spans multiple tasks. The server enforces a soft duplicate guard (`ErrConflict`) listing similar questions unless `force: true` is passed for a genuinely distinct decision.
- **Compact, Precise, Zero Preambles**: One decision per question; single-sentence `title` (no filler or `"Covers TASK-1..."` preambles); omit `context` unless needed (max 2–4 terse factual bullets like `file:symbol`, never restate options).
- **Structured Answer Modes by Default**: Default to `mode: "single_select"` (option box) or `mode: "multi_select"` (checkboxes) with 2–6 concise `options: [{ id, label, description?, recommended? }]`; reserve `mode: "text"` strictly for genuinely open-ended answers.

## 4. CLI Fallback Reference
```sh
flowsk status --branch <current-branch>                         # Branch-scoped board & active leases
flowsk search "type:questions token" --all-branches            # Cross-branch Search-Before-Ask dedup
flowsk goal bundle <goal-slug>                                 # Download composed goal .md blueprint
flowsk task next --actor <agent-handle> --claim --branch <br>  # Claim next ready task on branch
flowsk task doc <KEY>                                          # Read task .md specification
flowsk task done <KEY> --note "Verified with task verify"      # Close task & release lease
```
