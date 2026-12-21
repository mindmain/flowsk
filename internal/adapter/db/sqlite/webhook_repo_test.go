// File webhook_repo_test.go verifies SQLite webhook migration reversibility,
// token/webhook CRUD, atomic ClaimDelivery semantics, transactional OutboxHook
// evaluation across real domain services (including open+submitted last-question
// resolution, question_tasks objective linkage, plan.completed dedup, rollback
// safety, and deadlock-free AfterCommit), and sync preservation of local webhooks.
package sqlite_test

import (
	"context"
	"errors"
	"path/filepath"
	"sync/atomic"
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
	"github.com/mindmain/flowsk/internal/domain/webhook"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

func openMigratedWebhookTestAdapter(t *testing.T) *sqlite.Adapter {
	t.Helper()
	dbPath := filepath.Join(t.TempDir(), "webhooks_test.db")
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    dbPath,
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewAdapter failed: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })
	if _, err := adapter.Migrations().Up(context.Background()); err != nil {
		t.Fatalf("Migrations.Up failed: %v", err)
	}
	return adapter
}

func TestSQLiteWebhook_MigrationReversibleAndCRUD(t *testing.T) {
	adapter := openMigratedWebhookTestAdapter(t)
	ctx := context.Background()

	// Verify Down -> Up reverses and recreates webhook tables cleanly.
	if _, err := adapter.Migrations().Down(ctx); err != nil {
		t.Fatalf("Migrations.Down failed: %v", err)
	}
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations.Up (re-apply) failed: %v", err)
	}

	actorID := uuid.New()
	wsSvc := workspace.NewService(adapter.WorkspaceRepository(), adapter.TxManager())
	bootCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: uuid.New(),
		ActorID:     actorID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "owner",
	})
	ws, err := wsSvc.CreateWorkspace(bootCtx, workspace.CreateWorkspaceInput{
		Slug: "wh-test-ws",
		Name: "Webhook WS",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace failed: %v", err)
	}
	authedCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: ws.ID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "owner",
	})

	projSvc := project.NewService(adapter.ProjectRepository(), adapter.TxManager())
	proj, err := projSvc.CreateProject(authedCtx, project.CreateProjectInput{
		WorkspaceID: ws.ID,
		Slug:        "wh-proj",
		KeyPrefix:   "WHP",
		Name:        "Webhook Project",
	})
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	whSvc := webhook.NewService(adapter.WebhookRepository(), adapter.TxManager(), nil, uuid.New())
	cfg1, err := whSvc.GetProjectConfig(authedCtx, ws.ID, proj.ID)
	if err != nil || cfg1.SigningToken == "" {
		t.Fatalf("GetProjectConfig failed: %+v err=%v", cfg1, err)
	}
	cfg2, err := whSvc.RotateProjectToken(authedCtx, ws.ID, proj.ID)
	if err != nil || cfg2.SigningToken == cfg1.SigningToken {
		t.Fatalf("RotateProjectToken failed: old=%q new=%q err=%v", cfg1.SigningToken, cfg2.SigningToken, err)
	}

	created, _, err := whSvc.CreateWebhook(authedCtx, webhook.CreateWebhookInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Name:        "Primary",
		TargetURL:   "https://example.com/hook",
		Events:      []string{"*"},
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateWebhook failed: %v", err)
	}

	// Atomic ClaimDelivery must succeed once and return false on the second claim.
	now := time.Now().UTC()
	dID := uuid.New()
	if _, err := adapter.WebhookRepository().InsertDelivery(ctx, webhook.Delivery{
		ID:            dID,
		WorkspaceID:   ws.ID,
		ProjectID:     proj.ID,
		WebhookID:     created.ID,
		EventType:     "plan.completed",
		TargetURL:     created.TargetURL,
		PayloadJSON:   `{}`,
		Status:        webhook.DeliveryStatusPending,
		MaxAttempts:   3,
		NextAttemptAt: now,
		CreatedAt:     now,
		UpdatedAt:     now,
	}); err != nil {
		t.Fatalf("InsertDelivery failed: %v", err)
	}
	ok1, err := adapter.WebhookRepository().ClaimDelivery(ctx, dID, now)
	if err != nil || !ok1 {
		t.Fatalf("expected first ClaimDelivery true, got %v err=%v", ok1, err)
	}
	ok2, err := adapter.WebhookRepository().ClaimDelivery(ctx, dID, now)
	if err != nil || ok2 {
		t.Fatalf("expected second ClaimDelivery false, got %v err=%v", ok2, err)
	}

	// Soft-delete hides webhook from ListWebhooks.
	if err := whSvc.DeleteWebhook(authedCtx, ws.ID, created.ID); err != nil {
		t.Fatalf("DeleteWebhook failed: %v", err)
	}
	items, err := whSvc.ListWebhooks(authedCtx, ws.ID, &proj.ID)
	if err != nil || len(items) != 0 {
		t.Fatalf("expected 0 active webhooks after delete, got %d err=%v", len(items), err)
	}
}

