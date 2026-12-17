// File fts_test.go verifies SQLite FTS5 full-text indexing, migration Up/Down/Up
// backfill reversibility, trigger synchronization across task/comment lifecycle
// mutations and VACUUM, multi-tenant isolation, weighted BM25 ranking, adversarial
// FTS5 query escaping, and sub-millisecond search latency.
package sqlite_test

import (
	"context"
	"errors"
	"fmt"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

// ftsFixture holds a seeded workspace, primary/secondary projects, and actor IDs
// for concise FTS5 integration tests.
type ftsFixture struct {
	adapter     *sqlite.Adapter
	wsID        uuid.UUID
	wsOther     uuid.UUID
	proj1ID     uuid.UUID
	proj2ID     uuid.UUID
	projOtherID uuid.UUID
	actorID     uuid.UUID
}

func setupFTSFixture(t testing.TB, filePath string) ftsFixture {
	t.Helper()
	ctx := context.Background()

	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:               filePath,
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

	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations().Up: %v", err)
	}

	ws1 := workspace.Workspace{ID: uuid.New(), Slug: "fts-ws-1", Name: "FTS Workspace 1"}
	ws2 := workspace.Workspace{ID: uuid.New(), Slug: "fts-ws-2", Name: "FTS Workspace 2"}
	actorID := uuid.New()
	proj1 := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws1.ID,
		Slug:        "fts-core",
		KeyPrefix:   "FLOWSK",
		Name:        "FTS Core",
		Status:      project.StatusActive,
		CreatedBy:   actorID,
	}
	proj2 := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws1.ID,
		Slug:        "fts-web",
		KeyPrefix:   "WEB",
		Name:        "FTS Web",
		Status:      project.StatusActive,
		CreatedBy:   actorID,
	}
	projOther := project.Project{
		ID:          uuid.New(),
		WorkspaceID: ws2.ID,
		Slug:        "other-core",
		KeyPrefix:   "OTH",
		Name:        "Other Core",
		Status:      project.StatusActive,
		CreatedBy:   actorID,
	}

	txMgr := adapter.TxManager()
	wsRepo := adapter.WorkspaceRepository()
	projRepo := adapter.ProjectRepository()

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wTx := wsRepo.WithScope(scope)
		for _, ws := range []workspace.Workspace{ws1, ws2} {
			if err := wTx.Create(txCtx, ws); err != nil {
				return err
			}
			if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
				WorkspaceID: ws.ID,
				ActorID:     actorID,
				Kind:        authctx.ActorKindAgent,
				Handle:      "fts-agent",
				DisplayName: "FTS Agent",
				Role:        workspace.MemberRoleOwner,
			}); err != nil {
				return err
			}
		}
		pTx := projRepo.WithScope(scope)
		for _, p := range []project.Project{proj1, proj2, projOther} {
			if err := pTx.Create(txCtx, p); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed FTS fixture: %v", err)
	}

	return ftsFixture{
		adapter:     adapter,
		wsID:        ws1.ID,
		wsOther:     ws2.ID,
		proj1ID:     proj1.ID,
		proj2ID:     proj2.ID,
		projOtherID: projOther.ID,
		actorID:     actorID,
	}
}

func assertFTSIntegrity(t *testing.T, adapter *sqlite.Adapter) {
	t.Helper()
	ctx := context.Background()
	if _, err := adapter.SQLCBridge().WriteDBTX().ExecContext(
		ctx,
		`INSERT INTO task_search_fts(task_search_fts) VALUES('integrity-check')`,
	); err != nil {
		t.Fatalf("FTS5 integrity-check failed: %v", err)
	}
}

