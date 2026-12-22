// File engine_test.go verifies the Cloudflare Code Mode pure-Go sandboxed
// JavaScript execution engine (`dop251/goja`): zero-guide ES6 scripting against
// the `flowsk` SDK, single-transaction ACID atomicity, DryRun rollback, error
// rollback guarantees, infinite-loop timeout preemption, and zero host/OS access.
package codemode_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/clickup"
	"github.com/mindmain/flowsk/internal/adapter/clickup/clickuptest"
	"github.com/mindmain/flowsk/internal/adapter/codemode"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/mdstore"
	"github.com/mindmain/flowsk/internal/adapter/volume"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

func setupCodeModeTestEnv(t *testing.T) (*codemode.Engine, *sqlite.Adapter, context.Context, uuid.UUID, uuid.UUID) {
	t.Helper()
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    ":memory:",
		EnableWAL:   true,
		ForeignKeys: true,
	})
	if err != nil {
		t.Fatalf("sqlite.NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	ctx := context.Background()
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}

	wsSvc := workspace.NewService(adapter.WorkspaceRepository(), adapter.TxManager())
	projSvc := project.NewService(adapter.ProjectRepository(), adapter.TxManager())

	wsID := uuid.New()
	actorID := uuid.New()
	authCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "claude-codemode",
	})

	ws, err := wsSvc.CreateWorkspace(authCtx, workspace.CreateWorkspaceInput{
		Slug: "default",
		Name: "Default",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	wsID = ws.ID
	authCtx = authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "claude-codemode",
	})

	proj, err := projSvc.CreateProject(authCtx, project.CreateProjectInput{
		WorkspaceID: wsID,
		Slug:        "core",
		KeyPrefix:   "CORE",
		Name:        "Core Platform",
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	eng := codemode.NewEngine(codemode.Dependencies{
		TxManager:     adapter.TxManager(),
		ProjectRepo:   adapter.ProjectRepository(),
		ObjectiveRepo: adapter.ObjectiveRepository(),
		TaskRepo:      adapter.TaskRepository(),
		QuestionRepo:  adapter.QuestionRepository(),
		WebhookRepo:   adapter.WebhookRepository(),
	})
	return eng, adapter, authCtx, wsID, proj.ID
}

// TestCodeModeEngine_EndToEndJSWorkflowAndSearch verifies that an AI agent can
// write idiomatic ES6 JavaScript using `flowsk.goals`, `flowsk.tasks`, loops,
// filtering, and `flowsk.search(...)` in a single atomic transaction.
func TestCodeModeEngine_EndToEndJSWorkflowAndSearch(t *testing.T) {
	t.Parallel()
	eng, _, ctx, wsID, projID := setupCodeModeTestEnv(t)

	script := `
		const goal = flowsk.goals.create({
			title: "Cloudflare Code Mode Rollout",
			priority: "high",
			targetDate: "2026-12-31"
		});
		const t1 = flowsk.tasks.create({
			title: "Embed pure-Go Goja sandbox",
			objective: goal.key,
			priority: "urgent",
			tags: ["codemode", "security"],
			acceptance: "Zero OS/network globals exposed"
		});
		const t2 = flowsk.tasks.create({
			title: "Add GitHub-style flowsk_search tool",
			objective: goal.key,
			priority: "high",
			dependsOn: [t1.key],
			tags: ["search", "mcp"]
		});

		flowsk.tasks.claim(t1.key, 1800);
		flowsk.tasks.comment(t1.key, "Sandbox verified with timeout interrupt", "progress");
		flowsk.tasks.done(t1.key, "All tests green");

		// Claim next ready task (should now be t2 since t1 is done!)
		const next = flowsk.tasks.next({ claim: true, ttlSeconds: 1200 });
		const doneTasks = flowsk.tasks.search("state:done #codemode");
		const inProgTasks = flowsk.tasks.search("state:in_progress");

		console.log("completed:", doneTasks.map(x => x.key).join(","));
		return {
			goalKey: goal.key,
			doneCount: doneTasks.length,
			doneKey: doneTasks[0].key,
			nextClaimedKey: next.key,
			inProgressCount: inProgTasks.length
		};
	`

	res, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           script,
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	if !res.Committed || res.DryRun {
		t.Fatalf("expected Committed=true DryRun=false, got %+v", res)
	}
	if !strings.Contains(res.Summary, "CORE-1") || !strings.Contains(res.Summary, "CORE-2") {
		t.Fatalf("expected CORE-1 and CORE-2 in summary, got:\n%s", res.Summary)
	}
	if len(res.Console) != 1 || !strings.Contains(res.Console[0], "completed: CORE-1") {
		t.Fatalf("unexpected console logs: %+v", res.Console)
	}
}

// TestCodeModeEngine_DryRunAndErrorRollbackGuarantees verifies that DryRun
// simulates full JS execution without persisting writes, and runtime JS errors
// roll back all earlier mutations in the same script.
func TestCodeModeEngine_DryRunAndErrorRollbackGuarantees(t *testing.T) {
	t.Parallel()
	eng, adapter, ctx, wsID, projID := setupCodeModeTestEnv(t)

	// 1. DryRun creates tasks and returns keys, then rolls back cleanly.
	dryRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DryRun:           true,
		Script: `
			const a = flowsk.tasks.create({ title: "Simulated task", priority: "medium" });
			return a.key;
		`,
	})
	if err != nil {
		t.Fatalf("DryRun Execute failed: %v", err)
	}
	if dryRes.Committed || !dryRes.DryRun || !strings.Contains(dryRes.Summary, "CORE-1") {
		t.Fatalf("unexpected DryRun result: %+v", dryRes)
	}

	taskSvc := task.NewService(adapter.TaskRepository(), adapter.TxManager())
	remaining, err := taskSvc.PollWorkQueue(ctx, task.AgentWorkQueueFilter{WorkspaceID: wsID, ProjectID: projID, Limit: 50})
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 persisted tasks after DryRun, got len=%d err=%v", len(remaining), err)
	}

	// 2. Runtime JS exception after mutating must roll back the entire ACID transaction!
	_, err = eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			flowsk.tasks.create({ title: "Should roll back on throw" });
			throw new Error("simulated mid-script failure");
		`,
	})
	if err == nil {
		t.Fatal("expected error when JS script throws")
	}
	remaining, err = taskSvc.PollWorkQueue(ctx, task.AgentWorkQueueFilter{WorkspaceID: wsID, ProjectID: projID, Limit: 50})
	if err != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 persisted tasks after JS throw rollback, got len=%d err=%v", len(remaining), err)
	}
}

// TestCodeModeEngine_SandboxIsolationAndInfiniteLoopTimeout verifies that
// dangerous host globals (`process`, `require`, `fetch`) are undefined and
// runaway loops (`while (true) {}`) are preempted cleanly by Timeout.
func TestCodeModeEngine_SandboxIsolationAndInfiniteLoopTimeout(t *testing.T) {
	t.Parallel()
	eng, _, ctx, wsID, projID := setupCodeModeTestEnv(t)

	isoRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			return {
				hasProcess: typeof process !== "undefined",
				hasRequire: typeof require !== "undefined",
				hasFetch: typeof fetch !== "undefined"
			};
		`,
	})
	if err != nil {
		t.Fatalf("isolation check failed: %v", err)
	}
	if strings.Contains(isoRes.Summary, "true") {
		t.Fatalf("expected zero Node/browser host globals in sandbox, got: %s", isoRes.Summary)
	}

	start := time.Now()
	_, err = eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Timeout:          80 * time.Millisecond,
		Script:           `while (true) {}`,
	})
	if err == nil {
		t.Fatal("expected timeout error on infinite loop")
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("expected infinite loop interrupt within 2s, took %s", elapsed)
	}

	if err := codemode.ValidateSyntax(`const t = flowsk.tasks.create({ title: "Valid ES6" }); return t.key;`); err != nil {
		t.Fatalf("expected valid ES6 syntax to pass ValidateSyntax, got: %v", err)
	}
	if err := codemode.ValidateSyntax(`const = ;`); err == nil {
		t.Fatal("expected invalid ES6 syntax to fail ValidateSyntax")
	}
}

