// File question_v2_test.go verifies SQLite persistence for Questions v2:
// structured answer modes/options, multi-task linking via question_tasks,
// FTS5 BM25 indexing (including option label search without JSON key leaks),
// soft-delete/restore, and VACUUM stability.
package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

func TestSQLiteQuestionV2ModesMultiTaskAndFTS5(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "questions_v2.db")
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
	t1ID := uuid.New()
	t2ID := uuid.New()
	t3ID := uuid.New()
	ctx = authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "test-agent",
	})

	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := adapter.WorkspaceRepository().WithScope(scope).Create(txCtx, workspace.Workspace{
			ID: wsID, Slug: "ws-q2", Name: "WS Q2",
		}); err != nil {
			return err
		}
		if err := adapter.ProjectRepository().WithScope(scope).Create(txCtx, project.Project{
			ID: projID, WorkspaceID: wsID, KeyPrefix: "Q2", Slug: "q2", Name: "Q2 Proj", Status: project.StatusActive,
		}); err != nil {
			return err
		}
		tRepo := adapter.TaskRepository().WithScope(scope)
		for i, tid := range []uuid.UUID{t1ID, t2ID, t3ID} {
			if err := tRepo.Create(txCtx, task.Task{
				ID: tid, WorkspaceID: wsID, ProjectID: projID,
				Key: "Q2-" + string(rune('1'+i)), Title: "Task " + string(rune('1'+i)), Status: task.StatusReady,
			}); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatalf("seed workspace/project/tasks: %v", err)
	}

	qRepo := adapter.QuestionRepository()
	qSvc := question.NewService(qRepo, adapter.TxManager())
	allowCustom := false
	created, err := qSvc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		TaskIDs:     []uuid.UUID{t1ID, t2ID},
		Title:       "Choose Morningstar equity volatility window",
		Context:     "Applies across screener endpoints.",
		AnswerMode:  question.AnswerModeSingleSelect,
		Options: []question.Option{
			{ID: "opt-m36", Label: "Monthly stdDev36Month", Description: "Matches legacy DX table", Recommended: true},
			{ID: "opt-d756", Label: "Daily stdDev756Day", Description: "Higher precision rolling window"},
		},
		AllowCustomAnswer: &allowCustom,
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	if created.AnswerMode != question.AnswerModeSingleSelect || len(created.TaskIDs) != 2 || created.AllowCustomAnswer {
		t.Fatalf("unexpected created question: %+v", created)
	}

	// Filtering by secondary linked task t2ID must find the shared question.
	byT2, err := qSvc.ListQuestions(ctx, question.ListQuestionsFilter{
		WorkspaceID: wsID,
		ProjectID:   projID,
		TaskID:      &t2ID,
	})
	if err != nil || len(byT2) != 1 || byT2[0].ID != created.ID {
		t.Fatalf("ListQuestions(TaskID=t2ID) = %+v (err=%v), want [%s]", byT2, err, created.ID)
	}

	// Multi-token non-contiguous search must hit via FTS5.
	hits, err := qSvc.ListQuestions(ctx, question.ListQuestionsFilter{
		WorkspaceID: wsID,
		ProjectID:   projID,
		SearchQuery: "morningstar window",
	})
	if err != nil || len(hits) != 1 || hits[0].ID != created.ID {
		t.Fatalf("ListQuestions(multi-token) = %+v (err=%v), want [%s]", hits, err, created.ID)
	}

	// Searching option label/description must match, while internal JSON key "recommended" must NOT match.
	optHits, err := qSvc.ListQuestions(ctx, question.ListQuestionsFilter{
		WorkspaceID: wsID,
		ProjectID:   projID,
		SearchQuery: "stdDev756Day precision",
	})
	if err != nil || len(optHits) != 1 || optHits[0].ID != created.ID {
		t.Fatalf("ListQuestions(option text) = %+v (err=%v), want [%s]", optHits, err, created.ID)
	}
	leakHits, err := qSvc.ListQuestions(ctx, question.ListQuestionsFilter{
		WorkspaceID: wsID,
		ProjectID:   projID,
		SearchQuery: "recommended",
	})
	if err != nil || len(leakHits) != 0 {
		t.Fatalf("expected 0 hits for internal JSON key 'recommended', got %+v (err=%v)", leakHits, err)
	}

	// VACUUM must preserve question_search_fts mappings.
	if _, err := adapter.SQLCBridge().WriteDBTX().ExecContext(ctx, "VACUUM"); err != nil {
		t.Fatalf("VACUUM: %v", err)
	}
	postVacHits, err := qRepo.(db.QuestionFullTextSearcher).SearchQuestionsFullText(ctx, wsID, &projID, []string{"volatility", "legacy"}, 10)
	if err != nil || len(postVacHits) != 1 || postVacHits[0].QuestionID != created.ID {
		t.Fatalf("post-VACUUM SearchQuestionsFullText = %+v (err=%v)", postVacHits, err)
	}

	// Answer via structured selection, verify selected_option_ids persisted, then reopen clears it.
	answered, err := qSvc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID:       wsID,
		QuestionID:        created.ID,
		SelectedOptionIDs: []string{"opt-m36"},
	})
	if err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	if answered.Answer != "Monthly stdDev36Month" || len(answered.SelectedOptionIDs) != 1 || answered.SelectedOptionIDs[0] != "opt-m36" {
		t.Fatalf("unexpected answered state: %+v", answered)
	}

	// Add t3ID and remove t1ID.
	relinked, err := qSvc.UpdateQuestion(ctx, question.UpdateQuestionInput{
		WorkspaceID:   wsID,
		QuestionID:    created.ID,
		AddTaskIDs:    []uuid.UUID{t3ID},
		RemoveTaskIDs: []uuid.UUID{t1ID},
	})
	if err != nil {
		t.Fatalf("UpdateQuestion relink: %v", err)
	}
	if len(relinked.TaskIDs) != 2 || relinked.TaskIDs[0] != t2ID || relinked.TaskIDs[1] != t3ID {
		t.Fatalf("unexpected relinked TaskIDs: %+v", relinked.TaskIDs)
	}

	reopened, err := qSvc.ReopenQuestion(ctx, question.ReopenQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
	})
	if err != nil {
		t.Fatalf("ReopenQuestion: %v", err)
	}
	if len(reopened.SelectedOptionIDs) != 0 || reopened.Answer != "" {
		t.Fatalf("expected reopen to clear selectedOptionIDs and answer, got %+v", reopened)
	}

	// Soft-delete removes question from FTS5 index; restoring re-indexes it.
	if err := qSvc.DeleteQuestion(ctx, wsID, created.ID); err != nil {
		t.Fatalf("DeleteQuestion: %v", err)
	}
	afterDel, err := qRepo.(db.QuestionFullTextSearcher).SearchQuestionsFullText(ctx, wsID, &projID, []string{"volatility"}, 10)
	if err != nil || len(afterDel) != 0 {
		t.Fatalf("expected 0 FTS hits after soft-delete, got %+v (err=%v)", afterDel, err)
	}
	if _, err := adapter.SQLCBridge().WriteDBTX().ExecContext(ctx, `UPDATE questions SET deleted_at = NULL, updated_at = ? WHERE id = ?`,
		db.FormatSQLiteTime(time.Now().UTC()), created.ID.String()); err != nil {
		t.Fatalf("restore question: %v", err)
	}
	afterRestore, err := qRepo.(db.QuestionFullTextSearcher).SearchQuestionsFullText(ctx, wsID, &projID, []string{"volatility"}, 10)
	if err != nil || len(afterRestore) != 1 || afterRestore[0].QuestionID != created.ID {
		t.Fatalf("expected restored question in FTS5, got %+v (err=%v)", afterRestore, err)
	}
}

