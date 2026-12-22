// File tracker_repo.go implements `tracker.Repository` over SQLite using sqlcgen queries.
package sqlite

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite/sqlcgen"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// TrackerRepository implements `tracker.Repository` over SQLite using sqlcgen queries.
type TrackerRepository struct {
	adapter *Adapter
	scoped  bool
	scope   tx.Scope
}

var _ tracker.Repository = (*TrackerRepository)(nil)

// WithScope binds tracker repository operations to an active ACID SQLite transaction scope.
func (r *TrackerRepository) WithScope(scope tx.Scope) tracker.Repository {
	return &TrackerRepository{
		adapter: r.adapter,
		scoped:  true,
		scope:   scope,
	}
}

func mapSQLiteTrackerConnection(row sqlcgen.TrackerConnection) (tracker.Connection, error) {
	id, err := uuid.Parse(row.ID)
	if err != nil {
		return tracker.Connection{}, err
	}
	wsID, err := uuid.Parse(row.WorkspaceID)
	if err != nil {
		return tracker.Connection{}, err
	}
	return tracker.Connection{
		ID:                  id,
		WorkspaceID:         wsID,
		Provider:            tracker.ProviderKind(strings.TrimSpace(row.Provider)),
		DisplayName:         row.DisplayName,
		APIToken:            row.ApiToken,
		APIBaseURL:          row.ApiBaseUrl,
		DefaultTeamID:       row.DefaultTeamID,
		DefaultTeamName:     row.DefaultTeamName,
		Enabled:             row.Enabled != 0,
		PollIntervalSeconds: int32(row.PollIntervalSeconds),
		LastTestedAt:        db.ParseSQLiteTimePtr(row.LastTestedAt),
		LastError:           row.LastError,
		CreatedAt:           db.ParseSQLiteTime(row.CreatedAt),
		UpdatedAt:           db.ParseSQLiteTime(row.UpdatedAt),
		DeletedAt:           db.ParseSQLiteTimePtr(row.DeletedAt),
	}, nil
}

func mapSQLiteTrackerBinding(row sqlcgen.TrackerProjectBinding) (tracker.ProjectBinding, error) {
	id, err := uuid.Parse(row.ID)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	wsID, err := uuid.Parse(row.WorkspaceID)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	projID, err := uuid.Parse(row.ProjectID)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	connID, err := uuid.Parse(row.ConnectionID)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	return tracker.ProjectBinding{
		ID:                  id,
		WorkspaceID:         wsID,
		ProjectID:           projID,
		ConnectionID:        connID,
		Provider:            tracker.ProviderKind(strings.TrimSpace(row.Provider)),
		ScopeKind:           normalizeBindingScope(row.ScopeKind),
		ExternalTeamID:      row.ExternalTeamID,
		ExternalSpaceID:     row.ExternalSpaceID,
		ExternalSpaceName:   row.ExternalSpaceName,
		ExternalFolderID:    row.ExternalFolderID,
		ExternalFolderName:  row.ExternalFolderName,
		ExternalListID:      row.ExternalListID,
		ExternalListName:    row.ExternalListName,
		SyncDirection:       tracker.SyncDirection(row.SyncDirection),
		OnlyAssignedToMe:    row.OnlyAssignedToMe != 0,
		IncludeClosed:       row.IncludeClosed != 0,
		AutoArchiveUpstream: row.AutoArchiveUpstream != 0,
		StatusMapping:       tracker.DecodeStatusMappingJSON(row.StatusMapJson),
		LastCursorMS:        row.LastCursorMs,
		SyncState:           tracker.DecodeBindingSyncStateJSON(row.SyncStateJson),
		LastSyncedAt:        db.ParseSQLiteTimePtr(row.LastSyncedAt),
		LastSyncStatus:      tracker.SyncStatus(row.LastSyncStatus),
		LastSyncSummary:     tracker.DecodeSyncSummaryJSON(row.LastSyncSummaryJson),
		LastSyncError:       row.LastSyncError,
		Enabled:             row.Enabled != 0,
		CreatedAt:           db.ParseSQLiteTime(row.CreatedAt),
		UpdatedAt:           db.ParseSQLiteTime(row.UpdatedAt),
		DeletedAt:           db.ParseSQLiteTimePtr(row.DeletedAt),
	}, nil
}

func normalizeBindingScope(raw string) tracker.BindingScope {
	if s := tracker.BindingScope(strings.TrimSpace(raw)); s.IsValid() {
		return s
	}
	return tracker.BindingScopeList
}

