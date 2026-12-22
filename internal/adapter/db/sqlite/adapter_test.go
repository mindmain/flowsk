// Package sqlite_test verifies the pure-Go SQLite persistence adapter, automatic
// parent directory creation, Goose migration lifecycle, ACID transaction manager
// with atomic audit fail-fast semantics, all 6 domain repository contracts,
// lossless round-tripping, and multi-goroutine race-free lease coordination.
package sqlite_test

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite/sqlcgen"
	"github.com/mindmain/flowsk/internal/domain/audit"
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

// openMigratedSQLiteAdapter opens a fresh WAL-backed SQLite database in a nested
// temporary directory, runs Goose migrations up to latest, and registers cleanup.
func openMigratedSQLiteAdapter(t *testing.T) *sqlite.Adapter {
	t.Helper()

	dbPath := filepath.Join(t.TempDir(), "nested", "subdir", "flowsk.db")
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
		t.Fatalf("sqlite.NewAdapter: %v", err)
	}
	t.Cleanup(func() {
		if closeErr := adapter.Close(); closeErr != nil {
			t.Errorf("adapter.Close: %v", closeErr)
		}
	})

	if _, statErr := os.Stat(filepath.Dir(dbPath)); statErr != nil {
		t.Fatalf("expected parent directory %q to be auto-created: %v", filepath.Dir(dbPath), statErr)
	}

	ctx := context.Background()
	if err := adapter.Ping(ctx); err != nil {
		t.Fatalf("adapter.Ping: %v", err)
	}
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("adapter.Migrations().Up: %v", err)
	}
	return adapter
}

// TestAdapterLifecycleAndMigrations verifies configuration validation, nested parent
// directory creation, Ping, Goose Up -> Status -> Down -> Up reversibility, and Close.
func TestAdapterLifecycleAndMigrations(t *testing.T) {
	t.Parallel()

	if _, err := sqlite.NewAdapter(sqlite.Config{}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("NewAdapter(empty) error = %v, want errs.ErrValidation", err)
	}

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "deep", "tree", "flowsk.db")
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    dbPath,
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
		Synchronous: sqlite.SynchronousNormal,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if adapter.Dialect() != db.DialectSQLite {
		t.Fatalf("Dialect() = %q, want %q", adapter.Dialect(), db.DialectSQLite)
	}
	if err := adapter.Ping(ctx); err != nil {
		t.Fatalf("Ping: %v", err)
	}

	verUp, err := adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up (first): %v", err)
	}
	if verUp <= 0 {
		t.Fatalf("expected positive migration version after Up, got %d", verUp)
	}

	statuses, err := adapter.Migrations().Status(ctx)
	if err != nil {
		t.Fatalf("Migrations().Status: %v", err)
	}
	if len(statuses) == 0 || !statuses[len(statuses)-1].IsApplied || statuses[len(statuses)-1].Version != verUp {
		t.Fatalf("unexpected migration statuses after Up: %+v", statuses)
	}

	for range len(statuses) {
		if _, err := adapter.Migrations().Down(ctx); err != nil {
			t.Fatalf("Migrations().Down: %v", err)
		}
	}

	statusesAfterDown, err := adapter.Migrations().Status(ctx)
	if err != nil {
		t.Fatalf("Migrations().Status after Down: %v", err)
	}
	if len(statusesAfterDown) == 0 || statusesAfterDown[0].IsApplied || statusesAfterDown[len(statusesAfterDown)-1].IsApplied {
		t.Fatalf("expected unapplied status after rolling back all migrations: %+v", statusesAfterDown)
	}

	verReUp, err := adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up (re-apply): %v", err)
	}
	if verReUp != verUp {
		t.Fatalf("re-applied version = %d, want %d", verReUp, verUp)
	}
}

// TestTransactionsAndAuditFailFast verifies ACID commit, rollback on error, panic
// recovery + rollback, WithNoAuditTransaction rules, and atomic audit fail-fast.
func TestTransactionsAndAuditFailFast(t *testing.T) {
	t.Parallel()

	adapter := openMigratedSQLiteAdapter(t)
	ctx := context.Background()

	wsRepo := adapter.WorkspaceRepository()
	auditRepo := adapter.AuditRepository()
	txMgr := adapter.TxManager()

	actorID := uuid.New()

	// 1. Callback returning an error after writing business + audit rows rolls back BOTH.
	abortedWS := workspace.Workspace{
		ID:          uuid.New(),
		Slug:        "aborted-ws",
		Name:        "Aborted Workspace",
		Description: "Should never commit",
	}
	abortedAuditID := uuid.New()
	sentinelErr := errors.New("simulated domain failure")

	err := txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if !scope.IsAuditEnabled() {
			t.Fatal("expected IsAuditEnabled() == true inside WithTransaction")
		}
		if createErr := wsRepo.WithScope(scope).Create(txCtx, abortedWS); createErr != nil {
			return createErr
		}
		if recErr := scope.Audit().Record(txCtx, tx.AuditEntry{
			ID:           abortedAuditID,
			WorkspaceID:  abortedWS.ID,
			ActorID:      actorID,
			Action:       tx.AuditActionCreate,
			ResourceType: "workspace",
			ResourceID:   abortedWS.ID.String(),
			NewValues:    []byte(`{"slug":"aborted-ws"}`),
		}); recErr != nil {
			return recErr
		}
		return sentinelErr
	})
	if !errors.Is(err, sentinelErr) {
		t.Fatalf("WithTransaction error = %v, want %v", err, sentinelErr)
	}
	if _, getErr := wsRepo.GetByID(ctx, abortedWS.ID); !errors.Is(getErr, errs.ErrNotFound) {
		t.Fatalf("expected aborted workspace to roll back, got err=%v", getErr)
	}
	if _, getErr := auditRepo.GetByID(ctx, abortedWS.ID, abortedAuditID); !errors.Is(getErr, errs.ErrNotFound) {
		t.Fatalf("expected aborted audit record to roll back, got err=%v", getErr)
	}

	// 2. Audit fail-fast: if scope.Audit().Record fails validation, the preceding business write rolls back.
	failFastWS := workspace.Workspace{
		ID:   uuid.New(),
		Slug: "failfast-ws",
		Name: "FailFast Workspace",
	}
	err = txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if createErr := wsRepo.WithScope(scope).Create(txCtx, failFastWS); createErr != nil {
			return createErr
		}
		// Invalid AuditEntry (missing ResourceType) must fail validation and abort the tx.
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID: failFastWS.ID,
			ActorID:     actorID,
			Action:      tx.AuditActionCreate,
			ResourceID:  failFastWS.ID.String(),
		})
	})
	if !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected errs.ErrValidation on invalid audit entry, got %v", err)
	}
	if _, getErr := wsRepo.GetByID(ctx, failFastWS.ID); !errors.Is(getErr, errs.ErrNotFound) {
		t.Fatalf("expected fail-fast workspace to roll back, got err=%v", getErr)
	}

	// 3. Panic inside transaction rolls back mutations and re-panics cleanly.
	panicWS := workspace.Workspace{
		ID:   uuid.New(),
		Slug: "panic-ws",
		Name: "Panic Workspace",
	}
	func() {
		defer func() {
			if r := recover(); r == nil {
				t.Fatal("expected panic to propagate after rollback")
			}
		}()
		_ = txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
			if createErr := wsRepo.WithScope(scope).Create(txCtx, panicWS); createErr != nil {
				return createErr
			}
			panic("unexpected invariant crash")
		})
	}()
	if _, getErr := wsRepo.GetByID(ctx, panicWS.ID); !errors.Is(getErr, errs.ErrNotFound) {
		t.Fatalf("expected panicked workspace to roll back, got err=%v", getErr)
	}

	// 4. WithNoAuditTransaction disables IsAuditEnabled and commits maintenance writes cleanly.
	maintWS := workspace.Workspace{
		ID:   uuid.New(),
		Slug: "maint-ws",
		Name: "Maintenance Workspace",
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if scope.IsAuditEnabled() {
			t.Fatal("expected IsAuditEnabled() == false inside WithNoAuditTransaction")
		}
		return wsRepo.WithScope(scope).Create(txCtx, maintWS)
	}); err != nil {
		t.Fatalf("WithNoAuditTransaction: %v", err)
	}
	if got, getErr := wsRepo.GetByID(ctx, maintWS.ID); getErr != nil || got.Slug != "maint-ws" {
		t.Fatalf("expected maintenance workspace to persist, got %+v, err=%v", got, getErr)
	}
}

