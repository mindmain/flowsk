// File sync_repo.go implements `domainsync.Repository` over PostgreSQL (`jackc/pgx/v5`),
// providing repeatable-read snapshot export across all 12 operational tables, SQL
// entity counts, and FK-ordered atomic full-mirror replacement inside `tx.Scope`.
package postgres

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// SyncRepository implements `domainsync.Repository` over a PostgreSQL `Adapter`.
type SyncRepository struct {
	adapter *Adapter
}

// Compile-time check ensuring *SyncRepository satisfies domainsync.Repository.
var _ domainsync.Repository = (*SyncRepository)(nil)

// NewSyncRepository constructs a PostgreSQL `SyncRepository` bound to adapter.
func NewSyncRepository(adapter *Adapter) *SyncRepository {
	return &SyncRepository{adapter: adapter}
}

type pgQueryRunner interface {
	Query(ctx context.Context, sql string, args ...any) (pgx.Rows, error)
	QueryRow(ctx context.Context, sql string, args ...any) pgx.Row
	Exec(ctx context.Context, sql string, args ...any) (pgconn.CommandTag, error)
}

// GetInstanceInfo ensures the permanent `instance_id` exists and returns instance
// metadata alongside row counts across the 12 mirrored PostgreSQL tables.
func (r *SyncRepository) GetInstanceInfo(ctx context.Context, workspaceSlug string) (domainsync.InstanceInfo, error) {
	const op = "postgres.SyncRepository.GetInstanceInfo"
	if err := ctx.Err(); err != nil {
		return domainsync.InstanceInfo{}, fmt.Errorf("%s: %w", op, err)
	}
	if r == nil || r.adapter == nil {
		return domainsync.InstanceInfo{}, errs.New(errs.ErrPreconditionFailed, op, "postgres adapter is not initialized")
	}

	meta, err := r.adapter.InstanceRepository().EnsureInstanceID(ctx)
	if err != nil {
		return domainsync.InstanceInfo{}, err
	}

	var (
		scopedWSID *uuid.UUID
		counts     domainsync.EntityCounts
	)
	if err := r.withReadTx(ctx, op, func(runner pgQueryRunner) error {
		var rErr error
		scopedWSID, rErr = resolvePostgresWorkspaceIDBySlug(ctx, op, runner, workspaceSlug)
		if rErr != nil {
			return rErr
		}
		counts, rErr = queryPostgresEntityCounts(ctx, op, runner, scopedWSID)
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

// ExportSnapshot exports all 12 mirrored PostgreSQL tables (optionally restricted
// to workspaceSlug) inside a repeatable-read snapshot transaction.
func (r *SyncRepository) ExportSnapshot(ctx context.Context, workspaceSlug string) (domainsync.InstanceSnapshot, error) {
	const op = "postgres.SyncRepository.ExportSnapshot"
	if err := ctx.Err(); err != nil {
		return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: %w", op, err)
	}
	if r == nil || r.adapter == nil {
		return domainsync.InstanceSnapshot{}, errs.New(errs.ErrPreconditionFailed, op, "postgres adapter is not initialized")
	}

	meta, err := r.adapter.InstanceRepository().EnsureInstanceID(ctx)
	if err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	var snap domainsync.InstanceSnapshot
	if err := r.withReadTx(ctx, op, func(runner pgQueryRunner) error {
		var eErr error
		snap, eErr = exportPostgresSnapshot(ctx, op, runner, meta.InstanceID, workspaceSlug)
		return eErr
	}); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}
	return snap, nil
}

// ImportSnapshot atomically mirrors source's 12 relational tables onto PostgreSQL
// inside scope, preserves target's permanent instance_id, updates peer sync
// metadata, and records one local audit log entry when target holds at least one workspace.
func (r *SyncRepository) ImportSnapshot(
	ctx context.Context,
	scope tx.Scope,
	source domainsync.InstanceSnapshot,
	opts domainsync.ImportOptions,
) (domainsync.RepoImportOutcome, error) {
	const op = "postgres.SyncRepository.ImportSnapshot"
	if err := ctx.Err(); err != nil {
		return domainsync.RepoImportOutcome{}, fmt.Errorf("%s: %w", op, err)
	}
	if r == nil || r.adapter == nil {
		return domainsync.RepoImportOutcome{}, errs.New(errs.ErrPreconditionFailed, op, "postgres adapter is not initialized")
	}

	pgxTx, err := extractPostgresTx(op, scope)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	targetInstanceID, err := ensurePostgresInstanceMetadataInTx(ctx, op, pgxTx)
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
	targetScopeWSIDs, err := resolvePostgresTargetScopeWorkspaces(ctx, op, pgxTx, source, slug)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	beforeSnap, err := exportPostgresSnapshotByWorkspaceIDs(ctx, op, pgxTx, targetInstanceID, slug, targetScopeWSIDs)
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

	if err := guardOutOfScopePostgresActors(ctx, op, pgxTx, slug, targetScopeWSIDs, source.Actors); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	keptWSIDs, keptActorIDs, keptProjectIDs, err := computePostgresKeptIDs(ctx, op, pgxTx, targetScopeWSIDs, source)
	if err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	if err := deletePostgresScopeData(ctx, op, pgxTx, slug == "", targetScopeWSIDs, keptWSIDs, keptActorIDs, keptProjectIDs); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	if err := insertPostgresSnapshotData(ctx, op, pgxTx, source); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := r.adapter.InstanceRepository().RecordSyncMetadata(ctx, scope, source.InstanceID, now); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	if err := recordPostgresSyncAudit(ctx, op, scope, pgxTx, source, opts); err != nil {
		return domainsync.RepoImportOutcome{}, err
	}

	afterScopeWSIDs := make([]uuid.UUID, 0, len(source.Workspaces))
	for _, ws := range source.Workspaces {
		afterScopeWSIDs = append(afterScopeWSIDs, ws.ID)
	}
	afterSnap, err := exportPostgresSnapshotByWorkspaceIDs(ctx, op, pgxTx, targetInstanceID, slug, afterScopeWSIDs)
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

func (r *SyncRepository) withReadTx(ctx context.Context, op string, fn func(pgQueryRunner) error) error {
	pool, _, err := r.adapter.ensurePool(ctx, op)
	if err != nil {
		return err
	}
	readTx, err := pool.BeginTx(ctx, pgx.TxOptions{
		IsoLevel:   pgx.RepeatableRead,
		AccessMode: pgx.ReadOnly,
	})
	if err != nil {
		return fmt.Errorf("%s: begin repeatable-read tx: %w", op, err)
	}
	defer func() { _ = readTx.Rollback(context.Background()) }()
	return fn(readTx)
}

func extractPostgresTx(op string, scope tx.Scope) (pgx.Tx, error) {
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
		if h.PgxTx != nil {
			return h.PgxTx, nil
		}
	case *TxHandle:
		if h != nil && h.PgxTx != nil {
			return h.PgxTx, nil
		}
	default:
		return nil, errs.New(errs.ErrPreconditionFailed, op, fmt.Sprintf("incompatible transaction dialect %q for postgres sync", raw.TxDialect()))
	}
	return nil, errs.New(errs.ErrPreconditionFailed, op, "postgres transaction handle has nil pgx.Tx")
}

func ensurePostgresInstanceMetadataInTx(ctx context.Context, op string, pgxTx pgx.Tx) (uuid.UUID, error) {
	candidateID, vErr := uuid.NewV7()
	if vErr != nil || candidateID == uuid.Nil {
		candidateID = uuid.New()
	}
	now := time.Now().UTC().Truncate(time.Millisecond)
	if _, err := pgxTx.Exec(
		ctx,
		`INSERT INTO instance_metadata (singleton_key, instance_id, created_at, updated_at) VALUES (1, $1, $2, $3) ON CONFLICT (singleton_key) DO NOTHING`,
		candidateID, now, now,
	); err != nil {
		return uuid.Nil, db.MapSQLDriverError(op, err)
	}
	var instanceID uuid.UUID
	if err := pgxTx.QueryRow(ctx, `SELECT instance_id FROM instance_metadata WHERE singleton_key = 1`).Scan(&instanceID); err != nil {
		return uuid.Nil, db.MapSQLDriverError(op, err)
	}
	if instanceID == uuid.Nil {
		return uuid.Nil, fmt.Errorf("%s: invalid instance_id in instance_metadata", op)
	}
	return instanceID, nil
}

func resolvePostgresWorkspaceIDBySlug(ctx context.Context, op string, runner pgQueryRunner, slug string) (*uuid.UUID, error) {
	trimmed := strings.TrimSpace(slug)
	if trimmed == "" {
		return nil, nil
	}
	var wsID uuid.UUID
	err := runner.QueryRow(ctx, `SELECT id FROM workspaces WHERE slug = $1 AND deleted_at IS NULL LIMIT 1`, trimmed).Scan(&wsID)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return nil, errs.New(errs.ErrNotFound, op, fmt.Sprintf("workspace %q not found", trimmed))
		}
		return nil, db.MapSQLDriverError(op, err)
	}
	return &wsID, nil
}