// TestBuildFTS5MatchQuery verifies escaping, prefix wildcards on single
// alphanumeric tokens, exact phrase preservation, punctuation-only filtering,
// and safe handling of adversarial FTS5 operator inputs.
func TestBuildFTS5MatchQuery(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name  string
		terms []string
		want  string
	}{
		{name: "nil", terms: nil, want: ""},
		{name: "empty", terms: []string{"", "   "}, want: ""},
		{name: "punctuation_only", terms: []string{`"""`, "---", "***", "()", "::"}, want: ""},
		{name: "single_alnum_prefix", terms: []string{"wal"}, want: `"wal"*`},
		{name: "multi_alnum_terms", terms: []string{"sqlite", "wal"}, want: `"sqlite"* "wal"*`},
		{name: "multi_word_phrase", terms: []string{"wal mode"}, want: `"wal mode"`},
		{name: "hyphenated_key", terms: []string{"FLOWSK-6"}, want: `"FLOWSK-6"`},
		{name: "boolean_operators", terms: []string{"NOT", "OR"}, want: `"NOT"* "OR"*`},
		{name: "unclosed_quote", terms: []string{`"unclosed`}, want: `"""unclosed"`},
		{name: "adversarial_syntax", terms: []string{"a:b*c()"}, want: `"a:b*c()"`},
		{name: "mixed_valid_and_punct", terms: []string{`"""`, "checkpoint", "---", "wal mode"}, want: `"checkpoint"* "wal mode"`},
		{name: "unicode_diacritics", terms: []string{"café"}, want: `"café"*`},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			if got := sqlite.BuildFTS5MatchQuery(tc.terms); got != tc.want {
				t.Fatalf("BuildFTS5MatchQuery(%q) = %q, want %q", tc.terms, got, tc.want)
			}
		})
	}
}

