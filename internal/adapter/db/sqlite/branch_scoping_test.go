// File branch_scoping_test.go verifies SQLite persistence, base-branch visibility,
// strict feature-branch isolation, N:1 multi-goal scoping, Task and Question branch
// inheritance, ProjectDigest recomputation, unbranched filters, clear-branch updates,
// and peer SyncRepository roundtrip fidelity for logical Git branches.
package sqlite_test

import (
	"context"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

func TestSQLiteGitBranchScopingInheritanceDigestAndSync(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "branch_scoping.db")
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:               dbPath,
		EnableWAL:              true,
		ForeignKeys:            true,
		BusyTimeout:            10 * time.Second,
		Synchronous:            sqlite.SynchronousNormal,
		WALAutoCheckpointPages: 1000,
		MaxReadOpenConns:       4,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations().Up: %v", err)
	}

	wsID := uuid.New()
	projID := uuid.New()
	actorID := uuid.New()
	ctx = authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "branch-tester",
	})

	goalA1 := uuid.New()
	goalA2 := uuid.New()
	goalB := uuid.New()
	goalNone := uuid.New()

	tAInherited := uuid.New()
	tAOverrideB := uuid.New()
	tADirect := uuid.New()
	tBInherited := uuid.New()
	tNone := uuid.New()

	qADirect := uuid.New()
	qAFromGoal := uuid.New()
	qAFromTask := uuid.New()
	qBDirect := uuid.New()
	qNone := uuid.New()

	now := time.Now().UTC().Truncate(time.Millisecond)

	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := adapter.WorkspaceRepository().WithScope(scope).Create(txCtx, workspace.Workspace{
			ID: wsID, Slug: "ws-br", Name: "WS Branch",
		}); err != nil {
			return err
		}
		if err := adapter.ProjectRepository().WithScope(scope).Create(txCtx, project.Project{
			ID: projID, WorkspaceID: wsID, KeyPrefix: "BR", Slug: "br", Name: "Branch Proj", Status: project.StatusActive,
		}); err != nil {
			return err
		}

		oRepo := adapter.ObjectiveRepository().WithScope(scope)
		for _, o := range []objective.Objective{
			{ID: goalA1, WorkspaceID: wsID, ProjectID: projID, Slug: "a1", Title: "Goal A1", Kind: objective.KindGoal, Status: objective.StatusActive, GitBranch: "feat/a", CreatedBy: actorID},
			{ID: goalA2, WorkspaceID: wsID, ProjectID: projID, Slug: "a2", Title: "Goal A2", Kind: objective.KindMilestone, Status: objective.StatusActive, GitBranch: "feat/a", CreatedBy: actorID},
			{ID: goalB, WorkspaceID: wsID, ProjectID: projID, Slug: "b1", Title: "Goal B1", Kind: objective.KindGoal, Status: objective.StatusActive, GitBranch: "feat/b", CreatedBy: actorID},
			{ID: goalNone, WorkspaceID: wsID, ProjectID: projID, Slug: "unassigned", Title: "Goal None", Kind: objective.KindGoal, Status: objective.StatusActive, GitBranch: "", CreatedBy: actorID},
		} {
			if err := oRepo.Create(txCtx, o); err != nil {
				return err
			}
		}

		tRepo := adapter.TaskRepository().WithScope(scope)
		for _, tItem := range []task.Task{
			{ID: tAInherited, WorkspaceID: wsID, ProjectID: projID, ObjectiveID: &goalA1, Key: "BR-1", Title: "Task A Inherited", Status: task.StatusReady, Priority: task.PriorityHigh, GitBranch: "", CreatedBy: actorID},
			{ID: tAOverrideB, WorkspaceID: wsID, ProjectID: projID, ObjectiveID: &goalA1, Key: "BR-2", Title: "Task A Overridden To B", Status: task.StatusReady, Priority: task.PriorityMedium, GitBranch: "feat/b", CreatedBy: actorID},
			{ID: tADirect, WorkspaceID: wsID, ProjectID: projID, ObjectiveID: nil, Key: "BR-3", Title: "Task A Direct", Status: task.StatusDone, Priority: task.PriorityLow, GitBranch: "feat/a", CreatedBy: actorID},
			{ID: tBInherited, WorkspaceID: wsID, ProjectID: projID, ObjectiveID: &goalB, Key: "BR-4", Title: "Task B Inherited", Status: task.StatusReady, Priority: task.PriorityHigh, GitBranch: "", CreatedBy: actorID},
			{ID: tNone, WorkspaceID: wsID, ProjectID: projID, ObjectiveID: &goalNone, Key: "BR-5", Title: "Task Unassigned", Status: task.StatusReady, Priority: task.PriorityMedium, GitBranch: "", CreatedBy: actorID},
		} {
			if err := tRepo.Create(txCtx, tItem); err != nil {
				return err
			}
		}

		qRepo := adapter.QuestionRepository().WithScope(scope)
		for _, qItem := range []question.Question{
			{ID: qADirect, WorkspaceID: wsID, ProjectID: projID, SequenceNumber: 1, Identifier: "BR-Q1", Title: "Q A Direct", Status: question.StatusOpen, PriorityRank: 1, AnswerMode: question.AnswerModeText, AllowCustomAnswer: true, GitBranch: "feat/a", AskedByActorID: actorID},
			{ID: qAFromGoal, WorkspaceID: wsID, ProjectID: projID, ObjectiveID: &goalA2, SequenceNumber: 2, Identifier: "BR-Q2", Title: "Q A From Goal", Status: question.StatusOpen, PriorityRank: 2, AnswerMode: question.AnswerModeText, AllowCustomAnswer: true, GitBranch: "", AskedByActorID: actorID},
			{ID: qAFromTask, WorkspaceID: wsID, ProjectID: projID, TaskIDs: []uuid.UUID{tADirect}, SequenceNumber: 3, Identifier: "BR-Q3", Title: "Q A From Task", Status: question.StatusOpen, PriorityRank: 3, AnswerMode: question.AnswerModeText, AllowCustomAnswer: true, GitBranch: "", AskedByActorID: actorID},
			{ID: qBDirect, WorkspaceID: wsID, ProjectID: projID, ObjectiveID: &goalA1, SequenceNumber: 4, Identifier: "BR-Q4", Title: "Q Override B", Status: question.StatusOpen, PriorityRank: 1, AnswerMode: question.AnswerModeText, AllowCustomAnswer: true, GitBranch: "feat/b", AskedByActorID: actorID},
			{ID: qNone, WorkspaceID: wsID, ProjectID: projID, ObjectiveID: &goalNone, TaskIDs: []uuid.UUID{tNone}, SequenceNumber: 5, Identifier: "BR-Q5", Title: "Q Unassigned", Status: question.StatusOpen, PriorityRank: 4, AnswerMode: question.AnswerModeText, AllowCustomAnswer: true, GitBranch: "", AskedByActorID: actorID},
		} {
			if err := qRepo.Create(txCtx, qItem); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed branch scoping fixtures: %v", err)
	}

	// 1. Base branches ("", "main", "master", "dev", "develop") always return all items.
	for _, base := range []string{"", "main", "master", "dev", "develop", "refs/heads/main"} {
		objs, err := adapter.ObjectiveRepository().List(ctx, objective.ListObjectivesFilter{WorkspaceID: wsID, ProjectID: projID, GitBranch: base})
		if err != nil {
			t.Fatalf("ObjectiveRepository.List(%q): %v", base, err)
		}
		if len(objs) != 4 {
			t.Fatalf("base branch %q objectives = %d, want 4", base, len(objs))
		}
		tasks, err := adapter.TaskRepository().QueryCompactQueue(ctx, task.AgentWorkQueueFilter{WorkspaceID: wsID, ProjectID: projID, GitBranch: base, Limit: 50}, now)
		if err != nil {
			t.Fatalf("QueryCompactQueue(%q): %v", base, err)
		}
		if len(tasks) != 5 {
			t.Fatalf("base branch %q tasks = %d, want 5", base, len(tasks))
		}
		qs, err := adapter.QuestionRepository().List(ctx, question.ListQuestionsFilter{WorkspaceID: wsID, ProjectID: projID, GitBranch: base})
		if err != nil {
			t.Fatalf("QuestionRepository.List(%q): %v", base, err)
		}
		if len(qs) != 5 {
			t.Fatalf("base branch %q questions = %d, want 5", base, len(qs))
		}
	}

	// 2. Feature branch "feat/a" shows both N:1 goals, hides goalB and goalNone.
	objsA, err := adapter.ObjectiveRepository().List(ctx, objective.ListObjectivesFilter{WorkspaceID: wsID, ProjectID: projID, GitBranch: "feat/a"})
	if err != nil {
		t.Fatalf("ObjectiveRepository.List(feat/a): %v", err)
	}
	var objSlugsA []string
	for _, o := range objsA {
		objSlugsA = append(objSlugsA, o.Slug)
	}
	slices.Sort(objSlugsA)
	if !slices.Equal(objSlugsA, []string{"a1", "a2"}) {
		t.Fatalf("feat/a objectives = %v, want [a1 a2]", objSlugsA)
	}

	// 3. Task inheritance & override on feat/a and feat/b.
	tasksA, err := adapter.TaskRepository().QueryCompactQueue(ctx, task.AgentWorkQueueFilter{WorkspaceID: wsID, ProjectID: projID, GitBranch: "feat/a", Limit: 50}, now)
	if err != nil {
		t.Fatalf("QueryCompactQueue(feat/a): %v", err)
	}
	var taskKeysA []string
	for _, tk := range tasksA {
		taskKeysA = append(taskKeysA, tk.Key)
		if tk.GitBranch != "feat/a" {
			t.Fatalf("expected effective branch feat/a on %s, got %q", tk.Key, tk.GitBranch)
		}
	}
	slices.Sort(taskKeysA)
	if !slices.Equal(taskKeysA, []string{"BR-1", "BR-3"}) {
		t.Fatalf("feat/a tasks = %v, want [BR-1 BR-3]", taskKeysA)
	}

	tasksB, err := adapter.TaskRepository().QueryCompactQueue(ctx, task.AgentWorkQueueFilter{WorkspaceID: wsID, ProjectID: projID, GitBranch: "feat/b", Limit: 50}, now)
	if err != nil {
		t.Fatalf("QueryCompactQueue(feat/b): %v", err)
	}
	var taskKeysB []string
	for _, tk := range tasksB {
		taskKeysB = append(taskKeysB, tk.Key)
	}
	slices.Sort(taskKeysB)
	if !slices.Equal(taskKeysB, []string{"BR-2", "BR-4"}) {
		t.Fatalf("feat/b tasks = %v, want [BR-2 BR-4]", taskKeysB)
	}

	// 4. Question inheritance & direct override on feat/a.
	qsA, err := adapter.QuestionRepository().List(ctx, question.ListQuestionsFilter{WorkspaceID: wsID, ProjectID: projID, GitBranch: "feat/a"})
	if err != nil {
		t.Fatalf("QuestionRepository.List(feat/a): %v", err)
	}
	var qKeysA []string
	for _, qi := range qsA {
		qKeysA = append(qKeysA, qi.Identifier)
	}
	slices.Sort(qKeysA)
	if !slices.Equal(qKeysA, []string{"BR-Q1", "BR-Q2", "BR-Q3"}) {
		t.Fatalf("feat/a questions = %v, want [BR-Q1 BR-Q2 BR-Q3]", qKeysA)
	}

	// 5. UnbranchedOnly filters strictly to unassigned items across Objectives, Tasks, and Questions.
	objsUn, err := adapter.ObjectiveRepository().List(ctx, objective.ListObjectivesFilter{WorkspaceID: wsID, ProjectID: projID, UnbranchedOnly: true})
	if err != nil || len(objsUn) != 1 || objsUn[0].Slug != "unassigned" {
		t.Fatalf("unbranched objectives = %+v, err=%v", objsUn, err)
	}
	tasksUn, err := adapter.TaskRepository().QueryCompactQueue(ctx, task.AgentWorkQueueFilter{WorkspaceID: wsID, ProjectID: projID, UnbranchedOnly: true, Limit: 50}, now)
	if err != nil || len(tasksUn) != 1 || tasksUn[0].Key != "BR-5" {
		t.Fatalf("unbranched tasks = %+v, err=%v", tasksUn, err)
	}
	qsUn, err := adapter.QuestionRepository().List(ctx, question.ListQuestionsFilter{WorkspaceID: wsID, ProjectID: projID, UnbranchedOnly: true})
	if err != nil || len(qsUn) != 1 || qsUn[0].Identifier != "BR-Q5" {
		t.Fatalf("unbranched questions = %+v, err=%v", qsUn, err)
	}

	// 6. Digest recomputes counts, objectives, and ready queue strictly for feat/a.
	digestA, err := adapter.TaskRepository().BuildProjectDigest(ctx, wsID, projID, task.DigestOptions{GitBranch: "feat/a"}, now)
	if err != nil {
		t.Fatalf("BuildProjectDigest(feat/a): %v", err)
	}
	if digestA.GitBranch != "feat/a" {
		t.Fatalf("digest.GitBranch = %q, want feat/a", digestA.GitBranch)
	}
	if len(digestA.ActiveObjectives) != 2 {
		t.Fatalf("digest.ActiveObjectives = %d, want 2", len(digestA.ActiveObjectives))
	}
	if digestA.CountsByStatus[task.StatusReady] != 1 || digestA.CountsByStatus[task.StatusDone] != 1 {
		t.Fatalf("unexpected digest counts for feat/a: %+v", digestA.CountsByStatus)
	}
	if len(digestA.ReadyQueue) != 1 || digestA.ReadyQueue[0].Key != "BR-1" {
		t.Fatalf("unexpected digest ReadyQueue for feat/a: %+v", digestA.ReadyQueue)
	}

	// 7. Peer SyncRepository export/import roundtrip preserves git_branch.
	srcSnap, err := sqlite.NewSyncRepository(adapter).ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	targetAdapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:               filepath.Join(t.TempDir(), "branch_target.db"),
		EnableWAL:              true,
		ForeignKeys:            true,
		BusyTimeout:            10 * time.Second,
		Synchronous:            sqlite.SynchronousNormal,
		WALAutoCheckpointPages: 1000,
		MaxReadOpenConns:       4,
	})
	if err != nil {
		t.Fatalf("target NewAdapter: %v", err)
	}
	defer func() { _ = targetAdapter.Close() }()
	if _, err := targetAdapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("target Migrations().Up: %v", err)
	}
	if err := targetAdapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		_, iErr := sqlite.NewSyncRepository(targetAdapter).ImportSnapshot(txCtx, scope, srcSnap, domainsync.ImportOptions{})
		return iErr
	}); err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	gotTask, err := targetAdapter.TaskRepository().GetByID(ctx, wsID, tADirect)
	if err != nil || gotTask.GitBranch != "feat/a" {
		t.Fatalf("synced task git_branch = %q, err=%v, want feat/a", gotTask.GitBranch, err)
	}
	gotObj, err := targetAdapter.ObjectiveRepository().GetByID(ctx, wsID, goalA1)
	if err != nil || gotObj.GitBranch != "feat/a" {
		t.Fatalf("synced objective git_branch = %q, err=%v, want feat/a", gotObj.GitBranch, err)
	}
	gotQ, err := targetAdapter.QuestionRepository().GetByID(ctx, wsID, qADirect)
	if err != nil || gotQ.GitBranch != "feat/a" {
		t.Fatalf("synced question git_branch = %q, err=%v, want feat/a", gotQ.GitBranch, err)
	}

	// 8. Clear git_branch on Update persists empty string.
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		gotTask.GitBranch = ""
		if uErr := adapter.TaskRepository().WithScope(scope).Update(txCtx, gotTask, nil); uErr != nil {
			return uErr
		}
		gotObj.GitBranch = ""
		if uErr := adapter.ObjectiveRepository().WithScope(scope).Update(txCtx, gotObj); uErr != nil {
			return uErr
		}
		gotQ.GitBranch = ""
		return adapter.QuestionRepository().WithScope(scope).Update(txCtx, gotQ)
	}); err != nil {
		t.Fatalf("clear git_branch on Update: %v", err)
	}
	clearedTask, _ := adapter.TaskRepository().GetByID(ctx, wsID, tADirect)
	clearedObj, _ := adapter.ObjectiveRepository().GetByID(ctx, wsID, goalA1)
	clearedQ, _ := adapter.QuestionRepository().GetByID(ctx, wsID, qADirect)
	if clearedTask.GitBranch != "" || clearedObj.GitBranch != "" || clearedQ.GitBranch != "" {
		t.Fatalf("expected cleared branches, got task=%q obj=%q q=%q", clearedTask.GitBranch, clearedObj.GitBranch, clearedQ.GitBranch)
	}
}
