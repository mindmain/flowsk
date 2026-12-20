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