// CreateConnection inserts a new workspace external tracker connection row into SQLite.
func (r *TrackerRepository) CreateConnection(ctx context.Context, conn tracker.Connection) error {
	const op = "sqlite.TrackerRepository.CreateConnection"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()

	_, err = q.CreateTrackerConnection(ctx, sqlcgen.CreateTrackerConnectionParams{
		ID:                  conn.ID.String(),
		WorkspaceID:         conn.WorkspaceID.String(),
		Provider:            string(conn.Provider),
		DisplayName:         conn.DisplayName,
		ApiToken:            conn.APIToken,
		ApiBaseUrl:          conn.APIBaseURL,
		DefaultTeamID:       conn.DefaultTeamID,
		DefaultTeamName:     conn.DefaultTeamName,
		Enabled:             db.BoolToSQLiteInt(conn.Enabled),
		PollIntervalSeconds: int64(conn.PollIntervalSeconds),
		LastTestedAt:        db.FormatSQLiteTimePtr(conn.LastTestedAt),
		LastError:           conn.LastError,
	})
	return db.MapSQLDriverError(op, err)
}

// GetConnectionByID loads an active connection by (workspaceID, connID).
func (r *TrackerRepository) GetConnectionByID(ctx context.Context, workspaceID, connID uuid.UUID) (tracker.Connection, error) {
	const op = "sqlite.TrackerRepository.GetConnectionByID"
	if err := ctx.Err(); err != nil {
		return tracker.Connection{}, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.Connection{}, err
	}
	row, err := q.GetTrackerConnectionByID(ctx, sqlcgen.GetTrackerConnectionByIDParams{
		WorkspaceID: workspaceID.String(),
		ID:          connID.String(),
	})
	if err != nil {
		return tracker.Connection{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteTrackerConnection(row)
}

// GetConnectionByProvider loads an active connection by (workspaceID, provider).
func (r *TrackerRepository) GetConnectionByProvider(ctx context.Context, workspaceID uuid.UUID, provider tracker.ProviderKind) (tracker.Connection, error) {
	const op = "sqlite.TrackerRepository.GetConnectionByProvider"
	if err := ctx.Err(); err != nil {
		return tracker.Connection{}, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.Connection{}, err
	}
	row, err := q.GetTrackerConnectionByProvider(ctx, sqlcgen.GetTrackerConnectionByProviderParams{
		WorkspaceID: workspaceID.String(),
		Provider:    string(provider),
	})
	if err != nil {
		return tracker.Connection{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteTrackerConnection(row)
}

// ListConnectionsByWorkspace returns all active tracker connections within workspaceID.
func (r *TrackerRepository) ListConnectionsByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]tracker.Connection, error) {
	const op = "sqlite.TrackerRepository.ListConnectionsByWorkspace"
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListTrackerConnectionsByWorkspace(ctx, workspaceID.String())
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]tracker.Connection, 0, len(rows))
	for _, row := range rows {
		mapped, mErr := mapSQLiteTrackerConnection(row)
		if mErr != nil {
			return nil, mErr
		}
		out = append(out, mapped)
	}
	return out, nil
}

// ListPollableConnections returns all active enabled connections with background polling enabled across workspaces.
func (r *TrackerRepository) ListPollableConnections(ctx context.Context) ([]tracker.Connection, error) {
	const op = "sqlite.TrackerRepository.ListPollableConnections"
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListPollableTrackerConnections(ctx)
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]tracker.Connection, 0, len(rows))
	for _, row := range rows {
		mapped, mErr := mapSQLiteTrackerConnection(row)
		if mErr != nil {
			return nil, mErr
		}
		out = append(out, mapped)
	}
	return out, nil
}

// UpdateConnection persists configuration, credential, and polling updates on an active connection.
func (r *TrackerRepository) UpdateConnection(ctx context.Context, conn tracker.Connection) error {
	const op = "sqlite.TrackerRepository.UpdateConnection"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()

	_, err = q.UpdateTrackerConnection(ctx, sqlcgen.UpdateTrackerConnectionParams{
		DisplayName:         conn.DisplayName,
		ApiToken:            conn.APIToken,
		ApiBaseUrl:          conn.APIBaseURL,
		DefaultTeamID:       conn.DefaultTeamID,
		DefaultTeamName:     conn.DefaultTeamName,
		Enabled:             db.BoolToSQLiteInt(conn.Enabled),
		PollIntervalSeconds: int64(conn.PollIntervalSeconds),
		LastTestedAt:        db.FormatSQLiteTimePtr(conn.LastTestedAt),
		LastError:           conn.LastError,
		WorkspaceID:         conn.WorkspaceID.String(),
		ID:                  conn.ID.String(),
	})
	return db.MapSQLDriverError(op, err)
}

