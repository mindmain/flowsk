// File sync_repo.go implements `domainsync.Repository` over SQLite (`modernc.org/sqlite`),
// providing consistent snapshot export across all 12 operational tables, SQL entity
// counts, and FK-ordered atomic full-mirror replacement inside `tx.Scope`.
package sqlite

import (
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// SyncRepository implements `domainsync.Repository` over a SQLite `Adapter`.
type SyncRepository struct {
	adapter *Adapter
}

// Compile-time check ensuring *SyncRepository satisfies domainsync.Repository.
var _ domainsync.Repository = (*SyncRepository)(nil)

// NewSyncRepository constructs a SQLite `SyncRepository` bound to adapter.
func NewSyncRepository(adapter *Adapter) *SyncRepository {
	return &SyncRepository{adapter: adapter}
}

type sqliteQueryRunner interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// GetInstanceInfo ensures the permanent `instance_id` exists and returns instance
// metadata alongside row counts across the 12 mirrored SQLite tables.
func (r *SyncRepository) GetInstanceInfo(ctx context.Context, workspaceSlug string) (domainsync.InstanceInfo, error) {
	const op = "sqlite.SyncRepository.GetInstanceInfo"
	if err := ctx.Err(); err != nil {
		return domainsync.InstanceInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	if r == nil || r.adapter == nil {
		return domainsync.InstanceInfo{}, errs.New(errs.ErrPreconditionFailed, op, "sqlite adapter is not initialized")
	}

	meta, err := r.adapter.InstanceRepository().EnsureInstanceID(ctx)
	if err != nil {
		return domainsync.InstanceInfo{}, err
	}

	var (
		scopedWSID *uuid.UUID
		counts     domainsync.EntityCounts
	)
	if err := r.withReadRunner(ctx, op, func(runner sqliteQueryRunner) error {
		var rErr error
		scopedWSID, rErr = resolveSQLiteWorkspaceIDBySlug(ctx, op, runner, workspaceSlug)
		if rErr != nil {
			return rErr
		}
		counts, rErr = querySQLiteEntityCounts(ctx, op, runner, scopedWSID)
		return rErr
	}); err != nil {
		return domainsync.InstanceInfo{}, err
	}

	return domainsync.InstanceInfo{
		InstanceID:               meta.InstanceID,
		LastSyncedFromInstanceID: meta.LastSyncedFromInstanceID,
		LastSyncedAt:             meta.LastSyncedAt,
		CreatedAt:                meta.CreatedAt,
		UpdatedAt:                meta.UpdatedAt,
		ScopedWorkspaceID:        scopedWSID,
		Counts:                   counts,
	}, nil
}

// ExportSnapshot exports all 12 mirrored SQLite tables (optionally restricted to
// workspaceSlug) inside a consistent snapshot read transaction.
func (r *SyncRepository) ExportSnapshot(ctx context.Context, workspaceSlug string) (domainsync.InstanceSnapshot, error) {
	const op = "sqlite.SyncRepository.ExportSnapshot"
	if err := ctx.Err(); err != nil {
		return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: %w", op, err)
	}
	if r == nil || r.adapter == nil {
		return domainsync.InstanceSnapshot{}, errs.New(errs.ErrPreconditionFailed, op, "sqlite adapter is not initialized")
	}

	meta, err := r.adapter.InstanceRepository().EnsureInstanceID(ctx)
	if err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	var snap domainsync.InstanceSnapshot
	if err := r.withReadRunner(ctx, op, func(runner sqliteQueryRunner) error {
		var eErr error
		snap, eErr = exportSQLiteSnapshot(ctx, op, runner, meta.InstanceID, workspaceSlug)
		return eErr
	}); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}
	return snap, nil
}

// ImportSnapshot atomically mirrors source's 12 relational tables onto SQLite
// inside scope, preserves target's permanent instance_id, updates peer sync
// metadata, and records one local audit log entry when target holds at least one workspace.
func (r *SyncRepository) ImportSnapshot(
	ctx context.Context,
	scope tx.Scope,
	source domainsync.InstanceSnapshot,
	opts domainsync.ImportOptions,
) (domainsync.RepoImportOutcome, error) {
	const op = "sqlite.SyncRepository.ImportSnapshot"
	if err := ctx.Err(); err != nil {
		return domainsync.RepoImportOutcome{}, fmt.Errorf("%s: %w", op, err)
	}
	if r == nil || r.adapter == nil {
		return domainsync.RepoImportOutcome{}, errs.New(errs.ErrPreconditionFailed, op, "sqlite adapter is not initialized")
	}

	sqlTx, err := extractSQLiteTx(op, scope)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	targetInstanceID, err := ensureSQLiteInstanceMetadataInTx(ctx, op, sqlTx)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}
	if source.InstanceID == uuid.Nil || source.InstanceID == targetInstanceID {
		return domainsync.RepoImportOutcome{}, errs.Validation(op, "cannot sync an instance with itself", errs.FieldViolation{
			Field:       "snapshot.instance_id",
			Description: "source instance_id must differ from target instance_id",
		})
	}

	slug := strings.TrimSpace(opts.WorkspaceSlug)
	targetScopeWSIDs, err := resolveSQLiteTargetScopeWorkspaces(ctx, op, sqlTx, source, slug)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	beforeSnap, err := exportSQLiteSnapshotByWorkspaceIDs(ctx, op, sqlTx, targetInstanceID, slug, targetScopeWSIDs)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	scopeSet := make(map[uuid.UUID]struct{}, len(targetScopeWSIDs)+len(source.Workspaces))
	for _, id := range targetScopeWSIDs {
		scopeSet[id] = struct{}{}
	}
	for _, ws := range source.Workspaces {
		scopeSet[ws.ID] = struct{}{}
	}
	allScopeWSIDs := sortedUUIDSlice(scopeSet)

	if err := guardOutOfScopeSQLiteActors(ctx, op, sqlTx, slug, targetScopeWSIDs, source.Actors); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	keptWSIDs, keptActorIDs, keptProjectIDs, err := computeSQLiteKeptIDs(ctx, op, sqlTx, targetScopeWSIDs, source)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	if err := deleteSQLiteScopeData(ctx, op, sqlTx, slug == "", targetScopeWSIDs, keptWSIDs, keptActorIDs, keptProjectIDs); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	if err := insertSQLiteSnapshotData(ctx, op, sqlTx, source); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := r.adapter.InstanceRepository().RecordSyncMetadata(ctx, scope, source.InstanceID, now); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	if err := recordSQLiteSyncAudit(ctx, op, scope, sqlTx, source, opts); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	afterScopeWSIDs := make([]uuid.UUID, 0, len(source.Workspaces))
	for _, ws := range source.Workspaces {
		afterScopeWSIDs = append(afterScopeWSIDs, ws.ID)
	}
	afterSnap, err := exportSQLiteSnapshotByWorkspaceIDs(ctx, op, sqlTx, targetInstanceID, slug, afterScopeWSIDs)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	return domainsync.RepoImportOutcome{
		TargetInstanceID:  targetInstanceID,
		TargetBefore:      beforeSnap,
		TargetAfter:       afterSnap,
		ScopeWorkspaceIDs: allScopeWSIDs,
	}, nil
}

func (r *SyncRepository) withReadRunner(ctx context.Context, op string, fn func(sqliteQueryRunner) error) error {
	if r.adapter.inMemory {
		release, err := r.adapter.acquireWriteSlot(ctx, op)
		if err != nil {
			return err
		}
		defer release()
		return fn(r.adapter.writeDB)
	}

	readTx, err := r.adapter.readDB.BeginTx(ctx, &sql.TxOptions{ReadOnly: true})
	if err != nil {
		return fmt.Errorf("%s: begin read tx: %w", op, err)
	}
	defer func() { _ = readTx.Rollback() }()
	return fn(readTx)
}