func TestCodeModeEngine_MarkdownDocsAndGoalsLifecycle(t *testing.T) {
	t.Parallel()
	_, adapter, ctx, wsID, projID := setupCodeModeTestEnv(t)

	mdRoot := t.TempDir()
	store, err := mdstore.NewFileStore(mdRoot)
	if err != nil {
		t.Fatalf("mdstore.NewFileStore: %v", err)
	}

	eng := codemode.NewEngine(codemode.Dependencies{
		TxManager:     adapter.TxManager(),
		ProjectRepo:   adapter.ProjectRepository(),
		ObjectiveRepo: adapter.ObjectiveRepository(),
		TaskRepo:      adapter.TaskRepository(),
		QuestionRepo:  adapter.QuestionRepository(),
		MarkdownStore: store,
	})

	// 1. DryRun with markdown attachment must NOT write any .md file to disk!
	_, err = eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DryRun:           true,
		Script: `
			const t = flowsk.tasks.create({
				title: "Simulated spec task",
				state: "backlog",
				markdown: "# Simulated Spec\nShould never hit disk"
			});
			return flowsk.tasks.getDoc(t.key);
		`,
	})
	if err != nil {
		t.Fatalf("DryRun with markdown failed: %v", err)
	}
	scanAfterDry, err := store.ScanTaskMarkdown(ctx, wsID)
	if err != nil || len(scanAfterDry.ValidIDs) != 0 {
		t.Fatalf("expected 0 disk .md files after DryRun, got %+v (err=%v)", scanAfterDry, err)
	}

	// 2. Committed script creates milestone, updates status to at_risk, creates backlog task with .md, updates .md, and filters is:md.
	commitRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			const ms = flowsk.goals.create({
				title: "Real-Time Streaming v1",
				kind: "milestone",
				priority: "urgent",
				successCriteria: ["SSE hub live", "Structured Goals UI"]
			});
			const updatedMs = flowsk.goals.update(ms.key, { status: "at_risk" });

			// 1-arg flowsk.projects.setDoc(markdown) uses the active session project, and 2-arg explicit key also works.
			flowsk.projects.setDoc("# Initial Charter");
			flowsk.projects.setDoc("CORE", "# Core Architecture\n\nGo channels + SSE");
			const t1 = flowsk.tasks.create({
				title: "Implement Go channel EventBroker",
				state: "backlog",
				objective: ms.key,
				markdown: "# EventBroker Spec\n\n- Buffered per-workspace channels"
			});
			const docBefore = flowsk.tasks.getDoc(t1.key);
			flowsk.tasks.setDoc(t1.key, docBefore.markdown + "\n- Heartbeat ping frames");
			const mdTasks = flowsk.tasks.search("is:md");

			return {
				milestoneKind: updatedMs.kind,
				milestoneStatus: updatedMs.status,
				taskKey: t1.key,
				hasDoc: t1.hasMarkdownDoc,
				mdMatchCount: mdTasks.length,
				projDoc: flowsk.projects.getDoc("CORE").hasMarkdownDoc
			};
		`,
	})
	if err != nil {
		t.Fatalf("Committed Execute failed: %v", err)
	}
	for _, want := range []string{`"milestoneKind":"milestone"`, `"milestoneStatus":"at_risk"`, `"mdMatchCount":1`, `"projDoc":true`} {
		if !strings.Contains(commitRes.Summary, want) {
			t.Fatalf("expected %s in summary, got:\n%s", want, commitRes.Summary)
		}
	}

	scanAfterCommit, err := store.ScanTaskMarkdown(ctx, wsID)
	if err != nil || len(scanAfterCommit.ValidIDs) != 1 {
		t.Fatalf("expected 1 persisted task .md file on disk, got %+v (err=%v)", scanAfterCommit, err)
	}
	diskContent, err := store.ReadTaskMarkdown(ctx, wsID, scanAfterCommit.ValidIDs[0])
	if err != nil || !strings.Contains(diskContent, "Heartbeat ping frames") {
		t.Fatalf("unexpected persisted task markdown content: %q (err=%v)", diskContent, err)
	}
}

// TestCodeModeEngine_ArchivedSearchLargeProjectAndAssigneeFallback verifies:
//   - >100 tasks in a project are not truncated in tasks.list(), goals.list(), or flowsk.board()
//   - StatusArchived is excluded on unfiltered searches/boards and included when explicitly requested
//   - @actor / assignee: filters match task.AssigneeActorID via GetTask fallback when unclaimed
func TestCodeModeEngine_ArchivedSearchLargeProjectAndAssigneeFallback(t *testing.T) {
	t.Parallel()
	eng, adapter, ctx, wsID, projID := setupCodeModeTestEnv(t)

	otherAssignee := uuid.New()
	taskSvc := task.NewService(adapter.TaskRepository(), adapter.TxManager())
	assignedTask, err := taskSvc.CreateTask(ctx, task.CreateTaskInput{
		WorkspaceID:     wsID,
		ProjectID:       projID,
		Kind:            task.KindFeature,
		Title:           "Pre-assigned unclaimed task",
		Status:          task.StatusReady,
		Priority:        task.PriorityHigh,
		AssigneeActorID: &otherAssignee,
	})
	if err != nil {
		t.Fatalf("CreateTask assigned: %v", err)
	}

	res, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Timeout:          20 * time.Second,
		Script: `
			const g = flowsk.goals.create({ title: "Scale Past 100 Tasks" });
			for (let i = 0; i < 110; i++) {
				flowsk.tasks.create({
					title: "Bulk task " + i,
					objective: g.key,
					state: i < 5 ? "done" : "ready",
					tags: ["bulk"]
				});
			}
			const selfAssigned = flowsk.tasks.create({
				title: "Self-assigned task",
				assignee: "claude-codemode"
			});
			const arch = flowsk.tasks.create({ title: "Archived historical task" });
			flowsk.tasks.move(arch.key, "archived", "Done long ago");

			const openList = flowsk.tasks.list();
			const archState = flowsk.tasks.search("state:archived");
			const archIs = flowsk.tasks.search("is:archived");
			const archList = flowsk.tasks.list({ state: "archived" });
			const goals = flowsk.goals.list();
			const byUUID = flowsk.tasks.search("assignee:` + otherAssignee.String() + `");
			const byHandle = flowsk.tasks.search("@claude-codemode");

			return {
				openCount: openList.length,
				archStateCount: archState.length,
				archIsCount: archIs.length,
				archListCount: archList.length,
				goalTotal: goals[0].totalTasks,
				goalCompleted: goals[0].completedTasks,
				byUUIDKey: byUUID.length === 1 ? byUUID[0].key : "",
				byHandleKey: byHandle.length === 1 ? byHandle[0].key : "",
				selfKey: selfAssigned.key
			};
		`,
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	outMap, ok := res.Value.(map[string]any)
	if !ok {
		t.Fatalf("expected map Value, got %T: %+v", res.Value, res.Value)
	}
	// 1 pre-assigned + 110 bulk + 1 self-assigned = 112 non-archived tasks (archived excluded by default!).
	if outMap["openCount"] != int64(112) {
		t.Fatalf("expected openCount=112 (>100 without truncation, excluding archived), got %v", outMap["openCount"])
	}
	if outMap["archStateCount"] != int64(1) || outMap["archIsCount"] != int64(1) || outMap["archListCount"] != int64(1) {
		t.Fatalf("expected archived search counts to equal 1, got %+v", outMap)
	}
	if outMap["goalTotal"] != int64(110) || outMap["goalCompleted"] != int64(5) {
		t.Fatalf("expected goal rollup 5/110 without truncation, got %+v", outMap)
	}
	if outMap["byUUIDKey"] != assignedTask.Key {
		t.Fatalf("expected assignee UUID search to match %s, got %v", assignedTask.Key, outMap["byUUIDKey"])
	}
	if outMap["byHandleKey"] != outMap["selfKey"] {
		t.Fatalf("expected @claude-codemode search to match %v, got %v", outMap["selfKey"], outMap["byHandleKey"])
	}
}

// TestCodeModeEngine_CaughtDomainErrorAndCyclicReturnRollback verifies:
//   - Caught SDK errors inside JS try/catch do not leak as stale domain errors when a plain JS Error is thrown later
//   - Cyclic JS return objects fail JSON validation inside the transaction and roll back all writes
func TestCodeModeEngine_CaughtDomainErrorAndCyclicReturnRollback(t *testing.T) {
	t.Parallel()
	eng, adapter, ctx, wsID, projID := setupCodeModeTestEnv(t)

	// 1. Caught ErrNotFound followed by plain JS Error must return ErrValidation, NOT ErrNotFound.
	_, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			try {
				flowsk.tasks.get("CORE-9999");
			} catch (ignored) {}
			throw new Error("plain custom js failure");
		`,
	})
	if err == nil {
		t.Fatal("expected error from plain JS throw")
	}
	if errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("stale ErrNotFound leaked across JS try/catch: %v", err)
	}
	if !errors.Is(err, errs.ErrValidation) || !strings.Contains(err.Error(), "plain custom js failure") {
		t.Fatalf("expected ErrValidation with plain JS message, got: %v", err)
	}

	// 2. Uncaught SDK ErrNotFound still propagates ErrNotFound.
	_, err = eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           `return flowsk.tasks.get("CORE-9999");`,
	})
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected uncaught tasks.get to return ErrNotFound, got: %v", err)
	}

	// 3. Cyclic return object must fail inside WithTransaction and roll back earlier mutations.
	_, err = eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			flowsk.tasks.create({ title: "Must roll back on cyclic return" });
			const cyc = { ok: true };
			cyc.self = cyc;
			return cyc;
		`,
	})
	if !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for cyclic return value, got: %v", err)
	}
	taskSvc := task.NewService(adapter.TaskRepository(), adapter.TxManager())
	remaining, qErr := taskSvc.PollWorkQueue(ctx, task.AgentWorkQueueFilter{WorkspaceID: wsID, ProjectID: projID, Limit: 50})
	if qErr != nil || len(remaining) != 0 {
		t.Fatalf("expected 0 tasks after cyclic return rollback, got len=%d err=%v", len(remaining), qErr)
	}
}

// TestCodeModeEngine_SDKParameterAndErrorFidelity verifies project key normalization,
// RFC3339 & clearable targetDate, unfabricated & clearable slices, selective tasks.unblock,
// tasks.block status transition, upsertExternal kind/objective/parent/dependsOn,
// goals.close note, tasks.ready(limit), tasks.list({limit}), and flowsk.board(opts).
func TestCodeModeEngine_SDKParameterAndErrorFidelity(t *testing.T) {
	t.Parallel()
	eng, _, ctx, wsID, projID := setupCodeModeTestEnv(t)

	// Malformed targetDate must fail with ErrValidation instead of silently dropping.
	_, badDateErr := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           `return flowsk.goals.create({ title: "Bad Date", targetDate: "not-a-date" });`,
	})
	if !errors.Is(badDateErr, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for malformed targetDate, got: %v", badDateErr)
	}

	// Missing or undefined markdown arguments in setDoc must throw a TypeError and roll back!
	for _, badDocScript := range []string{
		`return flowsk.projects.setDoc();`,
		`return flowsk.projects.setDoc("CORE", undefined);`,
		`return flowsk.projects.setDoc(123);`,
		`const t = flowsk.tasks.create({ title: "Doc Check" }); return flowsk.tasks.setDoc(t.key);`,
		`const t = flowsk.tasks.create({ title: "Doc Check" }); return flowsk.tasks.setDoc(t.key, undefined);`,
	} {
		if _, badDocErr := eng.Execute(ctx, codemode.ExecuteInput{
			WorkspaceID:      wsID,
			DefaultProjectID: &projID,
			Script:           badDocScript,
		}); !errors.Is(badDocErr, errs.ErrValidation) {
			t.Fatalf("expected ErrValidation (JS TypeError) for %q, got: %v", badDocScript, badDocErr)
		}
	}

	res, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Timeout:          20 * time.Second,
		Script: `
			// 1. Auto-generated project keys normalize safely, and priority scale (0..4) is unified across goals & tasks.
			const p1 = flowsk.projects.create({ name: "v1-api" });
			const p2 = flowsk.projects.create({ name: "123-svc" });
			const p3 = flowsk.projects.create({ name: "x" });
			const prioGoalNum = flowsk.goals.create({ title: "Numeric P1 Goal", priority: 1 });
			const prioGoalStr = flowsk.goals.create({ title: "Urgent P1 Goal", priority: "urgent" });
			const prioTaskNum = flowsk.tasks.create({ title: "Numeric P1 Task", priority: 1 });
			const prioTaskP1 = flowsk.tasks.create({ title: "Token P1 Task", priority: "p1" });
			const prioTaskUrg = flowsk.tasks.create({ title: "Urgent P1 Task", priority: "urgent" });
			const prioTaskNone = flowsk.tasks.create({ title: "Unprioritized Task", priority: 0 });

			// 2. Goals: omitted successCriteria stays empty, RFC3339 targetDate works, "" clears targetDate, [] clears criteria, close records note.
			const g1 = flowsk.goals.create({
				title: "Q4 API Stability",
				targetDate: "2026-12-31T23:59:59Z"
			});
			const g1InitialCriteriaLen = g1.successCriteria.length;
			const g1InitialTarget = g1.targetDate;
			const g1WithCriteria = flowsk.goals.update(g1.key, {
				successCriteria: ["Zero 5xx"],
				targetDate: ""
			});
			const g1Cleared = flowsk.goals.update(g1.key, {
				successCriteria: []
			});
			const g2 = flowsk.goals.create({ title: "Secondary Goal" });

			// 3. upsertExternal respects kind, objective, parent, dependsOn, and slice clearing.
			const epic = flowsk.tasks.create({ title: "Parent Epic", kind: "epic", objective: g1.key });
			const depA = flowsk.tasks.create({ title: "Blocker A", objective: g1.key });
			const depB = flowsk.tasks.create({ title: "Blocker B", objective: g2.key });

			const extCreated = flowsk.tasks.upsertExternal({
				externalId: "LIN-100",
				kind: "bug",
				title: "External bug",
				tags: ["sync", "bug"],
				acceptance: ["Check A"]
			});
			const extUpdated = flowsk.tasks.upsertExternal({
				externalId: "LIN-100",
				kind: "chore",
				title: "External chore",
				objective: g1.key,
				parent: epic.key,
				dependsOn: [depA.key],
				tags: [],
				acceptance: []
			});

			// 4. Selective dependency block & unblock (keeps workflow status "ready" with blocked=true) vs external impediment block (transitions to "blocked").
			const target = flowsk.tasks.create({ title: "Target work", objective: g1.key });
			const blockedTarget = flowsk.tasks.block(target.key, "Waiting on A and B", [depA.key, depB.key]);
			const afterPartialUnblock = flowsk.tasks.unblock(target.key, [depA.key]);
			const afterFullUnblock = flowsk.tasks.unblock(target.key, [depB.key]);
			const impedimentTarget = flowsk.tasks.create({ title: "External Impediment", objective: g1.key });
			const externallyBlocked = flowsk.tasks.block(impedimentTarget.key, "Waiting on third-party API credentials");
			const externallyUnblocked = flowsk.tasks.unblock(impedimentTarget.key);

			// 5. Ready limit, list limit, board options, and goals.close(note).
			const readyLimited = flowsk.tasks.ready(2);
			const listLimited = flowsk.tasks.list({ limit: 2 });
			flowsk.tasks.done(depB.key, "Finished B");
			const boardOpen = flowsk.board({ includeCompleted: false });
			const boardAll = flowsk.board({ includeCompleted: true });
			const boardObj = flowsk.board({ includeCompleted: true, objective: g2.key });
			const closedGoal = flowsk.goals.close(g2.key, "Shipped secondary milestone");

			return {
				p1Key: p1.key,
				p2Key: p2.key,
				p3Key: p3.key,
				prioUnifiedOk: prioGoalNum.priority === 1 && prioGoalStr.priority === 1 && prioTaskNum.priority === 1 && prioTaskP1.priority === 1 && prioTaskUrg.priority === 1 && prioTaskNone.priority === 0,
				g1InitialCriteriaLen,
				g1InitialTarget,
				g1ClearedTarget: g1WithCriteria.targetDate,
				g1ClearedCriteriaLen: g1Cleared.successCriteria.length,
				extCreatedKind: extCreated.kind,
				extUpdatedKind: extUpdated.kind,
				extUpdatedObj: extUpdated.objective,
				extUpdatedParent: extUpdated.parent,
				extUpdatedBlocked: extUpdated.blocked,
				extUpdatedTagsLen: extUpdated.tags.length,
				extUpdatedAccLen: extUpdated.acceptance.length,
				blockedStatus: blockedTarget.status,
				blockedFlag: blockedTarget.blocked,
				partialUnblockBlocked: afterPartialUnblock.blocked,
				fullUnblockBlocked: afterFullUnblock.blocked,
				fullUnblockStatus: afterFullUnblock.status,
				externalBlockedStatus: externallyBlocked.status,
				externalUnblockedStatus: externallyUnblocked.status,
				readyLen: readyLimited.length,
				listLen: listLimited.length,
				boardOpenCount: boardOpen.tasks.length,
				boardAllCount: boardAll.tasks.length,
				boardObjTasksCount: boardObj.tasks.length,
				closedStatus: closedGoal.status,
				closedSummary: closedGoal.summary
			};
		`,
	})
	if err != nil {
		t.Fatalf("Execute failed: %v", err)
	}
	m := res.Value.(map[string]any)
	if m["p1Key"] != "V1API" || m["p2Key"] != "P123SVC" || m["p3Key"] != "PRJ" {
		t.Fatalf("unexpected normalized project keys: p1=%v p2=%v p3=%v", m["p1Key"], m["p2Key"], m["p3Key"])
	}
	if m["g1InitialCriteriaLen"] != int64(0) || m["g1InitialTarget"] != "2026-12-31" || m["g1ClearedTarget"] != nil || m["g1ClearedCriteriaLen"] != int64(0) {
		t.Fatalf("unexpected goal targetDate/criteria lifecycle: %+v", m)
	}
	if m["extCreatedKind"] != "bug" || m["extUpdatedKind"] != "chore" || m["extUpdatedObj"] != "q4-api-stability" ||
		m["extUpdatedBlocked"] != true || m["extUpdatedTagsLen"] != int64(0) || m["extUpdatedAccLen"] != int64(0) {
		t.Fatalf("unexpected upsertExternal behavior: %+v", m)
	}
	if m["prioUnifiedOk"] != true {
		t.Fatalf("expected unified 0..4 priority scale across goals and tasks, got %+v", m)
	}
	if m["blockedStatus"] != "ready" || m["blockedFlag"] != true || m["partialUnblockBlocked"] != true ||
		m["fullUnblockBlocked"] != false || m["fullUnblockStatus"] != "ready" ||
		m["externalBlockedStatus"] != "blocked" || m["externalUnblockedStatus"] != "ready" {
		t.Fatalf("unexpected block/unblock transitions: %+v", m)
	}
	if m["readyLen"] != int64(2) || m["listLen"] != int64(2) {
		t.Fatalf("expected ready(2) and list({limit:2}) to return 2 items, got ready=%v list=%v", m["readyLen"], m["listLen"])
	}
	if m["boardAllCount"].(int64) <= m["boardOpenCount"].(int64) || m["boardObjTasksCount"] != int64(1) {
		t.Fatalf("unexpected board filtering: open=%v all=%v obj=%v", m["boardOpenCount"], m["boardAllCount"], m["boardObjTasksCount"])
	}
	if m["closedStatus"] != "achieved" || !strings.Contains(m["closedSummary"].(string), "Shipped secondary milestone") {
		t.Fatalf("unexpected goals.close result: status=%v summary=%v", m["closedStatus"], m["closedSummary"])
	}

	// Verify lastSignalAt lifecycle in Code Mode: create sets it, move to in_review updates it, done freezes it.
	sigCreateRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           `return flowsk.tasks.create({ title: "Signal Tracked Task", state: "ready" });`,
	})
	if err != nil {
		t.Fatalf("Execute signal create failed: %v", err)
	}
	sigMap := sigCreateRes.Value.(map[string]any)
	taskKey, _ := sigMap["key"].(string)
	sig0, _ := sigMap["lastSignalAt"].(string)
	if sig0 == "" {
		t.Fatalf("expected non-empty lastSignalAt on created task, got %+v", sigMap)
	}

	time.Sleep(2 * time.Millisecond)
	sigReviewRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           fmt.Sprintf(`return flowsk.tasks.move(%q, "in_review");`, taskKey),
	})
	if err != nil {
		t.Fatalf("Execute signal move(in_review) failed: %v", err)
	}
	sig1, _ := sigReviewRes.Value.(map[string]any)["lastSignalAt"].(string)
	if sig1 == "" || sig1 == sig0 {
		t.Fatalf("expected move(in_review) to advance lastSignalAt (was %q, got %q)", sig0, sig1)
	}

	time.Sleep(2 * time.Millisecond)
	sigDoneRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           fmt.Sprintf(`return flowsk.tasks.done(%q, "Verified");`, taskKey),
	})
	if err != nil {
		t.Fatalf("Execute signal done failed: %v", err)
	}
	sig2, _ := sigDoneRes.Value.(map[string]any)["lastSignalAt"].(string)
	if sig2 != sig1 {
		t.Fatalf("expected tasks.done NOT to advance lastSignalAt (want %q, got %q)", sig1, sig2)
	}
}

func TestCodeModeEngine_GoalAndProjectMarkdownBundles(t *testing.T) {
	t.Parallel()
	_, adapter, ctx, wsID, projID := setupCodeModeTestEnv(t)

	mdRoot := t.TempDir()
	store, err := mdstore.NewFileStore(mdRoot)
	if err != nil {
		t.Fatalf("mdstore.NewFileStore: %v", err)
	}
	eng := codemode.NewEngine(codemode.Dependencies{
		TxManager:     adapter.TxManager(),
		ProjectRepo:   adapter.ProjectRepository(),
		ObjectiveRepo: adapter.ObjectiveRepository(),
		TaskRepo:      adapter.TaskRepository(),
		QuestionRepo:  adapter.QuestionRepository(),
		MarkdownStore: store,
	})

	res, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			flowsk.projects.setDoc("# Core Architecture Charter\n\n- Strict 3-layer separation\n- Zero host paths");
			const g = flowsk.goals.create({
				title: "Auth Session Hardening",
				slug: "auth-session-hardening",
				priority: 1,
				summary: "Replace legacy tokens with HMAC HttpOnly cookies.",
				successCriteria: ["Zero XSS surface", "Strict SameSite cookies"]
			});
			const t1 = flowsk.tasks.create({
				title: "Add HMAC cookie signer",
				objective: g.slug,
				priority: 1,
				tags: ["security", "http"],
				acceptance: ["Unit tests pass with -race"],
				markdown: "## Target Files\n- internal/transport/connectrpc/cookie.go\n\n## Details\nSign payload with SHA-256."
			});
			const t2 = flowsk.tasks.create({
				title: "Wire cookie middleware into SPA bootstrap",
				objective: g.slug,
				priority: 2,
				parent: t1.key,
				dependsOn: [t1.key],
				markdown: "## Target Files\n- internal/adapter/webui/handler.go"
			});
			const unscoped = flowsk.tasks.create({
				title: "Update Taskfile lint target",
				priority: 3,
				markdown: "## Target Files\n- Taskfile.yml"
			});

			flowsk.tasks.claim(t1.key, 1800);
			flowsk.tasks.comment(t1.key, "Chose 32-byte HKDF key derivation", "decision");
			const doneT1 = flowsk.tasks.done(t1.key, "Signer verified");

			const goalSingle = flowsk.goals.get("auth-session-hardening");
			const goalBundleAll = flowsk.goals.bundle("auth-session-hardening");
			const goalBundleOpen = flowsk.goals.getDoc("auth-session-hardening", { includeDone: false, includeProjectDoc: false });
			const projBundle = flowsk.projects.bundle({ includeDone: true });
			const claimedT2 = flowsk.tasks.claim(t2.key, 1800);

			return {
				doneT1MarkdownInline: doneT1.markdown.includes("cookie.go"),
				claimedT2MarkdownInline: claimedT2.markdown.includes("webui/handler.go"),
				goalTotal: goalSingle.totalTasks,
				goalCompleted: goalSingle.completedTasks,
				bundleAllTaskCount: goalBundleAll.tasks.length,
				bundleOpenTaskCount: goalBundleOpen.tasks.length,
				t2DependsOn: goalBundleAll.tasks[1].dependsOn,
				t1Blocks: goalBundleAll.tasks[0].blocks,
				goalMD: goalBundleAll.markdown,
				goalOpenMD: goalBundleOpen.markdown,
				projMD: projBundle.markdown,
				unscopedKey: unscoped.key
			};
		`,
	})
	if err != nil {
		t.Fatalf("Execute bundle workflow failed: %v", err)
	}
	m := res.Value.(map[string]any)
	if m["doneT1MarkdownInline"] != true || m["claimedT2MarkdownInline"] != true {
		t.Fatalf("expected inline TaskDetail.markdown on get/claim/done, got %+v", m)
	}
	if m["goalTotal"] != int64(2) || m["goalCompleted"] != int64(1) {
		t.Fatalf("unexpected goals.get counts: %+v", m)
	}
	if m["bundleAllTaskCount"] != int64(2) || m["bundleOpenTaskCount"] != int64(1) {
		t.Fatalf("unexpected bundle task counts: all=%v open=%v", m["bundleAllTaskCount"], m["bundleOpenTaskCount"])
	}
	goalMD, _ := m["goalMD"].(string)
	for _, token := range []string{
		"# Goal Blueprint: Auth Session Hardening (`auth-session-hardening`)",
		"## Project Charter (`CORE.md`)",
		"Strict 3-layer separation",
		"Zero XSS surface",
		"internal/transport/connectrpc/cookie.go",
		"internal/adapter/webui/handler.go",
		"Chose 32-byte HKDF key derivation",
	} {
		if !strings.Contains(goalMD, token) {
			t.Fatalf("expected %q in goalBundleAll.markdown, got:\n%s", token, goalMD)
		}
	}
	goalOpenMD, _ := m["goalOpenMD"].(string)
	if strings.Contains(goalOpenMD, "Project Charter") || strings.Contains(goalOpenMD, "cookie.go") || !strings.Contains(goalOpenMD, "webui/handler.go") {
		t.Fatalf("expected includeDone=false & includeProjectDoc=false to omit done task and charter, got:\n%s", goalOpenMD)
	}
	projMD, _ := m["projMD"].(string)
	if !strings.Contains(projMD, "# Project Blueprint: CORE") || !strings.Contains(projMD, "Unscoped Project Tasks") || !strings.Contains(projMD, "Taskfile.yml") {
		t.Fatalf("expected project bundle markdown to include goals and unscoped tasks, got:\n%s", projMD)
	}
}

