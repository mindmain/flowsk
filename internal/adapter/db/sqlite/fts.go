// File fts.go implements SQLite FTS5 full-text search and weighted BM25 ranking
// for `TaskRepository` across task identifiers, external IDs, titles, envelope-unwrapped
// descriptions, acceptance criteria, tags, and active comments.
package sqlite

import (
	"context"
	"database/sql"
	"fmt"
	"strings"
	"unicode"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/domain/errs"
)

const defaultFTSSearchLimit = 100

// Compile-time checks ensuring repositories satisfy native full-text searcher interfaces.
var (
	_ db.TaskFullTextSearcher     = (*TaskRepository)(nil)
	_ db.QuestionFullTextSearcher = (*QuestionRepository)(nil)
)

// ftsQueryExecutor abstracts `*sql.DB` and `*sql.Tx` for executing FTS5 queries.
type ftsQueryExecutor interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// BuildFTS5MatchQuery converts arbitrary caller-supplied search terms into a
// syntax-safe SQLite FTS5 MATCH expression with conjunctive (AND) semantics.
//
// Rules:
//   - Embedded double quotes are escaped (`"` -> `""`) and every valid token or
//     phrase is wrapped in double quotes so FTS5 operators (`NOT`, `OR`, `AND`,
//     `NEAR`, `:`, `*`, `(`, `)`) are never interpreted as query syntax.
//   - Single alphanumeric tokens without spaces or wildcards receive a trailing
//     `*` suffix for prefix matching (for example, `"wal"*`).
//   - Multi-word phrases and tokens containing punctuation/separators remain
//     exact quoted expressions (for example, `"wal mode"` or `"FLOWSK-6"`).
//   - Empty or punctuation-only tokens (containing no letters or digits) are
//     discarded; returns `""` when no valid tokens remain.
func BuildFTS5MatchQuery(terms []string) string {
	if len(terms) == 0 {
		return ""
	}
	parts := make([]string, 0, len(terms))
	for _, raw := range terms {
		cleaned := strings.ReplaceAll(raw, "\x00", "")
		trimmed := strings.TrimSpace(cleaned)
		if trimmed == "" {
			continue
		}
		hasAlnum := false
		isSingleAlnum := true
		for _, r := range trimmed {
			if unicode.IsLetter(r) || unicode.IsDigit(r) {
				hasAlnum = true
			} else {
				isSingleAlnum = false
			}
		}
		if !hasAlnum {
			continue
		}
		escaped := strings.ReplaceAll(trimmed, `"`, `""`)
		if isSingleAlnum {
			parts = append(parts, `"`+escaped+`"*`)
		} else {
			parts = append(parts, `"`+escaped+`"`)
		}
	}
	return strings.Join(parts, " ")
}

// resolveFTSExecutor returns either the active transaction `*sql.Tx` (when scoped)
// or the concurrent SQLite reader `*sql.DB` pool (when unscoped).
func (r *TaskRepository) resolveFTSExecutor(op string) (ftsQueryExecutor, error) {
	if r == nil {
		return nil, errs.New(errs.ErrPreconditionFailed, op, "sqlite task repository is nil")
	}
	if r.scoped {
		if r.scope == nil {
			return nil, errs.Validation(op, "transaction scope is required", errs.FieldViolation{
				Field:       "scope",
				Description: "tx.Scope must not be nil when running scoped FTS5 search",
			})
		}
		rawHandle := r.scope.TxHandle()
		if rawHandle == nil {
			return nil, errs.New(errs.ErrPreconditionFailed, op, "transaction scope carries a nil dialect handle")
		}
		var sqlTx *sql.Tx
		switch h := rawHandle.(type) {
		case TxHandle:
			sqlTx = h.SQLTx
		case *TxHandle:
			if h != nil {
				sqlTx = h.SQLTx
			}
		default:
			return nil, errs.New(
				errs.ErrPreconditionFailed,
				op,
				fmt.Sprintf("incompatible transaction dialect %q for %q FTS5 search", rawHandle.TxDialect(), db.DialectSQLite),
			)
		}
		if sqlTx == nil {
			return nil, errs.New(errs.ErrPreconditionFailed, op, "sqlite transaction handle holds a nil *sql.Tx")
		}
		return sqlTx, nil
	}
	if r.adapter == nil || r.adapter.readDB == nil {
		return nil, errs.New(errs.ErrPreconditionFailed, op, "sqlite reader pool is not initialized")
	}
	return r.adapter.readDB, nil
}