func extractSQLiteTx(op string, scope tx.Scope) (*sql.Tx, error) {
	if scope == nil {
		return nil, errs.Validation(op, "transaction scope is required", errs.FieldViolation{
			Field:       "scope",
			Description: "tx.Scope must not be nil",
		})
	}
	raw := scope.TxHandle()
	if raw == nil {
		return nil, errs.New(errs.ErrPreconditionFailed, op, "transaction scope carries nil handle")
	}
	switch h := raw.(type) {
	case TxHandle:
		if h.SQLTx != nil {
			return h.SQLTx, nil
		}
	case *TxHandle:
		if h != nil && h.SQLTx != nil {
			return h.SQLTx, nil
		}
	default:
		return nil, errs.New(errs.ErrPreconditionFailed, op, fmt.Sprintf("incompatible transaction dialect %q for sqlite sync", raw.TxDialect()))
	}
	return nil, errs.New(errs.ErrPreconditionFailed, op, "sqlite transaction handle has nil *sql.Tx")
}

func ensureSQLiteInstanceMetadataInTx(ctx context.Context, op string, sqlTx *sql.Tx) (uuid.UUID, error) {
	candidateID, vErr := uuid.NewV7()
	if vErr != nil || candidateID == uuid.Nil {
		candidateID = uuid.New()
	}
	nowStr := db.FormatSQLiteTime(time.Now().UTC())
	if _, err := sqlTx.ExecContext(
		ctx,
		`INSERT INTO instance_metadata (singleton_key, instance_id, created_at, updated_at) VALUES (1, ?, ?, ?) ON CONFLICT (singleton_key) DO NOTHING`,
		candidateID.String(), nowStr, nowStr,
	); err != nil {
		return uuid.Nil, db.MapSQLDriverError(op, err)
	}
	var rawID string
	if err := sqlTx.QueryRowContext(ctx, `SELECT instance_id FROM instance_metadata WHERE singleton_key = 1`).Scan(&rawID); err != nil {
		return uuid.Nil, db.MapSQLDriverError(op, err)
	}
	parsed, err := uuid.Parse(strings.TrimSpace(rawID))
	if err != nil || parsed == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%s: invalid instance_id in instance_metadata: %w", op, err)
	}
	return parsed, nil
}

func resolveSQLiteWorkspaceIDBySlug(ctx context.Context, op string, runner sqliteQueryRunner, slug string) (*uuid.UUID, error) {
	trimmed := strings.TrimSpace(slug)
	if trimmed == "" {
		return nil, nil
	}
	var rawID string
	err := runner.QueryRowContext(ctx, `SELECT id FROM workspaces WHERE slug = ? AND deleted_at IS NULL LIMIT 1`, trimmed).Scan(&rawID)
	if err != nil {
		if errors.Is(err, sql.ErrNoRows) {
			return nil, errs.New(errs.ErrNotFound, op, fmt.Sprintf("workspace %q not found", trimmed))
		}
		return nil, db.MapSQLDriverError(op, err)
	}
	parsed, parseErr := uuid.Parse(strings.TrimSpace(rawID))
	if parseErr != nil {
		return nil, fmt.Errorf("%s: parse workspace id: %w", op, parseErr)
	}
	return &parsed, nil
}

func querySQLiteEntityCounts(ctx context.Context, op string, runner sqliteQueryRunner, wsID *uuid.UUID) (domainsync.EntityCounts, error) {
	var counts domainsync.EntityCounts
	tables := []struct {
		queryAll    string
		queryScoped string
		dest        *int64
	}{
		{"SELECT COUNT(*) FROM workspaces", "SELECT COUNT(*) FROM workspaces WHERE id = ?", &counts.Workspaces},
		{"SELECT COUNT(*) FROM actors", "SELECT COUNT(*) FROM actors WHERE workspace_id = ?", &counts.Actors},
		{"SELECT COUNT(*) FROM projects", "SELECT COUNT(*) FROM projects WHERE workspace_id = ?", &counts.Projects},
		{"SELECT COUNT(*) FROM project_bindings", "SELECT COUNT(*) FROM project_bindings WHERE workspace_id = ?", &counts.ProjectBindings},
		{"SELECT COUNT(*) FROM workflow_states", "SELECT COUNT(*) FROM workflow_states WHERE workspace_id = ?", &counts.WorkflowStates},
		{"SELECT COUNT(*) FROM labels", "SELECT COUNT(*) FROM labels WHERE workspace_id = ?", &counts.Labels},
		{"SELECT COUNT(*) FROM objectives", "SELECT COUNT(*) FROM objectives WHERE workspace_id = ?", &counts.Objectives},
		{"SELECT COUNT(*) FROM tasks", "SELECT COUNT(*) FROM tasks WHERE workspace_id = ?", &counts.Tasks},
		{"SELECT COUNT(*) FROM task_labels", "SELECT COUNT(*) FROM task_labels WHERE workspace_id = ?", &counts.TaskLabels},
		{"SELECT COUNT(*) FROM task_relations", "SELECT COUNT(*) FROM task_relations WHERE workspace_id = ?", &counts.TaskRelations},
		{"SELECT COUNT(*) FROM task_comments", "SELECT COUNT(*) FROM task_comments WHERE workspace_id = ?", &counts.TaskComments},
		{"SELECT COUNT(*) FROM questions", "SELECT COUNT(*) FROM questions WHERE workspace_id = ?", &counts.Questions},
		{"SELECT COUNT(*) FROM question_tasks", "SELECT COUNT(*) FROM question_tasks WHERE workspace_id = ?", &counts.QuestionTasks},
	}
	for _, tbl := range tables {
		var row *sql.Row
		if wsID != nil {
			row = runner.QueryRowContext(ctx, tbl.queryScoped, wsID.String())
		} else {
			row = runner.QueryRowContext(ctx, tbl.queryAll)
		}
		if err := row.Scan(tbl.dest); err != nil {
			return domainsync.EntityCounts{}, db.MapSQLDriverError(op, err)
		}
	}
	return counts, nil
}

func exportSQLiteSnapshot(
	ctx context.Context,
	op string,
	runner sqliteQueryRunner,
	instanceID uuid.UUID,
	workspaceSlug string,
) (domainsync.InstanceSnapshot, error) {
	wsID, err := resolveSQLiteWorkspaceIDBySlug(ctx, op, runner, workspaceSlug)
	if err != nil {
		return domainsync.InstanceSnapshot{}, err
	}
	var scopeIDs []uuid.UUID
	if wsID != nil {
		scopeIDs = []uuid.UUID{*wsID}
	}
	if wsID == nil {
		return exportSQLiteSnapshotFiltered(ctx, op, runner, instanceID, strings.TrimSpace(workspaceSlug), false, nil)
	}
	return exportSQLiteSnapshotFiltered(ctx, op, runner, instanceID, strings.TrimSpace(workspaceSlug), true, scopeIDs)
}

func exportSQLiteSnapshotByWorkspaceIDs(
	ctx context.Context,
	op string,
	runner sqliteQueryRunner,
	instanceID uuid.UUID,
	workspaceSlug string,
	scopeWSIDs []uuid.UUID,
) (domainsync.InstanceSnapshot, error) {
	if strings.TrimSpace(workspaceSlug) == "" {
		return exportSQLiteSnapshotFiltered(ctx, op, runner, instanceID, "", false, nil)
	}
	return exportSQLiteSnapshotFiltered(ctx, op, runner, instanceID, strings.TrimSpace(workspaceSlug), true, scopeWSIDs)
}