// TestCodeModeEngine_QuestionsLifecycleAndValidation verifies the full
// `flowsk.questions` JavaScript SDK (`ask`, `create`, `get`, `list`, `update`,
// `answer`, `reopen`, `dismiss`, `delete`), `DryRun` rollback, mid-script error
// rollback, `TypeError` argument validation, multi-project resolution, and
// `flowsk.search` integration.
func TestCodeModeEngine_QuestionsLifecycleAndValidation(t *testing.T) {
	t.Parallel()
	eng, adapter, ctx, wsID, projID := setupCodeModeTestEnv(t)

	// 1. Validate TypeError on missing or invalid arguments (both uncaught and JS instanceof TypeError).
	badScripts := []string{
		`return flowsk.questions.ask();`,
		`return flowsk.questions.ask("not-an-object");`,
		`return flowsk.questions.ask({});`,
		`return flowsk.questions.ask({ title: "   " });`,
		`return flowsk.questions.ask({ title: 123 });`,
		`return flowsk.questions.ask({ title: "Valid", context: 42 });`,
		`return flowsk.questions.ask({ title: "Valid", priority: "invalid" });`,
		`return flowsk.questions.ask({ title: "Valid", priority: 9 });`,
		`return flowsk.questions.get();`,
		`return flowsk.questions.get("");`,
		`return flowsk.questions.get(42);`,
		`return flowsk.questions.list(123);`,
		`return flowsk.questions.list("open");`,
		`return flowsk.questions.list({ status: "bogus" });`,
		`return flowsk.questions.list({ limit: -1 });`,
		`return flowsk.questions.list({ limit: "2" });`,
		`return flowsk.questions.update("CORE-Q1");`,
		`return flowsk.questions.update("CORE-Q1", "bad");`,
		`return flowsk.questions.update("CORE-Q1", { title: "" });`,
		`return flowsk.questions.update("CORE-Q1", { priority: null });`,
		`return flowsk.questions.update("CORE-Q1", { objective: 123 });`,
		`return flowsk.questions.update("CORE-Q1", { task: 123 });`,
		`return flowsk.questions.answer("CORE-Q1");`,
		`return flowsk.questions.answer("CORE-Q1", "");`,
		`return flowsk.questions.answer("CORE-Q1", 123);`,
		`return flowsk.questions.reopen();`,
		`return flowsk.questions.reopen("CORE-Q1", 123);`,
		`return flowsk.questions.dismiss();`,
		`return flowsk.questions.dismiss("CORE-Q1", 123);`,
		`return flowsk.questions.delete();`,
		`return flowsk.questions.delete("");`,
		`return flowsk.questions.delete(123);`,
	}
	for _, s := range badScripts {
		_, err := eng.Execute(ctx, codemode.ExecuteInput{
			WorkspaceID:      wsID,
			DefaultProjectID: &projID,
			Script:           s,
		})
		if !errors.Is(err, errs.ErrValidation) || !strings.Contains(err.Error(), "TypeError") {
			t.Fatalf("expected ErrValidation wrapping TypeError for %q, got: %v", s, err)
		}

		// Verify JS try/catch sees a genuine JavaScript TypeError instance.
		jsCheck, jsErr := eng.Execute(ctx, codemode.ExecuteInput{
			WorkspaceID:      wsID,
			DefaultProjectID: &projID,
			Script:           fmt.Sprintf(`try { %s } catch (e) { return e instanceof TypeError; } return false;`, s),
		})
		if jsErr != nil || jsCheck.Value != true {
			t.Fatalf("expected JS instanceof TypeError for %q, got val=%v err=%v", s, jsCheck.Value, jsErr)
		}
	}

	// 2. End-to-end committed lifecycle workflow.
	res, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			const g = flowsk.goals.create({
				title: "Auth Hardening",
				slug: "auth-hardening",
				priority: "urgent"
			});
			const t1 = flowsk.tasks.create({
				title: "Implement refresh rotation",
				objective: g.slug,
				priority: "high"
			});
			const q1 = flowsk.questions.ask({
				title: "Clarify refresh token grace window",
				context: "Should old refresh tokens expire immediately or after 60s?",
				priority: "urgent",
				objective: g.slug,
				task: t1.key
			});
			const q2 = flowsk.questions.create({
				title: "Support hardware WebAuthn keys?",
				priority: 0,
				objective: g.id
			});
			const q3 = flowsk.questions.ask({
				title: "Temporary question to delete",
				priority: "low",
				task: t1.id
			});

			const gotByKey = flowsk.questions.get(q1.key.toLowerCase());
			const gotByID = flowsk.questions.get(q1.id);

			// Update title, context, priority; clear task via "" and objective via null while ignoring undefined.
			const updatedQ1 = flowsk.questions.update(q1.key, {
				title: "Clarify refresh token rotation grace window",
				priority: "high",
				objective: undefined,
				task: ""
			});
			const reattachedQ1 = flowsk.questions.update(q1.key, {
				task: t1.key,
				objective: null
			});
			const finalLinkedQ1 = flowsk.questions.update(q1.key, {
				objective: g.slug
			});

			const openBefore = flowsk.questions.list({ objective: g.slug, status: "open" });
			const byTask = flowsk.questions.list({ task: t1.key });
			const byQuery = flowsk.questions.list({ query: "grace window" });
			const limited = flowsk.questions.list({ limit: 1 });
			const zeroLimit = flowsk.questions.list({ limit: 0 });

			const answeredQ1 = flowsk.questions.answer(q1.key, "Allow a 60s clock-skew grace window.");
			const reopenedQ1 = flowsk.questions.reopen(q1.key, "Need mobile offline behavior too");
			const reansweredQ1 = flowsk.questions.answer(q1.id, "60s online, force re-auth offline.");
			const dismissedQ2 = flowsk.questions.dismiss(q2.key, "Deferred to v2 milestone");
			const deletedQ3 = flowsk.questions.delete(q3.key);

			let missingAfterDelete = false;
			try {
				flowsk.questions.get(q3.key);
			} catch (ignored) {
				missingAfterDelete = true;
			}

			const searchAll = flowsk.search("rotation");
			const searchTaskOnly = flowsk.search("state:ready");

			const webProj = flowsk.projects.create({ key: "WEB", name: "Web Console" });
			const webQ = flowsk.questions.ask({
				title: "SSR hydration boundary strategy",
				project: "WEB",
				priority: "medium"
			});

			return {
				q1Key: q1.key,
				q1Priority: q1.priority,
				q2Priority: q2.priority,
				gotKeyMatch: gotByKey.id === q1.id && gotByID.key === q1.key,
				clearedTaskKeepObj: updatedQ1.task === "" && updatedQ1.objective === g.slug && updatedQ1.priority === 2,
				clearedObjKeepTask: reattachedQ1.objective === "" && reattachedQ1.task === t1.key,
				reattachedObj: finalLinkedQ1.objective === g.slug,
				openBeforeCount: openBefore.length,
				byTaskCount: byTask.length,
				byQueryKey: byQuery.length === 1 ? byQuery[0].key : "",
				limitedLen: limited.length,
				zeroLimitLen: zeroLimit.length,
				answeredStatus: answeredQ1.status,
				answeredHasAt: answeredQ1.answeredAt !== null,
				reopenedStatus: reopenedQ1.status,
				reopenedHasNote: reopenedQ1.context.includes("Need mobile offline behavior too"),
				reopenedClearedAnswer: reopenedQ1.answer === "" && reopenedQ1.answeredAt === null,
				reansweredStatus: reansweredQ1.status,
				dismissedStatus: dismissedQ2.status,
				dismissedReason: dismissedQ2.answer,
				deletedOk: deletedQ3.deleted === true && deletedQ3.key === q3.key,
				missingAfterDelete,
				searchQuestionsCount: (searchAll.questions || []).length,
				searchTaskOnlyQuestionsCount: (searchTaskOnly.questions || []).length,
				webQKey: webQ.key,
				webQProj: webQ.project,
				webProjID: webProj.id
			};
		`,
	})
	if err != nil {
		t.Fatalf("Execute questions lifecycle failed: %v", err)
	}
	m := res.Value.(map[string]any)
	for _, boolField := range []string{
		"gotKeyMatch", "clearedTaskKeepObj", "clearedObjKeepTask", "reattachedObj",
		"answeredHasAt", "reopenedHasNote", "reopenedClearedAnswer",
		"deletedOk", "missingAfterDelete",
	} {
		if m[boolField] != true {
			t.Fatalf("expected %s=true, got %+v", boolField, m)
		}
	}
	if m["q1Key"] != "CORE-Q1" || m["q1Priority"] != int64(1) || m["q2Priority"] != int64(0) {
		t.Fatalf("unexpected created question fields: %+v", m)
	}
	if m["openBeforeCount"] != int64(2) || m["byTaskCount"] != int64(2) || m["byQueryKey"] != "CORE-Q1" ||
		m["limitedLen"] != int64(1) || m["zeroLimitLen"] != int64(0) {
		t.Fatalf("unexpected list/filter counts: %+v", m)
	}
	if m["answeredStatus"] != "answered" || m["reopenedStatus"] != "open" ||
		m["reansweredStatus"] != "answered" || m["dismissedStatus"] != "dismissed" ||
		m["dismissedReason"] != "Deferred to v2 milestone" {
		t.Fatalf("unexpected transition statuses: %+v", m)
	}
	if m["searchQuestionsCount"] != int64(1) || m["searchTaskOnlyQuestionsCount"] != int64(0) {
		t.Fatalf("unexpected flowsk.search question results: %+v", m)
	}
	if m["webQKey"] != "WEB-Q1" || m["webQProj"] != "WEB" {
		t.Fatalf("unexpected multi-project question result: %+v", m)
	}

	// 3. Verify omitted project without DefaultProjectID errors when multiple projects exist.
	_, multiProjErr := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID: wsID,
		Script:      `return flowsk.questions.ask({ title: "Ambiguous project question" });`,
	})
	if !errors.Is(multiProjErr, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation when workspace has multiple projects and no defaultProjectID, got: %v", multiProjErr)
	}

	// 4. Verify DryRun rollback and mid-script throw rollback leave question state untouched.
	qSvc := question.NewService(adapter.QuestionRepository(), adapter.TxManager())
	beforeList, err := qSvc.ListQuestions(ctx, question.ListQuestionsFilter{WorkspaceID: wsID, ProjectID: projID, Limit: 100})
	if err != nil {
		t.Fatalf("ListQuestions before DryRun: %v", err)
	}

	dryRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DryRun:           true,
		Script: `
			const dq = flowsk.questions.ask({ title: "DryRun question", priority: "urgent" });
			flowsk.questions.answer(dq.key, "Simulated answer");
			flowsk.questions.dismiss("CORE-Q1", "Simulated dismiss");
			return dq.key;
		`,
	})
	if err != nil {
		t.Fatalf("DryRun failed: %v", err)
	}
	if dryRes.Committed || !dryRes.DryRun || dryRes.Mutations != 3 {
		t.Fatalf("unexpected DryRun metadata: %+v", dryRes)
	}

	_, throwErr := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			flowsk.questions.ask({ title: "Should roll back on throw" });
			throw new Error("mid-script abort");
		`,
	})
	if throwErr == nil {
		t.Fatal("expected error from mid-script throw")
	}

	afterList, err := qSvc.ListQuestions(ctx, question.ListQuestionsFilter{WorkspaceID: wsID, ProjectID: projID, Limit: 100})
	if err != nil {
		t.Fatalf("ListQuestions after rollback: %v", err)
	}
	if len(afterList) != len(beforeList) {
		t.Fatalf("expected question count %d after DryRun/error rollback, got %d", len(beforeList), len(afterList))
	}
	coreQ1, err := qSvc.GetQuestionByIdentifier(ctx, wsID, "CORE-Q1")
	if err != nil || coreQ1.Status != question.StatusAnswered {
		t.Fatalf("expected CORE-Q1 to remain StatusAnswered after DryRun dismiss rollback, got status=%v err=%v", coreQ1.Status, err)
	}
}