// SearchTasksFullText searches active tasks inside workspaceID (and optionally
// projectID when non-nil and non-Nil) using SQLite FTS5 weighted BM25 ranking
// across identifier (6.0), external_id (5.0), title (10.0), description (3.0),
// acceptance_criteria (2.0), tags (4.0), and active comments (1.5).
// Returned matches are ordered from highest positive Score to lowest.
func (r *TaskRepository) SearchTasksFullText(
	ctx context.Context,
	workspaceID uuid.UUID,
	projectID *uuid.UUID,
	terms []string,
	limit int,
) ([]db.TaskSearchMatch, error) {
	const op = "sqlite.TaskRepository.SearchTasksFullText"
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if workspaceID == uuid.Nil {
		return nil, errs.Validation(op, "workspace_id is required", errs.FieldViolation{
			Field:       "workspace_id",
			Description: "workspaceID must not be uuid.Nil",
		})
	}
	matchExpr := BuildFTS5MatchQuery(terms)
	if matchExpr == "" {
		return nil, nil
	}
	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = defaultFTSSearchLimit
	}

	exec, err := r.resolveFTSExecutor(op)
	if err != nil {
		return nil, err
	}

	wsStr := workspaceID.String()
	var (
		query string
		args  []any
	)
	if projectID != nil && *projectID != uuid.Nil {
		query = `
SELECT
    task_search_fts.task_id,
    bm25(task_search_fts, 0.0, 0.0, 0.0, 6.0, 5.0, 10.0, 3.0, 2.0, 4.0, 1.5) AS bm25_score
FROM task_search_fts
JOIN tasks t ON t.id = task_search_fts.task_id
WHERE task_search_fts.workspace_id = ?
  AND t.workspace_id = ?
  AND t.deleted_at IS NULL
  AND task_search_fts.project_id = ?
  AND task_search_fts MATCH ?
ORDER BY bm25_score ASC, task_search_fts.task_id ASC
LIMIT ?`
		args = []any{wsStr, wsStr, projectID.String(), matchExpr, effectiveLimit}
	} else {
		query = `
SELECT
    task_search_fts.task_id,
    bm25(task_search_fts, 0.0, 0.0, 0.0, 6.0, 5.0, 10.0, 3.0, 2.0, 4.0, 1.5) AS bm25_score
FROM task_search_fts
JOIN tasks t ON t.id = task_search_fts.task_id
WHERE task_search_fts.workspace_id = ?
  AND t.workspace_id = ?
  AND t.deleted_at IS NULL
  AND task_search_fts MATCH ?
ORDER BY bm25_score ASC, task_search_fts.task_id ASC
LIMIT ?`
		args = []any{wsStr, wsStr, matchExpr, effectiveLimit}
	}

	rows, err := exec.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	defer func() { _ = rows.Close() }()

	matches := make([]db.TaskSearchMatch, 0)
	for rows.Next() {
		var (
			taskIDStr string
			bm25Score float64
		)
		if scanErr := rows.Scan(&taskIDStr, &bm25Score); scanErr != nil {
			return nil, db.MapSQLDriverError(op, scanErr)
		}
		taskID, parseErr := uuid.Parse(taskIDStr)
		if parseErr != nil {
			return nil, fmt.Errorf("%s: parse matched task_id %q: %w", op, taskIDStr, parseErr)
		}
		score := -bm25Score
		if score == 0 {
			score = 0
		}
		matches = append(matches, db.TaskSearchMatch{
			TaskID: taskID,
			Score:  score,
		})
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, db.MapSQLDriverError(op, rowsErr)
	}
	return matches, nil
}