// TestRepositoriesLosslessRoundTripIsolationAndSoftDelete exercises all 5 domain
// repositories end-to-end: lossless round-tripping, tenant isolation, soft-delete
// slug/key reuse, workflow state seeding, sequence allocation, relations, comments,
// leases, compact queues, project digests, and audit queries.
func TestRepositoriesLosslessRoundTripIsolationAndSoftDelete(t *testing.T) {
	t.Parallel()

	adapter := openMigratedSQLiteAdapter(t)
	ctx := context.Background()

	wsRepo := adapter.WorkspaceRepository()
	projRepo := adapter.ProjectRepository()
	objRepo := adapter.ObjectiveRepository()
	taskRepo := adapter.TaskRepository()
	auditRepo := adapter.AuditRepository()
	txMgr := adapter.TxManager()

	// --- 1. Workspace & Member round-trip + multi-workspace membership + soft-delete slug reuse ---
	wsA := workspace.Workspace{
		ID:                     uuid.New(),
		Slug:                   "acme-eng",
		Name:                   "Acme Engineering",
		Description:            "Primary platform workspace",
		DefaultLeaseTTLSeconds: 900,
		Labels:                 map[string]string{"tier": "enterprise", "region": "eu"},
	}
	wsB := workspace.Workspace{
		ID:          uuid.New(),
		Slug:        "other-tenant",
		Name:        "Other Tenant",
		Description: "Isolated second tenant",
	}
	sharedHumanID := uuid.New()
	agentActorID := uuid.New()

	if err := txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wTx := wsRepo.WithScope(scope)
		if err := wTx.Create(txCtx, wsA); err != nil {
			return err
		}
		if err := wTx.Create(txCtx, wsB); err != nil {
			return err
		}
		if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsA.ID,
			ActorID:     sharedHumanID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "alice",
			DisplayName: "Alice Maintainer",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsA.ID,
			ActorID:     agentActorID,
			Kind:        authctx.ActorKindAgent,
			Handle:      "swe-agent-01",
			DisplayName: "Autonomous Agent 01",
			Role:        workspace.MemberRoleContributor,
		}); err != nil {
			return err
		}
		// Same human ActorID joining wsB must succeed without PK collision.
		if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsB.ID,
			ActorID:     sharedHumanID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "alice",
			DisplayName: "Alice in Tenant B",
			Role:        workspace.MemberRoleReader,
		}); err != nil {
			return err
		}
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  wsA.ID,
			ActorID:      sharedHumanID,
			Action:       tx.AuditActionCreate,
			ResourceType: "workspace",
			ResourceID:   wsA.ID.String(),
			NewValues:    []byte(`{"slug":"acme-eng"}`),
		})
	}); err != nil {
		t.Fatalf("seed workspaces & members: %v", err)
	}

	gotWSA, err := wsRepo.GetBySlug(ctx, "acme-eng")
	if err != nil {
		t.Fatalf("wsRepo.GetBySlug: %v", err)
	}
	if gotWSA.Name != wsA.Name || gotWSA.Description != wsA.Description ||
		gotWSA.DefaultLeaseTTLSeconds != 900 || gotWSA.Labels["tier"] != "enterprise" || gotWSA.Labels["region"] != "eu" {
		t.Fatalf("Workspace round-trip mismatch: got %+v", gotWSA)
	}

	// Handle collision with a different ActorID in the same workspace must return ErrConflict.
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return wsRepo.WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsA.ID,
			ActorID:     uuid.New(),
			Kind:        authctx.ActorKindHuman,
			Handle:      "alice",
			DisplayName: "Impersonator",
			Role:        workspace.MemberRoleReader,
		})
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("expected errs.ErrConflict on duplicate member handle, got %v", err)
	}

	actorWorkspaces, err := wsRepo.ListForActor(ctx, sharedHumanID)
	if err != nil {
		t.Fatalf("ListForActor: %v", err)
	}
	if len(actorWorkspaces) != 2 || actorWorkspaces[0].Slug != "acme-eng" || actorWorkspaces[1].Slug != "other-tenant" {
		t.Fatalf("ListForActor mismatch: %+v", actorWorkspaces)
	}

	membersA, err := wsRepo.ListMembers(ctx, wsA.ID)
	if err != nil {
		t.Fatalf("ListMembers(wsA): %v", err)
	}
	if len(membersA) != 2 || membersA[0].Handle != "alice" || membersA[0].Role != workspace.MemberRoleOwner ||
		membersA[1].Handle != "swe-agent-01" || membersA[1].Kind != authctx.ActorKindAgent {
		t.Fatalf("ListMembers(wsA) mismatch: %+v", membersA)
	}

	// Soft-delete and slug reuse on Workspace.
	tempWS := workspace.Workspace{ID: uuid.New(), Slug: "ephemeral-ws", Name: "Ephemeral"}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := wsRepo.WithScope(scope).Create(txCtx, tempWS); err != nil {
			return err
		}
		return wsRepo.WithScope(scope).SoftDelete(txCtx, tempWS.ID)
	}); err != nil {
		t.Fatalf("create + soft-delete ephemeral workspace: %v", err)
	}
	if _, err := wsRepo.GetBySlug(ctx, "ephemeral-ws"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for soft-deleted workspace, got %v", err)
	}
	reusedWS := workspace.Workspace{ID: uuid.New(), Slug: "ephemeral-ws", Name: "Reborn"}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return wsRepo.WithScope(scope).Create(txCtx, reusedWS)
	}); err != nil {
		t.Fatalf("expected slug reuse after workspace soft-delete to succeed: %v", err)
	}

	// --- 2. Project round-trip, default workflow states, NextTaskSequence & soft-delete slug reuse ---
	unregisteredCreator := uuid.New() // Verifies FK safety even when creator wasn't pre-inserted via UpsertMember!
	projA := project.Project{
		ID:            uuid.New(),
		WorkspaceID:   wsA.ID,
		Slug:          "flowsk-core",
		KeyPrefix:     "FLW",
		Name:          "Flowsk Core",
		Description:   "Core persistence & language engine",
		RemoteRepoURL: "https://github.com/mindmain/flowsk",
		DefaultBranch: "main",
		Status:        project.StatusActive,
		Tags:          []string{"golang", "sqlite"},
		CreatedBy:     unregisteredCreator,
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return projRepo.WithScope(scope).Create(txCtx, projA)
	}); err != nil {
		t.Fatalf("projRepo.Create: %v", err)
	}

	gotProj, err := projRepo.GetBySlug(ctx, wsA.ID, "flowsk-core")
	if err != nil {
		t.Fatalf("projRepo.GetBySlug: %v", err)
	}
	if gotProj.RemoteRepoURL != projA.RemoteRepoURL || gotProj.DefaultBranch != "main" ||
		len(gotProj.Tags) != 2 || gotProj.Tags[0] != "golang" || gotProj.CreatedBy != unregisteredCreator {
		t.Fatalf("Project round-trip mismatch: %+v", gotProj)
	}

	// Tenant isolation check: wsB cannot read, update, or soft-delete wsA's project.
	if _, err := projRepo.GetByID(ctx, wsB.ID, projA.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant GetByID = %v, want errs.ErrNotFound", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return projRepo.WithScope(scope).SoftDelete(txCtx, wsB.ID, projA.ID)
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant SoftDelete = %v, want errs.ErrNotFound", err)
	}

	// Stub creator must not pollute WorkspaceRepository.ListMembers!
	membersAfterStub, err := wsRepo.ListMembers(ctx, wsA.ID)
	if err != nil || len(membersAfterStub) != 2 {
		t.Fatalf("expected stub FK actor to stay hidden from ListMembers, got %+v (err=%v)", membersAfterStub, err)
	}

	// NextTaskSequence increments monotonically (FLW-1, FLW-2).
	var pfx1, pfx2 string
	var seq1, seq2 int64
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var seqErr error
		pfx1, seq1, seqErr = projRepo.WithScope(scope).NextTaskSequence(txCtx, wsA.ID, projA.ID)
		if seqErr != nil {
			return seqErr
		}
		pfx2, seq2, seqErr = projRepo.WithScope(scope).NextTaskSequence(txCtx, wsA.ID, projA.ID)
		return seqErr
	}); err != nil {
		t.Fatalf("NextTaskSequence: %v", err)
	}
	if pfx1 != "FLW" || seq1 != 1 || pfx2 != "FLW" || seq2 != 2 {
		t.Fatalf("NextTaskSequence = (%s-%d, %s-%d), want (FLW-1, FLW-2)", pfx1, seq1, pfx2, seq2)
	}

	// Soft-delete project & reuse slug + key_prefix.
	tempProj := project.Project{
		ID:          uuid.New(),
		WorkspaceID: wsA.ID,
		Slug:        "temp-proj",
		KeyPrefix:   "TMP",
		Name:        "Temporary",
		Status:      project.StatusActive,
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		pTx := projRepo.WithScope(scope)
		if err := pTx.Create(txCtx, tempProj); err != nil {
			return err
		}
		if err := pTx.SoftDelete(txCtx, wsA.ID, tempProj.ID); err != nil {
			return err
		}
		tempProj.ID = uuid.New()
		return pTx.Create(txCtx, tempProj)
	}); err != nil {
		t.Fatalf("project soft-delete & slug/prefix reuse failed: %v", err)
	}

	// --- 3. Objective round-trip, priority ordering & soft-delete slug reuse ---
	targetDeadline := time.Now().UTC().Add(72 * time.Hour).Truncate(time.Millisecond)
	objA := objective.Objective{
		ID:              uuid.New(),
		WorkspaceID:     wsA.ID,
		ProjectID:       projA.ID,
		Slug:            "m1-storage-engine",
		Title:           "Deliver Dual-Engine Storage",
		Summary:         "Zero-SQLITE_BUSY WAL persistence and Postgres parity",
		SuccessCriteria: []string{"100% repo tests green", "Zero race warnings"},
		Status:          objective.StatusActive,
		PriorityRank:    1,
		TargetDate:      &targetDeadline,
		CreatedBy:       sharedHumanID,
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return objRepo.WithScope(scope).Create(txCtx, objA)
	}); err != nil {
		t.Fatalf("objRepo.Create: %v", err)
	}

	// Duplicate slug in same project must return ErrConflict.
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		dup := objA.Clone()
		dup.ID = uuid.New()
		return objRepo.WithScope(scope).Create(txCtx, dup)
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("duplicate objective slug error = %v, want errs.ErrConflict", err)
	}

	gotObj, err := objRepo.GetBySlug(ctx, wsA.ID, projA.ID, "m1-storage-engine")
	if err != nil {
		t.Fatalf("objRepo.GetBySlug: %v", err)
	}
	if gotObj.Summary != objA.Summary || len(gotObj.SuccessCriteria) != 2 ||
		gotObj.PriorityRank != 1 || gotObj.TargetDate == nil || !gotObj.TargetDate.Equal(targetDeadline) {
		t.Fatalf("Objective round-trip mismatch: %+v", gotObj)
	}

	// Cross-tenant isolation on Objective.
	if _, err := objRepo.GetByID(ctx, wsB.ID, objA.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant objRepo.GetByID = %v, want errs.ErrNotFound", err)
	}

	// Soft-delete objective & reuse slug.
	tempObj := objective.Objective{
		ID:          uuid.New(),
		WorkspaceID: wsA.ID,
		ProjectID:   projA.ID,
		Slug:        "retire-me",
		Title:       "Temporary Goal",
		Status:      objective.StatusDraft,
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		oTx := objRepo.WithScope(scope)
		if err := oTx.Create(txCtx, tempObj); err != nil {
			return err
		}
		if err := oTx.SoftDelete(txCtx, wsA.ID, tempObj.ID); err != nil {
			return err
		}
		tempObj.ID = uuid.New()
		return oTx.Create(txCtx, tempObj)
	}); err != nil {
		t.Fatalf("objective soft-delete & slug reuse failed: %v", err)
	}

	// --- 4. Task round-trip (KindChore, auto-Key minting, Version optimistic lock, Relations, Comments, Leases, Digest) ---
	epicTask := task.Task{
		ID:                 uuid.New(),
		WorkspaceID:        wsA.ID,
		ProjectID:          projA.ID,
		ObjectiveID:        &objA.ID,
		Key:                "", // Must auto-allocate FLW-3 from project!
		Kind:               task.KindEpic,
		Title:              "Storage Epic",
		Description:        "Parent epic for storage",
		AcceptanceCriteria: []string{"SQLite green", "Postgres green"},
		Status:             task.StatusReady,
		Priority:           task.PriorityCritical,
		Tags:               []string{"db", "storage"},
		Labels:             map[string]string{"component": "adapter"},
		CreatedBy:          sharedHumanID,
	}
	choreBlocker := task.Task{
		ID:                 uuid.New(),
		WorkspaceID:        wsA.ID,
		ProjectID:          projA.ID,
		ObjectiveID:        &objA.ID,
		ParentTaskID:       &epicTask.ID,
		Key:                "", // Must auto-allocate FLW-4!
		Kind:               task.KindChore,
		Title:              "Wire SQLite WAL Pragmas",
		Description:        "Configure busy_timeout and foreign_keys",
		AcceptanceCriteria: []string{"WAL enabled"},
		Status:             task.StatusReady,
		Priority:           task.PriorityHigh,
		AssigneeActorID:    &agentActorID,
		Tags:               []string{"sqlite", "wal"},
		Labels:             map[string]string{"owner": "agent"},
		CreatedBy:          sharedHumanID,
	}
	blockedResearch := task.Task{
		ID:           uuid.New(),
		WorkspaceID:  wsA.ID,
		ProjectID:    projA.ID,
		ObjectiveID:  &objA.ID,
		ParentTaskID: &epicTask.ID,
		Key:          "FLW-100",
		Kind:         task.KindResearch,
		Title:        "Benchmark Multi-Agent Throughput",
		Description:  "Depends on WAL pragmas",
		Status:       task.StatusReady,
		Priority:     task.PriorityMedium,
		Tags:         []string{"bench"},
		CreatedBy:    sharedHumanID,
	}

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		if err := tTx.Create(txCtx, epicTask); err != nil {
			return err
		}
		if err := tTx.Create(txCtx, choreBlocker); err != nil {
			return err
		}
		if err := tTx.Create(txCtx, blockedResearch); err != nil {
			return err
		}
		// Add 'blocks' relation (choreBlocker blocks blockedResearch) and 'subtask_of' relation with Note!
		if err := tTx.CreateRelation(txCtx, task.TaskRelation{
			ID:           uuid.New(),
			WorkspaceID:  wsA.ID,
			SourceTaskID: choreBlocker.ID,
			TargetTaskID: blockedResearch.ID,
			Type:         task.RelationBlocks,
			Note:         "Pragmas must land before running throughput benchmarks",
			CreatedBy:    sharedHumanID,
		}); err != nil {
			return err
		}
		return tTx.CreateRelation(txCtx, task.TaskRelation{
			ID:           uuid.New(),
			WorkspaceID:  wsA.ID,
			SourceTaskID: blockedResearch.ID,
			TargetTaskID: epicTask.ID,
			Type:         task.RelationSubtaskOf,
			Note:         "Child spike under storage epic",
			CreatedBy:    sharedHumanID,
		})
	}); err != nil {
		t.Fatalf("seed tasks & relations: %v", err)
	}

	gotChore, err := taskRepo.GetByID(ctx, wsA.ID, choreBlocker.ID)
	if err != nil {
		t.Fatalf("taskRepo.GetByID(choreBlocker): %v", err)
	}
	if gotChore.Key != "FLW-4" || gotChore.Kind != task.KindChore || gotChore.Priority != task.PriorityHigh ||
		gotChore.Status != task.StatusReady || gotChore.Version != 1 ||
		len(gotChore.AcceptanceCriteria) != 1 || gotChore.Labels["owner"] != "agent" ||
		len(gotChore.Tags) != 2 {
		t.Fatalf("Task KindChore round-trip mismatch: %+v", gotChore)
	}

	gotBlocked, err := taskRepo.GetByKey(ctx, wsA.ID, "FLW-100")
	if err != nil {
		t.Fatalf("taskRepo.GetByKey(FLW-100): %v", err)
	}
	if gotBlocked.Kind != task.KindResearch || gotBlocked.UnresolvedBlockerCount != 1 {
		t.Fatalf("expected FLW-100 KindResearch with UnresolvedBlockerCount=1, got %+v", gotBlocked)
	}

	// Verify TaskRelation lossless round-tripping (including RelationSubtaskOf and Note!).
	rels, err := taskRepo.ListRelationsForTask(ctx, wsA.ID, blockedResearch.ID)
	if err != nil {
		t.Fatalf("ListRelationsForTask: %v", err)
	}
	if len(rels) != 2 {
		t.Fatalf("len(ListRelationsForTask) = %d, want 2", len(rels))
	}
	var sawBlocks, sawSubtask bool
	for _, r := range rels {
		if r.Type == task.RelationBlocks && r.Note == "Pragmas must land before running throughput benchmarks" {
			sawBlocks = true
		}
		if r.Type == task.RelationSubtaskOf && r.Note == "Child spike under storage epic" {
			sawSubtask = true
		}
	}
	if !sawBlocks || !sawSubtask {
		t.Fatalf("TaskRelation lossless round-trip failed: %+v", rels)
	}

	// Verify workspace-wide relation listing returns active edges and enforces workspace isolation.
	wsRels, err := taskRepo.ListRelationsForWorkspace(ctx, wsA.ID)
	if err != nil {
		t.Fatalf("ListRelationsForWorkspace(wsA): %v", err)
	}
	if len(wsRels) != 2 {
		t.Fatalf("len(ListRelationsForWorkspace(wsA)) = %d, want 2", len(wsRels))
	}
	otherRels, err := taskRepo.ListRelationsForWorkspace(ctx, uuid.New())
	if err != nil {
		t.Fatalf("ListRelationsForWorkspace(other): %v", err)
	}
	if len(otherRels) != 0 {
		t.Fatalf("len(ListRelationsForWorkspace(other)) = %d, want 0", len(otherRels))
	}

	// Verify TaskComment lossless round-tripping across all CommentKinds.
	for _, kind := range []task.CommentKind{
		task.CommentKindProgress,
		task.CommentKindBlocker,
		task.CommentKindDecision,
		task.CommentKindHandoff,
		task.CommentKindNote,
	} {
		if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
			return taskRepo.WithScope(scope).CreateComment(txCtx, task.TaskComment{
				ID:            uuid.New(),
				WorkspaceID:   wsA.ID,
				TaskID:        choreBlocker.ID,
				AuthorActorID: agentActorID,
				AuthorKind:    authctx.ActorKindAgent,
				AuthorHandle:  "swe-agent-01",
				Kind:          kind,
				Body:          "Entry for " + string(kind),
			})
		}); err != nil {
			t.Fatalf("CreateComment(%s): %v", kind, err)
		}
	}
	comments, err := taskRepo.ListComments(ctx, wsA.ID, choreBlocker.ID, 10)
	if err != nil || len(comments) != 5 {
		t.Fatalf("ListComments = %+v (err=%v), want 5", comments, err)
	}
	if comments[2].Kind != task.CommentKindDecision || comments[2].AuthorHandle != "swe-agent-01" ||
		comments[2].AuthorKind != authctx.ActorKindAgent {
		t.Fatalf("TaskComment round-trip mismatch: %+v", comments[2])
	}

	// Verify Lease acquisition, ActiveLease population, Digest, and Optimistic Version Locking.
	now := time.Now().UTC().Truncate(time.Millisecond)
	lease := task.ClaimLease{
		TaskID:         choreBlocker.ID,
		WorkspaceID:    wsA.ID,
		LeaseToken:     "tok-001",
		HolderActorID:  agentActorID,
		HolderKind:     authctx.ActorKindAgent,
		HolderHandle:   "swe-agent-01",
		AgentSessionID: "sess-xyz",
		AcquiredAt:     now,
		HeartbeatAt:    now,
		ExpiresAt:      now.Add(10 * time.Minute),
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).UpsertLease(txCtx, lease)
	}); err != nil {
		t.Fatalf("UpsertLease: %v", err)
	}

	gotLease, err := taskRepo.GetLease(ctx, wsA.ID, choreBlocker.ID)
	if err != nil {
		t.Fatalf("GetLease: %v", err)
	}
	if gotLease.LeaseToken != "tok-001" || gotLease.AgentSessionID != "sess-xyz" ||
		gotLease.HolderActorID != agentActorID || gotLease.HolderHandle != "swe-agent-01" {
		t.Fatalf("ClaimLease round-trip mismatch: %+v", gotLease)
	}

	// Cross-tenant isolation on Task & Lease.
	if _, err := taskRepo.GetByID(ctx, wsB.ID, choreBlocker.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant taskRepo.GetByID = %v, want errs.ErrNotFound", err)
	}
	if _, err := taskRepo.GetLease(ctx, wsB.ID, choreBlocker.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant taskRepo.GetLease = %v, want errs.ErrNotFound", err)
	}

	// Compact queue & ProjectDigest accuracy before completing blocker.
	queue, err := taskRepo.QueryCompactQueue(ctx, task.AgentWorkQueueFilter{
		WorkspaceID:   wsA.ID,
		ProjectID:     projA.ID,
		Statuses:      []task.Status{task.StatusReady},
		OnlyUnblocked: true,
		OnlyUnclaimed: true,
		Limit:         10,
	}, now)
	if err != nil {
		t.Fatalf("QueryCompactQueue: %v", err)
	}
	// Only epicTask (FLW-3) is Ready + Unblocked + Unclaimed!
	if len(queue) != 1 || queue[0].ID != epicTask.ID || queue[0].ObjectiveSlug != "m1-storage-engine" {
		t.Fatalf("QueryCompactQueue unexpected result: %+v", queue)
	}

	digest, err := taskRepo.BuildProjectDigest(ctx, wsA.ID, projA.ID, task.DigestOptions{
		MaxReadyTasks:   10,
		MaxBlockedTasks: 10,
	}, now)
	if err != nil {
		t.Fatalf("BuildProjectDigest: %v", err)
	}
	if digest.ProjectSlug != "flowsk-core" || len(digest.ActiveObjectives) != 1 ||
		digest.ActiveObjectives[0].OpenTaskCount != 3 ||
		len(digest.ReadyQueue) != 1 || len(digest.ActiveLeases) != 1 || len(digest.BlockedTasks) != 1 {
		t.Fatalf("ProjectDigest mismatch: %+v", digest)
	}

	// Optimistic locking: wrong ExpectedVersion returns ErrConflict; matching ExpectedVersion increments Version -> 2 and transitions to Done!
	staleVer := int64(99)
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).Update(txCtx, gotChore, &staleVer)
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("expected ErrConflict on stale ExpectedVersion, got %v", err)
	}

	expectedV1 := int64(1)
	completedAt := time.Now().UTC().Truncate(time.Millisecond)
	gotChore.Status = task.StatusDone
	gotChore.CompletedAt = &completedAt
	var auditRecID uuid.UUID
	if err := txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		if err := tTx.Update(txCtx, gotChore, &expectedV1); err != nil {
			return err
		}
		if err := tTx.DeleteLease(txCtx, wsA.ID, gotChore.ID); err != nil {
			return err
		}
		auditRecID = uuid.New()
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			ID:           auditRecID,
			WorkspaceID:  wsA.ID,
			ActorID:      agentActorID,
			Action:       tx.AuditActionTransition,
			ResourceType: "task",
			ResourceID:   gotChore.Key,
			OldValues:    []byte(`{"status":"ready"}`),
			NewValues:    []byte(`{"status":"done"}`),
		})
	}); err != nil {
		t.Fatalf("Update(Done) + DeleteLease + Audit: %v", err)
	}

	// Now choreBlocker is Version=2, Status=Done, and blockedResearch has UnresolvedBlockerCount == 0!
	afterDone, err := taskRepo.GetByID(ctx, wsA.ID, gotChore.ID)
	if err != nil {
		t.Fatalf("GetByID after Done: %v", err)
	}
	if afterDone.Status != task.StatusDone || afterDone.Version != 2 || afterDone.ActiveLease != nil {
		t.Fatalf("expected Done v2 with nil ActiveLease, got %+v", afterDone)
	}
	unblockedNow, err := taskRepo.GetByID(ctx, wsA.ID, blockedResearch.ID)
	if err != nil || unblockedNow.UnresolvedBlockerCount != 0 {
		t.Fatalf("expected FLW-100 UnresolvedBlockerCount=0 after blocker completed, got %+v (err=%v)", unblockedNow, err)
	}

	// Task soft-delete & Key reuse.
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		if err := tTx.SoftDelete(txCtx, wsA.ID, blockedResearch.ID); err != nil {
			return err
		}
		reborn := blockedResearch.Clone()
		reborn.ID = uuid.New()
		reborn.ParentTaskID = nil
		return tTx.Create(txCtx, reborn)
	}); err != nil {
		t.Fatalf("task soft-delete & key FLW-100 reuse failed: %v", err)
	}

	// --- 5. AuditRepository GetByID, Query filtering & tenant isolation ---
	gotAudit, err := auditRepo.GetByID(ctx, wsA.ID, auditRecID)
	if err != nil {
		t.Fatalf("auditRepo.GetByID: %v", err)
	}
	if gotAudit.Action != tx.AuditActionTransition || gotAudit.ResourceType != "task" ||
		gotAudit.ResourceID != gotChore.Key || gotAudit.ActorID != agentActorID ||
		gotAudit.ActorHandle != "swe-agent-01" || gotAudit.ActorKind != authctx.ActorKindAgent ||
		!bytes.Equal(gotAudit.OldValues, []byte(`{"status":"ready"}`)) ||
		!bytes.Equal(gotAudit.NewValues, []byte(`{"status":"done"}`)) {
		t.Fatalf("Audit Record round-trip mismatch: %+v", gotAudit)
	}
	if _, err := auditRepo.GetByID(ctx, wsB.ID, auditRecID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant auditRepo.GetByID = %v, want errs.ErrNotFound", err)
	}

	queriedAudits, err := auditRepo.Query(ctx, audit.QueryFilter{
		WorkspaceID:  wsA.ID,
		ActorID:      agentActorID,
		Action:       tx.AuditActionTransition,
		ResourceType: "task",
		Limit:        10,
	})
	if err != nil || len(queriedAudits) != 1 || queriedAudits[0].ID != auditRecID {
		t.Fatalf("auditRepo.Query mismatch: %+v (err=%v)", queriedAudits, err)
	}

	// Verify DeleteExpiredLeases reaps expired leases cleanly without touching unexpired leases.
	expiredLease := task.ClaimLease{
		TaskID:        epicTask.ID,
		WorkspaceID:   wsA.ID,
		LeaseToken:    "expired-tok",
		HolderActorID: agentActorID,
		HolderKind:    authctx.ActorKindAgent,
		HolderHandle:  "swe-agent-01",
		AcquiredAt:    now.Add(-20 * time.Minute),
		HeartbeatAt:   now.Add(-20 * time.Minute),
		ExpiresAt:     now.Add(-5 * time.Minute),
	}
	var reapedCount int64
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		if err := tTx.UpsertLease(txCtx, expiredLease); err != nil {
			return err
		}
		var reapErr error
		reapedCount, reapErr = tTx.DeleteExpiredLeases(txCtx, wsA.ID, now)
		return reapErr
	}); err != nil {
		t.Fatalf("DeleteExpiredLeases: %v", err)
	}
	if reapedCount != 1 {
		t.Fatalf("reapedCount = %d, want 1", reapedCount)
	}
	if _, err := taskRepo.GetLease(ctx, wsA.ID, epicTask.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected reaped lease to be deleted, got %v", err)
	}
}