func queryPostgresEntityCounts(ctx context.Context, op string, runner pgQueryRunner, wsID *uuid.UUID) (domainsync.EntityCounts, error) {
	var counts domainsync.EntityCounts
	tables := []struct {
		queryAll    string
		queryScoped string
		dest        *int64
	}{
		{"SELECT COUNT(*) FROM workspaces", "SELECT COUNT(*) FROM workspaces WHERE id = $1", &counts.Workspaces},
		{"SELECT COUNT(*) FROM actors", "SELECT COUNT(*) FROM actors WHERE workspace_id = $1", &counts.Actors},
		{"SELECT COUNT(*) FROM projects", "SELECT COUNT(*) FROM projects WHERE workspace_id = $1", &counts.Projects},
		{"SELECT COUNT(*) FROM project_bindings", "SELECT COUNT(*) FROM project_bindings WHERE workspace_id = $1", &counts.ProjectBindings},
		{"SELECT COUNT(*) FROM workflow_states", "SELECT COUNT(*) FROM workflow_states WHERE workspace_id = $1", &counts.WorkflowStates},
		{"SELECT COUNT(*) FROM labels", "SELECT COUNT(*) FROM labels WHERE workspace_id = $1", &counts.Labels},
		{"SELECT COUNT(*) FROM objectives", "SELECT COUNT(*) FROM objectives WHERE workspace_id = $1", &counts.Objectives},
		{"SELECT COUNT(*) FROM tasks", "SELECT COUNT(*) FROM tasks WHERE workspace_id = $1", &counts.Tasks},
		{"SELECT COUNT(*) FROM task_labels", "SELECT COUNT(*) FROM task_labels WHERE workspace_id = $1", &counts.TaskLabels},
		{"SELECT COUNT(*) FROM task_relations", "SELECT COUNT(*) FROM task_relations WHERE workspace_id = $1", &counts.TaskRelations},
		{"SELECT COUNT(*) FROM task_comments", "SELECT COUNT(*) FROM task_comments WHERE workspace_id = $1", &counts.TaskComments},
		{"SELECT COUNT(*) FROM questions", "SELECT COUNT(*) FROM questions WHERE workspace_id = $1", &counts.Questions},
		{"SELECT COUNT(*) FROM question_tasks", "SELECT COUNT(*) FROM question_tasks WHERE workspace_id = $1", &counts.QuestionTasks},
	}
	for _, tbl := range tables {
		var row pgx.Row
		if wsID != nil {
			row = runner.QueryRow(ctx, tbl.queryScoped, *wsID)
		} else {
			row = runner.QueryRow(ctx, tbl.queryAll)
		}
		if err := row.Scan(tbl.dest); err != nil {
			return domainsync.EntityCounts{}, db.MapSQLDriverError(op, err)
		}
	}
	return counts, nil
}

