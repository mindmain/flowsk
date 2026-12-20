// Package postgres_test verifies offline lazy adapter construction, SQLC scope
// resolution guards, and optional live PostgreSQL integration parity when
// FLOWSK_TEST_POSTGRES_DSN is provided in the test environment.
package postgres_test

import (
	"context"
	"errors"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/postgres"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

// fakeScope is a lightweight tx.Scope test double for verifying cross-dialect
// rejection in postgres.ResolveScopeQuerier.
type fakeScope struct {
	handle tx.DialectTxHandle
}

func (f fakeScope) Audit() tx.AuditRecorder       { return nil }
func (f fakeScope) IsAuditEnabled() bool          { return false }
func (f fakeScope) TxHandle() tx.DialectTxHandle { return f.handle }

// TestNewAdapterOfflineAndScopeBridge verifies that NewAdapter validates DSN syntax
// lazily without requiring a live PostgreSQL server at construction time, wires
// non-nil domain repositories, and rejects incompatible transaction handles.
func TestNewAdapterOfflineAndScopeBridge(t *testing.T) {
	t.Parallel()

	if _, err := postgres.NewAdapter(postgres.Config{}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("NewAdapter(empty) = %v, want errs.ErrValidation", err)
	}

	adapter, err := postgres.NewAdapter(postgres.Config{
		DSN:             "postgres://flowsk:flowsk@127.0.0.1:5432/flowsk?sslmode=disable",
		MaxConns:        8,
		MinConns:        0,
		MaxConnLifetime: 30 * time.Minute,
		ConnectTimeout:  2 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewAdapter(valid offline DSN): %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if adapter.Dialect() != db.DialectPostgres {
		t.Fatalf("Dialect() = %q, want %q", adapter.Dialect(), db.DialectPostgres)
	}
	if adapter.TxManager() == nil ||
		adapter.WorkspaceRepository() == nil ||
		adapter.ProjectRepository() == nil ||
		adapter.ObjectiveRepository() == nil ||
		adapter.TaskRepository() == nil ||
		adapter.QuestionRepository() == nil ||
		adapter.TrackerRepository() == nil ||
		adapter.AuditRepository() == nil ||
		adapter.InstanceRepository() == nil ||
		adapter.Migrations() == nil {
		t.Fatal("expected all DatabaseAdapter providers on postgres.Adapter to return non-nil implementations")
	}

	// Cross-dialect SQLite handle passed into Postgres ResolveScopeQuerier must fail with ErrPreconditionFailed.
	if _, err := postgres.ResolveScopeQuerier(nil, fakeScope{handle: sqlite.TxHandle{}}); !errors.Is(err, errs.ErrPreconditionFailed) {
		t.Fatalf("ResolveScopeQuerier(sqlite handle) = %v, want errs.ErrPreconditionFailed", err)
	}
	if _, err := postgres.ResolveScopeQuerier(nil, nil); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("ResolveScopeQuerier(nil) = %v, want errs.ErrValidation", err)
	}
}

// TestLivePostgresIntegration exercises full Goose migrations, ACID transactions,
// and all concrete PostgreSQL repositories when FLOWSK_TEST_POSTGRES_DSN is set.
func TestLivePostgresIntegration(t *testing.T) {
	dsn := os.Getenv("FLOWSK_TEST_POSTGRES_DSN")
	if dsn == "" {
		t.Skip("FLOWSK_TEST_POSTGRES_DSN is unset; skipping live PostgreSQL integration suite")
	}

	ctx := context.Background()
	adapter, err := postgres.NewAdapter(postgres.Config{
		DSN:            dsn,
		MaxConns:       8,
		ConnectTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("postgres.NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if err := adapter.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}
	verUp, err := adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up: %v", err)
	}
	const trackerMigVer int64 = 20261217150000
	if verUp >= trackerMigVer {
		verDown, dErr := adapter.Migrations().Down(ctx)
		if dErr != nil {
			t.Fatalf("Migrations().Down(external_tracker): %v", dErr)
		}
		if verDown >= trackerMigVer {
			t.Fatalf("expected Down version < %d, got %d", trackerMigVer, verDown)
		}
		reUp, uErr := adapter.Migrations().Up(ctx)
		if uErr != nil || reUp != verUp {
			t.Fatalf("Migrations().Up (re-apply): ver=%d want=%d err=%v", reUp, verUp, uErr)
		}
	}

	slugSuffix := uuid.NewString()[:8]
	ws := workspace.Workspace{
		ID:                     uuid.New(),
		Slug:                   "pg-ws-" + slugSuffix,
		Name:                   "Postgres Workspace",
		Description:            "Live Postgres verification",
		DefaultLeaseTTLSeconds: 600,
		Labels:                 map[string]string{"engine": "postgres"},
	}
	actorID := uuid.New()
	proj := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws.ID,
		Slug:        "pg-proj-" + slugSuffix,
		KeyPrefix:   "PG" + slugSuffix[:3],
		Name:        "Postgres Project",
		Status:      project.StatusActive,
		Tags:        []string{"pgx"},
		CreatedBy:   actorID,
	}
	obj := objective.Objective{
		ID:              uuid.New(),
		WorkspaceID:     ws.ID,
		ProjectID:       proj.ID,
		Slug:            "pg-goal",
		Title:           "Postgres Parity",
		SuccessCriteria: []string{"All repos green"},
		Status:          objective.StatusActive,
		PriorityRank:    1,
		CreatedBy:       actorID,
	}
	extUpd := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Millisecond)
	extSync := time.Now().UTC().Add(-2 * time.Minute).Truncate(time.Millisecond)
	tsk := task.Task{
		ID:                      uuid.New(),
		WorkspaceID:             ws.ID,
		ProjectID:               proj.ID,
		ObjectiveID:             &obj.ID,
		ExternalID:              "CU-pg1",
		ExternalProvider:        "clickup",
		ExternalURL:             "https://app.clickup.com/t/pg1",
		ExternalStatus:          "to do",
		ExternalUpdatedAt:       &extUpd,
		LastSyncedAt:            &extSync,
		ExternalContentHash:     "0123456789abcdef",
		ExternalUpstreamDrifted: true,
		Kind:                    task.KindChore,
		Title:                   "Verify pgx sqlc queries",
		Status:                  task.StatusReady,
		Priority:                task.PriorityCritical,
		Tags:                    []string{"postgres"},
		CreatedBy:               actorID,
	}

	if err := adapter.TxManager().WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := adapter.WorkspaceRepository().WithScope(scope).Create(txCtx, ws); err != nil {
			return err
		}
		if err := adapter.WorkspaceRepository().WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: ws.ID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "pg-operator",
			DisplayName: "PG Operator",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		if err := adapter.ProjectRepository().WithScope(scope).Create(txCtx, proj); err != nil {
			return err
		}
		if err := adapter.ObjectiveRepository().WithScope(scope).Create(txCtx, obj); err != nil {
			return err
		}
		if err := adapter.TaskRepository().WithScope(scope).Create(txCtx, tsk); err != nil {
			return err
		}
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  ws.ID,
			ActorID:      actorID,
			Action:       tx.AuditActionCreate,
			ResourceType: "task",
			ResourceID:   tsk.ID.String(),
			NewValues:    []byte(`{"engine":"postgres"}`),
		})
	}); err != nil {
		t.Fatalf("live postgres transaction failed: %v", err)
	}

	gotTask, err := adapter.TaskRepository().GetByID(ctx, ws.ID, tsk.ID)
	if err != nil || gotTask.Kind != task.KindChore || gotTask.Key == "" {
		t.Fatalf("postgres GetByID task mismatch: %+v (err=%v)", gotTask, err)
	}
	if gotTask.ExternalProvider != "clickup" || gotTask.ExternalURL != "https://app.clickup.com/t/pg1" ||
		gotTask.ExternalStatus != "to do" || !gotTask.ExternalUpstreamDrifted ||
		gotTask.ExternalContentHash != "0123456789abcdef" ||
		gotTask.ExternalUpdatedAt == nil || !gotTask.ExternalUpdatedAt.Equal(extUpd) ||
		gotTask.LastSyncedAt == nil || !gotTask.LastSyncedAt.Equal(extSync) {
		t.Fatalf("postgres GetByID external metadata mismatch: %+v", gotTask)
	}
	byProv, err := adapter.TaskRepository().ListByExternalProvider(ctx, ws.ID, proj.ID, "clickup")
	if err != nil || len(byProv) != 1 || byProv[0].ID != tsk.ID {
		t.Fatalf("postgres ListByExternalProvider = %+v (err=%v)", byProv, err)
	}
	time.Sleep(5 * time.Millisecond)
	pgNextStatus := "in progress"
	pgDriftOff := false
	var syncedTask task.Task
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var uErr error
		syncedTask, uErr = adapter.TaskRepository().WithScope(scope).UpdateExternalSyncMetadata(txCtx, ws.ID, tsk.ID, task.ExternalSyncMetadataPatch{
			ExternalStatus:          &pgNextStatus,
			ExternalUpstreamDrifted: &pgDriftOff,
		})
		return uErr
	}); err != nil {
		t.Fatalf("postgres UpdateExternalSyncMetadata: %v", err)
	}
	if !syncedTask.UpdatedAt.Equal(gotTask.UpdatedAt) {
		t.Fatalf("postgres UpdateExternalSyncMetadata bumped UpdatedAt: %v -> %v", gotTask.UpdatedAt, syncedTask.UpdatedAt)
	}
	if syncedTask.LastSyncedAt == nil || !syncedTask.LastSyncedAt.After(extSync) || syncedTask.ExternalStatus != "in progress" || syncedTask.ExternalUpstreamDrifted {
		t.Fatalf("postgres UpdateExternalSyncMetadata mismatch: %+v", syncedTask)
	}

	pgConn := tracker.Connection{
		ID:          uuid.New(),
		WorkspaceID: ws.ID,
		Provider:    tracker.ProviderClickUp,
		DisplayName: "PG ClickUp",
		APIToken:    "pk_pg_test",
		Enabled:     true,
	}
	pgBinding := tracker.ProjectBinding{
		ID:             uuid.New(),
		WorkspaceID:    ws.ID,
		ProjectID:      proj.ID,
		ConnectionID:   pgConn.ID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "pg-list-1",
		Enabled:        true,
	}
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tRepo := adapter.TrackerRepository().WithScope(scope)
		if cErr := tRepo.CreateConnection(txCtx, pgConn); cErr != nil {
			return cErr
		}
		if _, tErr := tRepo.UpdateConnectionTestResult(txCtx, ws.ID, pgConn.ID, time.Time{}, "", "team-1", "Team"); tErr != nil {
			return tErr
		}
		return tRepo.CreateBinding(txCtx, pgBinding)
	}); err != nil {
		t.Fatalf("postgres TrackerRepository seed: %v", err)
	}
	gotPGBinding, err := adapter.TrackerRepository().GetBindingByID(ctx, ws.ID, pgBinding.ID)
	if err != nil || gotPGBinding.SyncDirection != tracker.SyncDirectionTwoWayStatus {
		t.Fatalf("postgres GetBindingByID = %+v (err=%v)", gotPGBinding, err)
	}

	// Verify multi-workspace actor enrollment inside a single pgx.Tx never aborts with SQLSTATE 25P02.
	ws2 := workspace.Workspace{
		ID:   uuid.New(),
		Slug: "pg-ws2-" + slugSuffix,
		Name: "Postgres Second Workspace",
	}
	proj2 := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws2.ID,
		Slug:        "pg-proj2-" + slugSuffix,
		KeyPrefix:   "P2" + slugSuffix[:3],
		Name:        "Second Project",
		Status:      project.StatusActive,
		CreatedBy:   actorID,
	}
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := adapter.WorkspaceRepository().WithScope(scope).Create(txCtx, ws2); err != nil {
			return err
		}
		if err := adapter.ProjectRepository().WithScope(scope).Create(txCtx, proj2); err != nil {
			return err
		}
		return adapter.WorkspaceRepository().WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: ws2.ID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "pg-operator",
			DisplayName: "PG Operator",
			Role:        workspace.MemberRoleOwner,
		})
	}); err != nil {
		t.Fatalf("multi-workspace actor transaction failed (25P02 regression): %v", err)
	}

	// Verify PostgreSQL QuestionRepository full lifecycle, sequence allocation, and Project.SoftDelete cascade.
	qRepo := adapter.QuestionRepository()
	responderID := uuid.New()
	var q1ID, q2ID uuid.UUID
	q1ID = uuid.New()
	q2ID = uuid.New()
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		qTx := qRepo.WithScope(scope)
		pfx, seq, nErr := qTx.NextSequence(txCtx, ws.ID, proj.ID)
		if nErr != nil {
			return nErr
		}
		if seq != 1 {
			t.Fatalf("postgres NextSequence #1 = %d, want 1", seq)
		}
		if err := qTx.Create(txCtx, question.Question{
			ID:             q1ID,
			WorkspaceID:    ws.ID,
			ProjectID:      proj.ID,
			ObjectiveID:    &obj.ID,
			TaskID:         &tsk.ID,
			SequenceNumber: seq,
			Identifier:     pfx + "-Q1",
			Title:          "Postgres Question 1",
			Context:        "Initial pg context",
			Status:         question.StatusOpen,
			PriorityRank:   2,
			AskedByActorID: actorID,
		}); err != nil {
			return err
		}
		pfx2, seq2, nErr := qTx.NextSequence(txCtx, ws.ID, proj.ID)
		if nErr != nil {
			return nErr
		}
		if err := qTx.Create(txCtx, question.Question{
			ID:             q2ID,
			WorkspaceID:    ws.ID,
			ProjectID:      proj.ID,
			SequenceNumber: seq2,
			Identifier:     pfx2 + "-Q2",
			Title:          "Postgres Question 2",
			Context:        "Dismiss target",
			Status:         question.StatusOpen,
			PriorityRank:   1,
			AskedByActorID: actorID,
		}); err != nil {
			return err
		}
		if err := qTx.SoftDelete(txCtx, ws.ID, q2ID); err != nil {
			return err
		}
		_, seq3, nErr := qTx.NextSequence(txCtx, ws.ID, proj.ID)
		if nErr != nil {
			return nErr
		}
		if seq3 != 3 {
			t.Fatalf("postgres NextSequence after soft-delete = %d, want 3", seq3)
		}
		return nil
	}); err != nil {
		t.Fatalf("postgres question create/sequence transaction failed: %v", err)
	}

	gotQ1, err := qRepo.GetByID(ctx, ws.ID, q1ID)
	if err != nil {
		t.Fatalf("postgres QuestionRepository.GetByID: %v", err)
	}
	if _, err := qRepo.GetByIdentifier(ctx, ws.ID, " "+strings.ToLower(gotQ1.Identifier)+" "); err != nil {
		t.Fatalf("postgres QuestionRepository.GetByIdentifier: %v", err)
	}
	if listed, err := qRepo.List(ctx, question.ListQuestionsFilter{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		SearchQuery: "postgres question",
		Limit:       10,
	}); err != nil || len(listed) != 1 || listed[0].ID != q1ID {
		t.Fatalf("postgres QuestionRepository.List = %+v (err=%v), want [q1]", listed, err)
	}
	if _, err := qRepo.GetByID(ctx, ws2.ID, q1ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("postgres cross-tenant Question.GetByID = %v, want errs.ErrNotFound", err)
	}

	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		qTx := qRepo.WithScope(scope)
		gotQ1.TaskID = nil
		gotQ1.TaskIDs = nil
		gotQ1.Title = "Postgres Question 1 Updated"
		if err := qTx.Update(txCtx, gotQ1); err != nil {
			return err
		}
		ans, err := qTx.Answer(txCtx, ws.ID, q1ID, responderID, "Resolved in Postgres", nil, time.Now().UTC())
		if err != nil {
			return err
		}
		if ans.Status != question.StatusAnswered {
			t.Fatalf("expected StatusAnswered, got %s", ans.Status)
		}
		reopened, err := qTx.Reopen(txCtx, ws.ID, q1ID, nil)
		if err != nil {
			return err
		}
		if reopened.Status != question.StatusOpen || reopened.Answer != "" {
			t.Fatalf("expected reopened open state, got %+v", reopened)
		}
		dismissed, err := qTx.Dismiss(txCtx, ws.ID, q1ID, responderID, "Not needed", time.Now().UTC())
		if err != nil {
			return err
		}
		if dismissed.Status != question.StatusDismissed {
			t.Fatalf("expected StatusDismissed, got %s", dismissed.Status)
		}
		return nil
	}); err != nil {
		t.Fatalf("postgres question lifecycle failed: %v", err)
	}

	if openCnt, err := qRepo.CountOpenByProject(ctx, ws.ID, proj.ID); err != nil || openCnt != 0 {
		t.Fatalf("postgres CountOpenByProject = %d (err=%v), want 0", openCnt, err)
	}
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return adapter.ProjectRepository().WithScope(scope).SoftDelete(txCtx, ws.ID, proj.ID)
	}); err != nil {
		t.Fatalf("postgres Project.SoftDelete cascade failed: %v", err)
	}
	if _, err := qRepo.GetByID(ctx, ws.ID, q1ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after postgres Project.SoftDelete, got %v", err)
	}
	if _, err := adapter.TrackerRepository().GetBindingByID(ctx, ws.ID, pgBinding.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for tracker binding after postgres Project.SoftDelete, got %v", err)
	}

	// Verify PostgreSQL InstanceRepository idempotent minting and immutable instance_id across RecordSyncMetadata.
	instRepo := adapter.InstanceRepository()
	firstMeta, err := instRepo.EnsureInstanceID(ctx)
	if err != nil {
		t.Fatalf("postgres EnsureInstanceID #1: %v", err)
	}
	if firstMeta.InstanceID == uuid.Nil {
		t.Fatal("expected non-nil postgres instance_id")
	}
	secondMeta, err := instRepo.EnsureInstanceID(ctx)
	if err != nil {
		t.Fatalf("postgres EnsureInstanceID #2: %v", err)
	}
	if secondMeta.InstanceID != firstMeta.InstanceID {
		t.Fatalf("postgres EnsureInstanceID overwrote instance_id: %s vs %s", secondMeta.InstanceID, firstMeta.InstanceID)
	}
	peerID := uuid.New()
	syncedAt := time.Now().UTC().Truncate(time.Millisecond)
	var syncedMeta db.InstanceMetadata
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var sErr error
		syncedMeta, sErr = instRepo.RecordSyncMetadata(txCtx, scope, peerID, syncedAt)
		return sErr
	}); err != nil {
		t.Fatalf("postgres RecordSyncMetadata: %v", err)
	}
	if syncedMeta.InstanceID != firstMeta.InstanceID {
		t.Fatalf("postgres RecordSyncMetadata mutated instance_id: got %s, want %s", syncedMeta.InstanceID, firstMeta.InstanceID)
	}
	if syncedMeta.LastSyncedFromInstanceID == nil || *syncedMeta.LastSyncedFromInstanceID != peerID {
		t.Fatalf("postgres LastSyncedFromInstanceID = %v, want %s", syncedMeta.LastSyncedFromInstanceID, peerID)
	}
	fetchedMeta, err := instRepo.GetInstanceMetadata(ctx)
	if err != nil || fetchedMeta.InstanceID != firstMeta.InstanceID {
		t.Fatalf("postgres GetInstanceMetadata = %+v (err=%v), want instance_id=%s", fetchedMeta, err, firstMeta.InstanceID)
	}
}