// TestConcurrentMultiAgentStressSQLiteWAL spawns 20 concurrent agent goroutines
// competing to claim a shared pool of tasks and read digests simultaneously under
// -race, verifying zero SQLITE_BUSY errors and zero double-claims.
func TestConcurrentMultiAgentStressSQLiteWAL(t *testing.T) {
	t.Parallel()

	adapter := openMigratedSQLiteAdapter(t)
	ctx := context.Background()

	wsRepo := adapter.WorkspaceRepository()
	projRepo := adapter.ProjectRepository()
	taskRepo := adapter.TaskRepository()
	txMgr := adapter.TxManager()

	ws := workspace.Workspace{ID: uuid.New(), Slug: "swarm-ws", Name: "Swarm Workspace"}
	proj := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws.ID,
		Slug:        "swarm-proj",
		KeyPrefix:   "SWM",
		Name:        "Swarm Project",
		Status:      project.StatusActive,
	}

	const numTasks = 10
	const numAgents = 20

	taskIDs := make([]uuid.UUID, numTasks)
	agentIDs := make([]uuid.UUID, numAgents)

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := wsRepo.WithScope(scope).Create(txCtx, ws); err != nil {
			return err
		}
		for i := range numAgents {
			agentIDs[i] = uuid.New()
			if err := wsRepo.WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
				WorkspaceID: ws.ID,
				ActorID:     agentIDs[i],
				Kind:        authctx.ActorKindAgent,
				Handle:      fmt.Sprintf("worker-%02d", i),
				DisplayName: fmt.Sprintf("Worker %02d", i),
				Role:        workspace.MemberRoleContributor,
			}); err != nil {
				return err
			}
		}
		if err := projRepo.WithScope(scope).Create(txCtx, proj); err != nil {
			return err
		}
		for i := range numTasks {
			taskIDs[i] = uuid.New()
			if err := taskRepo.WithScope(scope).Create(txCtx, task.Task{
				ID:          taskIDs[i],
				WorkspaceID: ws.ID,
				ProjectID:   proj.ID,
				Kind:        task.KindFeature,
				Title:       fmt.Sprintf("Concurrent Work Item %d", i),
				Status:      task.StatusReady,
				Priority:    task.PriorityHigh,
				CreatedBy:   agentIDs[0],
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed concurrent stress fixture: %v", err)
	}

	// Track which agent successfully claimed each task to prove zero double-claims.
	var claimMu sync.Mutex
	claimedWinner := make(map[uuid.UUID]uuid.UUID, numTasks)
	var unexpectedErrors atomic.Int32

	var wg sync.WaitGroup
	startGate := make(chan struct{})

	for a := range numAgents {
		agentID := agentIDs[a]
		handle := fmt.Sprintf("worker-%02d", a)
		wg.Add(1)
		go func(workerIdx int) {
			defer wg.Done()
			<-startGate

			// Interleave concurrent reader pool digest queries while writers run transactions!
			if _, digestErr := taskRepo.BuildProjectDigest(ctx, ws.ID, proj.ID, task.DigestOptions{MaxReadyTasks: 5}, time.Now().UTC()); digestErr != nil {
				t.Errorf("worker %d BuildProjectDigest failed: %v", workerIdx, digestErr)
				unexpectedErrors.Add(1)
				return
			}

			for offset := range numTasks {
				targetTaskID := taskIDs[(workerIdx+offset)%numTasks]
				claimed := false

				txErr := txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
					tTx := taskRepo.WithScope(scope)
					now := time.Now().UTC()
					current, getErr := tTx.GetByID(txCtx, ws.ID, targetTaskID)
					if getErr != nil {
						return getErr
					}
					if current.ActiveLease != nil && !current.ActiveLease.IsExpiredAt(now) {
						return errs.New(errs.ErrLeaseHeld, "stress.claim", "already claimed")
					}
					lease := task.ClaimLease{
						TaskID:        targetTaskID,
						WorkspaceID:   ws.ID,
						LeaseToken:    uuid.NewString(),
						HolderActorID: agentID,
						HolderKind:    authctx.ActorKindAgent,
						HolderHandle:  handle,
						AcquiredAt:    now,
						HeartbeatAt:   now,
						ExpiresAt:     now.Add(5 * time.Minute),
					}
					if upsertErr := tTx.UpsertLease(txCtx, lease); upsertErr != nil {
						return upsertErr
					}
					return scope.Audit().Record(txCtx, tx.AuditEntry{
						WorkspaceID:  ws.ID,
						ActorID:      agentID,
						Action:       tx.AuditActionClaim,
						ResourceType: "task",
						ResourceID:   targetTaskID.String(),
						NewValues:    []byte(`{"claimed":true}`),
					})
				})

				if txErr == nil {
					claimed = true
				} else if !errors.Is(txErr, errs.ErrLeaseHeld) {
					t.Errorf("worker %d unexpected transaction error: %v", workerIdx, txErr)
					unexpectedErrors.Add(1)
					return
				}

				if claimed {
					claimMu.Lock()
					if prev, dup := claimedWinner[targetTaskID]; dup {
						t.Errorf("DOUBLE CLAIM DETECTED on task %s: %s and %s", targetTaskID, prev, agentID)
						unexpectedErrors.Add(1)
					} else {
						claimedWinner[targetTaskID] = agentID
					}
					claimMu.Unlock()
					break
				}
			}
		}(a)
	}

	close(startGate)
	wg.Wait()

	if unexpectedErrors.Load() != 0 {
		t.Fatalf("stress test recorded %d unexpected errors", unexpectedErrors.Load())
	}
	if len(claimedWinner) != numTasks {
		t.Fatalf("claimed tasks count = %d, want all %d tasks claimed exactly once", len(claimedWinner), numTasks)
	}
}

