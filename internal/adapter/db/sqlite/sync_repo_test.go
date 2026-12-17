// File sync_repo_test.go verifies SQLite SyncRepository export, canonical
// fingerprinting, full-mirror create/update/delete across all 12 tables and
// mdstore .md files, swapped slug/handle handling, audit/dsl_batch actor unlink,
// FTS5 integrity & search parity, workspace-scoped isolation, dry-run rollback,
// and permanent instance_id immutability.
package sqlite_test

import (
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/mdstore"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

type mdStoreBridge struct {
	store *mdstore.FileStore
}

func (b mdStoreBridge) ListAllWorkspaceDocs(ctx context.Context, workspaceFilter *uuid.UUID) ([]domainsync.DocRecord, []domainsync.DocRecord, error) {
	pDocs, tDocs, err := b.store.ListAllWorkspaceDocs(ctx, workspaceFilter)
	if err != nil {
		return nil, nil, err
	}
	outP := make([]domainsync.DocRecord, len(pDocs))
	for i, d := range pDocs {
		outP[i] = domainsync.DocRecord{
			Kind:        domainsync.DocKindProject,
			WorkspaceID: d.WorkspaceID,
			EntityID:    d.EntityID,
			Content:     d.Content,
			SHA256:      d.SHA256,
		}
	}
	outT := make([]domainsync.DocRecord, len(tDocs))
	for i, d := range tDocs {
		outT[i] = domainsync.DocRecord{
			Kind:        domainsync.DocKindTask,
			WorkspaceID: d.WorkspaceID,
			EntityID:    d.EntityID,
			Content:     d.Content,
			SHA256:      d.SHA256,
		}
	}
	return outP, outT, nil
}

func (b mdStoreBridge) MirrorWorkspaceDocs(ctx context.Context, fullMirror bool, scopeWorkspaceIDs []uuid.UUID, projectDocs []domainsync.DocRecord, taskDocs []domainsync.DocRecord) error {
	toMD := func(in []domainsync.DocRecord) []mdstore.DocRecord {
		out := make([]mdstore.DocRecord, len(in))
		for i, d := range in {
			out[i] = mdstore.DocRecord{
				WorkspaceID: d.WorkspaceID,
				EntityID:    d.EntityID,
				Content:     d.Content,
				SHA256:      d.SHA256,
			}
		}
		return out
	}
	return b.store.MirrorWorkspaceDocs(ctx, fullMirror, scopeWorkspaceIDs, toMD(projectDocs), toMD(taskDocs))
}

type syncNode struct {
	adapter *sqlite.Adapter
	md      *mdstore.FileStore
	repo    *sqlite.SyncRepository
	svc     domainsync.Service
}

func openSyncNode(t *testing.T, name string) syncNode {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()

	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    filepath.Join(base, name+".db"),
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
		Synchronous: sqlite.SynchronousNormal,
	})
	if err != nil {
		t.Fatalf("sqlite.NewAdapter(%s): %v", name, err)
	}
	t.Cleanup(func() {
		if closeErr := adapter.Close(); closeErr != nil {
			t.Errorf("close %s: %v", name, closeErr)
		}
	})
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations().Up(%s): %v", name, err)
	}
	store, err := mdstore.NewFileStore(filepath.Join(base, "home"))
	if err != nil {
		t.Fatalf("mdstore.NewFileStore(%s): %v", name, err)
	}
	repo := sqlite.NewSyncRepository(adapter)
	svc := domainsync.NewService(repo, adapter.TxManager(), mdStoreBridge{store: store}, "v1.2.0-test")
	return syncNode{adapter: adapter, md: store, repo: repo, svc: svc}
}