func exportPostgresSnapshot(
	ctx context.Context,
	op string,
	runner pgQueryRunner,
	instanceID uuid.UUID,
	workspaceSlug string,
) (domainsync.InstanceSnapshot, error) {
	wsID, err := resolvePostgresWorkspaceIDBySlug(ctx, op, runner, workspaceSlug)
	if err != nil {
		return domainsync.InstanceSnapshot{}, err
	}
	if wsID == nil {
		return exportPostgresSnapshotFiltered(ctx, op, runner, instanceID, strings.TrimSpace(workspaceSlug), false, nil)
	}
	return exportPostgresSnapshotFiltered(ctx, op, runner, instanceID, strings.TrimSpace(workspaceSlug), true, []uuid.UUID{*wsID})
}

func exportPostgresSnapshotByWorkspaceIDs(
	ctx context.Context,
	op string,
	runner pgQueryRunner,
	instanceID uuid.UUID,
	workspaceSlug string,
	scopeWSIDs []uuid.UUID,
) (domainsync.InstanceSnapshot, error) {
	if strings.TrimSpace(workspaceSlug) == "" {
		return exportPostgresSnapshotFiltered(ctx, op, runner, instanceID, "", false, nil)
	}
	return exportPostgresSnapshotFiltered(ctx, op, runner, instanceID, strings.TrimSpace(workspaceSlug), true, scopeWSIDs)
}