// TestRepositoryStabilizationInvariants verifies FLOWSK-14 persistence invariants:
//   - Clearing nullable Task (ObjectiveID, ParentTaskID, AssigneeActorID) and Objective (TargetDate)
//     clears both domain fields and underlying SQL columns while preserving EstimatePoints;
//   - Cross-project and cross-tenant ObjectiveID validation on TaskRepository.Create and Update;
//   - ProjectRepository.SoftDelete cascading soft-delete to tasks/objectives and KeyPrefix reuse;
//   - TaskRepository.Create O(1) sequence/identifier conflict reallocation and sidecar cleanup;
//   - BoardMetadataRepository & BoardMetadataService custom workflow states ("archived" mapping,
//     single-default invariant) and project labels CRUD;
//   - AuditRepository.Query SQL Offset/Limit pushdown and filtered pagination.
func TestRepositoryStabilizationInvariants(t *testing.T) {
	t.Parallel()

	adapter := openMigratedSQLiteAdapter(t)
	ctx := context.Background()

	wsRepo := adapter.WorkspaceRepository()
	projRepo := adapter.ProjectRepository()
	objRepo := adapter.ObjectiveRepository()
	taskRepo := adapter.TaskRepository()
	auditRepo := adapter.AuditRepository()
	txMgr := adapter.TxManager()
	readQ := adapter.SQLCBridge().ReadQueries()

	wsA := workspace.Workspace{ID: uuid.New(), Slug: "stab-ws-a", Name: "Stabilization A"}
	wsB := workspace.Workspace{ID: uuid.New(), Slug: "stab-ws-b", Name: "Stabilization B"}
	actorID := uuid.New()
	assigneeID := uuid.New()

	proj1 := project.Project{ID: uuid.New(), WorkspaceID: wsA.ID, Slug: "proj-one", KeyPrefix: "ONE", Name: "Project One", Status: project.StatusActive, CreatedBy: actorID}
	proj2 := project.Project{ID: uuid.New(), WorkspaceID: wsA.ID, Slug: "proj-two", KeyPrefix: "TWO", Name: "Project Two", Status: project.StatusActive, CreatedBy: actorID}
	projB := project.Project{ID: uuid.New(), WorkspaceID: wsB.ID, Slug: "proj-b", KeyPrefix: "PRB", Name: "Project B", Status: project.StatusActive, CreatedBy: actorID}

	deadline := time.Now().UTC().Add(48 * time.Hour).Truncate(time.Millisecond)
	obj1 := objective.Objective{
		ID:          uuid.New(),
		WorkspaceID: wsA.ID,
		ProjectID:   proj1.ID,
		Slug:        "obj-one",
		Title:       "Objective One",
		Status:      objective.StatusActive,
		TargetDate:  &deadline,
		CreatedBy:   actorID,
	}
	objB := objective.Objective{
		ID:          uuid.New(),
		WorkspaceID: wsB.ID,
		ProjectID:   projB.ID,
		Slug:        "obj-b",
		Title:       "Objective B",
		Status:      objective.StatusActive,
		CreatedBy:   actorID,
	}

	parentTask := task.Task{
		ID:          uuid.New(),
		WorkspaceID: wsA.ID,
		ProjectID:   proj1.ID,
		Kind:        task.KindEpic,
		Title:       "Parent Epic",
		Status:      task.StatusReady,
		Priority:    task.PriorityHigh,
		CreatedBy:   actorID,
	}
	childTask := task.Task{
		ID:              uuid.New(),
		WorkspaceID:     wsA.ID,
		ProjectID:       proj1.ID,
		ObjectiveID:     &obj1.ID,
		ParentTaskID:    &parentTask.ID,
		AssigneeActorID: &assigneeID,
		Kind:            task.KindFeature,
		Title:           "Child Feature",
		Status:          task.StatusReady,
		Priority:        task.PriorityCritical,
		CreatedBy:       actorID,
	}

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := wsRepo.WithScope(scope).Create(txCtx, wsA); err != nil {
			return err
		}
		if err := wsRepo.WithScope(scope).Create(txCtx, wsB); err != nil {
			return err
		}
		for _, p := range []project.Project{proj1, proj2, projB} {
			if err := projRepo.WithScope(scope).Create(txCtx, p); err != nil {
				return err
			}
		}
		if err := objRepo.WithScope(scope).Create(txCtx, obj1); err != nil {
			return err
		}
		if err := objRepo.WithScope(scope).Create(txCtx, objB); err != nil {
			return err
		}
		if err := taskRepo.WithScope(scope).Create(txCtx, parentTask); err != nil {
			return err
		}
		return taskRepo.WithScope(scope).Create(txCtx, childTask)
	}); err != nil {
		t.Fatalf("seed stabilization fixtures: %v", err)
	}

	// 1. Cross-project and cross-tenant ObjectiveID validation on Create & Update.
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).Create(txCtx, task.Task{
			ID:          uuid.New(),
			WorkspaceID: wsA.ID,
			ProjectID:   proj2.ID,
			ObjectiveID: &obj1.ID, // belongs to proj1, not proj2!
			Title:       "Cross-project objective task",
			Status:      task.StatusReady,
		})
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for cross-project ObjectiveID on Create, got %v", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).Create(txCtx, task.Task{
			ID:          uuid.New(),
			WorkspaceID: wsA.ID,
			ProjectID:   proj1.ID,
			ObjectiveID: &objB.ID, // belongs to wsB!
			Title:       "Cross-tenant objective task",
			Status:      task.StatusReady,
		})
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for cross-tenant ObjectiveID on Create, got %v", err)
	}

	proj2Task := task.Task{
		ID:          uuid.New(),
		WorkspaceID: wsA.ID,
		ProjectID:   proj2.ID,
		Title:       "Proj2 Task",
		Status:      task.StatusReady,
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).Create(txCtx, proj2Task)
	}); err != nil {
		t.Fatalf("Create proj2Task: %v", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		badUpd := proj2Task.Clone()
		badUpd.ObjectiveID = &obj1.ID
		return taskRepo.WithScope(scope).Update(txCtx, badUpd, nil)
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for cross-project ObjectiveID on Update, got %v", err)
	}

	// 2. Nullable field clearing on Task (ObjectiveID, ParentTaskID, AssigneeActorID) & Objective (TargetDate).
	loadedChild, err := taskRepo.GetByID(ctx, wsA.ID, childTask.ID)
	if err != nil {
		t.Fatalf("GetByID(childTask): %v", err)
	}
	if loadedChild.ObjectiveID == nil || loadedChild.ParentTaskID == nil || loadedChild.AssigneeActorID == nil {
		t.Fatalf("expected non-nil initial pointers on childTask: %+v", loadedChild)
	}

	loadedChild.ObjectiveID = nil
	loadedChild.ParentTaskID = nil
	loadedChild.AssigneeActorID = nil

	loadedObj, err := objRepo.GetByID(ctx, wsA.ID, obj1.ID)
	if err != nil || loadedObj.TargetDate == nil {
		t.Fatalf("GetByID(obj1): %+v, err=%v", loadedObj, err)
	}
	loadedObj.TargetDate = nil

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := taskRepo.WithScope(scope).Update(txCtx, loadedChild, nil); err != nil {
			return err
		}
		return objRepo.WithScope(scope).Update(txCtx, loadedObj)
	}); err != nil {
		t.Fatalf("Update clearing nullable fields: %v", err)
	}

	clearedChild, err := taskRepo.GetByID(ctx, wsA.ID, childTask.ID)
	if err != nil {
		t.Fatalf("GetByID(clearedChild): %v", err)
	}
	if clearedChild.ObjectiveID != nil || clearedChild.ParentTaskID != nil || clearedChild.AssigneeActorID != nil {
		t.Fatalf("expected nil domain pointers after clearing, got %+v", clearedChild)
	}

	// Verify underlying SQL columns in ListTasksByProject and ListAgentClaimableTasks are NULL!
	wsAStr := wsA.ID.String()
	proj1Str := proj1.ID.String()
	obj1Str := obj1.ID.String()
	sqlTasks, err := readQ.ListTasksByProject(ctx, sqliteSQLCListTasksParams(wsAStr, proj1Str, nil))
	if err != nil {
		t.Fatalf("readQ.ListTasksByProject: %v", err)
	}
	var foundChildSQL bool
	for _, r := range sqlTasks {
		if r.ID == childTask.ID.String() {
			foundChildSQL = true
			if r.ObjectiveID != nil || r.ParentTaskID != nil || r.AssigneeActorID != nil {
				t.Fatalf("expected SQL NULL columns on cleared task, got obj=%v parent=%v assignee=%v",
					r.ObjectiveID, r.ParentTaskID, r.AssigneeActorID)
			}
		}
	}
	if !foundChildSQL {
		t.Fatal("childTask missing from ListTasksByProject")
	}
	byOldObj, err := readQ.ListTasksByProject(ctx, sqliteSQLCListTasksParams(wsAStr, proj1Str, &obj1Str))
	if err != nil || len(byOldObj) != 0 {
		t.Fatalf("expected 0 SQL tasks still linked to cleared ObjectiveID, got %d (err=%v)", len(byOldObj), err)
	}
	otherActorStr := uuid.NewString()
	claimable, err := readQ.ListAgentClaimableTasks(ctx, sqliteSQLCClaimableParams(wsAStr, &proj1Str, &otherActorStr, 20))
	if err != nil {
		t.Fatalf("ListAgentClaimableTasks: %v", err)
	}
	var childClaimable bool
	for _, c := range claimable {
		if c.ID == childTask.ID.String() && c.AssigneeActorID == nil {
			childClaimable = true
		}
	}
	if !childClaimable {
		t.Fatalf("expected cleared-assignee childTask to appear in ListAgentClaimableTasks for another actor")
	}

	clearedObj, err := objRepo.GetByID(ctx, wsA.ID, obj1.ID)
	if err != nil || clearedObj.TargetDate != nil {
		t.Fatalf("expected nil TargetDate on clearedObj, got %+v (err=%v)", clearedObj, err)
	}
	rawObj, err := readQ.GetObjectiveByID(ctx, sqliteSQLCGetObjParams(wsAStr, obj1Str))
	if err != nil || rawObj.TargetDate != nil {
		t.Fatalf("expected SQL NULL target_date on objective, got %v (err=%v)", rawObj.TargetDate, err)
	}

	// 3. TaskRepository.Create collision reallocation & relation sidecar cleanup on DeleteRelation + HardDelete.
	seqProj := project.Project{ID: uuid.New(), WorkspaceID: wsA.ID, Slug: "seq-proj", KeyPrefix: "SEQ", Name: "Seq Project", Status: project.StatusActive}
	manualSeq1 := task.Task{ID: uuid.New(), WorkspaceID: wsA.ID, ProjectID: seqProj.ID, Key: "SEQ-1", Title: "Manual SEQ-1", Status: task.StatusReady}
	collidingKey := task.Task{ID: uuid.New(), WorkspaceID: wsA.ID, ProjectID: seqProj.ID, Key: "SEQ-1", Title: "Colliding SEQ-1", Status: task.StatusArchived}
	rel1ID := uuid.New()
	rel2ID := uuid.New()

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := projRepo.WithScope(scope).Create(txCtx, seqProj); err != nil {
			return err
		}
		tTx := taskRepo.WithScope(scope)
		if err := tTx.Create(txCtx, manualSeq1); err != nil {
			return err
		}
		if err := tTx.Create(txCtx, collidingKey); err != nil {
			return err
		}
		if err := tTx.CreateRelation(txCtx, task.TaskRelation{
			ID:           rel1ID,
			WorkspaceID:  wsA.ID,
			SourceTaskID: manualSeq1.ID,
			TargetTaskID: collidingKey.ID,
			Type:         task.RelationBlocks,
			Note:         "sidecar-1",
			CreatedBy:    actorID,
		}); err != nil {
			return err
		}
		return tTx.CreateRelation(txCtx, task.TaskRelation{
			ID:           rel2ID,
			WorkspaceID:  wsA.ID,
			SourceTaskID: collidingKey.ID,
			TargetTaskID: manualSeq1.ID,
			Type:         task.RelationSubtaskOf,
			Note:         "sidecar-2",
			CreatedBy:    actorID,
		})
	}); err != nil {
		t.Fatalf("seed colliding task & sidecar relations: %v", err)
	}
	reallocated, err := taskRepo.GetByID(ctx, wsA.ID, collidingKey.ID)
	if err != nil || reallocated.Key != "SEQ-2" {
		t.Fatalf("expected colliding SEQ-1 to reallocate to SEQ-2, got %+v (err=%v)", reallocated, err)
	}

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := taskRepo.WithScope(scope).DeleteRelation(txCtx, wsA.ID, rel1ID); err != nil {
			return err
		}
		return taskRepo.WithScope(scope).HardDelete(txCtx, wsA.ID, collidingKey.ID)
	}); err != nil {
		t.Fatalf("DeleteRelation + HardDelete: %v", err)
	}
	for _, rid := range []uuid.UUID{rel1ID, rel2ID} {
		if _, bErr := readQ.GetDSLExecutionBatchByIdempotencyKey(ctx, sqliteSQLCBatchByKeyParams(wsAStr, db.RelationMetaIdempotencyKey(rid))); bErr == nil {
			t.Fatalf("expected relation sidecar %s to be deleted from dsl_execution_batches", rid)
		}
	}

	// 4. DeleteProject cascade soft-deletes tasks + objectives so KeyPrefix can be reused cleanly!
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).UpsertLease(txCtx, task.ClaimLease{
			TaskID:        manualSeq1.ID,
			WorkspaceID:   wsA.ID,
			LeaseToken:    "lease-before-proj-del",
			HolderActorID: actorID,
			HolderKind:    authctx.ActorKindHuman,
			HolderHandle:  "alice",
			AcquiredAt:    time.Now().UTC(),
			HeartbeatAt:   time.Now().UTC(),
			ExpiresAt:     time.Now().UTC().Add(10 * time.Minute),
		})
	}); err != nil {
		t.Fatalf("UpsertLease before project delete: %v", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return projRepo.WithScope(scope).SoftDelete(txCtx, wsA.ID, seqProj.ID)
	}); err != nil {
		t.Fatalf("SoftDelete(seqProj): %v", err)
	}
	if _, err := taskRepo.GetByID(ctx, wsA.ID, manualSeq1.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected task of deleted project to return ErrNotFound, got %v", err)
	}
	reusedSeqProj := project.Project{ID: uuid.New(), WorkspaceID: wsA.ID, Slug: "seq-proj-reborn", KeyPrefix: "SEQ", Name: "Seq Reborn", Status: project.StatusActive}
	rebornSeq1 := task.Task{ID: uuid.New(), WorkspaceID: wsA.ID, ProjectID: reusedSeqProj.ID, Title: "Fresh SEQ-1", Status: task.StatusReady}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := projRepo.WithScope(scope).Create(txCtx, reusedSeqProj); err != nil {
			return err
		}
		return taskRepo.WithScope(scope).Create(txCtx, rebornSeq1)
	}); err != nil {
		t.Fatalf("reuse KeyPrefix SEQ and mint SEQ-1 after project SoftDelete failed: %v", err)
	}
	gotRebornSeq1, err := taskRepo.GetByID(ctx, wsA.ID, rebornSeq1.ID)
	if err != nil || gotRebornSeq1.Key != "SEQ-1" {
		t.Fatalf("expected reborn project first task key SEQ-1, got %+v (err=%v)", gotRebornSeq1, err)
	}

	// 5. BoardMetadataService (WorkflowStates & ProjectLabels) end-to-end over SQLite.
	projSvc := project.NewService(projRepo, txMgr)
	authCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsA.ID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "alice",
	})
	states, err := projSvc.ListWorkflowStates(authCtx, wsA.ID, proj1.ID)
	if err != nil || len(states) != 8 {
		t.Fatalf("ListWorkflowStates = %d states (err=%v), want 8", len(states), err)
	}
	var sawArchivedCat bool
	for _, st := range states {
		if st.Name == "Archived" && st.Category == "archived" {
			sawArchivedCat = true
		}
	}
	if !sawArchivedCat {
		t.Fatalf("expected seeded Archived state to expose Category='archived', got %+v", states)
	}

	qaState, err := projSvc.CreateWorkflowState(authCtx, project.CreateWorkflowStateInput{
		WorkspaceID: wsA.ID,
		ProjectID:   proj1.ID,
		Name:        "QA Verification",
		Category:    "started",
		ColorHex:    "#14B8A6",
		Position:    45,
		IsDefault:   true,
	})
	if err != nil || !qaState.IsDefault || qaState.ColorHex != "#14B8A6" {
		t.Fatalf("CreateWorkflowState failed: %+v, err=%v", qaState, err)
	}
	newStateName := "Staging QA"
	updatedQA, err := projSvc.UpdateWorkflowState(authCtx, project.UpdateWorkflowStateInput{
		WorkspaceID: wsA.ID,
		ProjectID:   proj1.ID,
		StateID:     qaState.ID,
		Name:        &newStateName,
	})
	if err != nil || updatedQA.Name != "Staging QA" {
		t.Fatalf("UpdateWorkflowState failed: %+v, err=%v", updatedQA, err)
	}
	statesAfter, err := projSvc.ListWorkflowStates(authCtx, wsA.ID, proj1.ID)
	if err != nil {
		t.Fatalf("ListWorkflowStates after update: %v", err)
	}
	defaultCount := 0
	for _, st := range statesAfter {
		if st.IsDefault {
			defaultCount++
		}
	}
	if defaultCount != 1 {
		t.Fatalf("expected exactly 1 default workflow state in project, got %d", defaultCount)
	}

	lbl, err := projSvc.CreateLabel(authCtx, project.CreateProjectLabelInput{
		WorkspaceID: wsA.ID,
		ProjectID:   proj1.ID,
		Name:        "security",
		ColorHex:    "#EF4444",
		Description: "Security-sensitive change",
	})
	if err != nil || lbl.Name != "security" {
		t.Fatalf("CreateLabel failed: %+v, err=%v", lbl, err)
	}
	labels, err := projSvc.ListLabels(authCtx, wsA.ID, proj1.ID)
	if err != nil || len(labels) != 1 || labels[0].ID != lbl.ID {
		t.Fatalf("ListLabels = %+v, err=%v", labels, err)
	}
	if err := projSvc.DeleteLabel(authCtx, wsA.ID, proj1.ID, lbl.ID); err != nil {
		t.Fatalf("DeleteLabel failed: %v", err)
	}
	labelsAfterDel, err := projSvc.ListLabels(authCtx, wsA.ID, proj1.ID)
	if err != nil || len(labelsAfterDel) != 0 {
		t.Fatalf("expected 0 labels after DeleteLabel, got %+v (err=%v)", labelsAfterDel, err)
	}
	if err := projSvc.DeleteLabel(authCtx, wsA.ID, proj1.ID, lbl.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound deleting already-deleted label, got %v", err)
	}

	// 6. AuditRepository.Query Offset/Limit pagination (both pushdown and post-filtered).
	page1, err := auditRepo.Query(ctx, audit.QueryFilter{WorkspaceID: wsA.ID, Offset: 0, Limit: 2})
	if err != nil || len(page1) != 2 {
		t.Fatalf("auditRepo.Query page1 = %+v (err=%v)", page1, err)
	}
	page2, err := auditRepo.Query(ctx, audit.QueryFilter{WorkspaceID: wsA.ID, Offset: 2, Limit: 2})
	if err != nil || len(page2) != 2 || page1[0].ID == page2[0].ID {
		t.Fatalf("auditRepo.Query page2 = %+v (err=%v)", page2, err)
	}
	filteredCreate, err := auditRepo.Query(ctx, audit.QueryFilter{
		WorkspaceID: wsA.ID,
		Action:      tx.AuditActionCreate,
		Offset:      1,
		Limit:       1,
	})
	if err != nil || len(filteredCreate) != 1 || filteredCreate[0].Action != tx.AuditActionCreate {
		t.Fatalf("auditRepo.Query filteredCreate = %+v (err=%v)", filteredCreate, err)
	}

	// 7. TaskRepository LastSignalAt default NULL and TouchSignal round-trip.
	nullSigTask := task.Task{
		ID:          uuid.New(),
		WorkspaceID: wsA.ID,
		ProjectID:   proj1.ID,
		Kind:        task.KindChore,
		Title:       "Nullable Signal Task",
		Status:      task.StatusReady,
		Priority:    task.PriorityMedium,
		CreatedBy:   actorID,
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return adapter.TaskRepository().WithScope(scope).Create(txCtx, nullSigTask)
	}); err != nil {
		t.Fatalf("Create nullSigTask: %v", err)
	}
	gotNullSig, err := adapter.TaskRepository().GetByID(ctx, wsA.ID, nullSigTask.ID)
	if err != nil || gotNullSig.LastSignalAt != nil {
		t.Fatalf("expected default NULL LastSignalAt on SQLite task, got %v (err=%v)", gotNullSig.LastSignalAt, err)
	}
	touchTime := time.Now().UTC().Truncate(time.Millisecond)
	var touchedTask task.Task
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var tErr error
		touchedTask, tErr = adapter.TaskRepository().WithScope(scope).TouchSignal(txCtx, wsA.ID, nullSigTask.ID, touchTime)
		return tErr
	}); err != nil {
		t.Fatalf("TouchSignal: %v", err)
	}
	if touchedTask.LastSignalAt == nil || !touchedTask.LastSignalAt.Equal(touchTime) {
		t.Fatalf("TouchSignal round-trip = %v, want %v", touchedTask.LastSignalAt, touchTime)
	}
	if !touchedTask.UpdatedAt.Equal(gotNullSig.UpdatedAt) {
		t.Fatalf("expected TouchSignal not to mutate UpdatedAt (was %v, got %v)", gotNullSig.UpdatedAt, touchedTask.UpdatedAt)
	}
}