// TestTaskFTSMigrationUpDownUpAndBackfill verifies Goose migration Up -> query ->
// Down (complete table/trigger teardown) -> Up (full backfill including enveloped
// descriptions, tags, acceptance criteria, external IDs, and active comments).
func TestTaskFTSMigrationUpDownUpAndBackfill(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fts-mig", "flowsk.db")
	fx := setupFTSFixture(t, dbPath)

	taskRepo := fx.adapter.TaskRepository()
	searcher, ok := taskRepo.(db.TaskFullTextSearcher)
	if !ok {
		t.Fatal("expected *sqlite.TaskRepository to implement db.TaskFullTextSearcher")
	}

	activeTask := task.Task{
		ID:                 uuid.New(),
		WorkspaceID:        fx.wsID,
		ProjectID:          fx.proj1ID,
		Key:                "FLOWSK-6",
		ExternalID:         "EXT-991",
		Kind:               task.KindFeature,
		Title:              "SQLite FTS5 Indexer",
		Description:        "Implement envelope-safe BM25 ranking",
		AcceptanceCriteria: []string{"Zero VACUUM rowid drift", "Sub-millisecond search"},
		Status:             task.StatusReady,
		Priority:           task.PriorityHigh,
		Tags:               []string{"storage", "fts5"},
		CreatedBy:          fx.actorID,
	}
	softDeletedTask := task.Task{
		ID:          uuid.New(),
		WorkspaceID: fx.wsID,
		ProjectID:   fx.proj1ID,
		Key:         "FLOWSK-7",
		Kind:        task.KindChore,
		Title:       "Retired Legacy Fulltext",
		Description: "Deleted task tombstone",
		Status:      task.StatusReady,
		Priority:    task.PriorityLow,
		CreatedBy:   fx.actorID,
	}

	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		if err := tTx.Create(txCtx, activeTask); err != nil {
			return err
		}
		if err := tTx.CreateComment(txCtx, task.TaskComment{
			ID:            uuid.New(),
			WorkspaceID:   fx.wsID,
			TaskID:        activeTask.ID,
			AuthorActorID: fx.actorID,
			AuthorKind:    authctx.ActorKindAgent,
			AuthorHandle:  "fts-agent",
			Kind:          task.CommentKindProgress,
			Body:          "Backfill verification comment token: zebrafin",
		}); err != nil {
			return err
		}
		if err := tTx.Create(txCtx, softDeletedTask); err != nil {
			return err
		}
		return tTx.SoftDelete(txCtx, fx.wsID, softDeletedTask.ID)
	}); err != nil {
		t.Fatalf("seed tasks for migration test: %v", err)
	}

	// 1. Query before Down.
	hits, err := searcher.SearchTasksFullText(ctx, fx.wsID, &fx.proj1ID, []string{"zebrafin"}, 10)
	if err != nil || len(hits) != 1 || hits[0].TaskID != activeTask.ID {
		t.Fatalf("pre-Down SearchTasksFullText = %+v (err=%v), want [%s]", hits, err, activeTask.ID)
	}

	// 2. Roll back through the FTS migration (`20261216170000`) via Down().
	const ftsMigrationVersion int64 = 20261216170000
	verBeforeDown, err := fx.adapter.Migrations().Status(ctx)
	if err != nil || len(verBeforeDown) == 0 {
		t.Fatalf("Migrations().Status before Down: %+v (err=%v)", verBeforeDown, err)
	}
	latestVer := verBeforeDown[len(verBeforeDown)-1].Version

	downVer := latestVer
	for downVer >= ftsMigrationVersion {
		downVer, err = fx.adapter.Migrations().Down(ctx)
		if err != nil {
			t.Fatalf("Migrations().Down: %v", err)
		}
	}
	if downVer >= ftsMigrationVersion {
		t.Fatalf("expected version < %d after Down, got %d", ftsMigrationVersion, downVer)
	}

	// Verify both FTS tables and all 6 triggers were cleanly dropped.
	readDB := fx.adapter.SQLCBridge().ReadDBTX()
	var tableCount int
	if err := readDB.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'table' AND name IN ('task_search_fts', 'task_search_fts_map')`,
	).Scan(&tableCount); err != nil {
		t.Fatalf("query sqlite_master tables: %v", err)
	}
	if tableCount != 0 {
		t.Fatalf("expected 0 FTS tables after Down, got %d", tableCount)
	}

	var triggerCount int
	if err := readDB.QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM sqlite_master WHERE type = 'trigger' AND name IN (
			'trg_tasks_fts_insert',
			'trg_tasks_fts_update',
			'trg_tasks_fts_delete',
			'trg_task_comments_fts_insert',
			'trg_task_comments_fts_update',
			'trg_task_comments_fts_delete'
		)`,
	).Scan(&triggerCount); err != nil {
		t.Fatalf("query sqlite_master triggers: %v", err)
	}
	if triggerCount != 0 {
		t.Fatalf("expected 0 FTS triggers after Down, got %d", triggerCount)
	}

	// 3. Re-apply via Up() and verify backfill re-indexed activeTask + comments + tags + AC,
	//    while skipping soft-deleted tasks and hiding internal JSON envelope keys.
	reUpVer, err := fx.adapter.Migrations().Up(ctx)
	if err != nil {
		t.Fatalf("Migrations().Up (re-apply): %v", err)
	}
	if reUpVer != latestVer {
		t.Fatalf("re-applied version = %d, want %d", reUpVer, latestVer)
	}

	for _, term := range []string{"FLOWSK-6", "EXT-991", "BM25", "drift", "fts5", "zebrafin"} {
		res, searchErr := searcher.SearchTasksFullText(ctx, fx.wsID, &fx.proj1ID, []string{term}, 10)
		if searchErr != nil || len(res) != 1 || res[0].TaskID != activeTask.ID {
			t.Fatalf("post-Up backfill SearchTasksFullText(%q) = %+v (err=%v), want [%s]", term, res, searchErr, activeTask.ID)
		}
	}

	// Soft-deleted task must NOT be backfilled.
	delHits, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"tombstone"}, 10)
	if err != nil || len(delHits) != 0 {
		t.Fatalf("expected 0 hits for soft-deleted task after backfill, got %+v (err=%v)", delHits, err)
	}

	// Internal envelope keys must NOT be indexed as user terms.
	for _, internalKey := range []string{"domain_kind", "priority_scale", "has_objective_id"} {
		leakHits, leakErr := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{internalKey}, 10)
		if leakErr != nil || len(leakHits) != 0 {
			t.Fatalf("expected internal envelope key %q not to match, got %+v (err=%v)", internalKey, leakHits, leakErr)
		}
	}
	assertFTSIntegrity(t, fx.adapter)
}