func (r *QuestionRepository) resolveFTSExecutor(op string) (ftsQueryExecutor, error) {
	if r == nil {
		return nil, errs.New(errs.ErrPreconditionFailed, op, "sqlite question repository is nil")
	}
	if r.scoped {
		if r.scope == nil {
			return nil, errs.Validation(op, "transaction scope is required", errs.FieldViolation{
				Field:       "scope",
				Description: "tx.Scope must not be nil when running scoped FTS5 search",
			})
		}
		rawHandle := r.scope.TxHandle()
		if rawHandle == nil {
			return nil, errs.New(errs.ErrPreconditionFailed, op, "transaction scope carries a nil dialect handle")
		}
		var sqlTx *sql.Tx
		switch h := rawHandle.(type) {
		case TxHandle:
			sqlTx = h.SQLTx
		case *TxHandle:
			if h != nil {
				sqlTx = h.SQLTx
			}
		default:
			return nil, errs.New(
				errs.ErrPreconditionFailed,
				op,
				fmt.Sprintf("incompatible transaction dialect %q for %q FTS5 search", rawHandle.TxDialect(), db.DialectSQLite),
			)
		}
		if sqlTx == nil {
			return nil, errs.New(errs.ErrPreconditionFailed, op, "sqlite transaction handle holds a nil *sql.Tx")
		}
		return sqlTx, nil
	}
	if r.adapter == nil || r.adapter.readDB == nil {
		return nil, errs.New(errs.ErrPreconditionFailed, op, "sqlite reader pool is not initialized")
	}
	return r.adapter.readDB, nil
}

// SearchQuestionsFullText searches active questions inside workspaceID (and optionally
// projectID) using SQLite FTS5 weighted BM25 ranking across identifier (6.0),
// title (10.0), context (3.0), options_text (4.0), and answer (3.0).
func (r *QuestionRepository) SearchQuestionsFullText(
	ctx context.Context,
	workspaceID uuid.UUID,
	projectID *uuid.UUID,
	terms []string,
	limit int,
) ([]db.QuestionSearchMatch, error) {
	const op = "sqlite.QuestionRepository.SearchQuestionsFullText"
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	if workspaceID == uuid.Nil {
		return nil, errs.Validation(op, "workspace_id is required", errs.FieldViolation{
			Field:       "workspace_id",
			Description: "workspaceID must not be uuid.Nil",
		})
	}
	matchExpr := BuildFTS5MatchQuery(terms)
	if matchExpr == "" {
		return nil, nil
	}
	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = defaultFTSSearchLimit
	}
	exec, err := r.resolveFTSExecutor(op)
	if err != nil {
		return nil, err
	}

	wsStr := workspaceID.String()
	var (
		query string
		args  []any
	)
	if projectID != nil && *projectID != uuid.Nil {
		query = `
SELECT
    question_search_fts.question_id,
    bm25(question_search_fts, 0.0, 0.0, 0.0, 6.0, 10.0, 3.0, 4.0, 3.0) AS bm25_score
FROM question_search_fts
JOIN questions q ON q.id = question_search_fts.question_id
WHERE question_search_fts.workspace_id = ?
  AND q.workspace_id = ?
  AND q.deleted_at IS NULL
  AND question_search_fts.project_id = ?
  AND question_search_fts MATCH ?
ORDER BY bm25_score ASC, question_search_fts.question_id ASC
LIMIT ?`
		args = []any{wsStr, wsStr, projectID.String(), matchExpr, effectiveLimit}
	} else {
		query = `
SELECT
    question_search_fts.question_id,
    bm25(question_search_fts, 0.0, 0.0, 0.0, 6.0, 10.0, 3.0, 4.0, 3.0) AS bm25_score
FROM question_search_fts
JOIN questions q ON q.id = question_search_fts.question_id
WHERE question_search_fts.workspace_id = ?
  AND q.workspace_id = ?
  AND q.deleted_at IS NULL
  AND question_search_fts MATCH ?
ORDER BY bm25_score ASC, question_search_fts.question_id ASC
LIMIT ?`
		args = []any{wsStr, wsStr, matchExpr, effectiveLimit}
	}

	rows, err := exec.QueryContext(ctx, query, args...)
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	defer func() { _ = rows.Close() }()

	matches := make([]db.QuestionSearchMatch, 0)
	for rows.Next() {
		var (
			qIDStr    string
			bm25Score float64
		)
		if scanErr := rows.Scan(&qIDStr, &bm25Score); scanErr != nil {
			return nil, db.MapSQLDriverError(op, scanErr)
		}
		qID, parseErr := uuid.Parse(qIDStr)
		if parseErr != nil {
			return nil, fmt.Errorf("%s: parse matched question_id %q: %w", op, qIDStr, parseErr)
		}
		score := -bm25Score
		if score == 0 {
			score = 0
		}
		matches = append(matches, db.QuestionSearchMatch{
			QuestionID: qID,
			Score:      score,
		})
	}
	if rowsErr := rows.Err(); rowsErr != nil {
		return nil, db.MapSQLDriverError(op, rowsErr)
	}
	return matches, nil
}