func sqliteSQLCListTasksParams(wsID, projID string, objID *string) sqlcgen.ListTasksByProjectParams {
	return sqlcgen.ListTasksByProjectParams{
		WorkspaceID: wsID,
		ProjectID:   projID,
		ObjectiveID: objID,
	}
}

func sqliteSQLCClaimableParams(wsID string, projID, actorID *string, limit int64) sqlcgen.ListAgentClaimableTasksParams {
	return sqlcgen.ListAgentClaimableTasksParams{
		WorkspaceID: wsID,
		ProjectID:   projID,
		ActorID:     actorID,
		Limit:       limit,
	}
}

func sqliteSQLCGetObjParams(wsID, objID string) sqlcgen.GetObjectiveByIDParams {
	return sqlcgen.GetObjectiveByIDParams{
		WorkspaceID: wsID,
		ID:          objID,
	}
}

func sqliteSQLCBatchByKeyParams(wsID, key string) sqlcgen.GetDSLExecutionBatchByIdempotencyKeyParams {
	return sqlcgen.GetDSLExecutionBatchByIdempotencyKeyParams{
		WorkspaceID:    wsID,
		IdempotencyKey: key,
	}
}

// TestQuestionMigrationUpDownUp verifies Goose migration Up -> Down -> Up reversibility
// specifically for the `20261216160000_questions` migration and QuestionRepository wiring.
func TestQuestionMigrationUpDownUp(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "q-mig", "flowsk.db")
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    dbPath,
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
		Synchronous: sqlite.SynchronousNormal,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	if adapter.QuestionRepository() == nil {
		t.Fatal("expected QuestionRepository() to be non-nil")
	}

	countQuestionsTable := func() int {
		t.Helper()
		var cnt int
		row := adapter.SQLCBridge().ReadDBTX().QueryRowContext(
			ctx,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'questions'",
		)
		if scanErr := row.Scan(&cnt); scanErr != nil {
			t.Fatalf("query sqlite_master for questions: %v", scanErr)
		}
		return cnt
	}

	verUp, err := adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up: %v", err)
	}
	if countQuestionsTable() != 1 {
		t.Fatalf("expected questions table to exist after Up")
	}

	verDown := verUp
	for verDown >= 20261216160000 {
		verDown, err = adapter.Migrations().Down(ctx)
		if err != nil {
			t.Fatalf("Migrations().Down(questions): %v", err)
		}
	}
	if verDown >= verUp {
		t.Fatalf("expected version to decrease after Down: up=%d down=%d", verUp, verDown)
	}
	if countQuestionsTable() != 0 {
		t.Fatalf("expected questions table to be dropped after Down")
	}

	statusesAfterDown, err := adapter.Migrations().Status(ctx)
	if err != nil {
		t.Fatalf("Migrations().Status after Down: %v", err)
	}
	for _, st := range statusesAfterDown {
		if st.Version >= 20261216160000 && st.IsApplied {
			t.Fatalf("expected migration (%s) to be unapplied after Down", st.Name)
		}
	}

	verReUp, err := adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up (re-apply questions): %v", err)
	}
	if verReUp != verUp {
		t.Fatalf("re-applied version = %d, want %d", verReUp, verUp)
	}
	if countQuestionsTable() != 1 {
		t.Fatalf("expected questions table to exist after re-Up")
	}
}