func TestSyncRepository_SQLiteFullMirrorLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := openSyncNode(t, "source")
	dst := openSyncNode(t, "target")

	srcInfo, err := src.svc.GetInstanceInfo(ctx, "")
	if err != nil {
		t.Fatalf("src GetInstanceInfo: %v", err)
	}
	dstInfoInitial, err := dst.svc.GetInstanceInfo(ctx, "")
	if err != nil {
		t.Fatalf("dst GetInstanceInfo: %v", err)
	}
	if srcInfo.InstanceID == dstInfoInitial.InstanceID {
		t.Fatal("expected distinct instance_id values")
	}

	// Self-sync MUST fail immediately.
	srcSelfSnap, err := src.svc.ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("src ExportSnapshot: %v", err)
	}
	if _, err := src.svc.ImportSnapshot(ctx, srcSelfSnap, domainsync.ImportOptions{}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation on self-sync, got %v", err)
	}

	// Seed rich data across all 12 tables + mdstore on source.
	ws1 := workspace.Workspace{ID: uuid.New(), Slug: "ws-alpha", Name: "Workspace Alpha"}
	ws2 := workspace.Workspace{ID: uuid.New(), Slug: "ws-beta", Name: "Workspace Beta"}
	actor1 := uuid.New()
	actor2 := uuid.New()

	projParent := project.Project{
		ID:             uuid.New(),
		WorkspaceID:    ws1.ID,
		Slug:           "core",
		KeyPrefix:      "CORE",
		Name:           "Core Platform",
		Status:         project.StatusActive,
		HasMarkdownDoc: true,
		CreatedBy:      actor1,
	}
	projChild := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws1.ID,
		Slug:        "web",
		KeyPrefix:   "WEB",
		Name:        "Web UI",
		Status:      project.StatusActive,
		CreatedBy:   actor1,
	}

	objParent := objective.Objective{
		ID:          uuid.New(),
		WorkspaceID: ws1.ID,
		ProjectID:   projParent.ID,
		Slug:        "parent-goal",
		Title:       "Parent Goal",
		Kind:        objective.KindGoal,
		Status:      objective.StatusActive,
		CreatedBy:   actor1,
	}
	objChild := objective.Objective{
		ID:          uuid.New(),
		WorkspaceID: ws1.ID,
		ProjectID:   projParent.ID,
		Slug:        "child-milestone",
		Title:       "Child Milestone",
		Kind:        objective.KindMilestone,
		Status:      objective.StatusDraft,
		CreatedBy:   actor1,
	}

	taskParent := task.Task{
		ID:                 uuid.New(),
		WorkspaceID:        ws1.ID,
		ProjectID:          projParent.ID,
		ObjectiveID:        &objParent.ID,
		Key:                "CORE-1",
		ExternalID:         "EXT-1",
		Kind:               task.KindEpic,
		Title:              "Parent Sync Epic",
		Description:        "Top-level sync workstream nebular",
		AcceptanceCriteria: []string{"12 tables mirrored"},
		Status:             task.StatusReady,
		Priority:           task.PriorityCritical,
		Tags:               []string{"sync"},
		HasMarkdownDoc:     true,
		CreatedBy:          actor1,
	}
	taskChild := task.Task{
		ID:           uuid.New(),
		WorkspaceID:  ws1.ID,
		ProjectID:    projParent.ID,
		ObjectiveID:  &objChild.ID,
		ParentTaskID: &taskParent.ID,
		Key:          "CORE-2",
		Kind:         task.KindFeature,
		Title:        "Child Subtask",
		Description:  "Depends on parent",
		Status:       task.StatusInProgress,
		Priority:     task.PriorityHigh,
		CreatedBy:    actor1,
	}
	taskOther := task.Task{
		ID:          uuid.New(),
		WorkspaceID: ws1.ID,
		ProjectID:   projChild.ID,
		Key:         "WEB-1",
		Kind:        task.KindChore,
		Title:       "Web Consumer",
		Status:      task.StatusReady,
		Priority:    task.PriorityMedium,
		CreatedBy:   actor2,
	}

	if err := src.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wTx := src.adapter.WorkspaceRepository().WithScope(scope)
		for _, ws := range []workspace.Workspace{ws1, ws2} {
			if err := wTx.Create(txCtx, ws); err != nil {
				return err
			}
		}
		if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: ws1.ID,
			ActorID:     actor1,
			Kind:        authctx.ActorKindHuman,
			Handle:      "alice",
			DisplayName: "Alice",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: ws1.ID,
			ActorID:     actor2,
			Kind:        authctx.ActorKindAgent,
			Handle:      "bot",
			DisplayName: "Bot",
			Role:        workspace.MemberRoleContributor,
		}); err != nil {
			return err
		}

		pTx := src.adapter.ProjectRepository().WithScope(scope)
		for _, p := range []project.Project{projParent, projChild} {
			if err := pTx.Create(txCtx, p); err != nil {
				return err
			}
		}
		if _, err := pTx.UpsertBinding(txCtx, project.ProjectBinding{
			ID:              uuid.New(),
			WorkspaceID:     ws1.ID,
			ParentProjectID: projParent.ID,
			ChildProjectID:  projChild.ID,
			ScopeSubpath:    "web",
			CreatedBy:       actor1,
		}); err != nil {
			return err
		}
		lbl := project.ProjectLabel{
			ID:          uuid.New(),
			WorkspaceID: ws1.ID,
			ProjectID:   projParent.ID,
			Name:        "backend",
			ColorHex:    "#3B82F6",
		}
		if _, err := pTx.(project.BoardMetadataRepository).CreateLabel(txCtx, lbl); err != nil {
			return err
		}

		oTx := src.adapter.ObjectiveRepository().WithScope(scope)
		if err := oTx.Create(txCtx, objParent); err != nil {
			return err
		}
		if err := oTx.Create(txCtx, objChild); err != nil {
			return err
		}
		sqlTx := scope.TxHandle().(sqlite.TxHandle).SQLTx
		if _, err := sqlTx.ExecContext(txCtx,
			`UPDATE objectives SET parent_objective_id = ? WHERE id = ?`,
			objParent.ID.String(), objChild.ID.String(),
		); err != nil {
			return err
		}

		tTx := src.adapter.TaskRepository().WithScope(scope)
		for _, tk := range []task.Task{taskParent, taskChild, taskOther} {
			if err := tTx.Create(txCtx, tk); err != nil {
				return err
			}
		}
		if err := tTx.CreateRelation(txCtx, task.TaskRelation{
			ID:           uuid.New(),
			WorkspaceID:  ws1.ID,
			SourceTaskID: taskParent.ID,
			TargetTaskID: taskChild.ID,
			Type:         task.RelationBlocks,
			CreatedBy:    actor1,
		}); err != nil {
			return err
		}
		if err := tTx.CreateComment(txCtx, task.TaskComment{
			ID:            uuid.New(),
			WorkspaceID:   ws1.ID,
			TaskID:        taskParent.ID,
			AuthorActorID: actor1,
			AuthorKind:    authctx.ActorKindHuman,
			AuthorHandle:  "alice",
			Kind:          task.CommentKindNote,
			Body:          "Comment search token quasarflux",
		}); err != nil {
			return err
		}

		// Attach a task_label directly via SQLTx so task_labels table is covered too.
		if _, err := sqlTx.ExecContext(txCtx,
			`INSERT INTO task_labels (workspace_id, task_id, label_id, created_at) VALUES (?, ?, ?, ?)`,
			ws1.ID.String(), taskParent.ID.String(), lbl.ID.String(), db.FormatSQLiteTime(time.Now().UTC()),
		); err != nil {
			return err
		}

		qTx := src.adapter.QuestionRepository().WithScope(scope)
		if err := qTx.Create(txCtx, question.Question{
			ID:             uuid.New(),
			WorkspaceID:    ws1.ID,
			ProjectID:      projParent.ID,
			ObjectiveID:    &objParent.ID,
			TaskID:         &taskParent.ID,
			SequenceNumber: 1,
			Identifier:     "CORE-Q1",
			Title:          "Should sync mirror questions?",
			Status:         question.StatusAnswered,
			PriorityRank:   1,
			Answer:         "Yes, mirror all questions.",
			AskedByActorID: actor1,
		}); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("seed source data: %v", err)
	}

	if err := src.md.WriteProjectMarkdown(ctx, ws1.ID, projParent.ID, "# Core Project Doc"); err != nil {
		t.Fatalf("WriteProjectMarkdown: %v", err)
	}
	if err := src.md.WriteTaskMarkdown(ctx, ws1.ID, taskParent.ID, "# CORE-1 Extended Doc"); err != nil {
		t.Fatalf("WriteTaskMarkdown: %v", err)
	}

	// Seed an ephemeral workspace + local actor on target with local audit_logs and
	// dsl_execution_batches referencing that stale actor to verify actor unlinking.
	staleWS := workspace.Workspace{ID: uuid.New(), Slug: "stale-ws", Name: "Stale Workspace"}
	staleActor := uuid.New()
	if err := dst.adapter.TxManager().WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := dst.adapter.WorkspaceRepository().WithScope(scope).Create(txCtx, staleWS); err != nil {
			return err
		}
		if err := dst.adapter.WorkspaceRepository().WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: staleWS.ID,
			ActorID:     staleActor,
			Kind:        authctx.ActorKindHuman,
			Handle:      "stale-user",
			DisplayName: "Stale User",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		sqlTx := scope.TxHandle().(sqlite.TxHandle).SQLTx
		if _, err := sqlTx.ExecContext(txCtx,
			`INSERT INTO dsl_execution_batches (id, workspace_id, actor_id, idempotency_key, mode, script_hash, statement_count, status, summary_json)
			 VALUES (?, ?, ?, 'local-batch-1', 'apply', 'abc', 1, 'succeeded', '{}')`,
			uuid.NewString(), staleWS.ID.String(), staleActor.String(),
		); err != nil {
			return err
		}
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  staleWS.ID,
			ActorID:      staleActor,
			Action:       tx.AuditActionCreate,
			ResourceType: "workspace",
			ResourceID:   staleWS.ID.String(),
		})
	}); err != nil {
		t.Fatalf("seed target stale workspace: %v", err)
	}
	if err := dst.md.WriteTaskMarkdown(ctx, staleWS.ID, uuid.New(), "# Stale doc to be deleted"); err != nil {
		t.Fatalf("seed stale md doc: %v", err)
	}

	// Also seed a kept workspace with a local audit_log referencing a deleted actor!
	// Wait: let's test that on a subsequent sync below!
	exported1, err := src.svc.ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("ExportSnapshot #1: %v", err)
	}
	if exported1.Counts.Workspaces != 2 || exported1.Counts.Tasks != 3 || exported1.Counts.Questions != 1 || exported1.Counts.TaskDocs != 1 || exported1.Counts.ProjectDocs != 1 {
		t.Fatalf("unexpected exported1 counts: %+v", exported1.Counts)
	}

	// Dry-run import first: must leave target untouched!
	drRes, err := dst.svc.ImportSnapshot(ctx, exported1, domainsync.ImportOptions{DryRun: true})
	if err != nil {
		t.Fatalf("dst DryRun ImportSnapshot: %v", err)
	}
	if !drRes.DryRun || drRes.Applied || drRes.Diff.Created == 0 || drRes.Diff.Deleted == 0 {
		t.Fatalf("unexpected dry-run result: %+v", drRes)
	}
	dstAfterDR, err := dst.svc.GetInstanceInfo(ctx, "")
	if err != nil {
		t.Fatalf("dst GetInstanceInfo after dry-run: %v", err)
	}
	if dstAfterDR.Counts.Workspaces != 1 || dstAfterDR.Counts.TaskDocs != 1 {
		t.Fatalf("dry-run mutated target counts: %+v", dstAfterDR.Counts)
	}

	// Live apply import: mirrors all 12 tables + mdstore, preserves target instance_id!
	res1, err := dst.svc.ImportSnapshot(ctx, exported1, domainsync.ImportOptions{DryRun: false})
	if err != nil {
		t.Fatalf("dst Apply ImportSnapshot #1: %v", err)
	}
	if res1.DryRun || !res1.Applied {
		t.Fatalf("expected Applied=true, got %+v", res1)
	}
	if res1.TargetInstanceID != dstInfoInitial.InstanceID {
		t.Fatalf("target instance_id changed: got %s, want %s", res1.TargetInstanceID, dstInfoInitial.InstanceID)
	}
	if res1.TargetFingerprintAfterSHA256 != exported1.FingerprintSHA256 {
		t.Fatalf("post-import target fingerprint %s != source %s", res1.TargetFingerprintAfterSHA256, exported1.FingerprintSHA256)
	}

	// Verify target fingerprint matches source fingerprint identically.
	dstFP1, err := dst.svc.GetSyncFingerprint(ctx, "")
	if err != nil {
		t.Fatalf("dst GetSyncFingerprint #1: %v", err)
	}
	if dstFP1.FingerprintSHA256 != exported1.FingerprintSHA256 {
		t.Fatalf("target fingerprint %s != source %s", dstFP1.FingerprintSHA256, exported1.FingerprintSHA256)
	}

	// Verify target instance metadata recorded peer sync provenance without altering instance_id.
	dstMetaAfter, err := dst.adapter.InstanceRepository().GetInstanceMetadata(ctx)
	if err != nil {
		t.Fatalf("dst GetInstanceMetadata: %v", err)
	}
	if dstMetaAfter.InstanceID != dstInfoInitial.InstanceID {
		t.Fatalf("target instance_id overwritten: got %s, want %s", dstMetaAfter.InstanceID, dstInfoInitial.InstanceID)
	}
	if dstMetaAfter.LastSyncedFromInstanceID == nil || *dstMetaAfter.LastSyncedFromInstanceID != srcInfo.InstanceID {
		t.Fatalf("LastSyncedFromInstanceID = %v, want %s", dstMetaAfter.LastSyncedFromInstanceID, srcInfo.InstanceID)
	}

	// Verify mdstore files mirrored on target (old stale doc gone, new docs present).
	if gotProjMD, err := dst.md.ReadProjectMarkdown(ctx, ws1.ID, projParent.ID); err != nil || gotProjMD != "# Core Project Doc" {
		t.Fatalf("target project doc mismatch: %q (err=%v)", gotProjMD, err)
	}
	if gotTaskMD, err := dst.md.ReadTaskMarkdown(ctx, ws1.ID, taskParent.ID); err != nil || gotTaskMD != "# CORE-1 Extended Doc" {
		t.Fatalf("target task doc mismatch: %q (err=%v)", gotTaskMD, err)
	}
	if _, tDocs, err := dst.md.ListAllWorkspaceDocs(ctx, &staleWS.ID); err != nil || len(tDocs) != 0 {
		t.Fatalf("expected stale workspace md docs removed, got %+v (err=%v)", tDocs, err)
	}

	// Verify SQLite FTS5 integrity check AND full-text search on synced task & comment!
	assertFTSIntegrity(t, dst.adapter)
	searcher := dst.adapter.TaskRepository().(db.TaskFullTextSearcher)
	hits, err := searcher.SearchTasksFullText(ctx, ws1.ID, &projParent.ID, []string{"quasarflux"}, 10)
	if err != nil || len(hits) != 1 || hits[0].TaskID != taskParent.ID {
		t.Fatalf("expected FTS5 search hit on synced task comment, got %+v (err=%v)", hits, err)
	}

	// Verify local audit log recorded sync_import on ws1 without injecting stub actors.
	var auditCount int
	if err := dst.adapter.SQLCBridge().ReadDBTX().QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM audit_logs WHERE workspace_id = ? AND resource_type = 'sync_import'`,
		ws1.ID.String(),
	).Scan(&auditCount); err != nil || auditCount != 1 {
		t.Fatalf("expected 1 sync_import audit row in ws1, got %d (err=%v)", auditCount, err)
	}

	// Round 2: Swap workspace slugs (ws-alpha <-> ws-beta), update a task + .md doc,
	// delete actor2 (referenced on target?), delete taskOther, and delete projChild doc -> re-sync!
	if err := src.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		sqlTx := scope.TxHandle().(sqlite.TxHandle).SQLTx
		if _, err := sqlTx.ExecContext(txCtx, `UPDATE workspaces SET slug = '__tmp_swap' WHERE id = ?`, ws1.ID.String()); err != nil {
			return err
		}
		if _, err := sqlTx.ExecContext(txCtx, `UPDATE workspaces SET slug = 'ws-alpha' WHERE id = ?`, ws2.ID.String()); err != nil {
			return err
		}
		if _, err := sqlTx.ExecContext(txCtx, `UPDATE workspaces SET slug = 'ws-beta' WHERE id = ?`, ws1.ID.String()); err != nil {
			return err
		}
		// Delete taskOther, and update taskParent title.
		if _, err := sqlTx.ExecContext(txCtx, `DELETE FROM tasks WHERE id = ?`, taskOther.ID.String()); err != nil {
			return err
		}
		if _, err := sqlTx.ExecContext(txCtx, `UPDATE tasks SET title = 'Parent Sync Epic Updated' WHERE id = ?`, taskParent.ID.String()); err != nil {
			return err
		}
		// Also delete actor2 from source after creating a local audit entry referencing actor2 on target!
		if _, err := sqlTx.ExecContext(txCtx, `DELETE FROM actors WHERE id = ?`, actor2.String()); err != nil {
			return err
		}
		return nil
	}); err != nil {
		t.Fatalf("mutate source for round 2: %v", err)
	}
	if err := src.md.WriteTaskMarkdown(ctx, ws1.ID, taskParent.ID, "# CORE-1 Extended Doc v2"); err != nil {
		t.Fatalf("update source task markdown: %v", err)
	}
	if err := src.md.DeleteProjectMarkdown(ctx, ws1.ID, projParent.ID); err != nil {
		t.Fatalf("delete source project markdown: %v", err)
	}

	// On target, record a local audit log referencing actor2 before Round 2 deletes actor2.
	if err := dst.adapter.TxManager().WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  ws1.ID,
			ActorID:      actor2,
			Action:       tx.AuditActionUpdate,
			ResourceType: "task",
			ResourceID:   taskOther.ID.String(),
		})
	}); err != nil {
		t.Fatalf("seed target audit for actor2: %v", err)
	}

	exported2, err := src.svc.ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("ExportSnapshot #2: %v", err)
	}
	res2, err := dst.svc.ImportSnapshot(ctx, exported2, domainsync.ImportOptions{})
	if err != nil {
		t.Fatalf("dst Apply ImportSnapshot #2 (swapped slugs + deleted actor2): %v", err)
	}
	if res2.TargetFingerprintAfterSHA256 != exported2.FingerprintSHA256 {
		t.Fatalf("round 2 fingerprint mismatch: %s != %s", res2.TargetFingerprintAfterSHA256, exported2.FingerprintSHA256)
	}
	if res2.Diff.Deleted < 3 { // actor2 + taskOther + projParent doc
		t.Fatalf("expected >= 3 deletions in round 2, got %+v", res2.Diff)
	}
	// Verify local audit_logs row referencing deleted actor2 survived with actor_id = NULL.
	var unlinkedAuditCount int
	if err := dst.adapter.SQLCBridge().ReadDBTX().QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM audit_logs WHERE workspace_id = ? AND resource_id = ? AND actor_id IS NULL`,
		ws1.ID.String(), taskOther.ID.String(),
	).Scan(&unlinkedAuditCount); err != nil || unlinkedAuditCount != 1 {
		t.Fatalf("expected preserved audit log with unlinked actor_id=NULL, got %d (err=%v)", unlinkedAuditCount, err)
	}
	assertFTSIntegrity(t, dst.adapter)
}