func exportSQLiteSnapshotFiltered(
	ctx context.Context,
	op string,
	runner sqliteQueryRunner,
	instanceID uuid.UUID,
	workspaceSlug string,
	scoped bool,
	scopeWSIDs []uuid.UUID,
) (domainsync.InstanceSnapshot, error) {
	snap := domainsync.InstanceSnapshot{
		InstanceID:    instanceID,
		WorkspaceSlug: workspaceSlug,
		ExportedAt:    time.Now().UTC().Truncate(time.Millisecond),
	}
	if scoped && len(scopeWSIDs) == 0 {
		return domainsync.NormalizeSnapshot(snap), nil
	}

	var filterArg any
	wsFilterClause := ""
	wsSelfClause := ""
	if scoped {
		filterArg = encodeUUIDsJSON(scopeWSIDs)
		wsFilterClause = " WHERE workspace_id IN (SELECT value FROM json_each(?))"
		wsSelfClause = " WHERE id IN (SELECT value FROM json_each(?))"
	}

	queryRows := func(baseSQL, clause string) (*sql.Rows, error) {
		if scoped {
			return runner.QueryContext(ctx, baseSQL+clause, filterArg)
		}
		return runner.QueryContext(ctx, baseSQL)
	}

	// 1. workspaces
	rows, err := queryRows(`SELECT id, slug, name, description, created_at, updated_at, deleted_at FROM workspaces`, wsSelfClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, slug, name, desc, createdStr, updatedStr string
		var delPtr *string
		if sErr := rows.Scan(&idStr, &slug, &name, &desc, &createdStr, &updatedStr, &delPtr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan workspace: %w", op, sErr)
		}
		id, pErr := uuid.Parse(idStr)
		if pErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: parse workspace id: %w", op, pErr)
		}
		snap.Workspaces = append(snap.Workspaces, domainsync.WorkspaceRow{
			ID:          id,
			Slug:        slug,
			Name:        name,
			Description: desc,
			CreatedAt:   db.ParseSQLiteTime(createdStr),
			UpdatedAt:   db.ParseSQLiteTime(updatedStr),
			DeletedAt:   parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 2. actors
	rows, err = queryRows(`SELECT id, workspace_id, handle, display_name, kind, harness_hint, capabilities_json, created_at, updated_at, deleted_at FROM actors`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, wsStr, handle, display, kind, harness, caps, createdStr, updatedStr string
		var delPtr *string
		if sErr := rows.Scan(&idStr, &wsStr, &handle, &display, &kind, &harness, &caps, &createdStr, &updatedStr, &delPtr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan actor: %w", op, sErr)
		}
		id, pErr1 := uuid.Parse(idStr)
		wsID, pErr2 := uuid.Parse(wsStr)
		if pErr1 != nil || pErr2 != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: parse actor UUIDs", op)
		}
		snap.Actors = append(snap.Actors, domainsync.ActorRow{
			ID:               id,
			WorkspaceID:      wsID,
			Handle:           handle,
			DisplayName:      display,
			Kind:             kind,
			HarnessHint:      harness,
			CapabilitiesJSON: caps,
			CreatedAt:        db.ParseSQLiteTime(createdStr),
			UpdatedAt:        db.ParseSQLiteTime(updatedStr),
			DeletedAt:        parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 3. projects
	rows, err = queryRows(`SELECT id, workspace_id, key_prefix, slug, name, description, status, issue_counter, created_by_actor_id, has_markdown_doc, created_at, updated_at, deleted_at FROM projects`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, wsStr, prefix, slug, name, desc, status, createdStr, updatedStr string
		var counter, hasMD int64
		var createdByPtr, delPtr *string
		if sErr := rows.Scan(&idStr, &wsStr, &prefix, &slug, &name, &desc, &status, &counter, &createdByPtr, &hasMD, &createdStr, &updatedStr, &delPtr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan project: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		snap.Projects = append(snap.Projects, domainsync.ProjectRow{
			ID:               id,
			WorkspaceID:      wsID,
			KeyPrefix:        prefix,
			Slug:             slug,
			Name:             name,
			Description:      desc,
			Status:           status,
			IssueCounter:     counter,
			CreatedByActorID: parseOptionalUUID(createdByPtr),
			HasMarkdownDoc:   hasMD != 0,
			CreatedAt:        db.ParseSQLiteTime(createdStr),
			UpdatedAt:        db.ParseSQLiteTime(updatedStr),
			DeletedAt:        parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 4. project_bindings
	rows, err = queryRows(`SELECT id, workspace_id, parent_project_id, child_project_id, scope_subpath, created_by_actor_id, created_at, updated_at FROM project_bindings`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, wsStr, parentStr, childStr, subpath, createdStr, updatedStr string
		var createdByPtr *string
		if sErr := rows.Scan(&idStr, &wsStr, &parentStr, &childStr, &subpath, &createdByPtr, &createdStr, &updatedStr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan project_binding: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		parentID, _ := uuid.Parse(parentStr)
		childID, _ := uuid.Parse(childStr)
		snap.ProjectBindings = append(snap.ProjectBindings, domainsync.ProjectBindingRow{
			ID:               id,
			WorkspaceID:      wsID,
			ParentProjectID:  parentID,
			ChildProjectID:   childID,
			ScopeSubpath:     subpath,
			CreatedByActorID: parseOptionalUUID(createdByPtr),
			CreatedAt:        db.ParseSQLiteTime(createdStr),
			UpdatedAt:        db.ParseSQLiteTime(updatedStr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 5. workflow_states
	rows, err = queryRows(`SELECT id, workspace_id, project_id, name, category, position, color, is_default, created_at, updated_at, deleted_at FROM workflow_states`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, wsStr, projStr, name, cat, color, createdStr, updatedStr string
		var pos, isDef int64
		var delPtr *string
		if sErr := rows.Scan(&idStr, &wsStr, &projStr, &name, &cat, &pos, &color, &isDef, &createdStr, &updatedStr, &delPtr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan workflow_state: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		projID, _ := uuid.Parse(projStr)
		snap.WorkflowStates = append(snap.WorkflowStates, domainsync.WorkflowStateRow{
			ID:          id,
			WorkspaceID: wsID,
			ProjectID:   projID,
			Name:        name,
			Category:    cat,
			Position:    int32(pos),
			Color:       color,
			IsDefault:   isDef != 0,
			CreatedAt:   db.ParseSQLiteTime(createdStr),
			UpdatedAt:   db.ParseSQLiteTime(updatedStr),
			DeletedAt:   parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 6. labels
	rows, err = queryRows(`SELECT id, workspace_id, project_id, name, color, description, created_at, updated_at, deleted_at FROM labels`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, wsStr, name, color, desc, createdStr, updatedStr string
		var projPtr, delPtr *string
		if sErr := rows.Scan(&idStr, &wsStr, &projPtr, &name, &color, &desc, &createdStr, &updatedStr, &delPtr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan label: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		snap.Labels = append(snap.Labels, domainsync.LabelRow{
			ID:          id,
			WorkspaceID: wsID,
			ProjectID:   parseOptionalUUID(projPtr),
			Name:        name,
			Color:       color,
			Description: desc,
			CreatedAt:   db.ParseSQLiteTime(createdStr),
			UpdatedAt:   db.ParseSQLiteTime(updatedStr),
			DeletedAt:   parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 7. objectives
	rows, err = queryRows(`SELECT id, workspace_id, project_id, parent_objective_id, title, description, kind, status, starts_at, target_date, created_by_actor_id, created_at, updated_at, deleted_at, git_branch FROM objectives`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, wsStr, projStr, title, desc, kind, status, createdStr, updatedStr, gitBranch string
		var parentPtr, startsPtr, targetPtr, createdByPtr, delPtr *string
		if sErr := rows.Scan(&idStr, &wsStr, &projStr, &parentPtr, &title, &desc, &kind, &status, &startsPtr, &targetPtr, &createdByPtr, &createdStr, &updatedStr, &delPtr, &gitBranch); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan objective: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		projID, _ := uuid.Parse(projStr)
		snap.Objectives = append(snap.Objectives, domainsync.ObjectiveRow{
			ID:                id,
			WorkspaceID:       wsID,
			ProjectID:         projID,
			ParentObjectiveID: parseOptionalUUID(parentPtr),
			Title:             title,
			Description:       desc,
			Kind:              kind,
			Status:            status,
			StartsAt:          parseNullableSQLiteTime(startsPtr),
			TargetDate:        parseNullableSQLiteTime(targetPtr),
			CreatedByActorID:  parseOptionalUUID(createdByPtr),
			GitBranch:         gitBranch,
			CreatedAt:         db.ParseSQLiteTime(createdStr),
			UpdatedAt:         db.ParseSQLiteTime(updatedStr),
			DeletedAt:         parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 8. tasks
	rows, err = queryRows(`SELECT id, workspace_id, project_id, objective_id, parent_task_id, state_id, sequence_number, identifier, kind, priority, title, description, acceptance_criteria, estimate_points, reporter_actor_id, assignee_actor_id, claimed_by_actor_id, claim_token, claim_expires_at, completed_at, created_at, updated_at, deleted_at, has_markdown_doc, external_id, last_signal_at, external_provider, external_url, external_status, external_updated_at, last_synced_at, external_content_hash, external_upstream_drifted, git_branch FROM tasks`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var (
			idStr, wsStr, projStr, stateStr, ident, kind, title, desc, ac, createdStr, updatedStr, gitBranch string
			seq, prio, hasMD, extDrifted                                                                     int64
			objPtr, parentPtr, repPtr, assPtr, claimedPtr, claimTokPtr                                       *string
			claimExpPtr, compPtr, delPtr, extIDPtr, lastSigPtr                                               *string
			extProvPtr, extURLPtr, extStatusPtr, extUpdPtr, lastSyncPtr, extHashPtr                          *string
			estPtr                                                                                           *int64
		)
		if sErr := rows.Scan(
			&idStr, &wsStr, &projStr, &objPtr, &parentPtr, &stateStr,
			&seq, &ident, &kind, &prio, &title, &desc, &ac, &estPtr,
			&repPtr, &assPtr, &claimedPtr, &claimTokPtr, &claimExpPtr, &compPtr,
			&createdStr, &updatedStr, &delPtr, &hasMD, &extIDPtr, &lastSigPtr,
			&extProvPtr, &extURLPtr, &extStatusPtr, &extUpdPtr, &lastSyncPtr, &extHashPtr, &extDrifted, &gitBranch,
		); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan task: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		projID, _ := uuid.Parse(projStr)
		stateID, _ := uuid.Parse(stateStr)
		var estInt32 *int32
		if estPtr != nil {
			v := int32(*estPtr)
			estInt32 = &v
		}
		snap.Tasks = append(snap.Tasks, domainsync.TaskRow{
			ID:                 id,
			WorkspaceID:        wsID,
			ProjectID:          projID,
			ObjectiveID:        parseOptionalUUID(objPtr),
			ParentTaskID:       parseOptionalUUID(parentPtr),
			StateID:            stateID,
			SequenceNumber:     seq,
			Identifier:         ident,
			Kind:               kind,
			Priority:           int32(prio),
			Title:              title,
			Description:        desc,
			AcceptanceCriteria: ac,
			EstimatePoints:     estInt32,
			ReporterActorID:    parseOptionalUUID(repPtr),
			AssigneeActorID:    parseOptionalUUID(assPtr),
			ClaimedByActorID:   parseOptionalUUID(claimedPtr),
			ClaimToken:         claimTokPtr,
			ClaimExpiresAt:     parseNullableSQLiteTime(claimExpPtr),
			CompletedAt:        parseNullableSQLiteTime(compPtr),
			HasMarkdownDoc:          hasMD != 0,
			ExternalID:              extIDPtr,
			LastSignalAt:            parseNullableSQLiteTime(lastSigPtr),
			ExternalProvider:        extProvPtr,
			ExternalURL:             extURLPtr,
			ExternalStatus:          extStatusPtr,
			ExternalUpdatedAt:       parseNullableSQLiteTime(extUpdPtr),
			LastSyncedAt:            parseNullableSQLiteTime(lastSyncPtr),
			ExternalContentHash:     extHashPtr,
			ExternalUpstreamDrifted: extDrifted != 0,
			GitBranch:               gitBranch,
			CreatedAt:               db.ParseSQLiteTime(createdStr),
			UpdatedAt:          db.ParseSQLiteTime(updatedStr),
			DeletedAt:          parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 9. task_labels
	rows, err = queryRows(`SELECT workspace_id, task_id, label_id, created_at FROM task_labels`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var wsStr, taskStr, labelStr, createdStr string
		if sErr := rows.Scan(&wsStr, &taskStr, &labelStr, &createdStr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan task_label: %w", op, sErr)
		}
		wsID, _ := uuid.Parse(wsStr)
		taskID, _ := uuid.Parse(taskStr)
		labelID, _ := uuid.Parse(labelStr)
		snap.TaskLabels = append(snap.TaskLabels, domainsync.TaskLabelRow{
			WorkspaceID: wsID,
			TaskID:      taskID,
			LabelID:     labelID,
			CreatedAt:   db.ParseSQLiteTime(createdStr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 10. task_relations
	rows, err = queryRows(`SELECT id, workspace_id, source_task_id, target_task_id, relation_type, created_by_actor_id, created_at FROM task_relations`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, wsStr, srcStr, tgtStr, relType, createdStr string
		var createdByPtr *string
		if sErr := rows.Scan(&idStr, &wsStr, &srcStr, &tgtStr, &relType, &createdByPtr, &createdStr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan task_relation: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		srcID, _ := uuid.Parse(srcStr)
		tgtID, _ := uuid.Parse(tgtStr)
		snap.TaskRelations = append(snap.TaskRelations, domainsync.TaskRelationRow{
			ID:               id,
			WorkspaceID:      wsID,
			SourceTaskID:     srcID,
			TargetTaskID:     tgtID,
			RelationType:     relType,
			CreatedByActorID: parseOptionalUUID(createdByPtr),
			CreatedAt:        db.ParseSQLiteTime(createdStr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 11. task_comments
	rows, err = queryRows(`SELECT id, workspace_id, task_id, author_actor_id, kind, body, metadata_json, created_at, updated_at, deleted_at FROM task_comments`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr, wsStr, taskStr, authorStr, kind, body, metaJSON, createdStr, updatedStr string
		var delPtr *string
		if sErr := rows.Scan(&idStr, &wsStr, &taskStr, &authorStr, &kind, &body, &metaJSON, &createdStr, &updatedStr, &delPtr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan task_comment: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		taskID, _ := uuid.Parse(taskStr)
		authorID, _ := uuid.Parse(authorStr)
		snap.TaskComments = append(snap.TaskComments, domainsync.TaskCommentRow{
			ID:            id,
			WorkspaceID:   wsID,
			TaskID:        taskID,
			AuthorActorID: authorID,
			Kind:          kind,
			Body:          body,
			MetadataJSON:  metaJSON,
			CreatedAt:     db.ParseSQLiteTime(createdStr),
			UpdatedAt:     db.ParseSQLiteTime(updatedStr),
			DeletedAt:     parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 12. questions
	rows, err = queryRows(`SELECT id, workspace_id, project_id, objective_id, task_id, sequence_number, identifier, title, context, status, priority_rank, answer, answer_mode, options_json, allow_custom_answer, selected_option_ids_json, asked_by_actor_id, answered_by_actor_id, answered_at, submitted_at, submitted_note, external_provider, external_task_id, external_comment_id, external_comment_url, external_replies_json, external_last_synced_at, created_at, updated_at, deleted_at, git_branch FROM questions`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var (
			idStr, wsStr, projStr, ident, title, ctxBody, status, answer, createdStr, updatedStr, gitBranch string
			answerMode, optionsJSON, selectedOptionIDsJSON, submittedNote                                   string
			extProvider, extTaskID, extCommentID, extCommentURL, extRepliesJSON                             string
			seq, prio, allowCustomInt                                                                       int64
			objPtr, taskPtr, askedByPtr, answeredByPtr, answeredAtPtr, submittedAtPtr                       *string
			extLastSyncedPtr, delPtr                                                                        *string
		)
		if sErr := rows.Scan(
			&idStr, &wsStr, &projStr, &objPtr, &taskPtr, &seq, &ident,
			&title, &ctxBody, &status, &prio, &answer,
			&answerMode, &optionsJSON, &allowCustomInt, &selectedOptionIDsJSON,
			&askedByPtr, &answeredByPtr,
			&answeredAtPtr, &submittedAtPtr, &submittedNote,
			&extProvider, &extTaskID, &extCommentID, &extCommentURL, &extRepliesJSON, &extLastSyncedPtr,
			&createdStr, &updatedStr, &delPtr, &gitBranch,
		); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan question: %w", op, sErr)
		}
		id, _ := uuid.Parse(idStr)
		wsID, _ := uuid.Parse(wsStr)
		projID, _ := uuid.Parse(projStr)
		snap.Questions = append(snap.Questions, domainsync.QuestionRow{
			ID:                    id,
			WorkspaceID:           wsID,
			ProjectID:             projID,
			ObjectiveID:           parseOptionalUUID(objPtr),
			TaskID:                parseOptionalUUID(taskPtr),
			SequenceNumber:        seq,
			Identifier:            ident,
			Title:                 title,
			Context:               ctxBody,
			Status:                status,
			PriorityRank:          int32(prio),
			Answer:                answer,
			AnswerMode:            answerMode,
			OptionsJSON:           optionsJSON,
			AllowCustomAnswer:     allowCustomInt != 0,
			SelectedOptionIDsJSON: selectedOptionIDsJSON,
			AskedByActorID:        parseOptionalUUID(askedByPtr),
			AnsweredByActorID:     parseOptionalUUID(answeredByPtr),
			AnsweredAt:            parseNullableSQLiteTime(answeredAtPtr),
			SubmittedAt:           parseNullableSQLiteTime(submittedAtPtr),
			SubmittedNote:         submittedNote,
			ExternalProvider:      extProvider,
			ExternalTaskID:        extTaskID,
			ExternalCommentID:     extCommentID,
			ExternalCommentURL:    extCommentURL,
			ExternalRepliesJSON:   extRepliesJSON,
			ExternalLastSyncedAt:  parseNullableSQLiteTime(extLastSyncedPtr),
			GitBranch:             gitBranch,
			CreatedAt:             db.ParseSQLiteTime(createdStr),
			UpdatedAt:             db.ParseSQLiteTime(updatedStr),
			DeletedAt:             parseNullableSQLiteTime(delPtr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 13. question_tasks
	rows, err = queryRows(`SELECT workspace_id, question_id, task_id, created_at FROM question_tasks`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var wsStr, qStr, tStr, createdStr string
		if sErr := rows.Scan(&wsStr, &qStr, &tStr, &createdStr); sErr != nil {
			_ = rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan question_task: %w", op, sErr)
		}
		wsID, _ := uuid.Parse(wsStr)
		qID, _ := uuid.Parse(qStr)
		tID, _ := uuid.Parse(tStr)
		snap.QuestionTasks = append(snap.QuestionTasks, domainsync.QuestionTaskRow{
			WorkspaceID: wsID,
			QuestionID:  qID,
			TaskID:      tID,
			CreatedAt:   db.ParseSQLiteTime(createdStr),
		})
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	return domainsync.NormalizeSnapshot(snap), nil
}

func resolveSQLiteTargetScopeWorkspaces(
	ctx context.Context,
	op string,
	sqlTx *sql.Tx,
	source domainsync.InstanceSnapshot,
	slug string,
) ([]uuid.UUID, error) {
	wsSet := make(map[uuid.UUID]struct{})
	if slug == "" {
		rows, err := sqlTx.QueryContext(ctx, `SELECT id FROM workspaces`)
		if err != nil {
			return nil, db.MapSQLDriverError(op, err)
		}
		for rows.Next() {
			var idStr string
			if sErr := rows.Scan(&idStr); sErr != nil {
				_ = rows.Close()
				return nil, sErr
			}
			if parsed, pErr := uuid.Parse(idStr); pErr == nil && parsed != uuid.Nil {
				wsSet[parsed] = struct{}{}
			}
		}
		if err := closeRowsChecked(op, rows); err != nil {
			return nil, err
		}
		return sortedUUIDSlice(wsSet), nil
	}

	// Single-workspace scope: match active workspace by slug AND check any matching source ID.
	if len(source.Workspaces) > 0 {
		srcWS := source.Workspaces[0]
		var existingSlug string
		var existingDel *string
		err := sqlTx.QueryRowContext(ctx, `SELECT slug, deleted_at FROM workspaces WHERE id = ?`, srcWS.ID.String()).Scan(&existingSlug, &existingDel)
		if err == nil {
			if existingDel == nil && existingSlug != slug {
				return nil, errs.New(errs.ErrConflict, op, fmt.Sprintf("source workspace %s conflicts with active target workspace slug %q", srcWS.ID, existingSlug))
			}
			wsSet[srcWS.ID] = struct{}{}
		} else if !errors.Is(err, sql.ErrNoRows) {
			return nil, db.MapSQLDriverError(op, err)
		}
	}

	rows, err := sqlTx.QueryContext(ctx, `SELECT id FROM workspaces WHERE slug = ? AND deleted_at IS NULL`, slug)
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var idStr string
		if sErr := rows.Scan(&idStr); sErr != nil {
			_ = rows.Close()
			return nil, sErr
		}
		if parsed, pErr := uuid.Parse(idStr); pErr == nil && parsed != uuid.Nil {
			wsSet[parsed] = struct{}{}
		}
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return nil, err
	}
	return sortedUUIDSlice(wsSet), nil
}

func guardOutOfScopeSQLiteActors(
	ctx context.Context,
	op string,
	sqlTx *sql.Tx,
	slug string,
	targetScopeWSIDs []uuid.UUID,
	srcActors []domainsync.ActorRow,
) error {
	if slug == "" || len(srcActors) == 0 {
		return nil
	}
	srcActorIDs := make([]uuid.UUID, 0, len(srcActors))
	for _, a := range srcActors {
		srcActorIDs = append(srcActorIDs, a.ID)
	}
	query := `SELECT COUNT(*) FROM actors WHERE id IN (SELECT value FROM json_each(?))`
	args := []any{encodeUUIDsJSON(srcActorIDs)}
	if len(targetScopeWSIDs) > 0 {
		query += ` AND workspace_id NOT IN (SELECT value FROM json_each(?))`
		args = append(args, encodeUUIDsJSON(targetScopeWSIDs))
	}
	var cnt int64
	if err := sqlTx.QueryRowContext(ctx, query, args...).Scan(&cnt); err != nil {
		return db.MapSQLDriverError(op, err)
	}
	if cnt > 0 {
		return errs.New(errs.ErrConflict, op, "source actor primary key conflicts with another workspace on target")
	}
	return nil
}

func computeSQLiteKeptIDs(
	ctx context.Context,
	op string,
	sqlTx *sql.Tx,
	targetScopeWSIDs []uuid.UUID,
	source domainsync.InstanceSnapshot,
) (keptWS []uuid.UUID, keptActors []uuid.UUID, keptProjects []uuid.UUID, err error) {
	if len(targetScopeWSIDs) == 0 {
		return nil, nil, nil, nil
	}

	tgtWSSet := make(map[uuid.UUID]struct{}, len(targetScopeWSIDs))
	for _, id := range targetScopeWSIDs {
		tgtWSSet[id] = struct{}{}
	}
	for _, ws := range source.Workspaces {
		if _, ok := tgtWSSet[ws.ID]; ok {
			keptWS = append(keptWS, ws.ID)
		}
	}

	scopeJSON := encodeUUIDsJSON(targetScopeWSIDs)
	rows, err := sqlTx.QueryContext(ctx, `SELECT id FROM actors WHERE workspace_id IN (SELECT value FROM json_each(?))`, scopeJSON)
	if err != nil {
		return nil, nil, nil, db.MapSQLDriverError(op, err)
	}
	tgtActorSet := make(map[uuid.UUID]struct{})
	for rows.Next() {
		var idStr string
		if sErr := rows.Scan(&idStr); sErr != nil {
			_ = rows.Close()
			return nil, nil, nil, sErr
		}
		if parsed, pErr := uuid.Parse(idStr); pErr == nil {
			tgtActorSet[parsed] = struct{}{}
		}
	}
	if err := closeRowsChecked(op, rows); err != nil {
		return nil, nil, nil, err
	}
	for _, a := range source.Actors {
		if _, ok := tgtActorSet[a.ID]; ok {
			keptActors = append(keptActors, a.ID)
		}
	}

	projRows, err := sqlTx.QueryContext(ctx, `SELECT id FROM projects WHERE workspace_id IN (SELECT value FROM json_each(?))`, scopeJSON)
	if err != nil {
		return nil, nil, nil, db.MapSQLDriverError(op, err)
	}
	tgtProjSet := make(map[uuid.UUID]struct{})
	for projRows.Next() {
		var idStr string
		if sErr := projRows.Scan(&idStr); sErr != nil {
			_ = projRows.Close()
			return nil, nil, nil, sErr
		}
		if parsed, pErr := uuid.Parse(idStr); pErr == nil {
			tgtProjSet[parsed] = struct{}{}
		}
	}
	if err := closeRowsChecked(op, projRows); err != nil {
		return nil, nil, nil, err
	}
	for _, p := range source.Projects {
		if _, ok := tgtProjSet[p.ID]; ok {
			keptProjects = append(keptProjects, p.ID)
		}
	}
	return keptWS, keptActors, keptProjects, nil
}

func deleteSQLiteScopeData(
	ctx context.Context,
	op string,
	sqlTx *sql.Tx,
	fullInstance bool,
	targetScopeWSIDs []uuid.UUID,
	keptWSIDs []uuid.UUID,
	keptActorIDs []uuid.UUID,
	keptProjectIDs []uuid.UUID,
) error {
	if !fullInstance && len(targetScopeWSIDs) == 0 {
		return nil
	}

	scopeJSON := encodeUUIDsJSON(targetScopeWSIDs)
	keptWSJSON := encodeUUIDsJSON(keptWSIDs)
	keptActorJSON := encodeUUIDsJSON(keptActorIDs)
	keptProjectJSON := encodeUUIDsJSON(keptProjectIDs)

	execScoped := func(baseSQL, scopedWhere string) error {
		var err error
		if fullInstance {
			_, err = sqlTx.ExecContext(ctx, baseSQL)
		} else {
			_, err = sqlTx.ExecContext(ctx, baseSQL+scopedWhere, scopeJSON)
		}
		if err != nil {
			return db.MapSQLDriverError(op, err)
		}
		return nil
	}

	// 1. Unlink local audit_logs and dsl_execution_batches from stale actors before actor deletion.
	if fullInstance {
		if len(keptActorIDs) > 0 {
			if _, err := sqlTx.ExecContext(ctx, `UPDATE audit_logs SET actor_id = NULL WHERE actor_id IS NOT NULL AND actor_id NOT IN (SELECT value FROM json_each(?))`, keptActorJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
			if _, err := sqlTx.ExecContext(ctx, `UPDATE dsl_execution_batches SET actor_id = NULL WHERE actor_id IS NOT NULL AND actor_id NOT IN (SELECT value FROM json_each(?))`, keptActorJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := sqlTx.ExecContext(ctx, `UPDATE audit_logs SET actor_id = NULL WHERE actor_id IS NOT NULL`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
			if _, err := sqlTx.ExecContext(ctx, `UPDATE dsl_execution_batches SET actor_id = NULL WHERE actor_id IS NOT NULL`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	} else {
		if len(keptActorIDs) > 0 {
			if _, err := sqlTx.ExecContext(ctx, `UPDATE audit_logs SET actor_id = NULL WHERE workspace_id IN (SELECT value FROM json_each(?)) AND actor_id IS NOT NULL AND actor_id NOT IN (SELECT value FROM json_each(?))`, scopeJSON, keptActorJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
			if _, err := sqlTx.ExecContext(ctx, `UPDATE dsl_execution_batches SET actor_id = NULL WHERE workspace_id IN (SELECT value FROM json_each(?)) AND actor_id IS NOT NULL AND actor_id NOT IN (SELECT value FROM json_each(?))`, scopeJSON, keptActorJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := sqlTx.ExecContext(ctx, `UPDATE audit_logs SET actor_id = NULL WHERE workspace_id IN (SELECT value FROM json_each(?)) AND actor_id IS NOT NULL`, scopeJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
			if _, err := sqlTx.ExecContext(ctx, `UPDATE dsl_execution_batches SET actor_id = NULL WHERE workspace_id IN (SELECT value FROM json_each(?)) AND actor_id IS NOT NULL`, scopeJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 2. Delete child tables in strict reverse topological FK order.
	stmts := []struct {
		base   string
		scoped string
	}{
		{`DELETE FROM question_tasks`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`DELETE FROM questions`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`DELETE FROM task_comments`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`DELETE FROM task_relations`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`DELETE FROM task_labels`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`UPDATE tasks SET parent_task_id = NULL`, ` WHERE workspace_id IN (SELECT value FROM json_each(?)) AND parent_task_id IS NOT NULL`},
		{`DELETE FROM tasks`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`UPDATE objectives SET parent_objective_id = NULL`, ` WHERE workspace_id IN (SELECT value FROM json_each(?)) AND parent_objective_id IS NOT NULL`},
		{`DELETE FROM objectives`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`DELETE FROM labels`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`DELETE FROM workflow_states`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
		{`DELETE FROM project_bindings`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`},
	}
	for _, st := range stmts {
		if err := execScoped(st.base, st.scoped); err != nil {
			return err
		}
	}

	// Preserve kept projects across sync so local non-exported FKs (such as tracker_project_bindings)
	// are not cascade-deleted, and detach stale created_by_actor_id references prior to actor cleanup.
	if err := execScoped(`UPDATE projects SET created_by_actor_id = NULL`, ` WHERE workspace_id IN (SELECT value FROM json_each(?))`); err != nil {
		return err
	}
	if fullInstance {
		if len(keptProjectIDs) > 0 {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM projects WHERE id NOT IN (SELECT value FROM json_each(?))`, keptProjectJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM projects`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	} else {
		if len(keptProjectIDs) > 0 {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM projects WHERE workspace_id IN (SELECT value FROM json_each(?)) AND id NOT IN (SELECT value FROM json_each(?))`, scopeJSON, keptProjectJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM projects WHERE workspace_id IN (SELECT value FROM json_each(?))`, scopeJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 3. Delete stale actors and stale workspaces outside kept sets.
	if fullInstance {
		if len(keptActorIDs) > 0 {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM actors WHERE id NOT IN (SELECT value FROM json_each(?))`, keptActorJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM actors`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
		if len(keptWSIDs) > 0 {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM workspaces WHERE id NOT IN (SELECT value FROM json_each(?))`, keptWSJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM workspaces`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	} else {
		if len(keptActorIDs) > 0 {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM actors WHERE workspace_id IN (SELECT value FROM json_each(?)) AND id NOT IN (SELECT value FROM json_each(?))`, scopeJSON, keptActorJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM actors WHERE workspace_id IN (SELECT value FROM json_each(?))`, scopeJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
		if len(keptWSIDs) > 0 {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM workspaces WHERE id IN (SELECT value FROM json_each(?)) AND id NOT IN (SELECT value FROM json_each(?))`, scopeJSON, keptWSJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := sqlTx.ExecContext(ctx, `DELETE FROM workspaces WHERE id IN (SELECT value FROM json_each(?))`, scopeJSON); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 4. Temporarily de-conflict kept workspace slugs, project slugs/prefixes, & actor handles before upsert.
	if len(keptWSIDs) > 0 {
		if _, err := sqlTx.ExecContext(ctx, `UPDATE workspaces SET slug = '__sync_tmp_' || id WHERE id IN (SELECT value FROM json_each(?))`, keptWSJSON); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	if len(keptProjectIDs) > 0 {
		if _, err := sqlTx.ExecContext(ctx, `UPDATE projects SET slug = '__sync_tmp_' || id, key_prefix = '__sync_tmp_' || id WHERE id IN (SELECT value FROM json_each(?))`, keptProjectJSON); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	if len(keptActorIDs) > 0 {
		if _, err := sqlTx.ExecContext(ctx, `UPDATE actors SET handle = '__sync_tmp_' || id WHERE id IN (SELECT value FROM json_each(?))`, keptActorJSON); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	return nil
}

func insertSQLiteSnapshotData(ctx context.Context, op string, sqlTx *sql.Tx, s domainsync.InstanceSnapshot) error {
	// 1. workspaces
	for _, r := range s.Workspaces {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO workspaces (id, slug, name, description, created_at, updated_at, deleted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET
				slug = excluded.slug,
				name = excluded.name,
				description = excluded.description,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at,
				deleted_at = excluded.deleted_at
		`,
			r.ID.String(), r.Slug, r.Name, r.Description,
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 2. actors
	for _, r := range s.Actors {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO actors (id, workspace_id, handle, display_name, kind, harness_hint, capabilities_json, created_at, updated_at, deleted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET
				workspace_id = excluded.workspace_id,
				handle = excluded.handle,
				display_name = excluded.display_name,
				kind = excluded.kind,
				harness_hint = excluded.harness_hint,
				capabilities_json = excluded.capabilities_json,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at,
				deleted_at = excluded.deleted_at
		`,
			r.ID.String(), r.WorkspaceID.String(), r.Handle, r.DisplayName, r.Kind, r.HarnessHint,
			domainsync.CanonicalizeJSON(r.CapabilitiesJSON),
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 3. projects
	for _, r := range s.Projects {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO projects (id, workspace_id, key_prefix, slug, name, description, status, issue_counter, created_by_actor_id, created_at, updated_at, deleted_at, has_markdown_doc)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
			ON CONFLICT (id) DO UPDATE SET
				workspace_id = excluded.workspace_id,
				key_prefix = excluded.key_prefix,
				slug = excluded.slug,
				name = excluded.name,
				description = excluded.description,
				status = excluded.status,
				issue_counter = excluded.issue_counter,
				created_by_actor_id = excluded.created_by_actor_id,
				created_at = excluded.created_at,
				updated_at = excluded.updated_at,
				deleted_at = excluded.deleted_at,
				has_markdown_doc = excluded.has_markdown_doc
		`,
			r.ID.String(), r.WorkspaceID.String(), r.KeyPrefix, r.Slug, r.Name, r.Description,
			r.Status, r.IssueCounter, formatUUIDPtr(r.CreatedByActorID),
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt),
			boolToSQLiteInt(r.HasMarkdownDoc),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 4. project_bindings
	for _, r := range s.ProjectBindings {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO project_bindings (id, workspace_id, parent_project_id, child_project_id, scope_subpath, created_by_actor_id, created_at, updated_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?)
		`,
			r.ID.String(), r.WorkspaceID.String(), r.ParentProjectID.String(), r.ChildProjectID.String(),
			r.ScopeSubpath, formatUUIDPtr(r.CreatedByActorID),
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 5. workflow_states
	for _, r := range s.WorkflowStates {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO workflow_states (id, workspace_id, project_id, name, category, position, color, is_default, created_at, updated_at, deleted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			r.ID.String(), r.WorkspaceID.String(), r.ProjectID.String(), r.Name, r.Category,
			int64(r.Position), r.Color, boolToSQLiteInt(r.IsDefault),
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 6. labels
	for _, r := range s.Labels {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO labels (id, workspace_id, project_id, name, color, description, created_at, updated_at, deleted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			r.ID.String(), r.WorkspaceID.String(), formatUUIDPtr(r.ProjectID), r.Name, r.Color, r.Description,
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 7. objectives (2-pass so arbitrary parent trees succeed regardless of order).
	for _, r := range s.Objectives {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO objectives (id, workspace_id, project_id, parent_objective_id, title, description, kind, status, starts_at, target_date, created_by_actor_id, created_at, updated_at, deleted_at, git_branch)
			VALUES (?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			r.ID.String(), r.WorkspaceID.String(), r.ProjectID.String(), r.Title, r.Description, r.Kind, r.Status,
			formatSQLiteTimePtr(r.StartsAt), formatSQLiteTimePtr(r.TargetDate), formatUUIDPtr(r.CreatedByActorID),
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt), r.GitBranch,
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	for _, r := range s.Objectives {
		if r.ParentObjectiveID != nil && *r.ParentObjectiveID != uuid.Nil {
			if _, err := sqlTx.ExecContext(ctx, `UPDATE objectives SET parent_objective_id = ? WHERE id = ?`, r.ParentObjectiveID.String(), r.ID.String()); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 8. tasks (2-pass so arbitrary subtask trees succeed regardless of order; FTS5 triggers run cleanly).
	for _, r := range s.Tasks {
		var estArg *int64
		if r.EstimatePoints != nil {
			v := int64(*r.EstimatePoints)
			estArg = &v
		}
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO tasks (
				id, workspace_id, project_id, objective_id, parent_task_id, state_id,
				sequence_number, identifier, kind, priority, title, description,
				acceptance_criteria, estimate_points, reporter_actor_id, assignee_actor_id,
				claimed_by_actor_id, claim_token, claim_expires_at, completed_at,
				created_at, updated_at, deleted_at, has_markdown_doc, external_id, last_signal_at,
				external_provider, external_url, external_status, external_updated_at,
				last_synced_at, external_content_hash, external_upstream_drifted, git_branch
			) VALUES (?, ?, ?, ?, NULL, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			r.ID.String(), r.WorkspaceID.String(), r.ProjectID.String(), formatUUIDPtr(r.ObjectiveID),
			r.StateID.String(), r.SequenceNumber, r.Identifier, r.Kind, int64(r.Priority), r.Title, r.Description,
			r.AcceptanceCriteria, estArg, formatUUIDPtr(r.ReporterActorID), formatUUIDPtr(r.AssigneeActorID),
			formatUUIDPtr(r.ClaimedByActorID), r.ClaimToken, formatSQLiteTimePtr(r.ClaimExpiresAt), formatSQLiteTimePtr(r.CompletedAt),
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt),
			boolToSQLiteInt(r.HasMarkdownDoc), r.ExternalID, formatSQLiteTimePtr(r.LastSignalAt),
			r.ExternalProvider, r.ExternalURL, r.ExternalStatus, formatSQLiteTimePtr(r.ExternalUpdatedAt),
			formatSQLiteTimePtr(r.LastSyncedAt), r.ExternalContentHash, boolToSQLiteInt(r.ExternalUpstreamDrifted), r.GitBranch,
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	for _, r := range s.Tasks {
		if r.ParentTaskID != nil && *r.ParentTaskID != uuid.Nil {
			if _, err := sqlTx.ExecContext(ctx, `UPDATE tasks SET parent_task_id = ? WHERE id = ?`, r.ParentTaskID.String(), r.ID.String()); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 9. task_labels
	for _, r := range s.TaskLabels {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO task_labels (workspace_id, task_id, label_id, created_at)
			VALUES (?, ?, ?, ?)
		`,
			r.WorkspaceID.String(), r.TaskID.String(), r.LabelID.String(), formatSQLiteTimeReq(r.CreatedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 10. task_relations
	for _, r := range s.TaskRelations {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO task_relations (id, workspace_id, source_task_id, target_task_id, relation_type, created_by_actor_id, created_at)
			VALUES (?, ?, ?, ?, ?, ?, ?)
		`,
			r.ID.String(), r.WorkspaceID.String(), r.SourceTaskID.String(), r.TargetTaskID.String(),
			r.RelationType, formatUUIDPtr(r.CreatedByActorID), formatSQLiteTimeReq(r.CreatedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 11. task_comments
	for _, r := range s.TaskComments {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO task_comments (id, workspace_id, task_id, author_actor_id, kind, body, metadata_json, created_at, updated_at, deleted_at)
			VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			r.ID.String(), r.WorkspaceID.String(), r.TaskID.String(), r.AuthorActorID.String(),
			r.Kind, r.Body, domainsync.CanonicalizeJSON(r.MetadataJSON),
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 12. questions
	for _, r := range s.Questions {
		mode := strings.TrimSpace(r.AnswerMode)
		if mode == "" {
			mode = "text"
		}
		optsJSON := strings.TrimSpace(r.OptionsJSON)
		if optsJSON == "" {
			optsJSON = "[]"
		}
		selJSON := strings.TrimSpace(r.SelectedOptionIDsJSON)
		if selJSON == "" {
			selJSON = "[]"
		}
		extRepliesJSON := strings.TrimSpace(r.ExternalRepliesJSON)
		if extRepliesJSON == "" {
			extRepliesJSON = "[]"
		}
		allowCustomInt := int64(1)
		if mode != "text" && !r.AllowCustomAnswer {
			allowCustomInt = 0
		}
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO questions (
				id, workspace_id, project_id, objective_id, task_id, sequence_number, identifier,
				title, context, status, priority_rank, answer,
				answer_mode, options_json, allow_custom_answer, selected_option_ids_json,
				asked_by_actor_id, answered_by_actor_id,
				answered_at, submitted_at, submitted_note,
				external_provider, external_task_id, external_comment_id,
				external_comment_url, external_replies_json, external_last_synced_at,
				created_at, updated_at, deleted_at, git_branch
			) VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)
		`,
			r.ID.String(), r.WorkspaceID.String(), r.ProjectID.String(),
			formatUUIDPtr(r.ObjectiveID), formatUUIDPtr(r.TaskID), r.SequenceNumber, r.Identifier,
			r.Title, r.Context, r.Status, int64(r.PriorityRank), r.Answer,
			mode, optsJSON, allowCustomInt, selJSON,
			formatUUIDPtr(r.AskedByActorID), formatUUIDPtr(r.AnsweredByActorID),
			formatSQLiteTimePtr(r.AnsweredAt),
			formatSQLiteTimePtr(r.SubmittedAt), r.SubmittedNote,
			r.ExternalProvider, r.ExternalTaskID, r.ExternalCommentID,
			r.ExternalCommentURL, extRepliesJSON, formatSQLiteTimePtr(r.ExternalLastSyncedAt),
			formatSQLiteTimeReq(r.CreatedAt), formatSQLiteTimeReq(r.UpdatedAt), formatSQLiteTimePtr(r.DeletedAt), r.GitBranch,
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 13. question_tasks
	for _, r := range s.QuestionTasks {
		if _, err := sqlTx.ExecContext(ctx, `
			INSERT INTO question_tasks (workspace_id, question_id, task_id, created_at)
			VALUES (?, ?, ?, ?)
		`,
			r.WorkspaceID.String(), r.QuestionID.String(), r.TaskID.String(), formatSQLiteTimeReq(r.CreatedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	return nil
}

func recordSQLiteSyncAudit(
	ctx context.Context,
	op string,
	scope tx.Scope,
	sqlTx *sql.Tx,
	source domainsync.InstanceSnapshot,
	opts domainsync.ImportOptions,
) error {
	if !scope.IsAuditEnabled() || len(source.Workspaces) == 0 {
		return nil
	}

	var auditWSID uuid.UUID
	caller, callerErr := authctx.FromContext(ctx)
	if callerErr == nil {
		for _, ws := range source.Workspaces {
			if ws.ID == caller.WorkspaceID {
				auditWSID = ws.ID
				break
			}
		}
	}
	if auditWSID == uuid.Nil {
		activeActorWS := make(map[uuid.UUID]struct{})
		for _, a := range source.Actors {
			if a.DeletedAt == nil {
				activeActorWS[a.WorkspaceID] = struct{}{}
			}
		}
		for _, ws := range source.Workspaces {
			if ws.DeletedAt == nil {
				if _, hasActor := activeActorWS[ws.ID]; hasActor {
					auditWSID = ws.ID
					break
				}
			}
		}
	}
	if auditWSID == uuid.Nil {
		for _, ws := range source.Workspaces {
			if ws.DeletedAt == nil {
				auditWSID = ws.ID
				break
			}
		}
	}
	if auditWSID == uuid.Nil {
		auditWSID = source.Workspaces[0].ID
	}

	var activeActorID uuid.UUID
	if callerErr == nil && caller.WorkspaceID == auditWSID {
		for _, a := range source.Actors {
			if a.WorkspaceID == auditWSID && a.DeletedAt == nil && a.ID == caller.ActorID {
				activeActorID = a.ID
				break
			}
		}
	}
	if activeActorID == uuid.Nil {
		for _, a := range source.Actors {
			if a.WorkspaceID == auditWSID && a.DeletedAt == nil {
				activeActorID = a.ID
				break
			}
		}
	}

	summaryBytes, _ := json.Marshal(map[string]any{
		"source_instance_id": source.InstanceID.String(),
		"workspace_slug":     opts.WorkspaceSlug,
		"counts":             source.Counts,
	})

	if activeActorID != uuid.Nil {
		return scope.Audit().Record(ctx, tx.AuditEntry{
			WorkspaceID:  auditWSID,
			ActorID:      activeActorID,
			Action:       tx.AuditActionBatchExec,
			ResourceType: "sync_import",
			ResourceID:   source.InstanceID.String(),
			NewValues:    summaryBytes,
		})
	}

	// Fallback when the synced workspace contains zero active actors: insert directly
	// with actor_id = NULL so audit recording never injects a stub actor row.
	if _, err := sqlTx.ExecContext(ctx, `
		INSERT INTO audit_logs (id, workspace_id, actor_id, action, resource_type, resource_id, old_values_json, new_values_json)
		VALUES (?, ?, NULL, ?, 'sync_import', ?, NULL, ?)
	`,
		uuid.NewString(), auditWSID.String(), string(tx.AuditActionBatchExec), source.InstanceID.String(), string(summaryBytes),
	); err != nil {
		return db.MapSQLDriverError(op, err)
	}
	return nil
}

func encodeUUIDsJSON(ids []uuid.UUID) string {
	strs := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != uuid.Nil {
			strs = append(strs, id.String())
		}
	}
	raw, err := json.Marshal(strs)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

func sortedUUIDSlice(set map[uuid.UUID]struct{}) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(set))
	for id := range set {
		if id != uuid.Nil {
			out = append(out, id)
		}
	}
	slices.SortFunc(out, func(a, b uuid.UUID) int {
		return cmp.Compare(a.String(), b.String())
	})
	return out
}

func closeRowsChecked(op string, rows *sql.Rows) error {
	iterErr := rows.Err()
	closeErr := rows.Close()
	if iterErr != nil {
		return fmt.Errorf("%s: iterate rows: %w", op, iterErr)
	}
	if closeErr != nil {
		return fmt.Errorf("%s: close rows: %w", op, closeErr)
	}
	return nil
}

func parseOptionalUUID(raw *string) *uuid.UUID {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	parsed, err := uuid.Parse(strings.TrimSpace(*raw))
	if err != nil || parsed == uuid.Nil {
		return nil
	}
	return &parsed
}

func formatUUIDPtr(p *uuid.UUID) *string {
	if p == nil || *p == uuid.Nil {
		return nil
	}
	s := p.String()
	return &s
}

func parseNullableSQLiteTime(raw *string) *time.Time {
	if raw == nil || strings.TrimSpace(*raw) == "" {
		return nil
	}
	parsed := db.ParseSQLiteTime(*raw)
	if parsed.IsZero() {
		return nil
	}
	utc := parsed.UTC().Truncate(time.Millisecond)
	return &utc
}

func formatSQLiteTimeReq(t time.Time) string {
	if t.IsZero() {
		return db.FormatSQLiteTime(time.Now().UTC())
	}
	return db.FormatSQLiteTime(t.UTC())
}

func formatSQLiteTimePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := db.FormatSQLiteTime(t.UTC())
	return &s
}

func boolToSQLiteInt(b bool) int64 {
	if b {
		return 1
	}
	return 0
}