// TestQuestionRepositoryLifecycleAndCascade verifies QuestionRepository CRUD,
// monotonic KEY-Q<N> sequence allocation (including after soft-delete), Answer,
// Reopen, Dismiss, List filtering/search/ordering/pagination, CountOpenByProject,
// Project.SoftDelete cascading SoftDeleteQuestionsByProject, cross-workspace
// isolation, and integration with question.Service.
func TestQuestionRepositoryLifecycleAndCascade(t *testing.T) {
	t.Parallel()

	adapter := openMigratedSQLiteAdapter(t)
	ctx := context.Background()

	wsRepo := adapter.WorkspaceRepository()
	projRepo := adapter.ProjectRepository()
	objRepo := adapter.ObjectiveRepository()
	taskRepo := adapter.TaskRepository()
	qRepo := adapter.QuestionRepository()
	txMgr := adapter.TxManager()

	wsA := workspace.Workspace{ID: uuid.New(), Slug: "q-ws-a", Name: "Question WS A"}
	wsB := workspace.Workspace{ID: uuid.New(), Slug: "q-ws-b", Name: "Question WS B"}
	askerID := uuid.New()
	responderID := uuid.New() // Unregistered actor across wsA & wsB to verify FK & stub actor isolation.

	projA1 := project.Project{ID: uuid.New(), WorkspaceID: wsA.ID, Slug: "proj-a1", KeyPrefix: "KEY", Name: "Project A1", Status: project.StatusActive, CreatedBy: askerID}
	projA2 := project.Project{ID: uuid.New(), WorkspaceID: wsA.ID, Slug: "proj-a2", KeyPrefix: "AUX", Name: "Project A2", Status: project.StatusActive, CreatedBy: askerID}
	projB := project.Project{ID: uuid.New(), WorkspaceID: wsB.ID, Slug: "proj-b", KeyPrefix: "KEY", Name: "Project B", Status: project.StatusActive, CreatedBy: askerID}

	objA1 := objective.Objective{ID: uuid.New(), WorkspaceID: wsA.ID, ProjectID: projA1.ID, Slug: "obj-a1", Title: "Obj A1", Status: objective.StatusActive, CreatedBy: askerID}
	objB := objective.Objective{ID: uuid.New(), WorkspaceID: wsB.ID, ProjectID: projB.ID, Slug: "obj-b", Title: "Obj B", Status: objective.StatusActive, CreatedBy: askerID}
	taskA1 := task.Task{ID: uuid.New(), WorkspaceID: wsA.ID, ProjectID: projA1.ID, Key: "KEY-1", Kind: task.KindChore, Title: "Task A1", Status: task.StatusReady, Priority: task.PriorityMedium, CreatedBy: askerID}
	taskB := task.Task{ID: uuid.New(), WorkspaceID: wsB.ID, ProjectID: projB.ID, Key: "KEY-1", Kind: task.KindChore, Title: "Task B", Status: task.StatusReady, Priority: task.PriorityMedium, CreatedBy: askerID}

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := wsRepo.WithScope(scope).Create(txCtx, wsA); err != nil {
			return err
		}
		if err := wsRepo.WithScope(scope).Create(txCtx, wsB); err != nil {
			return err
		}
		if err := wsRepo.WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsA.ID,
			ActorID:     askerID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "asker",
			DisplayName: "Asker User",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		for _, p := range []project.Project{projA1, projA2, projB} {
			if err := projRepo.WithScope(scope).Create(txCtx, p); err != nil {
				return err
			}
		}
		if err := objRepo.WithScope(scope).Create(txCtx, objA1); err != nil {
			return err
		}
		if err := objRepo.WithScope(scope).Create(txCtx, objB); err != nil {
			return err
		}
		if err := taskRepo.WithScope(scope).Create(txCtx, taskA1); err != nil {
			return err
		}
		return taskRepo.WithScope(scope).Create(txCtx, taskB)
	}); err != nil {
		t.Fatalf("seed question test fixtures: %v", err)
	}

	// Cross-tenant NextSequence must return ErrNotFound.
	if _, _, err := qRepo.NextSequence(ctx, wsB.ID, projA1.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant NextSequence error = %v, want errs.ErrNotFound", err)
	}

	// Sequence allocation: KEY-Q1, KEY-Q2, AUX-Q1, soft-deleted KEY-Q3 -> KEY-Q4.
	var q1ID, q2ID, qTempID, qAuxID, q4ID, q5ID uuid.UUID
	q1ID = uuid.New()
	q2ID = uuid.New()
	qTempID = uuid.New()
	qAuxID = uuid.New()
	q4ID = uuid.New()
	q5ID = uuid.New()

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		qTx := qRepo.WithScope(scope)

		pfx, seq, err := qTx.NextSequence(txCtx, wsA.ID, projA1.ID)
		if err != nil {
			return err
		}
		if pfx != "KEY" || seq != 1 {
			t.Fatalf("NextSequence #1 = (%q, %d), want (KEY, 1)", pfx, seq)
		}
		if err := qTx.Create(txCtx, question.Question{
			ID:             q1ID,
			WorkspaceID:    wsA.ID,
			ProjectID:      projA1.ID,
			ObjectiveID:    &objA1.ID,
			TaskID:         &taskA1.ID,
			SequenceNumber: seq,
			Identifier:     fmt.Sprintf("%s-Q%d", pfx, seq),
			Title:          "Should soft-deleted tasks keep links?",
			Context:        "Initial alpha context",
			Status:         question.StatusOpen,
			PriorityRank:   2,
			AskedByActorID: askerID,
		}); err != nil {
			return err
		}

		pfx, seq, err = qTx.NextSequence(txCtx, wsA.ID, projA1.ID)
		if err != nil {
			return err
		}
		if pfx != "KEY" || seq != 2 {
			t.Fatalf("NextSequence #2 = (%q, %d), want (KEY, 2)", pfx, seq)
		}
		if err := qTx.Create(txCtx, question.Question{
			ID:             q2ID,
			WorkspaceID:    wsA.ID,
			ProjectID:      projA1.ID,
			SequenceNumber: seq,
			Identifier:     fmt.Sprintf("%s-Q%d", pfx, seq),
			Title:          "Should WAL checkpoint interval be configurable?",
			Context:        "Need latency measurements for busy clusters",
			Status:         question.StatusOpen,
			PriorityRank:   1,
			AskedByActorID: askerID,
		}); err != nil {
			return err
		}

		// Create & soft-delete KEY-Q3, then verify next sequence advances to 4.
		pfx, seq, err = qTx.NextSequence(txCtx, wsA.ID, projA1.ID)
		if err != nil {
			return err
		}
		if seq != 3 {
			t.Fatalf("NextSequence #3 = %d, want 3", seq)
		}
		if err := qTx.Create(txCtx, question.Question{
			ID:             qTempID,
			WorkspaceID:    wsA.ID,
			ProjectID:      projA1.ID,
			SequenceNumber: seq,
			Identifier:     fmt.Sprintf("%s-Q%d", pfx, seq),
			Title:          "Temporary question to be deleted",
			Status:         question.StatusOpen,
			PriorityRank:   3,
			AskedByActorID: askerID,
		}); err != nil {
			return err
		}
		if err := qTx.SoftDelete(txCtx, wsA.ID, qTempID); err != nil {
			return err
		}

		pfx, seq, err = qTx.NextSequence(txCtx, wsA.ID, projA1.ID)
		if err != nil {
			return err
		}
		if seq != 4 {
			t.Fatalf("NextSequence after soft-delete = %d, want 4", seq)
		}
		if err := qTx.Create(txCtx, question.Question{
			ID:             q4ID,
			WorkspaceID:    wsA.ID,
			ProjectID:      projA1.ID,
			TaskID:         &taskA1.ID,
			SequenceNumber: seq,
			Identifier:     fmt.Sprintf("%s-Q%d", pfx, seq),
			Title:          "Critical priority blocker question",
			Context:        "Blocking release candidate",
			Status:         question.StatusOpen,
			PriorityRank:   1,
			AskedByActorID: askerID,
		}); err != nil {
			return err
		}

		// Independent sequence on projA2 -> AUX-Q1.
		pfx2, seq2, err := qTx.NextSequence(txCtx, wsA.ID, projA2.ID)
		if err != nil {
			return err
		}
		if pfx2 != "AUX" || seq2 != 1 {
			t.Fatalf("projA2 NextSequence = (%q, %d), want (AUX, 1)", pfx2, seq2)
		}
		if err := qTx.Create(txCtx, question.Question{
			ID:             qAuxID,
			WorkspaceID:    wsA.ID,
			ProjectID:      projA2.ID,
			SequenceNumber: seq2,
			Identifier:     fmt.Sprintf("%s-Q%d", pfx2, seq2),
			Title:          "Auxiliary project unprioritized question",
			Context:        "Low-urgency cleanup check",
			Status:         question.StatusOpen,
			PriorityRank:   0,
			AskedByActorID: askerID,
		}); err != nil {
			return err
		}

		// Pre-seeded answered question KEY-Q5 for ordering & answer search tests.
		pfx, seq, err = qTx.NextSequence(txCtx, wsA.ID, projA1.ID)
		if err != nil {
			return err
		}
		return qTx.Create(txCtx, question.Question{
			ID:             q5ID,
			WorkspaceID:    wsA.ID,
			ProjectID:      projA1.ID,
			SequenceNumber: seq,
			Identifier:     fmt.Sprintf("%s-Q%d", pfx, seq),
			Title:          "Database driver selection",
			Context:        "Evaluate CGO-free drivers",
			Status:         question.StatusOpen,
			PriorityRank:   2,
			AskedByActorID: askerID,
		})
	}); err != nil {
		t.Fatalf("create questions: %v", err)
	}

	// Verify GetByID & GetByIdentifier (case-insensitive + trimmed).
	gotQ1, err := qRepo.GetByID(ctx, wsA.ID, q1ID)
	if err != nil {
		t.Fatalf("GetByID(q1): %v", err)
	}
	if gotQ1.Identifier != "KEY-Q1" || gotQ1.ObjectiveID == nil || *gotQ1.ObjectiveID != objA1.ID ||
		gotQ1.TaskID == nil || *gotQ1.TaskID != taskA1.ID || gotQ1.AskedByActorID != askerID ||
		gotQ1.Status != question.StatusOpen || gotQ1.PriorityRank != 2 {
		t.Fatalf("q1 round-trip mismatch: %+v", gotQ1)
	}

	gotByIdent, err := qRepo.GetByIdentifier(ctx, wsA.ID, "  key-q1 ")
	if err != nil || gotByIdent.ID != q1ID {
		t.Fatalf("GetByIdentifier('  key-q1 ') = %+v (err=%v)", gotByIdent, err)
	}

	if _, err := qRepo.GetByID(ctx, wsA.ID, qTempID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for soft-deleted qTemp, got %v", err)
	}

	// Verify Update persists metadata and clears TaskID while preserving ObjectiveID.
	gotQ1.Title = "Should soft-deleted tasks keep question links?"
	gotQ1.Context = "Updated alpha context"
	gotQ1.PriorityRank = 4
	gotQ1.TaskID = nil
	gotQ1.TaskIDs = nil
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return qRepo.WithScope(scope).Update(txCtx, gotQ1)
	}); err != nil {
		t.Fatalf("Update(q1): %v", err)
	}
	updatedQ1, err := qRepo.GetByID(ctx, wsA.ID, q1ID)
	if err != nil {
		t.Fatalf("GetByID after Update(q1): %v", err)
	}
	if updatedQ1.Title != gotQ1.Title || updatedQ1.Context != "Updated alpha context" ||
		updatedQ1.PriorityRank != 4 || updatedQ1.TaskID != nil ||
		updatedQ1.ObjectiveID == nil || *updatedQ1.ObjectiveID != objA1.ID {
		t.Fatalf("Update round-trip mismatch: %+v", updatedQ1)
	}

	// Cross-tenant ObjectiveID / TaskID on Update must fail with ErrNotFound.
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		bad := updatedQ1.Clone()
		bad.ObjectiveID = &objB.ID
		return qRepo.WithScope(scope).Update(txCtx, bad)
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on cross-tenant ObjectiveID, got %v", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		bad := updatedQ1.Clone()
		bad.TaskID = &taskB.ID
		return qRepo.WithScope(scope).Update(txCtx, bad)
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound on cross-tenant TaskID, got %v", err)
	}

	// Verify CountOpenByProject before resolution (q1, q2, q4, q5 -> 4).
	openCnt, err := qRepo.CountOpenByProject(ctx, wsA.ID, projA1.ID)
	if err != nil || openCnt != 4 {
		t.Fatalf("CountOpenByProject initial = %d (err=%v), want 4", openCnt, err)
	}

	// Answer q1 and q5, Reopen q1 (preserving context, then replacing context), Dismiss q2.
	answeredAt := time.Now().UTC().Truncate(time.Millisecond)
	var ansQ1 question.Question
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		qTx := qRepo.WithScope(scope)
		var aErr error
		ansQ1, aErr = qTx.Answer(txCtx, wsA.ID, q1ID, responderID, "Yes, preserve immutable audit links.", nil, answeredAt)
		if aErr != nil {
			return aErr
		}
		_, aErr = qTx.Answer(txCtx, wsA.ID, q5ID, responderID, "Use modernc.org/sqlite with WAL-MAGIC-TOKEN.", nil, answeredAt)
		return aErr
	}); err != nil {
		t.Fatalf("Answer(q1, q5): %v", err)
	}
	if ansQ1.Status != question.StatusAnswered || ansQ1.Answer != "Yes, preserve immutable audit links." ||
		ansQ1.AnsweredByActorID == nil || *ansQ1.AnsweredByActorID != responderID ||
		ansQ1.AnsweredAt == nil || !ansQ1.AnsweredAt.Equal(answeredAt) {
		t.Fatalf("Answer round-trip mismatch: %+v", ansQ1)
	}

	openCnt, err = qRepo.CountOpenByProject(ctx, wsA.ID, projA1.ID)
	if err != nil || openCnt != 2 {
		t.Fatalf("CountOpenByProject after Answer = %d (err=%v), want 2", openCnt, err)
	}

	// Reopen q1 with nil context (must preserve "Updated alpha context") and then non-nil context.
	var reopenedQ1 question.Question
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var rErr error
		reopenedQ1, rErr = qRepo.WithScope(scope).Reopen(txCtx, wsA.ID, q1ID, nil)
		return rErr
	}); err != nil {
		t.Fatalf("Reopen(q1, nil): %v", err)
	}
	if reopenedQ1.Status != question.StatusOpen || reopenedQ1.Answer != "" ||
		reopenedQ1.AnsweredByActorID != nil || reopenedQ1.AnsweredAt != nil ||
		reopenedQ1.Context != "Updated alpha context" {
		t.Fatalf("Reopen(nil) mismatch: %+v", reopenedQ1)
	}

	nextCtx := "Reopened with edge case details"
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var rErr error
		reopenedQ1, rErr = qRepo.WithScope(scope).Reopen(txCtx, wsA.ID, q1ID, &nextCtx)
		return rErr
	}); err != nil {
		t.Fatalf("Reopen(q1, nextCtx): %v", err)
	}
	if reopenedQ1.Context != nextCtx {
		t.Fatalf("Reopen(nextCtx) context = %q, want %q", reopenedQ1.Context, nextCtx)
	}

	// Dismiss q2.
	dismissedAt := time.Now().UTC().Add(time.Second).Truncate(time.Millisecond)
	var dismissedQ2 question.Question
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var dErr error
		dismissedQ2, dErr = qRepo.WithScope(scope).Dismiss(txCtx, wsA.ID, q2ID, responderID, "Superseded by ADR-42", dismissedAt)
		return dErr
	}); err != nil {
		t.Fatalf("Dismiss(q2): %v", err)
	}
	if dismissedQ2.Status != question.StatusDismissed || dismissedQ2.Answer != "Superseded by ADR-42" ||
		dismissedQ2.AnsweredByActorID == nil || *dismissedQ2.AnsweredByActorID != responderID ||
		dismissedQ2.AnsweredAt == nil || !dismissedQ2.AnsweredAt.Equal(dismissedAt) {
		t.Fatalf("Dismiss round-trip mismatch: %+v", dismissedQ2)
	}

	// Stub responder actor must NOT appear in WorkspaceRepository.ListMembers.
	members, err := wsRepo.ListMembers(ctx, wsA.ID)
	if err != nil || len(members) != 1 || members[0].ActorID != askerID {
		t.Fatalf("expected stub responder actor hidden from ListMembers, got %+v (err=%v)", members, err)
	}

	openCnt, err = qRepo.CountOpenByProject(ctx, wsA.ID, projA1.ID)
	if err != nil || openCnt != 2 {
		t.Fatalf("CountOpenByProject after Reopen+Dismiss = %d (err=%v), want 2", openCnt, err)
	}

	// List ordering across workspace: open (prio 1 q4, prio 4 q1, prio 0 qAux), answered (q5), dismissed (q2).
	allWS, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID})
	if err != nil {
		t.Fatalf("List(wsA): %v", err)
	}
	wantOrder := []uuid.UUID{q4ID, q1ID, qAuxID, q5ID, q2ID}
	if len(allWS) != len(wantOrder) {
		t.Fatalf("len(List(wsA)) = %d, want %d", len(allWS), len(wantOrder))
	}
	for i, wantID := range wantOrder {
		if allWS[i].ID != wantID {
			t.Fatalf("List[%d].ID = %s (%s), want %s", i, allWS[i].ID, allWS[i].Identifier, wantID)
		}
	}

	// List filters: ProjectID, ObjectiveID, TaskID, Status, SearchQuery, Offset/Limit.
	byProj, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, ProjectID: projA1.ID})
	if err != nil || len(byProj) != 4 {
		t.Fatalf("List(projA1) len = %d (err=%v), want 4", len(byProj), err)
	}
	byObj, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, ObjectiveID: &objA1.ID})
	if err != nil || len(byObj) != 1 || byObj[0].ID != q1ID {
		t.Fatalf("List(objA1) = %+v (err=%v), want [q1]", byObj, err)
	}
	byTask, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, TaskID: &taskA1.ID})
	if err != nil || len(byTask) != 1 || byTask[0].ID != q4ID {
		t.Fatalf("List(taskA1) = %+v (err=%v), want [q4]", byTask, err)
	}
	stDismissed := question.StatusDismissed
	byStatus, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, Status: &stDismissed})
	if err != nil || len(byStatus) != 1 || byStatus[0].ID != q2ID {
		t.Fatalf("List(dismissed) = %+v (err=%v), want [q2]", byStatus, err)
	}
	byAnswerSearch, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, SearchQuery: "wal-magic-token"})
	if err != nil || len(byAnswerSearch) != 1 || byAnswerSearch[0].ID != q5ID {
		t.Fatalf("List(search answer) = %+v (err=%v), want [q5]", byAnswerSearch, err)
	}
	byIdentSearch, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, SearchQuery: "aux-q1"})
	if err != nil || len(byIdentSearch) != 1 || byIdentSearch[0].ID != qAuxID {
		t.Fatalf("List(search identifier) = %+v (err=%v), want [qAux]", byIdentSearch, err)
	}
	byTitleSearch, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, SearchQuery: "CRITICAL PRIORITY"})
	if err != nil || len(byTitleSearch) != 1 || byTitleSearch[0].ID != q4ID {
		t.Fatalf("List(search title) = %+v (err=%v), want [q4]", byTitleSearch, err)
	}
	byCtxSearch, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, SearchQuery: "edge case details"})
	if err != nil || len(byCtxSearch) != 1 || byCtxSearch[0].ID != q1ID {
		t.Fatalf("List(search context) = %+v (err=%v), want [q1]", byCtxSearch, err)
	}
	paged, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, Offset: 1, Limit: 2})
	if err != nil || len(paged) != 2 || paged[0].ID != q1ID || paged[1].ID != qAuxID {
		t.Fatalf("List(offset=1, limit=2) = %+v (err=%v), want [q1, qAux]", paged, err)
	}
	if emptyPage, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID, Offset: 99, Limit: 10}); err != nil || len(emptyPage) != 0 {
		t.Fatalf("List(offset=99) = %+v (err=%v), want empty", emptyPage, err)
	}

	// Cross-workspace isolation checks.
	if crossList, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsB.ID}); err != nil || len(crossList) != 0 {
		t.Fatalf("cross-tenant List(wsB) = %+v (err=%v), want empty", crossList, err)
	}
	if _, err := qRepo.GetByID(ctx, wsB.ID, q1ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant GetByID = %v, want errs.ErrNotFound", err)
	}
	if _, err := qRepo.GetByIdentifier(ctx, wsB.ID, "KEY-Q1"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant GetByIdentifier = %v, want errs.ErrNotFound", err)
	}
	if cntB, err := qRepo.CountOpenByProject(ctx, wsB.ID, projA1.ID); err != nil || cntB != 0 {
		t.Fatalf("cross-tenant CountOpenByProject = %d (err=%v), want 0", cntB, err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		bad := reopenedQ1.Clone()
		bad.WorkspaceID = wsB.ID
		return qRepo.WithScope(scope).Update(txCtx, bad)
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant Update = %v, want errs.ErrNotFound", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		_, aErr := qRepo.WithScope(scope).Answer(txCtx, wsB.ID, q1ID, responderID, "cross", nil, time.Now().UTC())
		return aErr
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant Answer = %v, want errs.ErrNotFound", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		_, rErr := qRepo.WithScope(scope).Reopen(txCtx, wsB.ID, q1ID, nil)
		return rErr
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant Reopen = %v, want errs.ErrNotFound", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		_, dErr := qRepo.WithScope(scope).Dismiss(txCtx, wsB.ID, q1ID, responderID, "cross", time.Now().UTC())
		return dErr
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant Dismiss = %v, want errs.ErrNotFound", err)
	}
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return qRepo.WithScope(scope).SoftDelete(txCtx, wsB.ID, q1ID)
	}); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("cross-tenant SoftDelete = %v, want errs.ErrNotFound", err)
	}

	// Project.SoftDelete cascades SoftDeleteQuestionsByProject!
	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return projRepo.WithScope(scope).SoftDelete(txCtx, wsA.ID, projA1.ID)
	}); err != nil {
		t.Fatalf("projRepo.SoftDelete(projA1): %v", err)
	}
	for _, deletedQID := range []uuid.UUID{q1ID, q2ID, q4ID, q5ID} {
		if _, err := qRepo.GetByID(ctx, wsA.ID, deletedQID); !errors.Is(err, errs.ErrNotFound) {
			t.Fatalf("expected ErrNotFound for cascaded deleted question %s, got %v", deletedQID, err)
		}
	}
	if _, err := qRepo.GetByIdentifier(ctx, wsA.ID, "KEY-Q1"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for KEY-Q1 after project soft-delete, got %v", err)
	}
	if cntAfterProjDel, err := qRepo.CountOpenByProject(ctx, wsA.ID, projA1.ID); err != nil || cntAfterProjDel != 0 {
		t.Fatalf("CountOpenByProject after project delete = %d (err=%v), want 0", cntAfterProjDel, err)
	}
	surviving, err := qRepo.List(ctx, question.ListQuestionsFilter{WorkspaceID: wsA.ID})
	if err != nil || len(surviving) != 1 || surviving[0].ID != qAuxID {
		t.Fatalf("expected only projA2 question qAux to survive project SoftDelete, got %+v (err=%v)", surviving, err)
	}

	// Verify question.Service integration over surviving projA2 in SQLite.
	qSvc := question.NewService(qRepo, txMgr)
	authCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsA.ID,
		ActorID:     askerID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "asker",
	})
	svcCreated, err := qSvc.CreateQuestion(authCtx, question.CreateQuestionInput{
		WorkspaceID: wsA.ID,
		ProjectID:   projA2.ID,
		Title:       "Service-minted question",
		Context:     "Created via question.NewService",
	})
	if err != nil {
		t.Fatalf("question.Service.CreateQuestion: %v", err)
	}
	if svcCreated.Identifier != "AUX-Q2" || svcCreated.SequenceNumber != 2 {
		t.Fatalf("expected AUX-Q2 / seq 2, got %s / %d", svcCreated.Identifier, svcCreated.SequenceNumber)
	}
}