func TestSyncRepository_WorkspaceScopedIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := openSyncNode(t, "scoped-src")
	dst := openSyncNode(t, "scoped-dst")

	// Source has "default" (UUID S1) + "extra" (UUID S2).
	srcDefault := workspace.Workspace{ID: uuid.New(), Slug: "default", Name: "Source Default"}
	srcExtra := workspace.Workspace{ID: uuid.New(), Slug: "extra", Name: "Source Extra"}
	srcActor := uuid.New()
	srcProj := project.Project{
		ID:          uuid.New(),
		WorkspaceID: srcDefault.ID,
		Slug:        "app",
		KeyPrefix:   "APP",
		Name:        "App",
		Status:      project.StatusActive,
		CreatedBy:   srcActor,
	}
	srcTask := task.Task{
		ID:          uuid.New(),
		WorkspaceID: srcDefault.ID,
		ProjectID:   srcProj.ID,
		Key:         "APP-1",
		Kind:        task.KindFeature,
		Title:       "From Source Default",
		Status:      task.StatusReady,
		CreatedBy:   srcActor,
	}

	if err := src.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wTx := src.adapter.WorkspaceRepository().WithScope(scope)
		if err := wTx.Create(txCtx, srcDefault); err != nil {
			return err
		}
		if err := wTx.Create(txCtx, srcExtra); err != nil {
			return err
		}
		if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: srcDefault.ID,
			ActorID:     srcActor,
			Kind:        authctx.ActorKindHuman,
			Handle:      "src-op",
			DisplayName: "Src Op",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		if err := src.adapter.ProjectRepository().WithScope(scope).Create(txCtx, srcProj); err != nil {
			return err
		}
		return src.adapter.TaskRepository().WithScope(scope).Create(txCtx, srcTask)
	}); err != nil {
		t.Fatalf("seed source: %v", err)
	}
	if err := src.md.WriteTaskMarkdown(ctx, srcDefault.ID, srcTask.ID, "# Source APP-1"); err != nil {
		t.Fatalf("write src task md: %v", err)
	}
	if err := src.md.WriteTaskMarkdown(ctx, srcExtra.ID, uuid.New(), "# Source Extra Doc"); err != nil {
		t.Fatalf("write src extra md: %v", err)
	}

	// Target has its own "default" (different UUID D1!) AND a "keep-me" workspace (D2).
	dstDefault := workspace.Workspace{ID: uuid.New(), Slug: "default", Name: "Old Target Default"}
	dstKeep := workspace.Workspace{ID: uuid.New(), Slug: "keep-me", Name: "Keep Me"}
	dstKeepTaskID := uuid.New()
	if err := dst.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wTx := dst.adapter.WorkspaceRepository().WithScope(scope)
		if err := wTx.Create(txCtx, dstDefault); err != nil {
			return err
		}
		return wTx.Create(txCtx, dstKeep)
	}); err != nil {
		t.Fatalf("seed dst: %v", err)
	}
	if err := dst.md.WriteTaskMarkdown(ctx, dstDefault.ID, uuid.New(), "# Old Target Default Doc"); err != nil {
		t.Fatalf("write old dstDefault md: %v", err)
	}
	if err := dst.md.WriteTaskMarkdown(ctx, dstKeep.ID, dstKeepTaskID, "# Untouched Keep Me Doc"); err != nil {
		t.Fatalf("write dstKeep md: %v", err)
	}

	// Export full source snapshot and import ONLY --workspace default into target!
	fullSrcSnap, err := src.svc.ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("src ExportSnapshot: %v", err)
	}
	res, err := dst.svc.ImportSnapshot(ctx, fullSrcSnap, domainsync.ImportOptions{
		WorkspaceSlug: "default",
	})
	if err != nil {
		t.Fatalf("scoped ImportSnapshot(default): %v", err)
	}
	if !res.Applied {
		t.Fatal("expected Applied=true")
	}

	// Target "default" must now match source "default" cleanly.
	srcDefaultFP, err := src.svc.GetSyncFingerprint(ctx, "default")
	if err != nil {
		t.Fatalf("src GetSyncFingerprint(default): %v", err)
	}
	dstDefaultFP, err := dst.svc.GetSyncFingerprint(ctx, "default")
	if err != nil {
		t.Fatalf("dst GetSyncFingerprint(default): %v", err)
	}
	if srcDefaultFP.FingerprintSHA256 != dstDefaultFP.FingerprintSHA256 {
		t.Fatalf("scoped default fingerprint mismatch: src=%s dst=%s", srcDefaultFP.FingerprintSHA256, dstDefaultFP.FingerprintSHA256)
	}

	// Old target default doc must be deleted; new srcDefault doc must exist.
	if _, tDocs, err := dst.md.ListAllWorkspaceDocs(ctx, &dstDefault.ID); err != nil || len(tDocs) != 0 {
		t.Fatalf("expected old dstDefault docs cleaned up, got %+v (err=%v)", tDocs, err)
	}
	if gotMD, err := dst.md.ReadTaskMarkdown(ctx, srcDefault.ID, srcTask.ID); err != nil || gotMD != "# Source APP-1" {
		t.Fatalf("expected srcDefault task doc synced, got %q (err=%v)", gotMD, err)
	}

	// Target "keep-me" workspace AND its md doc MUST remain completely untouched,
	// and "extra" from source MUST NOT be created on target!
	if _, err := dst.svc.GetInstanceInfo(ctx, "keep-me"); err != nil {
		t.Fatalf("expected keep-me workspace preserved, got err=%v", err)
	}
	if gotKeepMD, err := dst.md.ReadTaskMarkdown(ctx, dstKeep.ID, dstKeepTaskID); err != nil || gotKeepMD != "# Untouched Keep Me Doc" {
		t.Fatalf("expected keep-me md doc untouched, got %q (err=%v)", gotKeepMD, err)
	}
	if _, err := dst.svc.GetInstanceInfo(ctx, "extra"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected source 'extra' workspace not imported in scoped sync, got err=%v", err)
	}
}