// TestTaskFTSTriggersVacuumAndLifecycle exercises insert/update/soft-delete/
// un-delete/hard-delete triggers on tasks, insert/update/soft-delete/delete
// triggers on task_comments, post-VACUUM persistence, and transaction rollback.
func TestTaskFTSTriggersVacuumAndLifecycle(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fts-lifecycle", "flowsk.db")
	fx := setupFTSFixture(t, dbPath)

	taskRepo := fx.adapter.TaskRepository()
	searcher := taskRepo.(db.TaskFullTextSearcher)
	writeDB := fx.adapter.SQLCBridge().WriteDBTX()

	// 1. Rolled-back transaction writes must never pollute task_search_fts.
	rolledBackID := uuid.New()
	rollbackSentinel := errors.New("intentional rollback")
	err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		scopedRepo := taskRepo.WithScope(scope)
		if createErr := scopedRepo.Create(txCtx, task.Task{
			ID:          rolledBackID,
			WorkspaceID: fx.wsID,
			ProjectID:   fx.proj1ID,
			Key:         "FLOWSK-901",
			Kind:        task.KindChore,
			Title:       "Ephemeral Rollback Phantom",
			Status:      task.StatusReady,
			CreatedBy:   fx.actorID,
		}); createErr != nil {
			return createErr
		}
		// Must be visible inside the uncommitted transaction scope!
		scopedHits, sErr := scopedRepo.(db.TaskFullTextSearcher).SearchTasksFullText(txCtx, fx.wsID, &fx.proj1ID, []string{"phantom"}, 10)
		if sErr != nil || len(scopedHits) != 1 || scopedHits[0].TaskID != rolledBackID {
			t.Fatalf("expected uncommitted task visible in scoped FTS search, got %+v (err=%v)", scopedHits, sErr)
		}
		return rollbackSentinel
	})
	if !errors.Is(err, rollbackSentinel) {
		t.Fatalf("expected rollbackSentinel, got %v", err)
	}
	if afterRB, rbErr := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"phantom"}, 10); rbErr != nil || len(afterRB) != 0 {
		t.Fatalf("expected rolled-back task absent from FTS, got %+v (err=%v)", afterRB, rbErr)
	}

	// 2. Create tasks (including deleted gaps so VACUUM actually shifts tasks.rowid!).
	var gapIDs []uuid.UUID
	liveTask := task.Task{
		ID:                 uuid.New(),
		WorkspaceID:        fx.wsID,
		ProjectID:          fx.proj1ID,
		Key:                "FLOWSK-10",
		ExternalID:         "EXT-10",
		Kind:               task.KindFeature,
		Title:              "Initial Alpha Title",
		Description:        "Initial description quasar",
		AcceptanceCriteria: []string{"Alpha criterion"},
		Status:             task.StatusReady,
		Priority:           task.PriorityHigh,
		Tags:               []string{"alpha"},
		CreatedBy:          fx.actorID,
	}
	hardDelTask := task.Task{
		ID:          uuid.New(),
		WorkspaceID: fx.wsID,
		ProjectID:   fx.proj1ID,
		Key:         "FLOWSK-11",
		Kind:        task.KindChore,
		Title:       "Purgeable Task Omega",
		Description: "Ready for hard delete",
		Status:      task.StatusArchived,
		CreatedBy:   fx.actorID,
	}

	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		for i := range 5 {
			gid := uuid.New()
			gapIDs = append(gapIDs, gid)
			if err := tTx.Create(txCtx, task.Task{
				ID:          gid,
				WorkspaceID: fx.wsID,
				ProjectID:   fx.proj1ID,
				Key:         fmt.Sprintf("FLOWSK-%d", 50+i),
				Title:       fmt.Sprintf("Gap task %d", i),
				Status:      task.StatusReady,
				CreatedBy:   fx.actorID,
			}); err != nil {
				return err
			}
		}
		if err := tTx.Create(txCtx, liveTask); err != nil {
			return err
		}
		if err := tTx.Create(txCtx, hardDelTask); err != nil {
			return err
		}
		for _, gid := range gapIDs {
			if err := tTx.HardDelete(txCtx, fx.wsID, gid); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed lifecycle tasks: %v", err)
	}

	// Verify gap tasks were removed from both task_search_fts and task_search_fts_map.
	var gapMapCount int
	if err := fx.adapter.SQLCBridge().ReadDBTX().QueryRowContext(
		ctx,
		`SELECT COUNT(*) FROM task_search_fts_map WHERE task_id = ?`,
		gapIDs[0].String(),
	).Scan(&gapMapCount); err != nil {
		t.Fatalf("check gap map count: %v", err)
	}
	if gapMapCount != 0 {
		t.Fatalf("expected 0 map rows for hard-deleted gap task, got %d", gapMapCount)
	}

	// 3. Run SQLite VACUUM and verify FTS index + companion doc_id survive intact.
	if _, err := writeDB.ExecContext(ctx, "VACUUM"); err != nil {
		t.Fatalf("VACUUM failed: %v", err)
	}
	assertFTSIntegrity(t, fx.adapter)

	if hits, err := searcher.SearchTasksFullText(ctx, fx.wsID, &fx.proj1ID, []string{"quasar"}, 10); err != nil || len(hits) != 1 || hits[0].TaskID != liveTask.ID {
		t.Fatalf("post-VACUUM SearchTasksFullText(quasar) = %+v (err=%v)", hits, err)
	}

	// 4. Update task post-VACUUM: old terms disappear, new terms appear.
	updatedTask, err := taskRepo.GetByID(ctx, fx.wsID, liveTask.ID)
	if err != nil {
		t.Fatalf("GetByID(liveTask): %v", err)
	}
	updatedTask.Title = "Updated Nebula Title"
	updatedTask.Description = "Refreshed description pulsar"
	updatedTask.ExternalID = "EXT-99"
	updatedTask.Tags = []string{"nebula"}
	updatedTask.AcceptanceCriteria = []string{"Pulsar criterion"}
	v1 := int64(1)
	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).Update(txCtx, updatedTask, &v1)
	}); err != nil {
		t.Fatalf("Update(liveTask): %v", err)
	}

	if oldHits, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"quasar"}, 10); err != nil || len(oldHits) != 0 {
		t.Fatalf("expected old term 'quasar' absent after update, got %+v (err=%v)", oldHits, err)
	}
	for _, term := range []string{"nebula", "pulsar", "EXT-99"} {
		if newHits, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{term}, 10); err != nil || len(newHits) != 1 || newHits[0].TaskID != liveTask.ID {
			t.Fatalf("expected updated term %q to match liveTask, got %+v (err=%v)", term, newHits, err)
		}
	}

	// 5. Comment insert / update / soft-delete / physical-delete triggers.
	c1ID := uuid.New()
	c2ID := uuid.New()
	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		if err := tTx.CreateComment(txCtx, task.TaskComment{
			ID:            c1ID,
			WorkspaceID:   fx.wsID,
			TaskID:        liveTask.ID,
			AuthorActorID: fx.actorID,
			AuthorKind:    authctx.ActorKindAgent,
			AuthorHandle:  "fts-agent",
			Kind:          task.CommentKindNote,
			Body:          "Comment alpha meteor",
		}); err != nil {
			return err
		}
		return tTx.CreateComment(txCtx, task.TaskComment{
			ID:            c2ID,
			WorkspaceID:   fx.wsID,
			TaskID:        liveTask.ID,
			AuthorActorID: fx.actorID,
			AuthorKind:    authctx.ActorKindAgent,
			AuthorHandle:  "fts-agent",
			Kind:          task.CommentKindProgress,
			Body:          "Comment beta comet",
		})
	}); err != nil {
		t.Fatalf("CreateComment: %v", err)
	}

	for _, term := range []string{"meteor", "comet"} {
		if hits, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{term}, 10); err != nil || len(hits) != 1 || hits[0].TaskID != liveTask.ID {
			t.Fatalf("expected comment term %q to match liveTask, got %+v (err=%v)", term, hits, err)
		}
	}

	// Update comment c1 body via SQL (exercising trg_task_comments_fts_update body branch).
	if _, err := writeDB.ExecContext(ctx, `UPDATE task_comments SET body = 'Comment alpha supernova' WHERE id = ?`, c1ID.String()); err != nil {
		t.Fatalf("update comment body: %v", err)
	}
	if oldC, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"meteor"}, 10); err != nil || len(oldC) != 0 {
		t.Fatalf("expected old comment term 'meteor' removed after update, got %+v (err=%v)", oldC, err)
	}
	if newC, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"supernova"}, 10); err != nil || len(newC) != 1 || newC[0].TaskID != liveTask.ID {
		t.Fatalf("expected updated comment term 'supernova' to match, got %+v (err=%v)", newC, err)
	}

	// Soft-delete comment c1 (exercising trg_task_comments_fts_update deleted_at branch).
	if _, err := writeDB.ExecContext(ctx, `UPDATE task_comments SET deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now') WHERE id = ?`, c1ID.String()); err != nil {
		t.Fatalf("soft-delete comment: %v", err)
	}
	if softDelC, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"supernova"}, 10); err != nil || len(softDelC) != 0 {
		t.Fatalf("expected soft-deleted comment term 'supernova' removed, got %+v (err=%v)", softDelC, err)
	}
	if keptC, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"comet"}, 10); err != nil || len(keptC) != 1 {
		t.Fatalf("expected remaining comment term 'comet' preserved, got %+v (err=%v)", keptC, err)
	}

	// Physical delete comment c2 (exercising trg_task_comments_fts_delete).
	if _, err := writeDB.ExecContext(ctx, `DELETE FROM task_comments WHERE id = ?`, c2ID.String()); err != nil {
		t.Fatalf("delete comment c2: %v", err)
	}
	if delC, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"comet"}, 10); err != nil || len(delC) != 0 {
		t.Fatalf("expected physically deleted comment term 'comet' removed, got %+v (err=%v)", delC, err)
	}

	// 6. Task soft-delete and un-delete (restore).
	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).SoftDelete(txCtx, fx.wsID, liveTask.ID)
	}); err != nil {
		t.Fatalf("SoftDelete(liveTask): %v", err)
	}
	if afterSoftDel, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"nebula"}, 10); err != nil || len(afterSoftDel) != 0 {
		t.Fatalf("expected soft-deleted task excluded, got %+v (err=%v)", afterSoftDel, err)
	}

	// Un-delete liveTask via SQL and verify it becomes searchable again.
	if _, err := writeDB.ExecContext(ctx, `UPDATE tasks SET deleted_at = NULL WHERE id = ?`, liveTask.ID.String()); err != nil {
		t.Fatalf("un-delete liveTask: %v", err)
	}
	if afterRestore, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"nebula"}, 10); err != nil || len(afterRestore) != 1 || afterRestore[0].TaskID != liveTask.ID {
		t.Fatalf("expected restored task re-indexed, got %+v (err=%v)", afterRestore, err)
	}

	// 7. HardDelete task post-VACUUM.
	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return taskRepo.WithScope(scope).HardDelete(txCtx, fx.wsID, hardDelTask.ID)
	}); err != nil {
		t.Fatalf("HardDelete(hardDelTask): %v", err)
	}
	if afterHardDel, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"omega"}, 10); err != nil || len(afterHardDel) != 0 {
		t.Fatalf("expected hard-deleted task removed from FTS, got %+v (err=%v)", afterHardDel, err)
	}
	assertFTSIntegrity(t, fx.adapter)
}