// TestInstanceMetadataMigrationIdempotencyAndSyncImmutability verifies:
//   - Reversible Goose migration Up -> Down -> Up for `20261217110000_instance_metadata`.
//   - GetInstanceMetadata returns ErrNotFound prior to EnsureInstanceID.
//   - EnsureInstanceID mints a permanent UUIDv7 atomically across concurrent callers
//     and preserves that exact UUID across adapter close & reopen cycles.
//   - RecordSyncMetadata updates peer sync tracking fields (and honors transaction
//     rollback) without ever modifying instance_id.
func TestInstanceMetadataMigrationIdempotencyAndSyncImmutability(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "inst-meta", "flowsk.db")

	openAdapter := func() *sqlite.Adapter {
		a, err := sqlite.NewAdapter(sqlite.Config{
			FilePath:    dbPath,
			EnableWAL:   true,
			ForeignKeys: true,
			BusyTimeout: 5 * time.Second,
			Synchronous: sqlite.SynchronousNormal,
		})
		if err != nil {
			t.Fatalf("NewAdapter: %v", err)
		}
		return a
	}

	adapter := openAdapter()
	defer func() { _ = adapter.Close() }()

	if adapter.InstanceRepository() == nil {
		t.Fatal("expected InstanceRepository() to be non-nil")
	}

	countInstanceMetadataTable := func(a *sqlite.Adapter) int {
		t.Helper()
		var cnt int
		row := a.SQLCBridge().ReadDBTX().QueryRowContext(
			ctx,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = 'instance_metadata'",
		)
		if scanErr := row.Scan(&cnt); scanErr != nil {
			t.Fatalf("query sqlite_master for instance_metadata: %v", scanErr)
		}
		return cnt
	}

	const instanceMigrationVer int64 = 20261217110000
	verUp, err := adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up: %v", err)
	}
	if verUp < instanceMigrationVer {
		t.Fatalf("expected migration version >= %d, got %d", instanceMigrationVer, verUp)
	}
	if countInstanceMetadataTable(adapter) != 1 {
		t.Fatalf("expected instance_metadata table after Up")
	}

	verDown := verUp
	for verDown >= instanceMigrationVer {
		verDown, err = adapter.Migrations().Down(ctx)
		if err != nil {
			t.Fatalf("Migrations().Down(instance_metadata): %v", err)
		}
	}
	if countInstanceMetadataTable(adapter) != 0 {
		t.Fatalf("expected instance_metadata table dropped after Down")
	}

	reUpVer, err := adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up (re-apply): %v", err)
	}
	if reUpVer != verUp || countInstanceMetadataTable(adapter) != 1 {
		t.Fatalf("re-apply failed: ver=%d want=%d table=%d", reUpVer, verUp, countInstanceMetadataTable(adapter))
	}

	instRepo := adapter.InstanceRepository()
	if _, err := instRepo.GetInstanceMetadata(ctx); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("GetInstanceMetadata before init = %v, want errs.ErrNotFound", err)
	}

	// Concurrent EnsureInstanceID calls on an uninitialized database must all settle on one identical UUIDv7.
	const workers = 12
	results := make([]db.InstanceMetadata, workers)
	errsCh := make(chan error, workers)
	var wg sync.WaitGroup
	startGate := make(chan struct{})
	for i := range workers {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			<-startGate
			meta, mErr := instRepo.EnsureInstanceID(ctx)
			if mErr != nil {
				errsCh <- mErr
				return
			}
			results[idx] = meta
		}(i)
	}
	close(startGate)
	wg.Wait()
	close(errsCh)
	for mErr := range errsCh {
		t.Fatalf("concurrent EnsureInstanceID failed: %v", mErr)
	}

	permanentID := results[0].InstanceID
	if permanentID == uuid.Nil || permanentID.Version() != 7 {
		t.Fatalf("expected non-nil UUIDv7 instance_id, got %s (version=%d)", permanentID, permanentID.Version())
	}
	for i := 1; i < workers; i++ {
		if results[i].InstanceID != permanentID {
			t.Fatalf("concurrent EnsureInstanceID diverged at %d: got %s, want %s", i, results[i].InstanceID, permanentID)
		}
	}

	// RecordSyncMetadata validation & rolled-back tx must not overwrite or persist sync state.
	if _, err := instRepo.RecordSyncMetadata(ctx, nil, uuid.Nil, time.Now().UTC()); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("RecordSyncMetadata(uuid.Nil) = %v, want errs.ErrValidation", err)
	}

	abortedPeerID := uuid.New()
	rollbackErr := errors.New("abort sync tx")
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if _, sErr := instRepo.RecordSyncMetadata(txCtx, scope, abortedPeerID, time.Now().UTC()); sErr != nil {
			return sErr
		}
		return rollbackErr
	}); !errors.Is(err, rollbackErr) {
		t.Fatalf("expected rollbackErr, got %v", err)
	}
	afterRB, err := instRepo.GetInstanceMetadata(ctx)
	if err != nil {
		t.Fatalf("GetInstanceMetadata after rollback: %v", err)
	}
	if afterRB.InstanceID != permanentID || afterRB.LastSyncedFromInstanceID != nil || afterRB.LastSyncedAt != nil {
		t.Fatalf("rolled-back RecordSyncMetadata leaked state: %+v", afterRB)
	}

	// Committed RecordSyncMetadata updates peer provenance while preserving permanent instance_id.
	peerID := uuid.New()
	syncedAt := time.Now().UTC().Truncate(time.Millisecond)
	var syncedMeta db.InstanceMetadata
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var sErr error
		syncedMeta, sErr = instRepo.RecordSyncMetadata(txCtx, scope, peerID, syncedAt)
		return sErr
	}); err != nil {
		t.Fatalf("RecordSyncMetadata commit: %v", err)
	}
	if syncedMeta.InstanceID != permanentID {
		t.Fatalf("RecordSyncMetadata mutated instance_id: got %s, want %s", syncedMeta.InstanceID, permanentID)
	}
	if syncedMeta.LastSyncedFromInstanceID == nil || *syncedMeta.LastSyncedFromInstanceID != peerID {
		t.Fatalf("LastSyncedFromInstanceID = %v, want %s", syncedMeta.LastSyncedFromInstanceID, peerID)
	}
	if syncedMeta.LastSyncedAt == nil || !syncedMeta.LastSyncedAt.Equal(syncedAt) {
		t.Fatalf("LastSyncedAt = %v, want %s", syncedMeta.LastSyncedAt, syncedAt)
	}

	// Close and reopen the SQLite database: permanent instance_id and sync provenance survive intact.
	if err := adapter.Close(); err != nil {
		t.Fatalf("Close first adapter: %v", err)
	}
	reopened := openAdapter()
	defer func() { _ = reopened.Close() }()
	if _, err := reopened.Migrations().Up(ctx); err != nil {
		t.Fatalf("reopened Migrations().Up: %v", err)
	}
	reopenedMeta, err := reopened.InstanceRepository().EnsureInstanceID(ctx)
	if err != nil {
		t.Fatalf("reopened EnsureInstanceID: %v", err)
	}
	if reopenedMeta.InstanceID != permanentID {
		t.Fatalf("reopened InstanceID = %s, want %s", reopenedMeta.InstanceID, permanentID)
	}
	if reopenedMeta.LastSyncedFromInstanceID == nil || *reopenedMeta.LastSyncedFromInstanceID != peerID {
		t.Fatalf("reopened LastSyncedFromInstanceID = %v, want %s", reopenedMeta.LastSyncedFromInstanceID, peerID)
	}
}