// TestCodeModeEngine_BundlesIncludeAndExcludeQuestions verifies that
// `flowsk.goals.bundle` and `flowsk.projects.bundle` include open and answered
// questions by default (omitting dismissed questions from Markdown) and suppress
// question sections when `{ includeQuestions: false }` is passed.
func TestCodeModeEngine_BundlesIncludeAndExcludeQuestions(t *testing.T) {
	t.Parallel()
	eng, _, ctx, wsID, projID := setupCodeModeTestEnv(t)

	res, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			const g = flowsk.goals.create({
				title: "Question Bundle Integration",
				slug: "question-bundle-integration",
				priority: 1
			});
			const t1 = flowsk.tasks.create({
				title: "Add bundle sections",
				objective: g.slug,
				priority: 1
			});
			const qOpenGoal = flowsk.questions.ask({
				title: "Should dismissed questions appear in summary?",
				context: "Evaluating signal-to-noise in composed bundles.",
				objective: g.slug,
				task: t1.key,
				priority: "urgent"
			});
			const qAnsGoal = flowsk.questions.ask({
				title: "Where should Open Questions render?",
				context: "Before or after Task Execution Map?",
				objective: g.slug,
				task: t1.key,
				priority: "high"
			});
			flowsk.questions.answer(qAnsGoal.key, "Render before Task Execution Map so agents see decisions first.");

			const qDismissedGoal = flowsk.questions.ask({
				title: "Obsolete question on legacy API",
				objective: g.slug
			});
			flowsk.questions.dismiss(qDismissedGoal.key, "Superseded");

			const qProjectOpen = flowsk.questions.ask({
				title: "Project-wide CI concurrency limit?",
				context: "Not tied to a single goal.",
				priority: "medium"
			});

			const goalDefault = flowsk.goals.bundle(g.slug);
			const goalNoQ = flowsk.goals.bundle(g.slug, { includeQuestions: false });
			const projDefault = flowsk.projects.bundle();
			const projNoQ = flowsk.projects.bundle({ includeQuestions: false });

			return {
				goalDefaultQuestionsLen: goalDefault.questions.length,
				goalDefaultOpenCount: goalDefault.openQuestionsCount,
				goalDefaultMD: goalDefault.markdown,
				goalNoQQuestionsLen: goalNoQ.questions.length,
				goalNoQOpenCount: goalNoQ.openQuestionsCount,
				goalNoQMD: goalNoQ.markdown,
				projDefaultQuestionsLen: projDefault.questions.length,
				projDefaultOpenCount: projDefault.openQuestionsCount,
				projDefaultMD: projDefault.markdown,
				projNoQQuestionsLen: projNoQ.questions.length,
				projNoQOpenCount: projNoQ.openQuestionsCount,
				projNoQMD: projNoQ.markdown,
				openGoalKey: qOpenGoal.key,
				ansGoalKey: qAnsGoal.key,
				dismissedKey: qDismissedGoal.key,
				projOpenKey: qProjectOpen.key
			};
		`,
	})
	if err != nil {
		t.Fatalf("Execute bundle questions workflow failed: %v", err)
	}
	m := res.Value.(map[string]any)
	if m["goalDefaultQuestionsLen"] != int64(3) || m["goalDefaultOpenCount"] != int64(1) {
		t.Fatalf("unexpected goal default question counts: %+v", m)
	}
	if m["goalNoQQuestionsLen"] != int64(0) || m["goalNoQOpenCount"] != int64(0) {
		t.Fatalf("unexpected goal includeQuestions=false counts: %+v", m)
	}
	if m["projDefaultQuestionsLen"] != int64(4) || m["projDefaultOpenCount"] != int64(2) {
		t.Fatalf("unexpected project default question counts: %+v", m)
	}
	if m["projNoQQuestionsLen"] != int64(0) || m["projNoQOpenCount"] != int64(0) {
		t.Fatalf("unexpected project includeQuestions=false counts: %+v", m)
	}

	goalMD, _ := m["goalDefaultMD"].(string)
	for _, want := range []string{
		"## Open Questions",
		"Should dismissed questions appear in summary?",
		"Evaluating signal-to-noise in composed bundles.",
		"## Answered Questions & Decisions",
		"Where should Open Questions render?",
		"Render before Task Execution Map so agents see decisions first.",
	} {
		if !strings.Contains(goalMD, want) {
			t.Fatalf("expected %q in goalDefaultMD, got:\n%s", want, goalMD)
		}
	}
	for _, unwanted := range []string{
		"Obsolete question on legacy API",
		"Project-wide CI concurrency limit?",
	} {
		if strings.Contains(goalMD, unwanted) {
			t.Fatalf("did not expect %q in goalDefaultMD, got:\n%s", unwanted, goalMD)
		}
	}

	goalNoQMD, _ := m["goalNoQMD"].(string)
	if strings.Contains(goalNoQMD, "## Open Questions") || strings.Contains(goalNoQMD, "## Answered Questions & Decisions") {
		t.Fatalf("expected includeQuestions=false to omit question sections from goal bundle, got:\n%s", goalNoQMD)
	}

	projMD, _ := m["projDefaultMD"].(string)
	for _, want := range []string{
		"## Open Questions",
		"Should dismissed questions appear in summary?",
		"Project-wide CI concurrency limit?",
		"## Answered Questions & Decisions",
		"Render before Task Execution Map so agents see decisions first.",
	} {
		if !strings.Contains(projMD, want) {
			t.Fatalf("expected %q in projDefaultMD, got:\n%s", want, projMD)
		}
	}
	if strings.Contains(projMD, "Obsolete question on legacy API") {
		t.Fatalf("did not expect dismissed question in projDefaultMD, got:\n%s", projMD)
	}

	projNoQMD, _ := m["projNoQMD"].(string)
	if strings.Contains(projNoQMD, "## Open Questions") || strings.Contains(projNoQMD, "## Answered Questions & Decisions") {
		t.Fatalf("expected includeQuestions=false to omit question sections from project bundle, got:\n%s", projNoQMD)
	}
}

type testSnapshotBridge struct {
	vol           *volume.Adapter
	beforeRestore func(context.Context) error
}

func (b *testSnapshotBridge) CreateSnapshot(ctx context.Context, label string) (volume.SnapshotMetadata, error) {
	return b.vol.Snapshots().CreateSnapshot(ctx, label)
}

func (b *testSnapshotBridge) ListSnapshots(ctx context.Context) ([]volume.SnapshotMetadata, error) {
	return b.vol.Snapshots().ListSnapshots(ctx)
}

func (b *testSnapshotBridge) VerifySnapshot(ctx context.Context, snapshotID string) (volume.SnapshotVerification, error) {
	return b.vol.Snapshots().VerifySnapshot(ctx, snapshotID)
}

func (b *testSnapshotBridge) RestoreSnapshot(ctx context.Context, snapshotID string) (volume.SnapshotRestoreResult, error) {
	return b.vol.Snapshots().RestoreSnapshot(ctx, snapshotID)
}

func (b *testSnapshotBridge) PruneSnapshots(ctx context.Context, keepLatest int) (int, error) {
	return b.vol.Snapshots().PruneSnapshots(ctx, keepLatest)
}

func (b *testSnapshotBridge) BeforeRestore(ctx context.Context) error {
	if b.beforeRestore != nil {
		return b.beforeRestore(ctx)
	}
	return nil
}

// TestCodeModeEngine_SnapshotsCreateListVerifyRestorePruneAndDryRun verifies
// `flowsk.snapshots.*` end-to-end against a real file-backed SQLite WAL DB,
// DryRun non-mutation guarantees, BeforeRestore lifecycle ordering, ACID throw
// safety, and zero host path leakage in JS outputs.
func TestCodeModeEngine_SnapshotsCreateListVerifyRestorePruneAndDryRun(t *testing.T) {
	t.Parallel()

	// 1. Without SnapshotManager (in-memory DB), flowsk.snapshots.* rejects cleanly.
	memEng, _, memCtx, memWS, memProj := setupCodeModeTestEnv(t)
	if _, err := memEng.Execute(memCtx, codemode.ExecuteInput{
		WorkspaceID:      memWS,
		DefaultProjectID: &memProj,
		Script:           `return flowsk.snapshots.list();`,
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation when SnapshotManager is nil, got %v", err)
	}

	// 2. Real file-backed SQLite + SharedVolumeAdapter setup.
	volRoot := filepath.Join(t.TempDir(), "flowsk-vol")
	dbPath := filepath.Join(volRoot, "flowsk.db")
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    dbPath,
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("sqlite.NewAdapter: %v", err)
	}
	closedByTest := false
	t.Cleanup(func() {
		if !closedByTest {
			_ = adapter.Close()
		}
	})

	ctx := context.Background()
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("migrations up: %v", err)
	}

	vol, err := volume.NewSharedVolumeAdapterWithDB(volRoot, dbPath)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapterWithDB: %v", err)
	}
	if _, err := vol.EnsureLayout(ctx); err != nil {
		t.Fatalf("EnsureLayout: %v", err)
	}

	wsSvc := workspace.NewService(adapter.WorkspaceRepository(), adapter.TxManager())
	projSvc := project.NewService(adapter.ProjectRepository(), adapter.TxManager())
	actorID := uuid.New()
	authCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: uuid.New(),
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "snap-agent",
	})
	ws, err := wsSvc.CreateWorkspace(authCtx, workspace.CreateWorkspaceInput{Slug: "default", Name: "Default"})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	authCtx = authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: ws.ID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "snap-agent",
	})
	proj, err := projSvc.CreateProject(authCtx, project.CreateProjectInput{
		WorkspaceID: ws.ID,
		Slug:        "core",
		KeyPrefix:   "CORE",
		Name:        "Core",
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	beforeRestoreCalls := 0
	bridge := &testSnapshotBridge{
		vol: vol,
		beforeRestore: func(context.Context) error {
			beforeRestoreCalls++
			closedByTest = true
			return adapter.Close()
		},
	}

	eng := codemode.NewEngine(codemode.Dependencies{
		TxManager:       adapter.TxManager(),
		ProjectRepo:     adapter.ProjectRepository(),
		ObjectiveRepo:   adapter.ObjectiveRepository(),
		TaskRepo:        adapter.TaskRepository(),
		QuestionRepo:    adapter.QuestionRepository(),
		SnapshotManager: bridge,
	})

	// Seed baseline task CORE-1.
	if _, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           `return flowsk.tasks.create({ title: "Baseline Before Snapshot" }).key;`,
	}); err != nil {
		t.Fatalf("create baseline task: %v", err)
	}

	// Create 2 snapshots + verify + list via Code Mode.
	snapRes, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script: `
			const s1 = flowsk.snapshots.create("baseline");
			const s2 = flowsk.snapshots.create("second");
			const all = flowsk.snapshots.list();
			const ver = flowsk.snapshots.verify(s1.id);
			return { s1, s2, all, ver };
		`,
	})
	if err != nil {
		t.Fatalf("snapshot create/list/verify failed: %v", err)
	}
	rawJSON, err := json.Marshal(snapRes.Value)
	if err != nil {
		t.Fatalf("marshal snapRes.Value: %v", err)
	}
	if strings.Contains(string(rawJSON), volRoot) || strings.Contains(snapRes.Summary, volRoot) {
		t.Fatalf("host filesystem path leaked in flowsk.snapshots output!\njson=%s\nsummary=%s", string(rawJSON), snapRes.Summary)
	}

	var parsed struct {
		S1 struct {
			ID             string `json:"id"`
			Filename       string `json:"filename"`
			SizeBytes      int64  `json:"sizeBytes"`
			ChecksumSHA256 string `json:"checksumSha256"`
		} `json:"s1"`
		S2 struct {
			ID string `json:"id"`
		} `json:"s2"`
		All []map[string]any `json:"all"`
		Ver struct {
			Valid         bool `json:"valid"`
			ChecksumMatch bool `json:"checksumMatch"`
			IntegrityOK   bool `json:"integrityOk"`
		} `json:"ver"`
	}
	if err := json.Unmarshal(rawJSON, &parsed); err != nil {
		t.Fatalf("unmarshal parsed snapshot result: %v", err)
	}
	if parsed.S1.ID == "" || !strings.HasSuffix(parsed.S1.Filename, ".db") || strings.ContainsAny(parsed.S1.Filename, `/\`) {
		t.Fatalf("expected basename filename only, got %+v", parsed.S1)
	}
	if len(parsed.All) != 2 || !parsed.Ver.Valid || !parsed.Ver.ChecksumMatch || !parsed.Ver.IntegrityOK {
		t.Fatalf("unexpected snapshot list/verify result: %+v", parsed)
	}

	// DryRun create/restore/prune must not mutate snapshots on disk or call BeforeRestore.
	dryRes, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		DryRun:           true,
		Script: fmt.Sprintf(`
			const simCreate = flowsk.snapshots.create("sim");
			const simRestore = flowsk.snapshots.restore(%q);
			const simPrune = flowsk.snapshots.prune(1);
			return { simCreate, simRestore, simPrune };
		`, parsed.S1.ID),
	})
	if err != nil {
		t.Fatalf("DryRun snapshots failed: %v", err)
	}
	dryJSON, _ := json.Marshal(dryRes.Value)
	if strings.Contains(string(dryJSON), volRoot) || !strings.Contains(string(dryJSON), `"dryRun":true`) {
		t.Fatalf("unexpected DryRun snapshot response: %s", string(dryJSON))
	}
	if beforeRestoreCalls != 0 {
		t.Fatalf("DryRun must not invoke BeforeRestore, got %d calls", beforeRestoreCalls)
	}
	onDiskAfterDry, err := vol.Snapshots().ListSnapshots(ctx)
	if err != nil || len(onDiskAfterDry) != 2 {
		t.Fatalf("DryRun mutated disk snapshots: len=%d err=%v", len(onDiskAfterDry), err)
	}

	// Prune down to 1 snapshot (removes s2 or older; wait: create both fast so verify s1 survives or keep=1?
	// Let's keep=1 -> note s1 and s2 were created close together; verify which survived before creating post-task).
	pruneRes, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           `return flowsk.snapshots.prune(1);`,
	})
	if err != nil {
		t.Fatalf("prune failed: %v", err)
	}
	pruneJSON, _ := json.Marshal(pruneRes.Value)
	if !strings.Contains(string(pruneJSON), `"removed":1`) {
		t.Fatalf("expected removed=1 from prune(1), got %s", string(pruneJSON))
	}
	surviving, err := vol.Snapshots().ListSnapshots(ctx)
	if err != nil || len(surviving) != 1 {
		t.Fatalf("expected 1 surviving snapshot, got %d err=%v", len(surviving), err)
	}
	snapID := surviving[0].ID

	// Reject negative keepLatest cleanly.
	if _, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           `return flowsk.snapshots.prune(-1);`,
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for negative prune keepLatest, got %v", err)
	}

	// Create post-snapshot task CORE-2.
	if _, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           `return flowsk.tasks.create({ title: "After Snapshot Ephemeral" }).key;`,
	}); err != nil {
		t.Fatalf("create post-snapshot task: %v", err)
	}

	// If a script calls restore() and then throws, ACID rollback must abort restore!
	if _, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script: fmt.Sprintf(`
			flowsk.snapshots.restore(%q);
			throw new Error("abort before restore");
		`, snapID),
	}); err == nil {
		t.Fatal("expected error when JS script throws after restore")
	}
	if beforeRestoreCalls != 0 {
		t.Fatalf("rolled-back script must not invoke BeforeRestore, got %d", beforeRestoreCalls)
	}

	// Corrupt a copy snapshot and confirm verify returns valid=false & restore throws ErrValidation.
	corruptID := "corrupt-snap-test"
	if err := os.WriteFile(filepath.Join(vol.Layout().SnapshotsDir, corruptID+".db"), []byte("corrupt-bytes"), 0o600); err != nil {
		t.Fatalf("write corrupt snap: %v", err)
	}
	corruptRes, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           fmt.Sprintf(`return flowsk.snapshots.verify(%q);`, corruptID),
	})
	if err != nil {
		t.Fatalf("verify corrupt snap failed unexpectedly: %v", err)
	}
	corruptJSON, _ := json.Marshal(corruptRes.Value)
	if !strings.Contains(string(corruptJSON), `"valid":false`) || !strings.Contains(string(corruptJSON), `"integrityOk":false`) {
		t.Fatalf("expected valid=false & integrityOk=false, got %s", string(corruptJSON))
	}
	if _, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           fmt.Sprintf(`return flowsk.snapshots.restore(%q);`, corruptID),
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected restore of corrupt snapshot to fail with ErrValidation, got %v", err)
	}

	// Live restore of valid snapID via Code Mode -> invokes BeforeRestore + RestoreSnapshot.
	restoreOut, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           fmt.Sprintf(`return flowsk.snapshots.restore(%q);`, snapID),
	})
	if err != nil {
		t.Fatalf("live restore via Code Mode failed: %v", err)
	}
	restoreJSON, _ := json.Marshal(restoreOut.Value)
	if strings.Contains(string(restoreJSON), volRoot) || !strings.Contains(string(restoreJSON), `"scheduled":true`) {
		t.Fatalf("unexpected live restore response: %s", string(restoreJSON))
	}
	if beforeRestoreCalls != 1 {
		t.Fatalf("expected BeforeRestore called once, got %d", beforeRestoreCalls)
	}

	// Reopen DB on dbPath and verify CORE-1 exists and CORE-2 is gone!
	reopened, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    dbPath,
		EnableWAL:   true,
		ForeignKeys: true,
	})
	if err != nil {
		t.Fatalf("reopen restored sqlite: %v", err)
	}
	defer func() { _ = reopened.Close() }()

	reopenedEng := codemode.NewEngine(codemode.Dependencies{
		TxManager:     reopened.TxManager(),
		ProjectRepo:   reopened.ProjectRepository(),
		ObjectiveRepo: reopened.ObjectiveRepository(),
		TaskRepo:      reopened.TaskRepository(),
		QuestionRepo:  reopened.QuestionRepository(),
	})
	postRestoreCheck, err := reopenedEng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           `return flowsk.tasks.list().map(t => t.key);`,
	})
	if err != nil {
		t.Fatalf("query restored tasks: %v", err)
	}
	if !strings.Contains(postRestoreCheck.Summary, "CORE-1") || strings.Contains(postRestoreCheck.Summary, "CORE-2") {
		t.Fatalf("expected only CORE-1 after snapshot restore, got: %s", postRestoreCheck.Summary)
	}
}

func TestCodeModeEngine_ExternalMetadataAndIntegrations(t *testing.T) {
	t.Parallel()
	eng, adapter, ctx, wsID, projID := setupCodeModeTestEnv(t)

	// 1. Test external metadata round-trip on create, update, upsertExternal, list, search.
	metaOut, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			const created = flowsk.tasks.create({
				title: "Manual External Link",
				externalId: "CU-MANUAL-1",
				externalProvider: "clickup",
				externalUrl: "https://app.clickup.com/t/manual1",
				externalStatus: "to do",
				priority: "high"
			});
			const upserted = flowsk.tasks.upsertExternal({
				externalId: "CU-MANUAL-1",
				title: "Manual External Link",
				externalStatus: "in progress",
				acknowledgeExternalDrift: true
			});
			const list = flowsk.tasks.list();
			const search = flowsk.search("ext:CU-MANUAL-1").tasks;
			return { created, upserted, listItem: list[0], searchItem: search[0] };
		`,
	})
	if err != nil {
		t.Fatalf("external metadata script failed: %v", err)
	}
	metaJSON, _ := json.Marshal(metaOut.Value)
	for _, want := range []string{
		`"externalProvider":"clickup"`,
		`"externalUrl":"https://app.clickup.com/t/manual1"`,
		`"externalStatus":"in progress"`,
		`"externalUpstreamDrifted":false`,
	} {
		if !strings.Contains(string(metaJSON), want) {
			t.Fatalf("expected %s in Code Mode task output, got: %s", want, string(metaJSON))
		}
	}

	// 2. Wire mock ClickUp server & tracker deps into Code Mode Engine.
	cuSrv := clickuptest.NewServer()
	t.Cleanup(cuSrv.Close)

	txMgr := adapter.TxManager()
	projRepo := adapter.ProjectRepository()
	taskRepo := adapter.TaskRepository()
	trkRepo := adapter.TrackerRepository()
	keyAlloc := task.KeyAllocatorFunc(func(allocCtx context.Context, scope tx.Scope, wID, pID uuid.UUID) (string, error) {
		prefix, seq, seqErr := projRepo.WithScope(scope).NextTaskSequence(allocCtx, wID, pID)
		if seqErr != nil {
			return "", seqErr
		}
		return fmt.Sprintf("%s-%d", prefix, seq), nil
	})
	projSvc := project.NewService(projRepo, txMgr)
	taskSvc := task.NewServiceWithKeyAllocator(taskRepo, txMgr, keyAlloc)
	reg := tracker.NewRegistry(clickup.NewClient(clickup.Config{
		Sleep: func(_ context.Context, _ time.Duration) error { return nil },
	}))
	trkSvc := tracker.NewService(trkRepo, taskSvc, projSvc, txMgr, reg)

	if _, err := trkSvc.UpsertConnection(ctx, tracker.UpsertConnectionInput{
		WorkspaceID: wsID,
		Provider:    tracker.ProviderClickUp,
		DisplayName: "Mock ClickUp",
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  cuSrv.BaseURL(),
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	if _, err := trkSvc.UpsertProjectBinding(ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    wsID,
		ProjectID:      projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	trkEng := codemode.NewEngine(codemode.Dependencies{
		TxManager:       txMgr,
		ProjectRepo:     projRepo,
		ObjectiveRepo:   adapter.ObjectiveRepository(),
		TaskRepo:        taskRepo,
		QuestionRepo:    adapter.QuestionRepository(),
		TrackerRepo:     trkRepo,
		TrackerRegistry: reg,
	})

	// 3. flowsk.integrations.status() must redact API token completely.
	statusOut, err := trkEng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           `return flowsk.integrations.status({ project: "core" });`,
	})
	if err != nil {
		t.Fatalf("integrations.status failed: %v", err)
	}
	statusBytes, _ := json.Marshal(statusOut.Value)
	if strings.Contains(string(statusBytes), clickuptest.DefaultToken) {
		t.Fatalf("raw API token leaked in integrations.status: %s", string(statusBytes))
	}
	if !strings.Contains(string(statusBytes), `"hasApiToken":true`) || !strings.Contains(string(statusBytes), `"apiTokenHint":"pk_...EF99"`) {
		t.Fatalf("expected redacted hint in integrations.status, got: %s", string(statusBytes))
	}

	// 4. Outer DryRun: true must force dryRun: true even when script passes { dryRun: false }.
	dryOut, err := trkEng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DryRun:           true,
		Script:           `return flowsk.integrations.sync({ project: "core", dryRun: false });`,
	})
	if err != nil {
		t.Fatalf("dry-run integrations.sync failed: %v", err)
	}
	dryJSON, _ := json.Marshal(dryOut.Value)
	if !strings.Contains(string(dryJSON), `"dryRun":true`) || !strings.Contains(string(dryJSON), `"created":2`) {
		t.Fatalf("expected forced dryRun preview created=2, got: %s", string(dryJSON))
	}
	if dryOut.Committed {
		t.Fatal("expected Committed=false for outer DryRun execution")
	}
	if got := cuSrv.PutCalls(); len(got) != 0 {
		t.Fatalf("dry-run sync unexpectedly sent upstream PUTs: %+v", got)
	}
	existingCheck, err := taskSvc.GetTaskByExternalID(ctx, wsID, projID, "CU-869abc1")
	if !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected CU-869abc1 absent after dry-run, got task=%+v err=%v", existingCheck, err)
	}

	// 5. Live integrations.sync() imports ClickUp tasks and exposes metadata in tasks.get / search.
	liveOut, err := trkEng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			const res = flowsk.integrations.sync({ project: "core" });
			const t1 = flowsk.tasks.getByExternal("CU-869abc1", "core");
			return { summary: res.summary, t1 };
		`,
	})
	if err != nil {
		t.Fatalf("live integrations.sync failed: %v", err)
	}
	if !liveOut.Committed || liveOut.Mutations == 0 {
		t.Fatalf("expected committed=true mutations>0, got committed=%t mutations=%d", liveOut.Committed, liveOut.Mutations)
	}
	liveJSON, _ := json.Marshal(liveOut.Value)
	for _, want := range []string{
		`"created":2`,
		`"externalId":"CU-869abc1"`,
		`"externalProvider":"clickup"`,
		`"externalUrl":"https://app.clickup.com/t/869abc1"`,
		`"externalStatus":"to do"`,
	} {
		if !strings.Contains(string(liveJSON), want) {
			t.Fatalf("expected %s in live sync result, got: %s", want, string(liveJSON))
		}
	}
}

// TestCodeModeIntegrationsSync_SharedBindingLockConflict verifies that Code Mode
// shares tracker.BindingLocks with external sync services and uses non-blocking TryLock
// so concurrent sync attempts immediately return errs.ErrConflict instead of stalling
// inside an active SQLite single-writer transaction.
func TestCodeModeIntegrationsSync_SharedBindingLockConflict(t *testing.T) {
	t.Parallel()
	_, adapter, ctx, wsID, projID := setupCodeModeTestEnv(t)

	cuSrv := clickuptest.NewServer()
	t.Cleanup(cuSrv.Close)

	txMgr := adapter.TxManager()
	projRepo := adapter.ProjectRepository()
	taskRepo := adapter.TaskRepository()
	trkRepo := adapter.TrackerRepository()
	keyAlloc := task.KeyAllocatorFunc(func(allocCtx context.Context, scope tx.Scope, wID, pID uuid.UUID) (string, error) {
		prefix, seq, seqErr := projRepo.WithScope(scope).NextTaskSequence(allocCtx, wID, pID)
		if seqErr != nil {
			return "", seqErr
		}
		return fmt.Sprintf("%s-%d", prefix, seq), nil
	})
	projSvc := project.NewService(projRepo, txMgr)
	taskSvc := task.NewServiceWithKeyAllocator(taskRepo, txMgr, keyAlloc)
	reg := tracker.NewRegistry(clickup.NewClient(clickup.Config{
		Sleep: func(_ context.Context, _ time.Duration) error { return nil },
	}))

	sharedLocks := tracker.NewBindingLocks()
	trkSvc := tracker.NewService(trkRepo, taskSvc, projSvc, txMgr, reg).WithBindingLocks(sharedLocks)

	if _, err := trkSvc.UpsertConnection(ctx, tracker.UpsertConnectionInput{
		WorkspaceID: wsID,
		Provider:    tracker.ProviderClickUp,
		DisplayName: "Mock ClickUp",
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  cuSrv.BaseURL(),
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	binding, err := trkSvc.UpsertProjectBinding(ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    wsID,
		ProjectID:      projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	trkEng := codemode.NewEngine(codemode.Dependencies{
		TxManager:       txMgr,
		ProjectRepo:     projRepo,
		ObjectiveRepo:   adapter.ObjectiveRepository(),
		TaskRepo:        taskRepo,
		QuestionRepo:    adapter.QuestionRepository(),
		TrackerRepo:     trkRepo,
		TrackerRegistry: reg,
		TrackerLocks:    sharedLocks,
	})

	// Simulate an active background poller / RPC sync holding the shared binding lock.
	unlock, ok := sharedLocks.TryLock(binding.ID)
	if !ok {
		t.Fatal("expected initial sharedLocks.TryLock to succeed")
	}

	start := time.Now()
	_, conflictErr := trkEng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Timeout:          2 * time.Second,
		Script:           `return flowsk.integrations.sync({ project: "core" });`,
	})
	elapsed := time.Since(start)
	if !errors.Is(conflictErr, errs.ErrConflict) {
		unlock()
		t.Fatalf("expected errs.ErrConflict when binding lock is held, got err=%v", conflictErr)
	}
	if !strings.Contains(conflictErr.Error(), "tracker binding sync already in progress") {
		unlock()
		t.Fatalf("expected conflict message 'tracker binding sync already in progress', got: %v", conflictErr)
	}
	if elapsed >= 500*time.Millisecond {
		unlock()
		t.Fatalf("expected non-blocking immediate TryLock rejection, took %v", elapsed)
	}
	if _, getErr := taskSvc.GetTaskByExternalID(ctx, wsID, projID, "CU-869abc1"); !errors.Is(getErr, errs.ErrNotFound) {
		unlock()
		t.Fatalf("expected no imported tasks during conflict rejection, got err=%v", getErr)
	}

	// Releasing the shared binding lock allows subsequent Code Mode sync to succeed.
	unlock()

	okOut, err := trkEng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           `return flowsk.integrations.sync({ project: "core" });`,
	})
	if err != nil {
		t.Fatalf("integrations.sync after lock release failed: %v", err)
	}
	if !okOut.Committed || okOut.Mutations == 0 {
		t.Fatalf("expected committed=true mutations>0 after lock release, got committed=%t mutations=%d", okOut.Committed, okOut.Mutations)
	}
}

// TestCodeModeEngine_QuestionsV2ModesSearchLinkingAndDedup verifies structured
// single_select/multi_select modes, strict TypeError validation, multi-task
// linking, search qualifier parsing, soft dedup conflict + force override,
// structured answers, and bundle option rendering.
func TestCodeModeEngine_QuestionsV2ModesSearchLinkingAndDedup(t *testing.T) {
	t.Parallel()

	eng, _, ctx, wsID, projID := setupCodeModeTestEnv(t)

	badScripts := []string{
		`return flowsk.questions.ask({ title: "Bad mode", mode: "radio" });`,
		`return flowsk.questions.ask({ title: "Bad options", mode: "single_select", options: "nope" });`,
		`return flowsk.questions.ask({ title: "Too few", mode: "single_select", options: [{ label: "Only one" }] });`,
		`return flowsk.questions.ask({ title: "Bad tasks", tasks: 123 });`,
		`return flowsk.questions.ask({ title: "Bad force", force: "yes" });`,
		`return flowsk.questions.linkTask();`,
		`return flowsk.questions.linkTask("CORE-Q1");`,
		`return flowsk.questions.unlinkTask("CORE-Q1", 42);`,
		`return flowsk.questions.search(123);`,
		`return flowsk.questions.search("token", { status: "bogus" });`,
		`return flowsk.questions.answer("CORE-Q1", {});`,
	}
	for _, script := range badScripts {
		if _, err := eng.Execute(ctx, codemode.ExecuteInput{
			WorkspaceID:      wsID,
			DefaultProjectID: &projID,
			Script:           script,
		}); err == nil {
			t.Fatalf("expected error for invalid v2 script %q", script)
		}
	}

	res, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			const g = flowsk.goals.create({ title: "Auth v2", slug: "auth-v2", priority: 1 });
			const t1 = flowsk.tasks.create({ title: "Token issuer", objective: g.slug });
			const t2 = flowsk.tasks.create({ title: "Token verifier", objective: g.slug });
			const t3 = flowsk.tasks.create({ title: "Mobile client", objective: g.slug });

			const q1 = flowsk.questions.ask({
				title: "Which refresh rotation grace window?",
				objective: g.slug,
				tasks: [t1.key, t2.key],
				mode: "single_select",
				options: [
					{ id: "grace_60", label: "60s sliding grace", description: "Prevents concurrent mobile logouts", recommended: true },
					{ id: "strict_0", label: "Immediate revoke", description: "Strict single-use tokens" }
				],
				priority: "urgent"
			});

			let dupBlocked = false;
			try {
				flowsk.questions.ask({ title: "Which refresh rotation grace window?" });
			} catch (e) {
				dupBlocked = String(e).toLowerCase().includes("similar");
			}

			const qDup = flowsk.questions.ask({
				title: "Which refresh rotation grace window?",
				objective: g.slug,
				force: true
			});

			const linked = flowsk.questions.linkTask(q1.key, t3.key);
			const unlinked = flowsk.questions.unlinkTask(q1.key, t2.key);

			const searchOpen = flowsk.questions.search("status:open obj:auth-v2 mobile");
			const searchMulti = flowsk.questions.search("status:open,answered prio:urgent grace");

			const ans = flowsk.questions.answer(q1.key, {
				selected: ["grace_60"],
				note: "Emit audit event on reuse."
			});
			const searchAnswered = flowsk.questions.search("status:answered obj:auth-v2 rotation");

			const qMulti = flowsk.questions.ask({
				title: "Which OAuth providers should ship in v1?",
				objective: g.slug,
				mode: "multi_select",
				options: [
					{ id: "google", label: "Google" },
					{ id: "github", label: "GitHub" },
					{ id: "apple", label: "Apple" }
				]
			});
			const ansMulti = flowsk.questions.answer(qMulti.key, { selectedOptionIds: ["google", "github"] });

			const bundle = flowsk.goals.bundle(g.slug);
			return {
				q1Mode: q1.mode,
				q1Tasks: q1.tasks,
				dupBlocked,
				qDupKey: qDup.key,
				linkedCount: linked.tasks.length,
				unlinkedTasks: unlinked.tasks,
				searchOpenLen: searchOpen.length,
				searchMultiLen: searchMulti.length,
				ansSelected: ans.selectedOptionIds,
				ansText: ans.answer,
				searchAnsweredLen: searchAnswered.length,
				ansMultiSelected: ansMulti.selectedOptionIds,
				bundleMD: bundle.markdown,
			};
		`,
	})
	if err != nil {
		t.Fatalf("Execute v2 questions workflow failed: %v", err)
	}
	m := res.Value.(map[string]any)
	if m["q1Mode"] != "single_select" {
		t.Fatalf("expected q1Mode=single_select, got %v", m["q1Mode"])
	}
	if m["dupBlocked"] != true {
		t.Fatalf("expected soft dedup conflict to block duplicate question without force=true: %+v", m)
	}
	if m["linkedCount"] != int64(3) {
		t.Fatalf("expected linkedCount=3 after linkTask, got %v", m["linkedCount"])
	}
	if m["searchOpenLen"] != int64(1) {
		t.Fatalf("expected searchOpenLen=1 for qualifier search matching option description, got %+v", m)
	}
	if m["searchMultiLen"] != int64(1) {
		t.Fatalf("expected searchMultiLen=1 for multi-status + priority search, got %+v", m)
	}
	if m["searchAnsweredLen"] != int64(1) {
		t.Fatalf("expected searchAnsweredLen=1 after answer, got %+v", m)
	}
	if ansText, _ := m["ansText"].(string); !strings.Contains(ansText, "60s sliding grace") || !strings.Contains(ansText, "Emit audit event on reuse.") {
		t.Fatalf("unexpected structured answer text: %q", ansText)
	}
	bundleMD, _ := m["bundleMD"].(string)
	for _, want := range []string{"**Mode**: `single_select`", "(x) `grace_60` **60s sliding grace**", "*(recommended)*", "[x] `google` **Google**", "[x] `github` **GitHub**", "[ ] `apple` **Apple**"} {
		if !strings.Contains(bundleMD, want) {
			t.Fatalf("expected %q in bundleMD:\n%s", want, bundleMD)
		}
	}
}