func TestSQLiteQuestionSubmittedMigrationAndLifecycle(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "questions_submitted.db")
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
	t1ID := uuid.New()
	qExistingID := uuid.New()
	nowStr := db.FormatSQLiteTime(time.Now().UTC())
	ctx = authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "test-agent",
	})

	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := adapter.WorkspaceRepository().WithScope(scope).Create(txCtx, workspace.Workspace{
			ID: wsID, Slug: "ws-sub", Name: "WS Sub",
		}); err != nil {
			return err
		}
		if err := adapter.ProjectRepository().WithScope(scope).Create(txCtx, project.Project{
			ID: projID, WorkspaceID: wsID, KeyPrefix: "SUB", Slug: "sub", Name: "Sub Proj", Status: project.StatusActive,
		}); err != nil {
			return err
		}
		return adapter.TaskRepository().WithScope(scope).Create(txCtx, task.Task{
			ID: t1ID, WorkspaceID: wsID, ProjectID: projID, Key: "SUB-1", Title: "Task 1", Status: task.StatusReady,
		})
	}); err != nil {
		t.Fatalf("seed workspace/project/task: %v", err)
	}

	// Step back across 20261223100000, 20261222100000, 20261221160000, and 20261221100000
	// so we can verify migrating existing rows + child tables.
	for _, label := range []string{"20261224100000", "20261223100000", "20261222100000", "20261221160000", "20261221100000"} {
		if ver, err := adapter.Migrations().Down(ctx); err != nil {
			t.Fatalf("initial Down(%s): %v (ver=%d)", label, err, ver)
		}
	}

	// Insert a question directly under the pre-20261221100000 schema plus a question_tasks link.
	writeDB := adapter.SQLCBridge().WriteDBTX()
	if _, err := writeDB.ExecContext(ctx, `
		INSERT INTO questions (
			id, workspace_id, project_id, task_id, sequence_number, identifier,
			title, context, status, priority_rank, answer, created_at, updated_at,
			answer_mode, options_json, allow_custom_answer, selected_option_ids_json
		) VALUES (?, ?, ?, ?, 1, 'SUB-Q1', 'Confirm billing cutoff', 'External ClickUp topic', 'open', 2, '', ?, ?, 'text', '[]', 1, '[]')
	`, qExistingID.String(), wsID.String(), projID.String(), t1ID.String(), nowStr, nowStr); err != nil {
		t.Fatalf("seed pre-migration question: %v", err)
	}
	if _, err := writeDB.ExecContext(ctx, `
		INSERT INTO question_tasks (workspace_id, question_id, task_id, created_at)
		VALUES (?, ?, ?, ?)
	`, wsID.String(), qExistingID.String(), t1ID.String(), nowStr); err != nil {
		t.Fatalf("seed pre-migration question_tasks: %v", err)
	}

	// Apply 20261221100000 Up over existing rows.
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("re-apply Migrations().Up: %v", err)
	}

	checkFKs := func(stage string) {
		t.Helper()
		rows, err := writeDB.QueryContext(ctx, `PRAGMA foreign_key_check`)
		if err != nil {
			t.Fatalf("%s PRAGMA foreign_key_check: %v", stage, err)
		}
		defer func() { _ = rows.Close() }()
		if rows.Next() {
			t.Fatalf("%s reported foreign key violations after migration", stage)
		}
	}
	checkFKs("after Up")

	qRepo := adapter.QuestionRepository()
	qSvc := question.NewService(qRepo, adapter.TxManager())

	// Existing row, question_tasks link, and FTS5 entry must survive the table rebuild.
	got, err := qSvc.GetQuestion(ctx, wsID, qExistingID)
	if err != nil {
		t.Fatalf("GetQuestion after Up: %v", err)
	}
	if got.Identifier != "SUB-Q1" || len(got.TaskIDs) != 1 || got.TaskIDs[0] != t1ID {
		t.Fatalf("existing question/task link lost after Up: %+v", got)
	}
	ftsHits, err := qRepo.(db.QuestionFullTextSearcher).SearchQuestionsFullText(ctx, wsID, &projID, []string{"billing", "cutoff"}, 10)
	if err != nil || len(ftsHits) != 1 || ftsHits[0].QuestionID != qExistingID {
		t.Fatalf("FTS5 index lost after Up: %+v (err=%v)", ftsHits, err)
	}

	// Submit -> filter by submitted -> search by submitted_note -> Answer -> Reopen clears fields.
	sub, err := qSvc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  qExistingID,
		Note:        "Asked in ClickUp #CU-42",
	})
	if err != nil {
		t.Fatalf("SubmitQuestion: %v", err)
	}
	if sub.Status != question.StatusSubmitted || sub.SubmittedAt == nil || sub.SubmittedNote != "Asked in ClickUp #CU-42" {
		t.Fatalf("unexpected submitted question: %+v", sub)
	}
	statusSub := question.StatusSubmitted
	subList, err := qSvc.ListQuestions(ctx, question.ListQuestionsFilter{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Status:      &statusSub,
	})
	if err != nil || len(subList) != 1 || subList[0].ID != qExistingID {
		t.Fatalf("ListQuestions(StatusSubmitted) = %+v (err=%v)", subList, err)
	}

	ans, err := qSvc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  qExistingID,
		Answer:      "End of calendar month UTC.",
	})
	if err != nil || ans.Status != question.StatusAnswered {
		t.Fatalf("AnswerQuestion from submitted: %+v (err=%v)", ans, err)
	}

	reopened, err := qSvc.ReopenQuestion(ctx, question.ReopenQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  qExistingID,
	})
	if err != nil {
		t.Fatalf("ReopenQuestion: %v", err)
	}
	if reopened.Status != question.StatusOpen || reopened.SubmittedAt != nil || reopened.SubmittedNote != "" || reopened.Answer != "" {
		t.Fatalf("expected reopen to clear submitted and answer metadata, got %+v", reopened)
	}

	// Re-submit, run Down, verify status mapped back to 'open' cleanly, then re-run Up.
	if _, err := qSvc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  qExistingID,
		Note:        "Re-posted before Down",
	}); err != nil {
		t.Fatalf("re-SubmitQuestion: %v", err)
	}
	for _, label := range []string{"20261224100000", "20261223100000", "20261222100000", "20261221160000", "20261221100000"} {
		if _, err := adapter.Migrations().Down(ctx); err != nil {
			t.Fatalf("round-trip Down(%s): %v", label, err)
		}
	}
	checkFKs("after Down")
	var statusAfterDown string
	if err := writeDB.QueryRowContext(ctx, `SELECT status FROM questions WHERE id = ?`, qExistingID.String()).Scan(&statusAfterDown); err != nil {
		t.Fatalf("scan status after Down: %v", err)
	}
	if statusAfterDown != "open" {
		t.Fatalf("expected Down to map submitted -> open, got %q", statusAfterDown)
	}
	var linkCount int
	if err := writeDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM question_tasks WHERE question_id = ?`, qExistingID.String()).Scan(&linkCount); err != nil || linkCount != 1 {
		t.Fatalf("expected question_tasks link preserved after Down, got count=%d err=%v", linkCount, err)
	}
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("round-trip Up(20261221100000): %v", err)
	}
	checkFKs("after round-trip Up")
}

func TestSQLiteClickUpMultiConnectionAndQuestionThreadsMigration(t *testing.T) {
	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "clickup_threads.db")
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
		Kind:        authctx.ActorKindHuman,
		Handle:      "owner",
	})
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := adapter.WorkspaceRepository().WithScope(scope).Create(txCtx, workspace.Workspace{
			ID: wsID, Slug: "ws-cu", Name: "WS CU",
		}); err != nil {
			return err
		}
		return adapter.ProjectRepository().WithScope(scope).Create(txCtx, project.Project{
			ID: projID, WorkspaceID: wsID, KeyPrefix: "CU", Slug: "cu", Name: "CU Proj", Status: project.StatusActive,
		})
	}); err != nil {
		t.Fatalf("seed workspace/project: %v", err)
	}

	writeDB := adapter.SQLCBridge().WriteDBTX()
	nowStr := db.FormatSQLiteTime(time.Now().UTC())
	conn1 := uuid.NewString()
	conn2 := uuid.NewString()
	// Two active ClickUp connections in the SAME workspace must succeed after 20261221160000.
	for i, cid := range []string{conn1, conn2} {
		name := "Client A"
		if i == 1 {
			name = "Client B"
		}
		if _, err := writeDB.ExecContext(ctx, `
			INSERT INTO tracker_connections (
				id, workspace_id, provider, display_name, api_token, api_base_url,
				enabled, poll_interval_seconds, created_at, updated_at
			) VALUES (?, ?, 'clickup', ?, ?, 'https://api.clickup.com/api/v2', 1, 0, ?, ?)
		`, cid, wsID.String(), name, "pk_test_"+cid[:8], nowStr, nowStr); err != nil {
			t.Fatalf("insert tracker connection %d: %v", i, err)
		}
	}

	qSvc := question.NewService(adapter.QuestionRepository(), adapter.TxManager())
	created, err := qSvc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Title:       "Which SLA tier applies to EU?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	linkedAt := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	linked, err := qSvc.LinkExternalComment(ctx, question.LinkExternalCommentInput{
		WorkspaceID:        wsID,
		QuestionID:         created.ID,
		Provider:           "clickup",
		ExternalTaskID:     "869eu1",
		ExternalCommentID:  "cu-comment-10",
		ExternalCommentURL: "https://app.clickup.com/t/869eu1",
		SubmittedAt:        linkedAt,
	})
	if err != nil {
		t.Fatalf("LinkExternalComment: %v", err)
	}
	if linked.Status != question.StatusSubmitted || linked.ExternalCommentID != "cu-comment-10" || linked.ExternalProvider != "clickup" {
		t.Fatalf("unexpected linked question: %+v", linked)
	}

	replyTime := linkedAt.Add(15 * time.Minute)
	synced, newCnt, err := qSvc.SyncExternalReplies(ctx, question.SyncExternalRepliesInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Replies: []question.ExternalReply{
			{ID: "rep-1", AuthorID: "202", AuthorName: "EU Lead", Body: "Gold tier (99.9%)", CreatedAt: replyTime},
		},
		SyncedAt: replyTime.Add(time.Minute),
	})
	if err != nil || newCnt != 1 || len(synced.ExternalReplies) != 1 || synced.ExternalReplies[0].Body != "Gold tier (99.9%)" {
		t.Fatalf("SyncExternalReplies unexpected: newCnt=%d err=%v q=%+v", newCnt, err, synced)
	}

	listed, err := qSvc.ListQuestionsWithExternalComment(ctx, wsID, &projID, "clickup")
	if err != nil || len(listed) != 1 || listed[0].ID != created.ID || len(listed[0].ExternalReplies) != 1 {
		t.Fatalf("ListQuestionsWithExternalComment unexpected: %+v (err=%v)", listed, err)
	}

	// Soft-delete conn2 so unique index restoration in Down succeeds cleanly, then verify Down -> Up.
	if _, err := writeDB.ExecContext(ctx, `UPDATE tracker_connections SET deleted_at = ? WHERE id = ?`, nowStr, conn2); err != nil {
		t.Fatalf("soft-delete conn2: %v", err)
	}
	for verDown := int64(20261224100000); verDown >= 20261221160000; {
		var dErr error
		verDown, dErr = adapter.Migrations().Down(ctx)
		if dErr != nil {
			t.Fatalf("Down to < 20261221160000: %v", dErr)
		}
	}
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("re-Up(20261221160000): %v", err)
	}
}