func exportPostgresSnapshotFiltered(
	ctx context.Context,
	op string,
	runner pgQueryRunner,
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

	wsFilterClause := ""
	wsSelfClause := ""
	if scoped {
		wsFilterClause = " WHERE workspace_id = ANY($1::uuid[])"
		wsSelfClause = " WHERE id = ANY($1::uuid[])"
	}

	queryRows := func(baseSQL, clause string) (pgx.Rows, error) {
		if scoped {
			return runner.Query(ctx, baseSQL+clause, scopeWSIDs)
		}
		return runner.Query(ctx, baseSQL)
	}

	// 1. workspaces
	rows, err := queryRows(`SELECT id, slug, name, description, created_at, updated_at, deleted_at FROM workspaces`, wsSelfClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.WorkspaceRow
		if sErr := rows.Scan(&r.ID, &r.Slug, &r.Name, &r.Description, &r.CreatedAt, &r.UpdatedAt, &r.DeletedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan workspace: %w", op, sErr)
		}
		snap.Workspaces = append(snap.Workspaces, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 2. actors
	rows, err = queryRows(`SELECT id, workspace_id, handle, display_name, kind, harness_hint, capabilities_json, created_at, updated_at, deleted_at FROM actors`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.ActorRow
		var caps []byte
		if sErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.Handle, &r.DisplayName, &r.Kind, &r.HarnessHint, &caps, &r.CreatedAt, &r.UpdatedAt, &r.DeletedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan actor: %w", op, sErr)
		}
		r.CapabilitiesJSON = string(caps)
		snap.Actors = append(snap.Actors, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 3. projects
	rows, err = queryRows(`SELECT id, workspace_id, key_prefix, slug, name, description, status, issue_counter, created_by_actor_id, has_markdown_doc, created_at, updated_at, deleted_at FROM projects`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.ProjectRow
		if sErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.KeyPrefix, &r.Slug, &r.Name, &r.Description, &r.Status, &r.IssueCounter, &r.CreatedByActorID, &r.HasMarkdownDoc, &r.CreatedAt, &r.UpdatedAt, &r.DeletedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan project: %w", op, sErr)
		}
		snap.Projects = append(snap.Projects, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 4. project_bindings
	rows, err = queryRows(`SELECT id, workspace_id, parent_project_id, child_project_id, scope_subpath, created_by_actor_id, created_at, updated_at FROM project_bindings`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.ProjectBindingRow
		if sErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.ParentProjectID, &r.ChildProjectID, &r.ScopeSubpath, &r.CreatedByActorID, &r.CreatedAt, &r.UpdatedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan project_binding: %w", op, sErr)
		}
		snap.ProjectBindings = append(snap.ProjectBindings, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 5. workflow_states
	rows, err = queryRows(`SELECT id, workspace_id, project_id, name, category, position, color, is_default, created_at, updated_at, deleted_at FROM workflow_states`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.WorkflowStateRow
		if sErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.ProjectID, &r.Name, &r.Category, &r.Position, &r.Color, &r.IsDefault, &r.CreatedAt, &r.UpdatedAt, &r.DeletedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan workflow_state: %w", op, sErr)
		}
		snap.WorkflowStates = append(snap.WorkflowStates, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 6. labels
	rows, err = queryRows(`SELECT id, workspace_id, project_id, name, color, description, created_at, updated_at, deleted_at FROM labels`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.LabelRow
		if sErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.ProjectID, &r.Name, &r.Color, &r.Description, &r.CreatedAt, &r.UpdatedAt, &r.DeletedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan label: %w", op, sErr)
		}
		snap.Labels = append(snap.Labels, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 7. objectives
	rows, err = queryRows(`SELECT id, workspace_id, project_id, parent_objective_id, title, description, kind, status, starts_at, target_date, created_by_actor_id, created_at, updated_at, deleted_at, git_branch FROM objectives`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.ObjectiveRow
		if sErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.ProjectID, &r.ParentObjectiveID, &r.Title, &r.Description, &r.Kind, &r.Status, &r.StartsAt, &r.TargetDate, &r.CreatedByActorID, &r.CreatedAt, &r.UpdatedAt, &r.DeletedAt, &r.GitBranch); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan objective: %w", op, sErr)
		}
		snap.Objectives = append(snap.Objectives, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 8. tasks
	rows, err = queryRows(`SELECT id, workspace_id, project_id, objective_id, parent_task_id, state_id, sequence_number, identifier, kind, priority, title, description, acceptance_criteria, estimate_points, reporter_actor_id, assignee_actor_id, claimed_by_actor_id, claim_token, claim_expires_at, completed_at, created_at, updated_at, deleted_at, has_markdown_doc, external_id, last_signal_at, external_provider, external_url, external_status, external_updated_at, last_synced_at, external_content_hash, external_upstream_drifted, git_branch FROM tasks`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.TaskRow
		if sErr := rows.Scan(
			&r.ID, &r.WorkspaceID, &r.ProjectID, &r.ObjectiveID, &r.ParentTaskID, &r.StateID,
			&r.SequenceNumber, &r.Identifier, &r.Kind, &r.Priority, &r.Title, &r.Description,
			&r.AcceptanceCriteria, &r.EstimatePoints, &r.ReporterActorID, &r.AssigneeActorID,
			&r.ClaimedByActorID, &r.ClaimToken, &r.ClaimExpiresAt, &r.CompletedAt,
			&r.CreatedAt, &r.UpdatedAt, &r.DeletedAt, &r.HasMarkdownDoc, &r.ExternalID, &r.LastSignalAt,
			&r.ExternalProvider, &r.ExternalURL, &r.ExternalStatus, &r.ExternalUpdatedAt,
			&r.LastSyncedAt, &r.ExternalContentHash, &r.ExternalUpstreamDrifted, &r.GitBranch,
		); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan task: %w", op, sErr)
		}
		snap.Tasks = append(snap.Tasks, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 9. task_labels
	rows, err = queryRows(`SELECT workspace_id, task_id, label_id, created_at FROM task_labels`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.TaskLabelRow
		if sErr := rows.Scan(&r.WorkspaceID, &r.TaskID, &r.LabelID, &r.CreatedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan task_label: %w", op, sErr)
		}
		snap.TaskLabels = append(snap.TaskLabels, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 10. task_relations
	rows, err = queryRows(`SELECT id, workspace_id, source_task_id, target_task_id, relation_type, created_by_actor_id, created_at FROM task_relations`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.TaskRelationRow
		if sErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.SourceTaskID, &r.TargetTaskID, &r.RelationType, &r.CreatedByActorID, &r.CreatedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan task_relation: %w", op, sErr)
		}
		snap.TaskRelations = append(snap.TaskRelations, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 11. task_comments
	rows, err = queryRows(`SELECT id, workspace_id, task_id, author_actor_id, kind, body, metadata_json, created_at, updated_at, deleted_at FROM task_comments`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.TaskCommentRow
		var metaBytes []byte
		if sErr := rows.Scan(&r.ID, &r.WorkspaceID, &r.TaskID, &r.AuthorActorID, &r.Kind, &r.Body, &metaBytes, &r.CreatedAt, &r.UpdatedAt, &r.DeletedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan task_comment: %w", op, sErr)
		}
		r.MetadataJSON = string(metaBytes)
		snap.TaskComments = append(snap.TaskComments, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 12. questions
	rows, err = queryRows(`SELECT id, workspace_id, project_id, objective_id, task_id, sequence_number, identifier, title, context, status, priority_rank, answer, answer_mode, options_json, allow_custom_answer, selected_option_ids_json, asked_by_actor_id, answered_by_actor_id, answered_at, submitted_at, submitted_note, external_provider, external_task_id, external_comment_id, external_comment_url, external_replies_json, external_last_synced_at, created_at, updated_at, deleted_at, git_branch FROM questions`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.QuestionRow
		if sErr := rows.Scan(
			&r.ID, &r.WorkspaceID, &r.ProjectID, &r.ObjectiveID, &r.TaskID,
			&r.SequenceNumber, &r.Identifier, &r.Title, &r.Context, &r.Status,
			&r.PriorityRank, &r.Answer,
			&r.AnswerMode, &r.OptionsJSON, &r.AllowCustomAnswer, &r.SelectedOptionIDsJSON,
			&r.AskedByActorID, &r.AnsweredByActorID,
			&r.AnsweredAt, &r.SubmittedAt, &r.SubmittedNote,
			&r.ExternalProvider, &r.ExternalTaskID, &r.ExternalCommentID,
			&r.ExternalCommentURL, &r.ExternalRepliesJSON, &r.ExternalLastSyncedAt,
			&r.CreatedAt, &r.UpdatedAt, &r.DeletedAt, &r.GitBranch,
		); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan question: %w", op, sErr)
		}
		snap.Questions = append(snap.Questions, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	// 13. question_tasks
	rows, err = queryRows(`SELECT workspace_id, question_id, task_id, created_at FROM question_tasks`, wsFilterClause)
	if err != nil {
		return domainsync.InstanceSnapshot{}, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var r domainsync.QuestionTaskRow
		if sErr := rows.Scan(&r.WorkspaceID, &r.QuestionID, &r.TaskID, &r.CreatedAt); sErr != nil {
			rows.Close()
			return domainsync.InstanceSnapshot{}, fmt.Errorf("%s: scan question_task: %w", op, sErr)
		}
		snap.QuestionTasks = append(snap.QuestionTasks, r)
	}
	if err := finishPgxRows(op, rows); err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	return domainsync.NormalizeSnapshot(snap), nil
}

func resolvePostgresTargetScopeWorkspaces(
	ctx context.Context,
	op string,
	pgxTx pgx.Tx,
	source domainsync.InstanceSnapshot,
	slug string,
) ([]uuid.UUID, error) {
	wsSet := make(map[uuid.UUID]struct{})
	if slug == "" {
		rows, err := pgxTx.Query(ctx, `SELECT id FROM workspaces`)
		if err != nil {
			return nil, db.MapSQLDriverError(op, err)
		}
		for rows.Next() {
			var id uuid.UUID
			if sErr := rows.Scan(&id); sErr != nil {
				rows.Close()
				return nil, sErr
			}
			if id != uuid.Nil {
				wsSet[id] = struct{}{}
			}
		}
		if err := finishPgxRows(op, rows); err != nil {
			return nil, err
		}
		return sortedUUIDSlice(wsSet), nil
	}

	if len(source.Workspaces) > 0 {
		srcWS := source.Workspaces[0]
		var existingSlug string
		var existingDel *time.Time
		err := pgxTx.QueryRow(ctx, `SELECT slug, deleted_at FROM workspaces WHERE id = $1`, srcWS.ID).Scan(&existingSlug, &existingDel)
		if err == nil {
			if existingDel == nil && existingSlug != slug {
				return nil, errs.New(errs.ErrConflict, op, fmt.Sprintf("source workspace %s conflicts with active target workspace slug %q", srcWS.ID, existingSlug))
			}
			wsSet[srcWS.ID] = struct{}{}
		} else if !errors.Is(err, pgx.ErrNoRows) {
			return nil, db.MapSQLDriverError(op, err)
		}
	}

	rows, err := pgxTx.Query(ctx, `SELECT id FROM workspaces WHERE slug = $1 AND deleted_at IS NULL`, slug)
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	for rows.Next() {
		var id uuid.UUID
		if sErr := rows.Scan(&id); sErr != nil {
			rows.Close()
			return nil, sErr
		}
		if id != uuid.Nil {
			wsSet[id] = struct{}{}
		}
	}
	if err := finishPgxRows(op, rows); err != nil {
		return nil, err
	}
	return sortedUUIDSlice(wsSet), nil
}

func guardOutOfScopePostgresActors(
	ctx context.Context,
	op string,
	pgxTx pgx.Tx,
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
	var cnt int64
	var err error
	if len(targetScopeWSIDs) > 0 {
		err = pgxTx.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM actors WHERE id = ANY($1::uuid[]) AND NOT (workspace_id = ANY($2::uuid[]))`,
			srcActorIDs, targetScopeWSIDs,
		).Scan(&cnt)
	} else {
		err = pgxTx.QueryRow(
			ctx,
			`SELECT COUNT(*) FROM actors WHERE id = ANY($1::uuid[])`,
			srcActorIDs,
		).Scan(&cnt)
	}
	if err != nil {
		return db.MapSQLDriverError(op, err)
	}
	if cnt > 0 {
		return errs.New(errs.ErrConflict, op, "source actor primary key conflicts with another workspace on target")
	}
	return nil
}

func computePostgresKeptIDs(
	ctx context.Context,
	op string,
	pgxTx pgx.Tx,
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

	rows, err := pgxTx.Query(ctx, `SELECT id FROM actors WHERE workspace_id = ANY($1::uuid[])`, targetScopeWSIDs)
	if err != nil {
		return nil, nil, nil, db.MapSQLDriverError(op, err)
	}
	tgtActorSet := make(map[uuid.UUID]struct{})
	for rows.Next() {
		var id uuid.UUID
		if sErr := rows.Scan(&id); sErr != nil {
			rows.Close()
			return nil, nil, nil, sErr
		}
		tgtActorSet[id] = struct{}{}
	}
	if err := finishPgxRows(op, rows); err != nil {
		return nil, nil, nil, err
	}
	for _, a := range source.Actors {
		if _, ok := tgtActorSet[a.ID]; ok {
			keptActors = append(keptActors, a.ID)
		}
	}

	projRows, err := pgxTx.Query(ctx, `SELECT id FROM projects WHERE workspace_id = ANY($1::uuid[])`, targetScopeWSIDs)
	if err != nil {
		return nil, nil, nil, db.MapSQLDriverError(op, err)
	}
	tgtProjSet := make(map[uuid.UUID]struct{})
	for projRows.Next() {
		var id uuid.UUID
		if sErr := projRows.Scan(&id); sErr != nil {
			projRows.Close()
			return nil, nil, nil, sErr
		}
		tgtProjSet[id] = struct{}{}
	}
	if err := finishPgxRows(op, projRows); err != nil {
		return nil, nil, nil, err
	}
	for _, p := range source.Projects {
		if _, ok := tgtProjSet[p.ID]; ok {
			keptProjects = append(keptProjects, p.ID)
		}
	}
	return keptWS, keptActors, keptProjects, nil
}

func deletePostgresScopeData(
	ctx context.Context,
	op string,
	pgxTx pgx.Tx,
	fullInstance bool,
	targetScopeWSIDs []uuid.UUID,
	keptWSIDs []uuid.UUID,
	keptActorIDs []uuid.UUID,
	keptProjectIDs []uuid.UUID,
) error {
	if !fullInstance && len(targetScopeWSIDs) == 0 {
		return nil
	}

	execScoped := func(baseSQL, scopedWhere string) error {
		var err error
		if fullInstance {
			_, err = pgxTx.Exec(ctx, baseSQL)
		} else {
			_, err = pgxTx.Exec(ctx, baseSQL+scopedWhere, targetScopeWSIDs)
		}
		if err != nil {
			return db.MapSQLDriverError(op, err)
		}
		return nil
	}

	// 1. Unlink local audit_logs and dsl_execution_batches from stale actors before actor deletion.
	if fullInstance {
		if len(keptActorIDs) > 0 {
			if _, err := pgxTx.Exec(ctx, `UPDATE audit_logs SET actor_id = NULL WHERE actor_id IS NOT NULL AND NOT (actor_id = ANY($1::uuid[]))`, keptActorIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
			if _, err := pgxTx.Exec(ctx, `UPDATE dsl_execution_batches SET actor_id = NULL WHERE actor_id IS NOT NULL AND NOT (actor_id = ANY($1::uuid[]))`, keptActorIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := pgxTx.Exec(ctx, `UPDATE audit_logs SET actor_id = NULL WHERE actor_id IS NOT NULL`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
			if _, err := pgxTx.Exec(ctx, `UPDATE dsl_execution_batches SET actor_id = NULL WHERE actor_id IS NOT NULL`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	} else {
		if len(keptActorIDs) > 0 {
			if _, err := pgxTx.Exec(ctx, `UPDATE audit_logs SET actor_id = NULL WHERE workspace_id = ANY($1::uuid[]) AND actor_id IS NOT NULL AND NOT (actor_id = ANY($2::uuid[]))`, targetScopeWSIDs, keptActorIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
			if _, err := pgxTx.Exec(ctx, `UPDATE dsl_execution_batches SET actor_id = NULL WHERE workspace_id = ANY($1::uuid[]) AND actor_id IS NOT NULL AND NOT (actor_id = ANY($2::uuid[]))`, targetScopeWSIDs, keptActorIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := pgxTx.Exec(ctx, `UPDATE audit_logs SET actor_id = NULL WHERE workspace_id = ANY($1::uuid[]) AND actor_id IS NOT NULL`, targetScopeWSIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
			if _, err := pgxTx.Exec(ctx, `UPDATE dsl_execution_batches SET actor_id = NULL WHERE workspace_id = ANY($1::uuid[]) AND actor_id IS NOT NULL`, targetScopeWSIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 2. Delete child tables in strict reverse topological FK order.
	stmts := []struct {
		base   string
		scoped string
	}{
		{`DELETE FROM question_tasks`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`DELETE FROM questions`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`DELETE FROM task_comments`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`DELETE FROM task_relations`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`DELETE FROM task_labels`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`UPDATE tasks SET parent_task_id = NULL`, ` WHERE workspace_id = ANY($1::uuid[]) AND parent_task_id IS NOT NULL`},
		{`DELETE FROM tasks`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`UPDATE objectives SET parent_objective_id = NULL`, ` WHERE workspace_id = ANY($1::uuid[]) AND parent_objective_id IS NOT NULL`},
		{`DELETE FROM objectives`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`DELETE FROM labels`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`DELETE FROM workflow_states`, ` WHERE workspace_id = ANY($1::uuid[])`},
		{`DELETE FROM project_bindings`, ` WHERE workspace_id = ANY($1::uuid[])`},
	}
	for _, st := range stmts {
		if err := execScoped(st.base, st.scoped); err != nil {
			return err
		}
	}

	// Preserve kept projects across sync so local non-exported FKs (such as tracker_project_bindings)
	// are not cascade-deleted, and detach stale created_by_actor_id references prior to actor cleanup.
	if err := execScoped(`UPDATE projects SET created_by_actor_id = NULL`, ` WHERE workspace_id = ANY($1::uuid[])`); err != nil {
		return err
	}
	if fullInstance {
		if len(keptProjectIDs) > 0 {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM projects WHERE NOT (id = ANY($1::uuid[]))`, keptProjectIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM projects`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	} else {
		if len(keptProjectIDs) > 0 {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM projects WHERE workspace_id = ANY($1::uuid[]) AND NOT (id = ANY($2::uuid[]))`, targetScopeWSIDs, keptProjectIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM projects WHERE workspace_id = ANY($1::uuid[])`, targetScopeWSIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 3. Delete stale actors and stale workspaces outside kept sets.
	if fullInstance {
		if len(keptActorIDs) > 0 {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM actors WHERE NOT (id = ANY($1::uuid[]))`, keptActorIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM actors`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
		if len(keptWSIDs) > 0 {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM workspaces WHERE NOT (id = ANY($1::uuid[]))`, keptWSIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM workspaces`); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	} else {
		if len(keptActorIDs) > 0 {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM actors WHERE workspace_id = ANY($1::uuid[]) AND NOT (id = ANY($2::uuid[]))`, targetScopeWSIDs, keptActorIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM actors WHERE workspace_id = ANY($1::uuid[])`, targetScopeWSIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
		if len(keptWSIDs) > 0 {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1::uuid[]) AND NOT (id = ANY($2::uuid[]))`, targetScopeWSIDs, keptWSIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		} else {
			if _, err := pgxTx.Exec(ctx, `DELETE FROM workspaces WHERE id = ANY($1::uuid[])`, targetScopeWSIDs); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 4. Temporarily de-conflict kept workspace slugs, project slugs/prefixes, & actor handles before upsert.
	if len(keptWSIDs) > 0 {
		if _, err := pgxTx.Exec(ctx, `UPDATE workspaces SET slug = '__sync_tmp_' || id::text WHERE id = ANY($1::uuid[])`, keptWSIDs); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	if len(keptProjectIDs) > 0 {
		if _, err := pgxTx.Exec(ctx, `UPDATE projects SET slug = '__sync_tmp_' || id::text, key_prefix = '__sync_tmp_' || id::text WHERE id = ANY($1::uuid[])`, keptProjectIDs); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	if len(keptActorIDs) > 0 {
		if _, err := pgxTx.Exec(ctx, `UPDATE actors SET handle = '__sync_tmp_' || id::text WHERE id = ANY($1::uuid[])`, keptActorIDs); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	return nil
}

func insertPostgresSnapshotData(ctx context.Context, op string, pgxTx pgx.Tx, s domainsync.InstanceSnapshot) error {
	// 1. workspaces
	for _, r := range s.Workspaces {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO workspaces (id, slug, name, description, created_at, updated_at, deleted_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
			ON CONFLICT (id) DO UPDATE SET
				slug = EXCLUDED.slug,
				name = EXCLUDED.name,
				description = EXCLUDED.description,
				created_at = EXCLUDED.created_at,
				updated_at = EXCLUDED.updated_at,
				deleted_at = EXCLUDED.deleted_at
		`,
			r.ID, r.Slug, r.Name, r.Description,
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 2. actors
	for _, r := range s.Actors {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO actors (id, workspace_id, handle, display_name, kind, harness_hint, capabilities_json, created_at, updated_at, deleted_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10)
			ON CONFLICT (id) DO UPDATE SET
				workspace_id = EXCLUDED.workspace_id,
				handle = EXCLUDED.handle,
				display_name = EXCLUDED.display_name,
				kind = EXCLUDED.kind,
				harness_hint = EXCLUDED.harness_hint,
				capabilities_json = EXCLUDED.capabilities_json,
				created_at = EXCLUDED.created_at,
				updated_at = EXCLUDED.updated_at,
				deleted_at = EXCLUDED.deleted_at
		`,
			r.ID, r.WorkspaceID, r.Handle, r.DisplayName, r.Kind, r.HarnessHint,
			[]byte(domainsync.CanonicalizeJSON(r.CapabilitiesJSON)),
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 3. projects
	for _, r := range s.Projects {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO projects (id, workspace_id, key_prefix, slug, name, description, status, issue_counter, created_by_actor_id, created_at, updated_at, deleted_at, has_markdown_doc)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13)
			ON CONFLICT (id) DO UPDATE SET
				workspace_id = EXCLUDED.workspace_id,
				key_prefix = EXCLUDED.key_prefix,
				slug = EXCLUDED.slug,
				name = EXCLUDED.name,
				description = EXCLUDED.description,
				status = EXCLUDED.status,
				issue_counter = EXCLUDED.issue_counter,
				created_by_actor_id = EXCLUDED.created_by_actor_id,
				created_at = EXCLUDED.created_at,
				updated_at = EXCLUDED.updated_at,
				deleted_at = EXCLUDED.deleted_at,
				has_markdown_doc = EXCLUDED.has_markdown_doc
		`,
			r.ID, r.WorkspaceID, r.KeyPrefix, r.Slug, r.Name, r.Description,
			r.Status, r.IssueCounter, r.CreatedByActorID,
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt),
			r.HasMarkdownDoc,
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 4. project_bindings
	for _, r := range s.ProjectBindings {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO project_bindings (id, workspace_id, parent_project_id, child_project_id, scope_subpath, created_by_actor_id, created_at, updated_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8)
		`,
			r.ID, r.WorkspaceID, r.ParentProjectID, r.ChildProjectID,
			r.ScopeSubpath, r.CreatedByActorID,
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 5. workflow_states
	for _, r := range s.WorkflowStates {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO workflow_states (id, workspace_id, project_id, name, category, position, color, is_default, created_at, updated_at, deleted_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11)
		`,
			r.ID, r.WorkspaceID, r.ProjectID, r.Name, r.Category,
			r.Position, r.Color, r.IsDefault,
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 6. labels
	for _, r := range s.Labels {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO labels (id, workspace_id, project_id, name, color, description, created_at, updated_at, deleted_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9)
		`,
			r.ID, r.WorkspaceID, r.ProjectID, r.Name, r.Color, r.Description,
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 7. objectives (2-pass for arbitrary parent trees).
	for _, r := range s.Objectives {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO objectives (id, workspace_id, project_id, parent_objective_id, title, description, kind, status, starts_at, target_date, created_by_actor_id, created_at, updated_at, deleted_at, git_branch)
			VALUES ($1, $2, $3, NULL, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14)
		`,
			r.ID, r.WorkspaceID, r.ProjectID, r.Title, r.Description, r.Kind, r.Status,
			domainsync.CanonicalizeTimePtr(r.StartsAt), domainsync.CanonicalizeTimePtr(r.TargetDate),
			r.CreatedByActorID, pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt), r.GitBranch,
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	for _, r := range s.Objectives {
		if r.ParentObjectiveID != nil && *r.ParentObjectiveID != uuid.Nil {
			if _, err := pgxTx.Exec(ctx, `UPDATE objectives SET parent_objective_id = $1 WHERE id = $2`, *r.ParentObjectiveID, r.ID); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 8. tasks (2-pass for arbitrary subtask trees).
	for _, r := range s.Tasks {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO tasks (
				id, workspace_id, project_id, objective_id, parent_task_id, state_id,
				sequence_number, identifier, kind, priority, title, description,
				acceptance_criteria, estimate_points, reporter_actor_id, assignee_actor_id,
				claimed_by_actor_id, claim_token, claim_expires_at, completed_at,
				created_at, updated_at, deleted_at, has_markdown_doc, external_id, last_signal_at,
				external_provider, external_url, external_status, external_updated_at,
				last_synced_at, external_content_hash, external_upstream_drifted, git_branch
			) VALUES ($1, $2, $3, $4, NULL, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32, $33)
		`,
			r.ID, r.WorkspaceID, r.ProjectID, r.ObjectiveID, r.StateID,
			r.SequenceNumber, r.Identifier, r.Kind, r.Priority, r.Title, r.Description,
			r.AcceptanceCriteria, r.EstimatePoints, r.ReporterActorID, r.AssigneeActorID,
			r.ClaimedByActorID, r.ClaimToken,
			domainsync.CanonicalizeTimePtr(r.ClaimExpiresAt), domainsync.CanonicalizeTimePtr(r.CompletedAt),
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt),
			r.HasMarkdownDoc, r.ExternalID, domainsync.CanonicalizeTimePtr(r.LastSignalAt),
			r.ExternalProvider, r.ExternalURL, r.ExternalStatus, domainsync.CanonicalizeTimePtr(r.ExternalUpdatedAt),
			domainsync.CanonicalizeTimePtr(r.LastSyncedAt), r.ExternalContentHash, r.ExternalUpstreamDrifted, r.GitBranch,
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	for _, r := range s.Tasks {
		if r.ParentTaskID != nil && *r.ParentTaskID != uuid.Nil {
			if _, err := pgxTx.Exec(ctx, `UPDATE tasks SET parent_task_id = $1 WHERE id = $2`, *r.ParentTaskID, r.ID); err != nil {
				return db.MapSQLDriverError(op, err)
			}
		}
	}

	// 9. task_labels
	for _, r := range s.TaskLabels {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO task_labels (workspace_id, task_id, label_id, created_at)
			VALUES ($1, $2, $3, $4)
		`,
			r.WorkspaceID, r.TaskID, r.LabelID, pgTimestampReq(r.CreatedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 10. task_relations
	for _, r := range s.TaskRelations {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO task_relations (id, workspace_id, source_task_id, target_task_id, relation_type, created_by_actor_id, created_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7)
		`,
			r.ID, r.WorkspaceID, r.SourceTaskID, r.TargetTaskID,
			r.RelationType, r.CreatedByActorID, pgTimestampReq(r.CreatedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 11. task_comments
	for _, r := range s.TaskComments {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO task_comments (id, workspace_id, task_id, author_actor_id, kind, body, metadata_json, created_at, updated_at, deleted_at)
			VALUES ($1, $2, $3, $4, $5, $6, $7::jsonb, $8, $9, $10)
		`,
			r.ID, r.WorkspaceID, r.TaskID, r.AuthorActorID,
			r.Kind, r.Body, []byte(domainsync.CanonicalizeJSON(r.MetadataJSON)),
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt),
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
		allowCustom := true
		if mode != "text" {
			allowCustom = r.AllowCustomAnswer
		}
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO questions (
				id, workspace_id, project_id, objective_id, task_id, sequence_number, identifier,
				title, context, status, priority_rank, answer,
				answer_mode, options_json, allow_custom_answer, selected_option_ids_json,
				asked_by_actor_id, answered_by_actor_id,
				answered_at, submitted_at, submitted_note,
				external_provider, external_task_id, external_comment_id,
				external_comment_url, external_replies_json, external_last_synced_at,
				created_at, updated_at, deleted_at, git_branch
			) VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31)
		`,
			r.ID, r.WorkspaceID, r.ProjectID,
			r.ObjectiveID, r.TaskID, r.SequenceNumber, r.Identifier,
			r.Title, r.Context, r.Status, r.PriorityRank, r.Answer,
			mode, optsJSON, allowCustom, selJSON,
			r.AskedByActorID, r.AnsweredByActorID,
			domainsync.CanonicalizeTimePtr(r.AnsweredAt),
			domainsync.CanonicalizeTimePtr(r.SubmittedAt), r.SubmittedNote,
			r.ExternalProvider, r.ExternalTaskID, r.ExternalCommentID,
			r.ExternalCommentURL, extRepliesJSON, domainsync.CanonicalizeTimePtr(r.ExternalLastSyncedAt),
			pgTimestampReq(r.CreatedAt), pgTimestampReq(r.UpdatedAt), domainsync.CanonicalizeTimePtr(r.DeletedAt), r.GitBranch,
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}

	// 13. question_tasks
	for _, r := range s.QuestionTasks {
		if _, err := pgxTx.Exec(ctx, `
			INSERT INTO question_tasks (workspace_id, question_id, task_id, created_at)
			VALUES ($1, $2, $3, $4)
		`,
			r.WorkspaceID, r.QuestionID, r.TaskID, pgTimestampReq(r.CreatedAt),
		); err != nil {
			return db.MapSQLDriverError(op, err)
		}
	}
	return nil
}

func recordPostgresSyncAudit(
	ctx context.Context,
	op string,
	scope tx.Scope,
	pgxTx pgx.Tx,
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

	if _, err := pgxTx.Exec(ctx, `
		INSERT INTO audit_logs (id, workspace_id, actor_id, action, resource_type, resource_id, old_values_json, new_values_json)
		VALUES ($1, $2, NULL, $3, 'sync_import', $4, NULL, $5::jsonb)
	`,
		uuid.New(), auditWSID, string(tx.AuditActionBatchExec), source.InstanceID.String(), summaryBytes,
	); err != nil {
		return db.MapSQLDriverError(op, err)
	}
	return nil
}

func finishPgxRows(op string, rows pgx.Rows) error {
	rows.Close()
	if err := rows.Err(); err != nil {
		return db.MapSQLDriverError(op, err)
	}
	return nil
}

func pgTimestampReq(t time.Time) time.Time {
	if t.IsZero() {
		return time.Now().UTC().Truncate(time.Millisecond)
	}
	return t.UTC().Truncate(time.Millisecond)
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