func TestSQLiteWebhook_OutboxEndToEndAndRollbackAndSyncPreservation(t *testing.T) {
	adapter := openMigratedWebhookTestAdapter(t)
	ctx := context.Background()

	actorID := uuid.New()
	wsSvc := workspace.NewService(adapter.WorkspaceRepository(), adapter.TxManager())
	bootCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: uuid.New(),
		ActorID:     actorID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "owner",
	})
	ws, err := wsSvc.CreateWorkspace(bootCtx, workspace.CreateWorkspaceInput{
		Slug: "outbox-ws",
		Name: "Outbox WS",
	})
	if err != nil {
		t.Fatalf("CreateWorkspace failed: %v", err)
	}
	authedCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: ws.ID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "owner",
	})

	projSvc := project.NewService(adapter.ProjectRepository(), adapter.TxManager())
	proj, err := projSvc.CreateProject(authedCtx, project.CreateProjectInput{
		WorkspaceID: ws.ID,
		Slug:        "outbox-proj",
		KeyPrefix:   "OBX",
		Name:        "Outbox Project",
	})
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	whSvc := webhook.NewService(adapter.WebhookRepository(), adapter.TxManager(), nil, uuid.New())
	wh, _, err := whSvc.CreateWebhook(authedCtx, webhook.CreateWebhookInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Name:        "All Events",
		TargetURL:   "https://example.com/events",
		Events:      []string{"*"},
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateWebhook failed: %v", err)
	}

	var afterCommitCalls atomic.Int32
	hook := webhook.NewOutboxHook(adapter.WebhookRepository(), uuid.New(), func(enqueued int) {
		afterCommitCalls.Add(int32(enqueued))
		// Verify writer semaphore was released by performing a fresh SQLite write inside AfterCommit!
		_, _ = adapter.WebhookRepository().RecoverStaleDelivering(context.Background(), time.Now().UTC().Add(-time.Hour), time.Now().UTC())
	})
	adapter.SetCommitHook(hook)

	objSvc := objective.NewService(adapter.ObjectiveRepository(), adapter.TxManager())
	taskSvc := task.NewService(adapter.TaskRepository(), adapter.TxManager())
	qSvc := question.NewService(adapter.QuestionRepository(), adapter.TxManager())

	obj, err := objSvc.CreateObjective(authedCtx, objective.CreateObjectiveInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Kind:        objective.KindGoal,
		Slug:        "plan-goal",
		Title:       "Plan Goal",
		Status:      objective.StatusDraft,
	})
	if err != nil {
		t.Fatalf("CreateObjective failed: %v", err)
	}
	if _, err := objSvc.CompletePlan(authedCtx, objective.CompletePlanInput{
		WorkspaceID: ws.ID,
		ObjectiveID: obj.ID,
		Note:        "Blueprint ready",
	}); err != nil {
		t.Fatalf("CompletePlan failed: %v", err)
	}

	tk, err := taskSvc.CreateTask(authedCtx, task.CreateTaskInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		ObjectiveID: &obj.ID,
		Title:       "Linked Task",
		Status:      task.StatusReady,
	})
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}

	// Q1 linked directly to obj; Q2 linked only indirectly via task tk -> obj.
	q1, err := qSvc.CreateQuestion(authedCtx, question.CreateQuestionInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		ObjectiveID: &obj.ID,
		Title:       "Direct question one?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion(q1) failed: %v", err)
	}
	q2, err := qSvc.CreateQuestion(authedCtx, question.CreateQuestionInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		TaskIDs:     []uuid.UUID{tk.ID},
		Title:       "Task-linked question two?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion(q2) failed: %v", err)
	}
	if _, err := qSvc.SubmitQuestion(authedCtx, question.SubmitQuestionInput{
		WorkspaceID: ws.ID,
		QuestionID:  q2.ID,
		Note:        "Sent to ClickUp",
	}); err != nil {
		t.Fatalf("SubmitQuestion(q2) failed: %v", err)
	}

	// Answering q1 while q2 is still `submitted` must NOT fire all_answered or objective.questions_resolved.
	if _, err := qSvc.AnswerQuestion(authedCtx, question.AnswerQuestionInput{
		WorkspaceID: ws.ID,
		QuestionID:  q1.ID,
		Answer:      "Option A",
	}); err != nil {
		t.Fatalf("AnswerQuestion(q1) failed: %v", err)
	}
	midDeliveries, err := whSvc.ListDeliveries(authedCtx, webhook.ListDeliveriesFilter{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Limit:       100,
	})
	if err != nil {
		t.Fatalf("ListDeliveries(mid) failed: %v", err)
	}
	for _, d := range midDeliveries {
		if d.EventType == "question.all_answered" || d.EventType == "objective.questions_resolved" {
			t.Fatalf("unexpected premature resolution event %q while q2 is submitted", d.EventType)
		}
	}

	// Answering q2 (the final submitted question) MUST fire both question.all_answered and objective.questions_resolved.
	if _, err := qSvc.AnswerQuestion(authedCtx, question.AnswerQuestionInput{
		WorkspaceID: ws.ID,
		QuestionID:  q2.ID,
		Answer:      "Option B",
	}); err != nil {
		t.Fatalf("AnswerQuestion(q2) failed: %v", err)
	}

	// Verify rollback inside WithTransaction records 0 extra deliveries and does not call AfterCommit.
	beforeRollback := afterCommitCalls.Load()
	_ = adapter.TxManager().WithTransaction(authedCtx, func(ctx context.Context, scope tx.Scope) error {
		_ = scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           uuid.New(),
			WorkspaceID:  ws.ID,
			ActorID:      actorID,
			Action:       tx.AuditActionUpdate,
			ResourceType: "project",
			ResourceID:   proj.ID.String(),
		})
		return errors.New("intentional rollback")
	})
	if afterCommitCalls.Load() != beforeRollback {
		t.Fatalf("AfterCommit fired despite rollback")
	}

	allDeliveries, err := whSvc.ListDeliveries(authedCtx, webhook.ListDeliveriesFilter{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Limit:       100,
	})
	if err != nil {
		t.Fatalf("ListDeliveries(all) failed: %v", err)
	}
	counts := map[string]int{}
	for _, d := range allDeliveries {
		counts[d.EventType]++
	}
	for _, want := range []string{
		"plan.completed",
		"goal.created",
		"task.created",
		"question.created",
		"question.submitted",
		"question.answered",
		"question.all_answered",
		"objective.questions_resolved",
	} {
		if counts[want] == 0 {
			t.Fatalf("missing expected webhook event %q in %+v", want, counts)
		}
	}
	if counts["plan.completed"] != 1 {
		t.Fatalf("expected exactly 1 plan.completed event, got %d", counts["plan.completed"])
	}
	if afterCommitCalls.Load() == 0 {
		t.Fatal("expected AfterCommit to be invoked")
	}

	// Verify peer sync export/import preserves local project webhook config and subscription.
	syncRepo := sqlite.NewSyncRepository(adapter)
	snap, err := syncRepo.ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("ExportSnapshot failed: %v", err)
	}
	snap.InstanceID = uuid.New()
	if err := adapter.TxManager().WithNoAuditTransaction(authedCtx, func(txCtx context.Context, scope tx.Scope) error {
		_, iErr := syncRepo.ImportSnapshot(txCtx, scope, snap, domainsync.ImportOptions{})
		return iErr
	}); err != nil {
		t.Fatalf("ImportSnapshot failed: %v", err)
	}
	keptWH, err := whSvc.GetWebhook(authedCtx, ws.ID, wh.ID)
	if err != nil || keptWH.ID != wh.ID {
		t.Fatalf("expected webhook to survive peer sync import, got %+v err=%v", keptWH, err)
	}
}