// UpdateConnectionTestResult updates credential verification timestamp, error message, and default team info.
func (r *TrackerRepository) UpdateConnectionTestResult(
	ctx context.Context,
	workspaceID, connID uuid.UUID,
	testedAt time.Time,
	lastErr, defaultTeamID, defaultTeamName string,
) (tracker.Connection, error) {
	const op = "sqlite.TrackerRepository.UpdateConnectionTestResult"
	if err := ctx.Err(); err != nil {
		return tracker.Connection{}, fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.Connection{}, err
	}
	defer release()

	utc := testedAt.UTC()
	row, err := q.UpdateTrackerConnectionTestResult(ctx, sqlcgen.UpdateTrackerConnectionTestResultParams{
		LastTestedAt:    db.FormatSQLiteTimePtr(&utc),
		LastError:       lastErr,
		DefaultTeamID:   defaultTeamID,
		DefaultTeamName: defaultTeamName,
		WorkspaceID:     workspaceID.String(),
		ID:              connID.String(),
	})
	if err != nil {
		return tracker.Connection{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteTrackerConnection(row)
}

// SoftDeleteConnection marks an active connection as deleted.
func (r *TrackerRepository) SoftDeleteConnection(ctx context.Context, workspaceID, connID uuid.UUID) error {
	const op = "sqlite.TrackerRepository.SoftDeleteConnection"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()

	rows, err := q.SoftDeleteTrackerConnection(ctx, sqlcgen.SoftDeleteTrackerConnectionParams{
		WorkspaceID: workspaceID.String(),
		ID:          connID.String(),
	})
	if err != nil {
		return db.MapSQLDriverError(op, err)
	}
	if rows == 0 {
		return errs.New(errs.ErrNotFound, op, "tracker connection not found")
	}
	return nil
}

// CreateBinding inserts a new per-project external list binding row into SQLite.
func (r *TrackerRepository) CreateBinding(ctx context.Context, binding tracker.ProjectBinding) error {
	const op = "sqlite.TrackerRepository.CreateBinding"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()

	status := binding.LastSyncStatus
	if status == "" {
		status = tracker.SyncStatusIdle
	}
	dir := binding.SyncDirection
	if dir == "" {
		dir = tracker.SyncDirectionTwoWayStatus
	}
	scope := normalizeBindingScope(string(binding.ScopeKind))
	_, err = q.CreateTrackerProjectBinding(ctx, sqlcgen.CreateTrackerProjectBindingParams{
		ID:                  binding.ID.String(),
		WorkspaceID:         binding.WorkspaceID.String(),
		ProjectID:           binding.ProjectID.String(),
		ConnectionID:        binding.ConnectionID.String(),
		Provider:            string(binding.Provider),
		ScopeKind:           string(scope),
		ExternalTeamID:      binding.ExternalTeamID,
		ExternalSpaceID:     binding.ExternalSpaceID,
		ExternalSpaceName:   binding.ExternalSpaceName,
		ExternalFolderID:    binding.ExternalFolderID,
		ExternalFolderName:  binding.ExternalFolderName,
		ExternalListID:      binding.ExternalListID,
		ExternalListName:    binding.ExternalListName,
		SyncDirection:       string(dir),
		OnlyAssignedToMe:    db.BoolToSQLiteInt(binding.OnlyAssignedToMe),
		IncludeClosed:       db.BoolToSQLiteInt(binding.IncludeClosed),
		AutoArchiveUpstream: db.BoolToSQLiteInt(binding.AutoArchiveUpstream),
		StatusMapJson:       tracker.EncodeStatusMappingJSON(binding.StatusMapping),
		LastCursorMs:        binding.LastCursorMS,
		SyncStateJson:       tracker.EncodeBindingSyncStateJSON(binding.SyncState),
		LastSyncedAt:        db.FormatSQLiteTimePtr(binding.LastSyncedAt),
		LastSyncStatus:      string(status),
		LastSyncSummaryJson: tracker.EncodeSyncSummaryJSON(binding.LastSyncSummary),
		LastSyncError:       binding.LastSyncError,
		Enabled:             db.BoolToSQLiteInt(binding.Enabled),
	})
	return db.MapSQLDriverError(op, err)
}

// GetBindingByID fetches an active project binding by (workspaceID, bindingID).
func (r *TrackerRepository) GetBindingByID(ctx context.Context, workspaceID, bindingID uuid.UUID) (tracker.ProjectBinding, error) {
	const op = "sqlite.TrackerRepository.GetBindingByID"
	if err := ctx.Err(); err != nil {
		return tracker.ProjectBinding{}, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	row, err := q.GetTrackerProjectBindingByID(ctx, sqlcgen.GetTrackerProjectBindingByIDParams{
		WorkspaceID: workspaceID.String(),
		ID:          bindingID.String(),
	})
	if err != nil {
		return tracker.ProjectBinding{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteTrackerBinding(row)
}

// GetBindingByUniqueList fetches an active list-scoped binding matching (workspaceID, projectID, provider, externalListID).
func (r *TrackerRepository) GetBindingByUniqueList(
	ctx context.Context,
	workspaceID, projectID uuid.UUID,
	provider tracker.ProviderKind,
	externalListID string,
) (tracker.ProjectBinding, error) {
	const op = "sqlite.TrackerRepository.GetBindingByUniqueList"
	if err := ctx.Err(); err != nil {
		return tracker.ProjectBinding{}, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	row, err := q.GetTrackerProjectBindingByUniqueList(ctx, sqlcgen.GetTrackerProjectBindingByUniqueListParams{
		WorkspaceID:    workspaceID.String(),
		ProjectID:      projectID.String(),
		Provider:       string(provider),
		ExternalListID: externalListID,
	})
	if err != nil {
		return tracker.ProjectBinding{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteTrackerBinding(row)
}

// GetBindingByUniqueFolder fetches an active folder-scoped binding matching (workspaceID, projectID, provider, externalFolderID).
func (r *TrackerRepository) GetBindingByUniqueFolder(
	ctx context.Context,
	workspaceID, projectID uuid.UUID,
	provider tracker.ProviderKind,
	externalFolderID string,
) (tracker.ProjectBinding, error) {
	const op = "sqlite.TrackerRepository.GetBindingByUniqueFolder"
	if err := ctx.Err(); err != nil {
		return tracker.ProjectBinding{}, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	row, err := q.GetTrackerProjectBindingByUniqueFolder(ctx, sqlcgen.GetTrackerProjectBindingByUniqueFolderParams{
		WorkspaceID:      workspaceID.String(),
		ProjectID:        projectID.String(),
		Provider:         string(provider),
		ExternalFolderID: externalFolderID,
	})
	if err != nil {
		return tracker.ProjectBinding{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteTrackerBinding(row)
}

// ListBindings lists all active project bindings in workspaceID, optionally scoped to projectID.
func (r *TrackerRepository) ListBindings(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]tracker.ProjectBinding, error) {
	const op = "sqlite.TrackerRepository.ListBindings"
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	var projFilter *string
	if projectID != nil && *projectID != uuid.Nil {
		s := projectID.String()
		projFilter = &s
	}
	rows, err := q.ListTrackerProjectBindings(ctx, sqlcgen.ListTrackerProjectBindingsParams{
		WorkspaceID: workspaceID.String(),
		ProjectID:   projFilter,
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]tracker.ProjectBinding, 0, len(rows))
	for _, row := range rows {
		mapped, mErr := mapSQLiteTrackerBinding(row)
		if mErr != nil {
			return nil, mErr
		}
		out = append(out, mapped)
	}
	return out, nil
}

// ListEnabledBindingsByConnection lists enabled project bindings associated with connID within workspaceID.
func (r *TrackerRepository) ListEnabledBindingsByConnection(ctx context.Context, workspaceID, connID uuid.UUID) ([]tracker.ProjectBinding, error) {
	const op = "sqlite.TrackerRepository.ListEnabledBindingsByConnection"
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("%s: %w", op, err)
	}
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListEnabledTrackerBindingsByConnection(ctx, sqlcgen.ListEnabledTrackerBindingsByConnectionParams{
		WorkspaceID:  workspaceID.String(),
		ConnectionID: connID.String(),
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]tracker.ProjectBinding, 0, len(rows))
	for _, row := range rows {
		mapped, mErr := mapSQLiteTrackerBinding(row)
		if mErr != nil {
			return nil, mErr
		}
		out = append(out, mapped)
	}
	return out, nil
}

// UpdateBinding persists binding metadata, filters, direction, status mapping, and enabled state.
func (r *TrackerRepository) UpdateBinding(ctx context.Context, binding tracker.ProjectBinding) error {
	const op = "sqlite.TrackerRepository.UpdateBinding"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()

	_, err = q.UpdateTrackerProjectBinding(ctx, sqlcgen.UpdateTrackerProjectBindingParams{
		ConnectionID:        binding.ConnectionID.String(),
		ScopeKind:           string(normalizeBindingScope(string(binding.ScopeKind))),
		ExternalTeamID:      binding.ExternalTeamID,
		ExternalSpaceID:     binding.ExternalSpaceID,
		ExternalSpaceName:   binding.ExternalSpaceName,
		ExternalFolderID:    binding.ExternalFolderID,
		ExternalFolderName:  binding.ExternalFolderName,
		ExternalListID:      binding.ExternalListID,
		ExternalListName:    binding.ExternalListName,
		SyncDirection:       string(binding.SyncDirection),
		OnlyAssignedToMe:    db.BoolToSQLiteInt(binding.OnlyAssignedToMe),
		IncludeClosed:       db.BoolToSQLiteInt(binding.IncludeClosed),
		AutoArchiveUpstream: db.BoolToSQLiteInt(binding.AutoArchiveUpstream),
		StatusMapJson:       tracker.EncodeStatusMappingJSON(binding.StatusMapping),
		LastCursorMs:        binding.LastCursorMS,
		SyncStateJson:       tracker.EncodeBindingSyncStateJSON(binding.SyncState),
		Enabled:             db.BoolToSQLiteInt(binding.Enabled),
		WorkspaceID:         binding.WorkspaceID.String(),
		ID:                  binding.ID.String(),
	})
	return db.MapSQLDriverError(op, err)
}

// UpdateBindingSyncState persists the incremental pull cursor, per-list sync state, and last sync run outcome/summary.
func (r *TrackerRepository) UpdateBindingSyncState(
	ctx context.Context,
	workspaceID, bindingID uuid.UUID,
	lastCursorMS int64,
	syncState tracker.BindingSyncState,
	lastSyncedAt *time.Time,
	status tracker.SyncStatus,
	summary *tracker.SyncRunSummary,
	syncErr string,
) (tracker.ProjectBinding, error) {
	const op = "sqlite.TrackerRepository.UpdateBindingSyncState"
	if err := ctx.Err(); err != nil {
		return tracker.ProjectBinding{}, fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	defer release()

	row, err := q.UpdateTrackerProjectBindingSyncState(ctx, sqlcgen.UpdateTrackerProjectBindingSyncStateParams{
		LastCursorMs:        lastCursorMS,
		SyncStateJson:       tracker.EncodeBindingSyncStateJSON(syncState),
		LastSyncedAt:        db.FormatSQLiteTimePtr(lastSyncedAt),
		LastSyncStatus:      string(status),
		LastSyncSummaryJson: tracker.EncodeSyncSummaryJSON(summary),
		LastSyncError:       syncErr,
		WorkspaceID:         workspaceID.String(),
		ID:                  bindingID.String(),
	})
	if err != nil {
		return tracker.ProjectBinding{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteTrackerBinding(row)
}

// SoftDeleteBinding marks a single active project binding as deleted.
func (r *TrackerRepository) SoftDeleteBinding(ctx context.Context, workspaceID, bindingID uuid.UUID) error {
	const op = "sqlite.TrackerRepository.SoftDeleteBinding"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()

	rows, err := q.SoftDeleteTrackerProjectBinding(ctx, sqlcgen.SoftDeleteTrackerProjectBindingParams{
		WorkspaceID: workspaceID.String(),
		ID:          bindingID.String(),
	})
	if err != nil {
		return db.MapSQLDriverError(op, err)
	}
	if rows == 0 {
		return errs.New(errs.ErrNotFound, op, "tracker project binding not found")
	}
	return nil
}

// SoftDeleteBindingsByConnection marks all active project bindings linked to connID as deleted.
func (r *TrackerRepository) SoftDeleteBindingsByConnection(ctx context.Context, workspaceID, connID uuid.UUID) error {
	const op = "sqlite.TrackerRepository.SoftDeleteBindingsByConnection"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()

	_, err = q.SoftDeleteTrackerBindingsByConnection(ctx, sqlcgen.SoftDeleteTrackerBindingsByConnectionParams{
		WorkspaceID:  workspaceID.String(),
		ConnectionID: connID.String(),
	})
	return db.MapSQLDriverError(op, err)
}