// TestTaskFTSIsolationBM25RankingAndAdversarialQueries verifies multi-tenant
// workspace isolation, project scoping, diacritic-insensitive matching, weighted
// BM25 ranking (title > description > comment), and zero syntax errors on
// adversarial query tokens.
func TestTaskFTSIsolationBM25RankingAndAdversarialQueries(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "fts-rank", "flowsk.db")
	fx := setupFTSFixture(t, dbPath)

	taskRepo := fx.adapter.TaskRepository()
	searcher := taskRepo.(db.TaskFullTextSearcher)
	otherProjID := fx.projOtherID

	titleHit := task.Task{
		ID:          uuid.New(),
		WorkspaceID: fx.wsID,
		ProjectID:   fx.proj1ID,
		Key:         "FLOWSK-20",
		Title:       "Configure kaleidoscope pipeline",
		Description: "Standard setup notes",
		Status:      task.StatusReady,
		CreatedBy:   fx.actorID,
	}
	descHit := task.Task{
		ID:          uuid.New(),
		WorkspaceID: fx.wsID,
		ProjectID:   fx.proj1ID,
		Key:         "FLOWSK-21",
		Title:       "Standard setup task",
		Description: "Use kaleidoscope pattern here",
		Status:      task.StatusReady,
		CreatedBy:   fx.actorID,
	}
	commentHit := task.Task{
		ID:          uuid.New(),
		WorkspaceID: fx.wsID,
		ProjectID:   fx.proj1ID,
		Key:         "FLOWSK-22",
		Title:       "Unrelated summary",
		Description: "Unrelated details",
		Status:      task.StatusReady,
		CreatedBy:   fx.actorID,
	}
	proj2Hit := task.Task{
		ID:          uuid.New(),
		WorkspaceID: fx.wsID,
		ProjectID:   fx.proj2ID,
		Key:         "WEB-1",
		Title:       "Web kaleidoscope résumé",
		Description: "Testing diacritics and project filter",
		Status:      task.StatusReady,
		CreatedBy:   fx.actorID,
	}
	otherTenantHit := task.Task{
		ID:          uuid.New(),
		WorkspaceID: fx.wsOther,
		ProjectID:   otherProjID,
		Key:         "OTH-1",
		Title:       "Tenant B kaleidoscope secret",
		Description: "Must never leak across workspaces",
		Status:      task.StatusReady,
		CreatedBy:   fx.actorID,
	}

	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		for _, tk := range []task.Task{titleHit, descHit, commentHit, proj2Hit, otherTenantHit} {
			if err := tTx.Create(txCtx, tk); err != nil {
				return err
			}
		}
		return tTx.CreateComment(txCtx, task.TaskComment{
			ID:            uuid.New(),
			WorkspaceID:   fx.wsID,
			TaskID:        commentHit.ID,
			AuthorActorID: fx.actorID,
			AuthorKind:    authctx.ActorKindAgent,
			AuthorHandle:  "fts-agent",
			Kind:          task.CommentKindNote,
			Body:          "Mentioned kaleidoscope only inside comment",
		})
	}); err != nil {
		t.Fatalf("seed ranking tasks: %v", err)
	}

	// 1. Weighted BM25 order within proj1ID: title (10.0) > description (3.0) > comment (1.5).
	ranked, err := searcher.SearchTasksFullText(ctx, fx.wsID, &fx.proj1ID, []string{"kaleidoscope"}, 10)
	if err != nil {
		t.Fatalf("SearchTasksFullText(kaleidoscope): %v", err)
	}
	gotIDs := make([]uuid.UUID, len(ranked))
	for i, m := range ranked {
		gotIDs[i] = m.TaskID
		if m.Score <= 0 {
			t.Fatalf("expected positive relevance score, got %+v", m)
		}
		if i > 0 && ranked[i].Score > ranked[i-1].Score {
			t.Fatalf("expected descending relevance score order, got %+v", ranked)
		}
	}
	wantOrder := []uuid.UUID{titleHit.ID, descHit.ID, commentHit.ID}
	if !slices.Equal(gotIDs, wantOrder) {
		t.Fatalf("BM25 order = %v, want %v (scores: %+v)", gotIDs, wantOrder, ranked)
	}

	// 2. Workspace-wide search (projectID == nil) finds both proj1 and proj2, never wsOther.
	wsWide, err := searcher.SearchTasksFullText(ctx, fx.wsID, nil, []string{"kaleidoscope"}, 10)
	if err != nil || len(wsWide) != 4 {
		t.Fatalf("workspace-wide search = %+v (err=%v), want 4 hits in ws1", wsWide, err)
	}
	for _, m := range wsWide {
		if m.TaskID == otherTenantHit.ID {
			t.Fatalf("cross-tenant leak detected: %v", m)
		}
	}

	// 3. Diacritics normalization: searching "resume" matches "résumé".
	diacriticHits, err := searcher.SearchTasksFullText(ctx, fx.wsID, &fx.proj2ID, []string{"resume"}, 10)
	if err != nil || len(diacriticHits) != 1 || diacriticHits[0].TaskID != proj2Hit.ID {
		t.Fatalf("diacritic search = %+v (err=%v), want [%s]", diacriticHits, err, proj2Hit.ID)
	}

	// 4. Adversarial queries never produce SQLite FTS5 syntax errors.
	adversarialInputs := [][]string{
		{"FLOWSK-20"},
		{"FLOWSK-6"},
		{"NOT", "OR"},
		{"AND", "NEAR"},
		{`"unclosed`},
		{`a:b*c()`},
		{`"""`},
		{`title:kaleidoscope`},
		{`NOT OR`, `"unclosed`, `a:b*c()`, `"""`},
		{"", "   ", "---"},
	}
	for _, terms := range adversarialInputs {
		if _, advErr := searcher.SearchTasksFullText(ctx, fx.wsID, nil, terms, 10); advErr != nil {
			t.Fatalf("adversarial query %q caused FTS5 error: %v", terms, advErr)
		}
	}

	// 5. Validation & cancellation checks.
	if _, err := searcher.SearchTasksFullText(ctx, uuid.Nil, nil, []string{"test"}, 10); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for uuid.Nil workspaceID, got %v", err)
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := searcher.SearchTasksFullText(canceledCtx, fx.wsID, nil, []string{"test"}, 10); !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