// TestExternalTrackerMigrationUpDownUpAndTaskMetadata verifies:
//   - Reversible Goose migration Up -> Down -> Up for `20261217150000_external_tracker_integrations`.
//   - Persistence, update, and `ListByExternalProvider` queries across all 7 external task columns.
func TestExternalTrackerMigrationUpDownUpAndTaskMetadata(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "tracker-mig", "flowsk.db")
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    dbPath,
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
		Synchronous: sqlite.SynchronousNormal,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	const trackerMigVer int64 = 20261217150000
	verUp, err := adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up: %v", err)
	}
	if verUp < trackerMigVer {
		t.Fatalf("expected migration version >= %d, got %d", trackerMigVer, verUp)
	}

	tableExists := func(name string) bool {
		t.Helper()
		var cnt int
		if sErr := adapter.SQLCBridge().ReadDBTX().QueryRowContext(
			ctx,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name = ?",
			name,
		).Scan(&cnt); sErr != nil {
			t.Fatalf("query sqlite_master for %s: %v", name, sErr)
		}
		return cnt == 1
	}
	indexExists := func(name string) bool {
		t.Helper()
		var cnt int
		if sErr := adapter.SQLCBridge().ReadDBTX().QueryRowContext(
			ctx,
			"SELECT COUNT(*) FROM sqlite_master WHERE type = 'index' AND name = ?",
			name,
		).Scan(&cnt); sErr != nil {
			t.Fatalf("query sqlite_master index %s: %v", name, sErr)
		}
		return cnt == 1
	}
	taskColumns := func() map[string]bool {
		t.Helper()
		rows, qErr := adapter.SQLCBridge().ReadDBTX().QueryContext(ctx, "PRAGMA table_info(tasks)")
		if qErr != nil {
			t.Fatalf("PRAGMA table_info(tasks): %v", qErr)
		}
		defer func() { _ = rows.Close() }()
		cols := make(map[string]bool)
		for rows.Next() {
			var cid int
			var name, colType string
			var notnull int
			var dflt *string
			var pk int
			if sErr := rows.Scan(&cid, &name, &colType, &notnull, &dflt, &pk); sErr != nil {
				t.Fatalf("scan PRAGMA table_info: %v", sErr)
			}
			cols[name] = true
		}
		if rErr := rows.Err(); rErr != nil {
			t.Fatalf("rows.Err PRAGMA table_info: %v", rErr)
		}
		return cols
	}
	externalTaskCols := []string{
		"external_provider",
		"external_url",
		"external_status",
		"external_updated_at",
		"last_synced_at",
		"external_content_hash",
		"external_upstream_drifted",
	}

	if !tableExists("tracker_connections") || !tableExists("tracker_project_bindings") {
		t.Fatal("expected tracker_connections and tracker_project_bindings after Up")
	}
	if !indexExists("idx_tasks_project_external_provider") {
		t.Fatal("expected idx_tasks_project_external_provider after Up")
	}
	colsUp := taskColumns()
	for _, col := range externalTaskCols {
		if !colsUp[col] {
			t.Fatalf("expected tasks column %q after Up", col)
		}
	}

	verDown := verUp
	for verDown >= trackerMigVer {
		verDown, err = adapter.Migrations().Down(ctx)
		if err != nil {
			t.Fatalf("Migrations().Down(external_tracker): %v", err)
		}
	}
	if tableExists("tracker_connections") || tableExists("tracker_project_bindings") {
		t.Fatal("expected tracker tables dropped after Down")
	}
	if indexExists("idx_tasks_project_external_provider") {
		t.Fatal("expected idx_tasks_project_external_provider dropped after Down")
	}
	colsDown := taskColumns()
	for _, col := range externalTaskCols {
		if colsDown[col] {
			t.Fatalf("expected tasks column %q removed after Down", col)
		}
	}

	if reUpVer, err := adapter.Migrations().Up(ctx); err != nil || reUpVer != verUp {
		t.Fatalf("Migrations().Up (re-apply): ver=%d want=%d err=%v", reUpVer, verUp, err)
	}
	if !tableExists("tracker_connections") || !tableExists("tracker_project_bindings") {
		t.Fatal("expected tracker tables restored after re-Up")
	}
	if !indexExists("idx_tasks_project_external_provider") {
		t.Fatal("expected idx_tasks_project_external_provider restored after re-Up")
	}
	colsReUp := taskColumns()
	for _, col := range externalTaskCols {
		if !colsReUp[col] {
			t.Fatalf("expected tasks column %q restored after re-Up", col)
		}
	}

	ws := workspace.Workspace{ID: uuid.New(), Slug: "trk-ws", Name: "Tracker WS"}
	actorID := uuid.New()
	proj := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws.ID,
		Slug:        "trk-proj",
		KeyPrefix:   "TRK",
		Name:        "Tracker Project",
		Status:      project.StatusActive,
		CreatedBy:   actorID,
	}
	extUpd := time.Now().UTC().Add(-5 * time.Minute).Truncate(time.Millisecond)
	syncedAt := time.Now().UTC().Truncate(time.Millisecond)
	tsk := task.Task{
		ID:                      uuid.New(),
		WorkspaceID:             ws.ID,
		ProjectID:               proj.ID,
		Key:                     "TRK-1",
		ExternalID:              "CU-86xyz",
		ExternalProvider:        "clickup",
		ExternalURL:             "https://app.clickup.com/t/86xyz",
		ExternalStatus:          "in progress",
		ExternalUpdatedAt:       &extUpd,
		LastSyncedAt:            &syncedAt,
		ExternalContentHash:     "0123456789abcdef",
		ExternalUpstreamDrifted: true,
		Kind:                    task.KindFeature,
		Title:                   "ClickUp Task",
		Status:                  task.StatusInProgress,
		CreatedBy:               actorID,
	}

	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wRepo := adapter.WorkspaceRepository().WithScope(scope)
		if err := wRepo.Create(txCtx, ws); err != nil {
			return err
		}
		if err := wRepo.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: ws.ID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "trk-op",
			DisplayName: "Tracker Op",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		if err := adapter.ProjectRepository().WithScope(scope).Create(txCtx, proj); err != nil {
			return err
		}
		return adapter.TaskRepository().WithScope(scope).Create(txCtx, tsk)
	}); err != nil {
		t.Fatalf("seed tracker task: %v", err)
	}

	got, err := adapter.TaskRepository().GetByID(ctx, ws.ID, tsk.ID)
	if err != nil {
		t.Fatalf("GetByID: %v", err)
	}
	if got.ExternalProvider != "clickup" || got.ExternalURL != "https://app.clickup.com/t/86xyz" ||
		got.ExternalStatus != "in progress" || !got.ExternalUpstreamDrifted ||
		got.ExternalContentHash != "0123456789abcdef" ||
		got.ExternalUpdatedAt == nil || !got.ExternalUpdatedAt.Equal(extUpd) ||
		got.LastSyncedAt == nil || !got.LastSyncedAt.Equal(syncedAt) {
		t.Fatalf("unexpected GetByID external fields: %+v", got)
	}

	listed, err := adapter.TaskRepository().ListByExternalProvider(ctx, ws.ID, proj.ID, "clickup")
	if err != nil || len(listed) != 1 || listed[0].ID != tsk.ID {
		t.Fatalf("ListByExternalProvider = %+v (err=%v)", listed, err)
	}

	got.ExternalUpstreamDrifted = false
	got.ExternalStatus = "complete"
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return adapter.TaskRepository().WithScope(scope).Update(txCtx, got, nil)
	}); err != nil {
		t.Fatalf("Update external metadata: %v", err)
	}
	after, err := adapter.TaskRepository().GetByID(ctx, ws.ID, tsk.ID)
	if err != nil {
		t.Fatalf("GetByID after update: %v", err)
	}
	if after.ExternalUpstreamDrifted || after.ExternalStatus != "complete" {
		t.Fatalf("expected updated drift/status, got %+v", after)
	}

	// Verify UpdateExternalSyncMetadata updates external columns + DB LastSyncedAt without bumping UpdatedAt.
	time.Sleep(5 * time.Millisecond)
	nextStatus := "in review"
	nextHash := "fedcba9876543210"
	driftOn := true
	var syncedTask task.Task
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var uErr error
		syncedTask, uErr = adapter.TaskRepository().WithScope(scope).UpdateExternalSyncMetadata(txCtx, ws.ID, tsk.ID, task.ExternalSyncMetadataPatch{
			ExternalStatus:          &nextStatus,
			ExternalContentHash:     &nextHash,
			ExternalUpstreamDrifted: &driftOn,
		})
		return uErr
	}); err != nil {
		t.Fatalf("UpdateExternalSyncMetadata: %v", err)
	}
	if !syncedTask.UpdatedAt.Equal(after.UpdatedAt) {
		t.Fatalf("expected UpdateExternalSyncMetadata to preserve UpdatedAt (%v), got %v", after.UpdatedAt, syncedTask.UpdatedAt)
	}
	if syncedTask.LastSyncedAt == nil || !syncedTask.LastSyncedAt.After(after.UpdatedAt) {
		t.Fatalf("expected DB-stamped LastSyncedAt > %v, got %v", after.UpdatedAt, syncedTask.LastSyncedAt)
	}
	if syncedTask.ExternalStatus != "in review" || syncedTask.ExternalContentHash != nextHash || !syncedTask.ExternalUpstreamDrifted {
		t.Fatalf("unexpected synced task external fields: %+v", syncedTask)
	}

	// Verify default SyncDirectionTwoWayStatus and ProjectRepository.SoftDelete cascading to tracker_project_bindings.
	conn := tracker.Connection{
		ID:                  uuid.New(),
		WorkspaceID:         ws.ID,
		Provider:            tracker.ProviderClickUp,
		DisplayName:         "ClickUp WS",
		APIToken:            "pk_test_1234567890",
		Enabled:             true,
		PollIntervalSeconds: 60,
	}
	binding := tracker.ProjectBinding{
		ID:               uuid.New(),
		WorkspaceID:      ws.ID,
		ProjectID:        proj.ID,
		ConnectionID:     conn.ID,
		Provider:         tracker.ProviderClickUp,
		ExternalListID:   "list-123",
		ExternalListName: "Backlog",
		Enabled:          true,
	}
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tRepo := adapter.TrackerRepository().WithScope(scope)
		if cErr := tRepo.CreateConnection(txCtx, conn); cErr != nil {
			return cErr
		}
		return tRepo.CreateBinding(txCtx, binding)
	}); err != nil {
		t.Fatalf("CreateConnection/CreateBinding: %v", err)
	}
	gotBinding, err := adapter.TrackerRepository().GetBindingByID(ctx, ws.ID, binding.ID)
	if err != nil {
		t.Fatalf("GetBindingByID: %v", err)
	}
	if gotBinding.SyncDirection != tracker.SyncDirectionTwoWayStatus {
		t.Fatalf("expected default SyncDirection two_way_status, got %q", gotBinding.SyncDirection)
	}

	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return adapter.ProjectRepository().WithScope(scope).SoftDelete(txCtx, ws.ID, proj.ID)
	}); err != nil {
		t.Fatalf("ProjectRepository.SoftDelete cascade: %v", err)
	}
	if _, err := adapter.TrackerRepository().GetBindingByID(ctx, ws.ID, binding.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound for binding after Project.SoftDelete cascade, got %v", err)
	}
	var deletedAt *string
	if qErr := adapter.SQLCBridge().ReadDBTX().QueryRowContext(
		ctx,
		"SELECT deleted_at FROM tracker_project_bindings WHERE id = ?",
		binding.ID.String(),
	).Scan(&deletedAt); qErr != nil {
		t.Fatalf("query binding deleted_at: %v", qErr)
	}
	if deletedAt == nil || *deletedAt == "" {
		t.Fatal("expected tracker_project_bindings.deleted_at to be stamped after Project.SoftDelete")
	}

	// Verify ListPollableConnections excludes soft-deleted workspaces.
	if pollable, err := adapter.TrackerRepository().ListPollableConnections(ctx); err != nil || len(pollable) == 0 {
		t.Fatalf("expected pollable connection before workspace soft-delete, got %d (err=%v)", len(pollable), err)
	}
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return adapter.WorkspaceRepository().WithScope(scope).SoftDelete(txCtx, ws.ID)
	}); err != nil {
		t.Fatalf("WorkspaceRepository.SoftDelete: %v", err)
	}
	if pollable, err := adapter.TrackerRepository().ListPollableConnections(ctx); err != nil {
		t.Fatalf("ListPollableConnections after workspace soft-delete: %v", err)
	} else {
		for _, c := range pollable {
			if c.ID == conn.ID {
				t.Fatal("expected pollable connections to exclude soft-deleted workspace")
			}
		}
	}
}