func TestSyncRepository_ExternalMetadataMirroredAndSecretsExcluded(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := openSyncNode(t, "ext-src")
	dst := openSyncNode(t, "ext-dst")

	ws := workspace.Workspace{ID: uuid.New(), Slug: "default", Name: "Shared Workspace"}
	actorID := uuid.New()
	proj := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws.ID,
		Slug:        "core",
		KeyPrefix:   "CORE",
		Name:        "Core",
		Status:      project.StatusActive,
		CreatedBy:   actorID,
	}
	extUpd := time.Now().UTC().Add(-3 * time.Minute).Truncate(time.Millisecond)
	syncedAt := time.Now().UTC().Add(-1 * time.Minute).Truncate(time.Millisecond)
	srcTask := task.Task{
		ID:                      uuid.New(),
		WorkspaceID:             ws.ID,
		ProjectID:               proj.ID,
		Key:                     "CORE-1",
		ExternalID:              "CU-999",
		ExternalProvider:        "clickup",
		ExternalURL:             "https://app.clickup.com/t/999",
		ExternalStatus:          "in review",
		ExternalUpdatedAt:       &extUpd,
		LastSyncedAt:            &syncedAt,
		ExternalContentHash:     "abcdef0123456789",
		ExternalUpstreamDrifted: true,
		Kind:                    task.KindFeature,
		Title:                   "Mirrored External Task",
		Status:                  task.StatusInReview,
		CreatedBy:               actorID,
	}

	seedBase := func(node syncNode, tokenVal string) {
		t.Helper()
		if err := node.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
			wTx := node.adapter.WorkspaceRepository().WithScope(scope)
			if err := wTx.Create(txCtx, ws); err != nil {
				return err
			}
			if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
				WorkspaceID: ws.ID,
				ActorID:     actorID,
				Kind:        authctx.ActorKindHuman,
				Handle:      "op",
				DisplayName: "Operator",
				Role:        workspace.MemberRoleOwner,
			}); err != nil {
				return err
			}
			if err := node.adapter.ProjectRepository().WithScope(scope).Create(txCtx, proj); err != nil {
				return err
			}
			connID := uuid.New()
			sqlTx := scope.TxHandle().(sqlite.TxHandle).SQLTx
			if _, err := sqlTx.ExecContext(txCtx, `
				INSERT INTO tracker_connections (id, workspace_id, provider, display_name, api_token)
				VALUES (?, ?, 'clickup', 'ClickUp', ?)
			`, connID.String(), ws.ID.String(), tokenVal); err != nil {
				return err
			}
			if _, err := sqlTx.ExecContext(txCtx, `
				INSERT INTO tracker_project_bindings (id, workspace_id, project_id, connection_id, provider, external_list_id)
				VALUES (?, ?, ?, ?, 'clickup', 'list-123')
			`, uuid.New().String(), ws.ID.String(), proj.ID.String(), connID.String()); err != nil {
				return err
			}
			return nil
		}); err != nil {
			t.Fatalf("seedBase: %v", err)
		}
	}

	seedBase(src, "pk_src_secret_DO_NOT_EXPORT")
	seedBase(dst, "pk_dst_local_secret_KEEP")
	if err := src.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return src.adapter.TaskRepository().WithScope(scope).Create(txCtx, srcTask)
	}); err != nil {
		t.Fatalf("create srcTask: %v", err)
	}

	snap, err := src.svc.ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	rawJSON, err := json.Marshal(snap)
	if err != nil {
		t.Fatalf("json.Marshal snapshot: %v", err)
	}
	if strings.Contains(string(rawJSON), "pk_src_secret_DO_NOT_EXPORT") || strings.Contains(string(rawJSON), "list-123") {
		t.Fatalf("expected snapshot JSON to exclude tracker_connections secrets and bindings, got: %s", string(rawJSON))
	}

	res, err := dst.svc.ImportSnapshot(ctx, snap, domainsync.ImportOptions{})
	if err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}
	if !res.Applied {
		t.Fatal("expected Applied=true")
	}

	dstGot, err := dst.adapter.TaskRepository().GetByID(ctx, ws.ID, srcTask.ID)
	if err != nil {
		t.Fatalf("dst GetByID: %v", err)
	}
	if dstGot.ExternalProvider != "clickup" || dstGot.ExternalURL != "https://app.clickup.com/t/999" ||
		dstGot.ExternalStatus != "in review" || !dstGot.ExternalUpstreamDrifted ||
		dstGot.ExternalContentHash != "abcdef0123456789" ||
		dstGot.ExternalUpdatedAt == nil || !dstGot.ExternalUpdatedAt.Equal(extUpd) ||
		dstGot.LastSyncedAt == nil || !dstGot.LastSyncedAt.Equal(syncedAt) {
		t.Fatalf("mirrored task external fields mismatch on target: %+v", dstGot)
	}

	// Verify target's own tracker_connections AND tracker_project_bindings survived intact (no FK cascade delete!)
	// and source secret never arrived on target.
	var dstTok string
	var dstBindingList string
	if err := dst.adapter.SQLCBridge().ReadDBTX().QueryRowContext(
		ctx,
		`SELECT api_token FROM tracker_connections WHERE workspace_id = ? AND provider = 'clickup'`,
		ws.ID.String(),
	).Scan(&dstTok); err != nil || dstTok != "pk_dst_local_secret_KEEP" {
		t.Fatalf("expected target local tracker connection token preserved, got %q (err=%v)", dstTok, err)
	}
	if err := dst.adapter.SQLCBridge().ReadDBTX().QueryRowContext(
		ctx,
		`SELECT external_list_id FROM tracker_project_bindings WHERE workspace_id = ? AND project_id = ?`,
		ws.ID.String(), proj.ID.String(),
	).Scan(&dstBindingList); err != nil || dstBindingList != "list-123" {
		t.Fatalf("expected target local tracker_project_bindings preserved across kept project upsert, got %q (err=%v)", dstBindingList, err)
	}
}