// BenchmarkTaskFTSSearch seeds 1,000 tasks and 1,000 comments across multiple
// projects and measures SQLite FTS5 BM25 query latency (expecting sub-millisecond
// execution per search operation).
func BenchmarkTaskFTSSearch(b *testing.B) {
	ctx := context.Background()
	dbPath := filepath.Join(b.TempDir(), "fts-bench", "flowsk.db")
	fx := setupFTSFixture(b, dbPath)

	taskRepo := fx.adapter.TaskRepository()
	searcher := taskRepo.(db.TaskFullTextSearcher)

	proj3 := project.Project{
		ID:          uuid.New(),
		WorkspaceID: fx.wsID,
		Slug:        "fts-bench-api",
		KeyPrefix:   "API",
		Name:        "Bench API",
		Status:      project.StatusActive,
		CreatedBy:   fx.actorID,
	}
	proj4 := project.Project{
		ID:          uuid.New(),
		WorkspaceID: fx.wsID,
		Slug:        "fts-bench-cli",
		KeyPrefix:   "CLI",
		Name:        "Bench CLI",
		Status:      project.StatusActive,
		CreatedBy:   fx.actorID,
	}
	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		pTx := fx.adapter.ProjectRepository().WithScope(scope)
		if err := pTx.Create(txCtx, proj3); err != nil {
			return err
		}
		return pTx.Create(txCtx, proj4)
	}); err != nil {
		b.Fatalf("create bench projects: %v", err)
	}

	projects := []struct {
		id     uuid.UUID
		prefix string
	}{
		{id: fx.proj1ID, prefix: "FLOWSK"},
		{id: fx.proj2ID, prefix: "WEB"},
		{id: proj3.ID, prefix: "API"},
		{id: proj4.ID, prefix: "CLI"},
	}

	const totalTasks = 1000
	if err := fx.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		tTx := taskRepo.WithScope(scope)
		for i := range totalTasks {
			p := projects[i%len(projects)]
			seq := (i / len(projects)) + 1
			taskID := uuid.New()
			title := fmt.Sprintf("Subsystem task %d worker telemetry", i)
			desc := fmt.Sprintf("Background processing pipeline item %d with standard retries", i)
			tags := []string{"pipeline", "telemetry"}
			if i%25 == 0 {
				title = fmt.Sprintf("Optimize WAL checkpoint latency %d", i)
				desc = "Tune SQLite wal_autocheckpoint and reader pool concurrency"
				tags = []string{"sqlite", "wal"}
			}
			if err := tTx.Create(txCtx, task.Task{
				ID:          taskID,
				WorkspaceID: fx.wsID,
				ProjectID:   p.id,
				Key:         fmt.Sprintf("%s-%d", p.prefix, seq),
				Kind:        task.KindFeature,
				Title:       title,
				Description: desc,
				Status:      task.StatusReady,
				Priority:    task.PriorityMedium,
				Tags:        tags,
				CreatedBy:   fx.actorID,
			}); err != nil {
				return err
			}
			commentBody := fmt.Sprintf("Execution log entry %d completed cleanly", i)
			if i%20 == 0 {
				commentBody = "Verified checkpoint flush and zero SQLITE_BUSY contention"
			}
			if err := tTx.CreateComment(txCtx, task.TaskComment{
				ID:            uuid.New(),
				WorkspaceID:   fx.wsID,
				TaskID:        taskID,
				AuthorActorID: fx.actorID,
				AuthorKind:    authctx.ActorKindAgent,
				AuthorHandle:  "fts-agent",
				Kind:          task.CommentKindProgress,
				Body:          commentBody,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		b.Fatalf("seed 1000 tasks + 1000 comments: %v", err)
	}

	// Warm page cache and verify expected hits before timing.
	warm, err := searcher.SearchTasksFullText(ctx, fx.wsID, &fx.proj1ID, []string{"wal", "checkpoint"}, 25)
	if err != nil || len(warm) == 0 {
		b.Fatalf("warm SearchTasksFullText failed: %+v (err=%v)", warm, err)
	}

	b.ResetTimer()
	for b.Loop() {
		hits, searchErr := searcher.SearchTasksFullText(ctx, fx.wsID, &fx.proj1ID, []string{"wal", "checkpoint"}, 25)
		if searchErr != nil {
			b.Fatalf("SearchTasksFullText: %v", searchErr)
		}
		if len(hits) == 0 {
			b.Fatal("expected non-empty FTS hits")
		}
	}
}