// TestCodeModeEngine_InlineTaskQuestionsBundleTaskLinksAndSubmit verifies that
// task detail payloads expose linked non-dismissed questions inline, goal bundles
// include task-linked questions even when objective is unset, and
// flowsk.questions.submit enforces strict typing and renders cleanly in bundles/search.
func TestCodeModeEngine_InlineTaskQuestionsBundleTaskLinksAndSubmit(t *testing.T) {
	t.Parallel()
	eng, _, authCtx, wsID, projID := setupCodeModeTestEnv(t)

	res, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			const g = flowsk.goals.create({ title: "Billing Sync", slug: "billing-sync" });
			const t1 = flowsk.tasks.create({ title: "Sync invoice cutoffs", objective: g.slug, state: "ready" });

			// Task-only question (no objective set!) marked submitted externally.
			const qSub = flowsk.questions.ask({
				title: "Confirm invoice cutoff timezone",
				tasks: [t1.key],
				context: "Needs client confirmation on ClickUp."
			});
			let submitTypeErr = false;
			try {
				flowsk.questions.submit(qSub.key, 123);
			} catch (e) {
				submitTypeErr = String(e).includes("TypeError");
			}
			const submitted = flowsk.questions.submit(qSub.key, "Posted in ClickUp #CU-701");

			// Answered question linked only to task.
			const qAns = flowsk.questions.ask({
				title: "Use half-up rounding?",
				tasks: [t1.key]
			});
			flowsk.questions.answer(qAns.key, "Yes, round half-up per line.");

			// Dismissed question must NOT appear inline on task detail.
			const qDis = flowsk.questions.ask({
				title: "Legacy CSV delimiter?",
				tasks: [t1.key]
			});
			flowsk.questions.dismiss(qDis.key, "Superseded");

			const got = flowsk.tasks.get(t1.key);
			const claimed = flowsk.tasks.claim(t1.key, 600);
			const bundle = flowsk.goals.bundle(g.slug);
			const foundSub = flowsk.questions.search("status:submitted cutoff");
			const foundExternal = flowsk.questions.search("status:external ClickUp");
			return {
				submitTypeErr,
				submittedStatus: submitted.status,
				submittedNote: submitted.submittedNote,
				hasSubmittedAt: Boolean(submitted.submittedAt),
				gotQuestionKeys: got.questions.map(q => q.key).sort(),
				claimedQuestionCount: claimed.questions.length,
				bundleQuestionKeys: bundle.questions.map(q => q.key).sort(),
				bundleMD: bundle.markdown,
				foundSubLen: foundSub.length,
				foundExternalLen: foundExternal.length,
			};
		`,
	})
	if err != nil {
		t.Fatalf("Execute delivery/submitted workflow failed: %v", err)
	}
	m := res.Value.(map[string]any)
	if m["submitTypeErr"] != true {
		t.Fatalf("expected TypeError for non-string submit note, got %+v", m)
	}
	if m["submittedStatus"] != "submitted" || m["submittedNote"] != "Posted in ClickUp #CU-701" || m["hasSubmittedAt"] != true {
		t.Fatalf("unexpected submitted question fields: %+v", m)
	}
	if m["claimedQuestionCount"] != int64(2) {
		t.Fatalf("expected 2 inline active questions on claimed task (excluding dismissed), got %+v", m)
	}
	if m["foundSubLen"] != int64(1) || m["foundExternalLen"] != int64(1) {
		t.Fatalf("expected status:submitted and status:external search hits, got %+v", m)
	}
	bundleMD, _ := m["bundleMD"].(string)
	for _, want := range []string{
		"`0` open, `1` submitted, `1` answered",
		"## Submitted Questions (Awaiting External Reply)",
		"**External Note:** Posted in ClickUp #CU-701",
		"Confirm invoice cutoff timezone",
		"Yes, round half-up per line.",
	} {
		if !strings.Contains(bundleMD, want) {
			t.Fatalf("expected %q in bundleMD:\n%s", want, bundleMD)
		}
	}
}

func TestCodeModeExposesExternalRepliesReadOnlyAndNoCommentPublishVerb(t *testing.T) {
	t.Parallel()
	eng, adapter, authCtx, wsID, projID := setupCodeModeTestEnv(t)

	qSvc := question.NewService(adapter.QuestionRepository(), adapter.TxManager())
	q, err := qSvc.CreateQuestion(authCtx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Title:       "Which SLA tier applies?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	if _, err := qSvc.LinkExternalComment(authCtx, question.LinkExternalCommentInput{
		WorkspaceID:        wsID,
		QuestionID:         q.ID,
		Provider:           "clickup",
		ExternalTaskID:     "869sla1",
		ExternalCommentID:  "cu-c-1",
		ExternalCommentURL: "https://app.clickup.com/t/869sla1",
		SubmittedAt:        time.Date(2026, 12, 21, 12, 0, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("LinkExternalComment: %v", err)
	}
	if _, _, err := qSvc.SyncExternalReplies(authCtx, question.SyncExternalRepliesInput{
		WorkspaceID: wsID,
		QuestionID:  q.ID,
		Replies: []question.ExternalReply{
			{ID: "r-1", AuthorID: "202", AuthorName: "Client Lead", Body: "Gold tier", CreatedAt: time.Date(2026, 12, 21, 12, 10, 0, 0, time.UTC)},
		},
		SyncedAt: time.Date(2026, 12, 21, 12, 11, 0, 0, time.UTC),
	}); err != nil {
		t.Fatalf("SyncExternalReplies: %v", err)
	}

	res, err := eng.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DryRun:           true,
		Script: fmt.Sprintf(`
			const q = flowsk.questions.get(%q);
			const b = flowsk.projects.bundle();
			return {
				extProvider: q.externalProvider,
				extCommentId: q.externalCommentId,
				repliesLen: q.externalReplies.length,
				replyBody: q.externalReplies[0].body,
				hasPublishOnIntegrations: typeof flowsk.integrations.publishQuestionComment !== "undefined" || typeof flowsk.integrations.postComment !== "undefined",
				hasPublishOnQuestions: typeof flowsk.questions.publishClickUp !== "undefined" || typeof flowsk.questions.pushClickUp !== "undefined",
				bundleHasDiscussion: b.markdown.includes("**External Discussion (ClickUp):**") && b.markdown.includes("Gold tier"),
			};
		`, q.Identifier),
	})
	if err != nil {
		t.Fatalf("Execute read-only external replies failed: %v", err)
	}
	m := res.Value.(map[string]any)
	if m["extProvider"] != "clickup" || m["extCommentId"] != "cu-c-1" || m["repliesLen"] != int64(1) || m["replyBody"] != "Gold tier" {
		t.Fatalf("unexpected read-only external fields: %+v", m)
	}
	if m["hasPublishOnIntegrations"] != false || m["hasPublishOnQuestions"] != false {
		t.Fatalf("Code Mode must NOT expose any ClickUp comment-publishing verb: %+v", m)
	}
	if m["bundleHasDiscussion"] != true {
		t.Fatalf("expected bundle markdown to include synced External Discussion: %+v", m)
	}
}

// TestCodeModeEngine_BranchScopingAndBundles verifies default feature-branch
// isolation, base-branch pass-through (main/dev/develop/master), N:1 goals per
// branch, task & question inheritance, explicit overrides (allBranches, branch:all,
// branch:none, explicit branch), auto-tagging & null/"" clearing on writes,
// point-lookup reachability across branches, bundle filtering/headers, and strict
// TypeError checks on invalid branch/allBranches arguments.
func TestCodeModeEngine_BranchScopingAndBundles(t *testing.T) {
	t.Parallel()
	eng, _, ctx, wsID, projID := setupCodeModeTestEnv(t)

	// 1. Seed items across feat/alpha (2 goals), feat/beta (1 goal + task + external task + question), and unassigned.
	seedRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DefaultBranch:    "refs/heads/feat/alpha",
		Script: `
			const activeBranch = flowsk.branch();
			const gAlpha1 = flowsk.goals.create({ title: "Alpha One", slug: "alpha-one" });
			const gAlpha2 = flowsk.goals.create({ title: "Alpha Two", slug: "alpha-two", gitBranch: "feat/alpha" });
			const gBeta = flowsk.goals.create({ title: "Beta Goal", slug: "beta-goal", branch: "feat/beta" });
			const gNone = flowsk.goals.create({ title: "Shared Goal", slug: "shared-goal", branch: null });

			const tAlphaAuto = flowsk.tasks.create({ title: "Alpha auto-tagged", objective: gAlpha1.slug });
			const tAlphaInherit = flowsk.tasks.create({ title: "Alpha inherited", objective: gAlpha2.slug, branch: null });
			const tBeta = flowsk.tasks.create({ title: "Beta task", objective: gBeta.slug, branch: "feat/beta" });
			const tBetaExt = flowsk.tasks.upsertExternal({ externalId: "CU-BETA-1", title: "Beta external", branch: "feat/beta" });
			const tBetaExtUpd = flowsk.tasks.upsertExternal({ externalId: "CU-BETA-1", title: "Beta external updated" });
			const tNone = flowsk.tasks.create({ title: "Unbranched task", branch: "" });

			const qAlphaAuto = flowsk.questions.ask({ title: "Alpha auto question?" });
			const qAlphaInherit = flowsk.questions.create({ title: "Alpha inherit question?", task: tAlphaInherit.key, branch: null });
			const qBeta = flowsk.questions.ask({ title: "Beta question?", objective: gBeta.slug, branch: "feat/beta" });
			const qNone = flowsk.questions.ask({ title: "Shared question?", branch: null });

			return {
				activeBranch,
				gAlpha1Branch: gAlpha1.gitBranch,
				gAlpha2Branch: gAlpha2.gitBranch,
				gBetaBranch: gBeta.gitBranch,
				gNoneBranch: gNone.gitBranch,
				tAlphaAutoBranch: tAlphaAuto.gitBranch,
				tAlphaInheritBranch: tAlphaInherit.gitBranch,
				tBetaExtBranch: tBetaExt.gitBranch,
				tBetaExtUpdBranch: tBetaExtUpd.gitBranch,
				tNoneBranch: tNone.gitBranch,
				qAlphaAutoBranch: qAlphaAuto.gitBranch,
				qAlphaInheritBranch: qAlphaInherit.gitBranch,
				qBetaBranch: qBeta.gitBranch,
				qNoneBranch: qNone.gitBranch,
				tBetaKey: tBeta.key,
				qBetaKey: qBeta.key,
			};
		`,
	})
	if err != nil {
		t.Fatalf("seed Execute failed: %v", err)
	}
	sm := seedRes.Value.(map[string]any)
	if sm["activeBranch"] != "feat/alpha" || sm["gAlpha1Branch"] != "feat/alpha" || sm["gAlpha2Branch"] != "feat/alpha" ||
		sm["gBetaBranch"] != "feat/beta" || sm["gNoneBranch"] != "" || sm["tAlphaAutoBranch"] != "feat/alpha" ||
		sm["tAlphaInheritBranch"] != "" || sm["tBetaExtBranch"] != "feat/beta" || sm["tBetaExtUpdBranch"] != "feat/beta" ||
		sm["tNoneBranch"] != "" || sm["qAlphaAutoBranch"] != "feat/alpha" || sm["qAlphaInheritBranch"] != "" ||
		sm["qBetaBranch"] != "feat/beta" || sm["qNoneBranch"] != "" {
		t.Fatalf("unexpected branch auto-tagging / clearing results: %+v", sm)
	}

	// 2. Verify base branches show everything and return flowsk.branch() === "".
	for _, baseBranch := range []string{"", "main", "master", "dev", "develop"} {
		baseRes, bErr := eng.Execute(ctx, codemode.ExecuteInput{
			WorkspaceID:      wsID,
			DefaultProjectID: &projID,
			DefaultBranch:    baseBranch,
			Script: `
				return {
					branch: flowsk.branch(),
					goals: flowsk.goals.list().length,
					tasks: flowsk.tasks.list().length,
					questions: flowsk.questions.list().length,
					boardBranch: flowsk.board().branch,
					boardGoals: flowsk.board().goals.length,
					boardTasks: flowsk.board().tasks.length,
				};
			`,
		})
		if bErr != nil {
			t.Fatalf("base branch %q Execute failed: %v", baseBranch, bErr)
		}
		bm := baseRes.Value.(map[string]any)
		if bm["branch"] != "" || bm["boardBranch"] != "" || bm["goals"] != int64(4) || bm["tasks"] != int64(5) ||
			bm["questions"] != int64(4) || bm["boardGoals"] != int64(4) || bm["boardTasks"] != int64(5) {
			t.Fatalf("base branch %q unexpected unfiltered view: %+v", baseBranch, bm)
		}
	}

	// 3. Verify strict feature-branch isolation, overrides, point lookups, and bundles from feat/alpha.
	isoRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DefaultBranch:    "feat/alpha",
		Script: fmt.Sprintf(`
			const goalsDefault = flowsk.goals.list();
			const goalsAll = flowsk.goals.list({ allBranches: true });
			const goalsAllStr = flowsk.goals.list("branch:all");
			const goalsNone = flowsk.goals.list({ branch: "none" });
			const goalsBeta = flowsk.goals.list({ branch: "feat/beta" });

			const tasksDefault = flowsk.tasks.list();
			const tasksReady = flowsk.tasks.ready();
			const tasksNext = flowsk.tasks.next();
			const tasksSearchAll = flowsk.tasks.search("branch:all");
			const tasksSearchStar = flowsk.tasks.search("branch:*");
			const tasksSearchNone = flowsk.tasks.search("branch:none");
			const tasksIsUnbranched = flowsk.tasks.search("is:unbranched");
			const tasksAllObj = flowsk.tasks.list({ allBranches: true });
			const tasksBeta = flowsk.tasks.list({ branch: "feat/beta" });

			const qDefault = flowsk.questions.list();
			const qAll = flowsk.questions.list({ allBranches: true });
			const qSearchDefault = flowsk.questions.search("question");
			const qSearchAll = flowsk.questions.search("question", { allBranches: true });
			const qSearchNone = flowsk.questions.search("branch:none question");
			const qSearchBeta = flowsk.questions.search("question", { branch: "feat/beta" });

			const globalDefault = flowsk.search("");
			const globalAll = flowsk.search("branch:all");
			const boardDefault = flowsk.board();
			const boardAll = flowsk.board({ allBranches: true });

			// Point lookups must succeed across branches.
			const ptTask = flowsk.tasks.get(%q);
			const ptExt = flowsk.tasks.getByExternal("CU-BETA-1");
			const ptGoal = flowsk.goals.get("beta-goal");
			const ptQ = flowsk.questions.get(%q);
			const ptGoalBundle = flowsk.goals.bundle("beta-goal");

			const projBundleDefault = flowsk.projects.bundle();
			const projBundleAll = flowsk.projects.bundle({ allBranches: true });
			const projBundleNone = flowsk.projects.bundle({ branch: "none" });

			return {
				goalsDefaultLen: goalsDefault.length,
				goalsAllLen: goalsAll.length,
				goalsAllStrLen: goalsAllStr.length,
				goalsNoneLen: goalsNone.length,
				goalsBetaLen: goalsBeta.length,
				tasksDefaultLen: tasksDefault.length,
				tasksDefaultBranches: tasksDefault.map(t => t.gitBranch),
				tasksReadyLen: tasksReady.length,
				tasksNextBranch: tasksNext ? tasksNext.gitBranch : null,
				tasksSearchAllLen: tasksSearchAll.length,
				tasksSearchStarLen: tasksSearchStar.length,
				tasksSearchNoneLen: tasksSearchNone.length,
				tasksIsUnbranchedLen: tasksIsUnbranched.length,
				tasksAllObjLen: tasksAllObj.length,
				tasksBetaLen: tasksBeta.length,
				qDefaultLen: qDefault.length,
				qAllLen: qAll.length,
				qSearchDefaultLen: qSearchDefault.length,
				qSearchAllLen: qSearchAll.length,
				qSearchNoneLen: qSearchNone.length,
				qSearchBetaLen: qSearchBeta.length,
				globalDefaultGoals: globalDefault.goals.length,
				globalDefaultTasks: globalDefault.tasks.length,
				globalDefaultQs: globalDefault.questions.length,
				globalAllGoals: globalAll.goals.length,
				globalAllTasks: globalAll.tasks.length,
				globalAllQs: globalAll.questions.length,
				boardBranch: boardDefault.branch,
				boardGoalsLen: boardDefault.goals.length,
				boardTasksLen: boardDefault.tasks.length,
				boardAllGoalsLen: boardAll.goals.length,
				boardAllTasksLen: boardAll.tasks.length,
				pointLookupsOk: ptTask.gitBranch === "feat/beta" && ptExt.gitBranch === "feat/beta" && ptGoal.gitBranch === "feat/beta" && ptQ.gitBranch === "feat/beta",
				goalBundleHasBranch: ptGoalBundle.markdown.includes("**Branch:** \x60feat/beta\x60"),
				projBundleDefaultGoals: projBundleDefault.goals.length,
				projBundleDefaultTasks: projBundleDefault.tasks.length,
				projBundleDefaultQs: projBundleDefault.questions.length,
				projBundleDefaultHasBranch: projBundleDefault.markdown.includes("**Branch:** \x60feat/alpha\x60"),
				projBundleDefaultExcludesBeta: !projBundleDefault.markdown.includes("Beta task"),
				projBundleAllGoals: projBundleAll.goals.length,
				projBundleAllTasks: projBundleAll.tasks.length,
				projBundleNoneGoals: projBundleNone.goals.length,
				projBundleNoneTasks: projBundleNone.tasks.length,
				projBundleNoneHasHeader: projBundleNone.markdown.includes("**Branch:** \x60none\x60"),
			};
		`, sm["tBetaKey"], sm["qBetaKey"]),
	})
	if err != nil {
		t.Fatalf("isolation Execute failed: %v", err)
	}
	im := isoRes.Value.(map[string]any)
	checks := map[string]any{
		"goalsDefaultLen":               int64(2),
		"goalsAllLen":                   int64(4),
		"goalsAllStrLen":                int64(4),
		"goalsNoneLen":                  int64(1),
		"goalsBetaLen":                  int64(1),
		"tasksDefaultLen":               int64(2),
		"tasksReadyLen":                 int64(2),
		"tasksSearchAllLen":             int64(5),
		"tasksSearchStarLen":            int64(5),
		"tasksSearchNoneLen":            int64(1),
		"tasksIsUnbranchedLen":          int64(1),
		"tasksAllObjLen":                int64(5),
		"tasksBetaLen":                  int64(2),
		"qDefaultLen":                   int64(2),
		"qAllLen":                       int64(4),
		"qSearchDefaultLen":             int64(2),
		"qSearchAllLen":                 int64(4),
		"qSearchNoneLen":                int64(1),
		"qSearchBetaLen":                int64(1),
		"globalDefaultGoals":            int64(2),
		"globalDefaultTasks":            int64(2),
		"globalDefaultQs":               int64(2),
		"globalAllGoals":                int64(4),
		"globalAllTasks":                int64(5),
		"globalAllQs":                   int64(4),
		"boardBranch":                   "feat/alpha",
		"boardGoalsLen":                 int64(2),
		"boardTasksLen":                 int64(2),
		"boardAllGoalsLen":              int64(4),
		"boardAllTasksLen":              int64(5),
		"pointLookupsOk":                true,
		"goalBundleHasBranch":           true,
		"projBundleDefaultGoals":        int64(2),
		"projBundleDefaultTasks":        int64(2),
		"projBundleDefaultQs":           int64(2),
		"projBundleDefaultHasBranch":    true,
		"projBundleDefaultExcludesBeta": true,
		"projBundleAllGoals":            int64(4),
		"projBundleAllTasks":            int64(5),
		"projBundleNoneGoals":           int64(1),
		"projBundleNoneTasks":           int64(1),
		"projBundleNoneHasHeader":       true,
	}
	for k, want := range checks {
		if im[k] != want {
			t.Errorf("%s = %#v, want %#v", k, im[k], want)
		}
	}

	// 4. Verify update clearing with explicit null and "" across goals, tasks, and questions.
	updRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DefaultBranch:    "feat/alpha",
		Script: fmt.Sprintf(`
			const gCleared = flowsk.goals.update("alpha-one", { branch: null });
			const tCleared = flowsk.tasks.update(%q, { branch: "" });
			const qCleared = flowsk.questions.update(%q, { branch: null });
			return {
				g: gCleared.gitBranch,
				t: tCleared.gitBranch,
				q: qCleared.gitBranch,
			};
		`, sm["tBetaKey"], sm["qBetaKey"]),
	})
	if err != nil {
		t.Fatalf("update clear Execute failed: %v", err)
	}
	um := updRes.Value.(map[string]any)
	if um["g"] != "" || um["t"] != "" || um["q"] != "" {
		t.Fatalf("expected cleared gitBranch values to be empty, got %+v", um)
	}

	// 5. Verify strict TypeError validation on invalid branch / allBranches argument types.
	for _, badScript := range []string{
		`return flowsk.goals.create({ title: "Bad", branch: 123 });`,
		`return flowsk.tasks.create({ title: "Bad", branch: {} });`,
		`return flowsk.questions.ask({ title: "Bad", branch: true });`,
		`return flowsk.goals.list({ allBranches: "yes" });`,
		`return flowsk.tasks.list({ branch: 42 });`,
		`return flowsk.board({ allBranches: 1 });`,
		`return flowsk.projects.bundle({ branch: 99 });`,
	} {
		if _, badErr := eng.Execute(ctx, codemode.ExecuteInput{
			WorkspaceID:      wsID,
			DefaultProjectID: &projID,
			Script:           badScript,
		}); !errors.Is(badErr, errs.ErrValidation) {
			t.Fatalf("expected ErrValidation (TypeError) for %q, got %v", badScript, badErr)
		}
	}
}

func TestCodeModeEngine_WebhooksCRUDConfigAndDryRun(t *testing.T) {
	t.Parallel()
	eng, _, ctx, wsID, projID := setupCodeModeTestEnv(t)

	// 1. Dry-run create MUST return signingToken and roll back completely.
	dryRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		DryRun:           true,
		Script: `
			const cfg = flowsk.webhooks.config();
			const created = flowsk.webhooks.create({
				name: "Dry Hook",
				targetUrl: "https://hooks.internal.example/dry",
				events: ["plan.completed", "question.all_answered"]
			});
			return { cfgToken: cfg.signingToken, hookToken: created.signingToken, enabled: created.enabled, id: created.id };
		`,
	})
	if err != nil {
		t.Fatalf("DryRun create failed: %v", err)
	}
	dm := dryRes.Value.(map[string]any)
	if dm["cfgToken"] == "" || dm["cfgToken"] != dm["hookToken"] || dm["enabled"] != true {
		t.Fatalf("unexpected dry-run webhook create result: %+v", dm)
	}
	afterDry, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script:           `return flowsk.webhooks.list();`,
	})
	if err != nil {
		t.Fatalf("list after DryRun failed: %v", err)
	}
	if items, ok := afterDry.Value.([]map[string]any); ok {
		if len(items) != 0 {
			t.Fatalf("expected 0 webhooks after DryRun rollback, got %+v", items)
		}
	} else if itemsAny, ok := afterDry.Value.([]any); !ok || len(itemsAny) != 0 {
		t.Fatalf("expected 0 webhooks after DryRun rollback, got %#v", afterDry.Value)
	}

	// 2. Live CRUD cycle: create -> get -> list (no signingToken) -> update -> delete.
	liveRes, err := eng.Execute(ctx, codemode.ExecuteInput{
		WorkspaceID:      wsID,
		DefaultProjectID: &projID,
		Script: `
			const created = flowsk.webhooks.create({
				name: "Agent Hook",
				targetUrl: "https://hooks.internal.example/live",
				events: ["plan.completed"]
			});
			const fetched = flowsk.webhooks.get(created.id);
			const listed = flowsk.webhooks.list();
			const updated = flowsk.webhooks.update(created.id, {
				name: "Agent Hook Updated",
				url: "https://hooks.internal.example/v2",
				events: ["question.all_answered"],
				enabled: false
			});
			const del = flowsk.webhooks.delete(created.id);
			const afterDel = flowsk.webhooks.list();
			return {
				createdToken: created.signingToken,
				hasTokenInList: Object.prototype.hasOwnProperty.call(listed[0], "signingToken"),
				fetchedName: fetched.name,
				updatedName: updated.name,
				updatedUrl: updated.targetUrl,
				updatedEnabled: updated.enabled,
				updatedEvents: updated.events,
				deleted: del.deleted,
				remaining: afterDel.length
			};
		`,
	})
	if err != nil {
		t.Fatalf("live CRUD failed: %v", err)
	}
	lm := liveRes.Value.(map[string]any)
	if lm["createdToken"] == "" || lm["hasTokenInList"] != false {
		t.Fatalf("unexpected token visibility: %+v", lm)
	}
	if lm["fetchedName"] != "Agent Hook" || lm["updatedName"] != "Agent Hook Updated" ||
		lm["updatedUrl"] != "https://hooks.internal.example/v2" || lm["updatedEnabled"] != false ||
		lm["deleted"] != true || lm["remaining"] != int64(0) {
		t.Fatalf("unexpected CRUD results: %+v", lm)
	}

	// 3. Invalid URL/event and sandbox absence of test/rotateToken.
	for _, badScript := range []string{
		`return flowsk.webhooks.create({ name: "Bad", targetUrl: "ftp://invalid", events: ["*"] });`,
		`return flowsk.webhooks.create({ name: "Bad", targetUrl: "https://example.com/h", events: [] });`,
		`return flowsk.webhooks.create({ name: "Bad", targetUrl: "https://example.com/h", events: ["*"], enabled: "yes" });`,
		`return typeof flowsk.webhooks.test === "undefined" && typeof flowsk.webhooks.rotateToken === "undefined" ? (() => { throw new Error("ok-absent"); })() : null;`,
	} {
		_, bErr := eng.Execute(ctx, codemode.ExecuteInput{
			WorkspaceID:      wsID,
			DefaultProjectID: &projID,
			Script:           badScript,
		})
		if bErr == nil {
			t.Fatalf("expected error for %q", badScript)
		}
	}
}
