// File tracker_repo.go implements `tracker.Repository` over PostgreSQL using pgxpool and sqlcgen.
package postgres

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/postgres/sqlcgen"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// TrackerRepository implements `tracker.Repository` over PostgreSQL using pgxpool and sqlcgen.
type TrackerRepository struct {
	adapter *Adapter
	scoped  bool
	scope   tx.Scope
}

var _ tracker.Repository = (*TrackerRepository)(nil)

// WithScope binds tracker repository operations to an active ACID PostgreSQL transaction scope.
func (r *TrackerRepository) WithScope(scope tx.Scope) tracker.Repository {
	return &TrackerRepository{
		adapter: r.adapter,
		scoped:  true,
		scope:   scope,
	}
}

func mapPostgresTrackerConnection(row sqlcgen.TrackerConnection) tracker.Connection {
	return tracker.Connection{
		ID:                  row.ID,
		WorkspaceID:         row.WorkspaceID,
		Provider:            tracker.ProviderKind(strings.TrimSpace(row.Provider)),
		DisplayName:         row.DisplayName,
		APIToken:            row.ApiToken,
		APIBaseURL:          row.ApiBaseUrl,
		DefaultTeamID:       row.DefaultTeamID,
		DefaultTeamName:     row.DefaultTeamName,
		Enabled:             row.Enabled,
		PollIntervalSeconds: row.PollIntervalSeconds,
		LastTestedAt:        db.UTCTimePtr(row.LastTestedAt),
		LastError:           row.LastError,
		CreatedAt:           row.CreatedAt.UTC(),
		UpdatedAt:           row.UpdatedAt.UTC(),
		DeletedAt:           db.UTCTimePtr(row.DeletedAt),
	}
}

func mapPostgresTrackerBinding(row sqlcgen.TrackerProjectBinding) tracker.ProjectBinding {
	return tracker.ProjectBinding{
		ID:                  row.ID,
		WorkspaceID:         row.WorkspaceID,
		ProjectID:           row.ProjectID,
		ConnectionID:        row.ConnectionID,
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
		OnlyAssignedToMe:    row.OnlyAssignedToMe,
		IncludeClosed:       row.IncludeClosed,
		AutoArchiveUpstream: row.AutoArchiveUpstream,
		StatusMapping:       tracker.DecodeStatusMappingJSON(row.StatusMapJson),
		LastCursorMS:        row.LastCursorMs,
		SyncState:           tracker.DecodeBindingSyncStateJSON(row.SyncStateJson),
		LastSyncedAt:        db.UTCTimePtr(row.LastSyncedAt),
		LastSyncStatus:      tracker.SyncStatus(row.LastSyncStatus),
		LastSyncSummary:     tracker.DecodeSyncSummaryJSON(row.LastSyncSummaryJson),
		LastSyncError:       row.LastSyncError,
		Enabled:             row.Enabled,
		CreatedAt:           row.CreatedAt.UTC(),
		UpdatedAt:           row.UpdatedAt.UTC(),
		DeletedAt:           db.UTCTimePtr(row.DeletedAt),
	}
}

func normalizeBindingScope(raw string) tracker.BindingScope {
	if s := tracker.BindingScope(strings.TrimSpace(raw)); s.IsValid() {
		return s
	}
	return tracker.BindingScopeList
}

// CreateConnection inserts a new workspace external tracker connection row into PostgreSQL.
func (r *TrackerRepository) CreateConnection(ctx context.Context, conn tracker.Connection) error {
	const op = "postgres.TrackerRepository.CreateConnection"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	_, err = q.CreateTrackerConnection(ctx, sqlcgen.CreateTrackerConnectionParams{
		ID:                  conn.ID,
		WorkspaceID:         conn.WorkspaceID,
		Provider:            string(conn.Provider),
		DisplayName:         conn.DisplayName,
		ApiToken:            conn.APIToken,
		ApiBaseUrl:          conn.APIBaseURL,
		DefaultTeamID:       conn.DefaultTeamID,
		DefaultTeamName:     conn.DefaultTeamName,
		Enabled:             conn.Enabled,
		PollIntervalSeconds: conn.PollIntervalSeconds,
		LastTestedAt:        db.UTCTimePtr(conn.LastTestedAt),
		LastError:           conn.LastError,
	})
	return db.MapSQLDriverError(op, err)
}

// GetConnectionByID loads an active connection by (workspaceID, connID).
func (r *TrackerRepository) GetConnectionByID(ctx context.Context, workspaceID, connID uuid.UUID) (tracker.Connection, error) {
	const op = "postgres.TrackerRepository.GetConnectionByID"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.Connection{}, err
	}
	row, err := q.GetTrackerConnectionByID(ctx, sqlcgen.GetTrackerConnectionByIDParams{
		WorkspaceID: workspaceID,
		ID:          connID,
	})
	if err != nil {
		return tracker.Connection{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresTrackerConnection(row), nil
}

// GetConnectionByProvider loads an active connection by (workspaceID, provider).
func (r *TrackerRepository) GetConnectionByProvider(ctx context.Context, workspaceID uuid.UUID, provider tracker.ProviderKind) (tracker.Connection, error) {
	const op = "postgres.TrackerRepository.GetConnectionByProvider"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.Connection{}, err
	}
	row, err := q.GetTrackerConnectionByProvider(ctx, sqlcgen.GetTrackerConnectionByProviderParams{
		WorkspaceID: workspaceID,
		Provider:    string(provider),
	})
	if err != nil {
		return tracker.Connection{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresTrackerConnection(row), nil
}

// ListConnectionsByWorkspace returns all active tracker connections within workspaceID.
func (r *TrackerRepository) ListConnectionsByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]tracker.Connection, error) {
	const op = "postgres.TrackerRepository.ListConnectionsByWorkspace"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListTrackerConnectionsByWorkspace(ctx, workspaceID)
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]tracker.Connection, 0, len(rows))
	for _, row := range rows {
		out = append(out, mapPostgresTrackerConnection(row))
	}
	return out, nil
}

// ListPollableConnections returns all enabled connections configured for automatic polling across workspaces.
func (r *TrackerRepository) ListPollableConnections(ctx context.Context) ([]tracker.Connection, error) {
	const op = "postgres.TrackerRepository.ListPollableConnections"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListPollableTrackerConnections(ctx)
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]tracker.Connection, 0, len(rows))
	for _, row := range rows {
		out = append(out, mapPostgresTrackerConnection(row))
	}
	return out, nil
}

// UpdateConnection persists configuration, credential, and polling updates on an active connection.
func (r *TrackerRepository) UpdateConnection(ctx context.Context, conn tracker.Connection) error {
	const op = "postgres.TrackerRepository.UpdateConnection"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	_, err = q.UpdateTrackerConnection(ctx, sqlcgen.UpdateTrackerConnectionParams{
		DisplayName:         conn.DisplayName,
		ApiToken:            conn.APIToken,
		ApiBaseUrl:          conn.APIBaseURL,
		DefaultTeamID:       conn.DefaultTeamID,
		DefaultTeamName:     conn.DefaultTeamName,
		Enabled:             conn.Enabled,
		PollIntervalSeconds: conn.PollIntervalSeconds,
		LastTestedAt:        db.UTCTimePtr(conn.LastTestedAt),
		LastError:           conn.LastError,
		WorkspaceID:         conn.WorkspaceID,
		ID:                  conn.ID,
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
	const op = "postgres.TrackerRepository.UpdateConnectionTestResult"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.Connection{}, err
	}
	row, err := q.UpdateTrackerConnectionTestResult(ctx, sqlcgen.UpdateTrackerConnectionTestResultParams{
		LastTestedAt:    db.UTCTimePtr(&testedAt),
		LastError:       lastErr,
		DefaultTeamID:   defaultTeamID,
		DefaultTeamName: defaultTeamName,
		WorkspaceID:     workspaceID,
		ID:              connID,
	})
	if err != nil {
		return tracker.Connection{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresTrackerConnection(row), nil
}

// SoftDeleteConnection marks an active connection as deleted.
func (r *TrackerRepository) SoftDeleteConnection(ctx context.Context, workspaceID, connID uuid.UUID) error {
	const op = "postgres.TrackerRepository.SoftDeleteConnection"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	rows, err := q.SoftDeleteTrackerConnection(ctx, sqlcgen.SoftDeleteTrackerConnectionParams{
		WorkspaceID: workspaceID,
		ID:          connID,
	})
	if err != nil {
		return db.MapSQLDriverError(op, err)
	}
	if rows == 0 {
		return errs.New(errs.ErrNotFound, op, "tracker connection not found")
	}
	return nil
}

// CreateBinding inserts a new per-project external list binding row into PostgreSQL.
func (r *TrackerRepository) CreateBinding(ctx context.Context, binding tracker.ProjectBinding) error {
	const op = "postgres.TrackerRepository.CreateBinding"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	status := binding.LastSyncStatus
	if status == "" {
		status = tracker.SyncStatusIdle
	}
	dir := binding.SyncDirection
	if dir == "" {
		dir = tracker.SyncDirectionTwoWayStatus
	}
	_, err = q.CreateTrackerProjectBinding(ctx, sqlcgen.CreateTrackerProjectBindingParams{
		ID:                  binding.ID,
		WorkspaceID:         binding.WorkspaceID,
		ProjectID:           binding.ProjectID,
		ConnectionID:        binding.ConnectionID,
		Provider:            string(binding.Provider),
		ScopeKind:           string(normalizeBindingScope(string(binding.ScopeKind))),
		ExternalTeamID:      binding.ExternalTeamID,
		ExternalSpaceID:     binding.ExternalSpaceID,
		ExternalSpaceName:   binding.ExternalSpaceName,
		ExternalFolderID:    binding.ExternalFolderID,
		ExternalFolderName:  binding.ExternalFolderName,
		ExternalListID:      binding.ExternalListID,
		ExternalListName:    binding.ExternalListName,
		SyncDirection:       string(dir),
		OnlyAssignedToMe:    binding.OnlyAssignedToMe,
		IncludeClosed:       binding.IncludeClosed,
		AutoArchiveUpstream: binding.AutoArchiveUpstream,
		StatusMapJson:       tracker.EncodeStatusMappingJSON(binding.StatusMapping),
		LastCursorMs:        binding.LastCursorMS,
		SyncStateJson:       tracker.EncodeBindingSyncStateJSON(binding.SyncState),
		LastSyncedAt:        db.UTCTimePtr(binding.LastSyncedAt),
		LastSyncStatus:      string(status),
		LastSyncSummaryJson: tracker.EncodeSyncSummaryJSON(binding.LastSyncSummary),
		LastSyncError:       binding.LastSyncError,
		Enabled:             binding.Enabled,
	})
	return db.MapSQLDriverError(op, err)
}

// GetBindingByID fetches an active project binding by (workspaceID, bindingID).
func (r *TrackerRepository) GetBindingByID(ctx context.Context, workspaceID, bindingID uuid.UUID) (tracker.ProjectBinding, error) {
	const op = "postgres.TrackerRepository.GetBindingByID"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	row, err := q.GetTrackerProjectBindingByID(ctx, sqlcgen.GetTrackerProjectBindingByIDParams{
		WorkspaceID: workspaceID,
		ID:          bindingID,
	})
	if err != nil {
		return tracker.ProjectBinding{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresTrackerBinding(row), nil
}

// GetBindingByUniqueList fetches an active list-scoped binding matching (workspaceID, projectID, provider, externalListID).
func (r *TrackerRepository) GetBindingByUniqueList(
	ctx context.Context,
	workspaceID, projectID uuid.UUID,
	provider tracker.ProviderKind,
	externalListID string,
) (tracker.ProjectBinding, error) {
	const op = "postgres.TrackerRepository.GetBindingByUniqueList"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	row, err := q.GetTrackerProjectBindingByUniqueList(ctx, sqlcgen.GetTrackerProjectBindingByUniqueListParams{
		WorkspaceID:    workspaceID,
		ProjectID:      projectID,
		Provider:       string(provider),
		ExternalListID: externalListID,
	})
	if err != nil {
		return tracker.ProjectBinding{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresTrackerBinding(row), nil
}

// GetBindingByUniqueFolder fetches an active folder-scoped binding matching (workspaceID, projectID, provider, externalFolderID).
func (r *TrackerRepository) GetBindingByUniqueFolder(
	ctx context.Context,
	workspaceID, projectID uuid.UUID,
	provider tracker.ProviderKind,
	externalFolderID string,
) (tracker.ProjectBinding, error) {
	const op = "postgres.TrackerRepository.GetBindingByUniqueFolder"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	row, err := q.GetTrackerProjectBindingByUniqueFolder(ctx, sqlcgen.GetTrackerProjectBindingByUniqueFolderParams{
		WorkspaceID:      workspaceID,
		ProjectID:        projectID,
		Provider:         string(provider),
		ExternalFolderID: externalFolderID,
	})
	if err != nil {
		return tracker.ProjectBinding{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresTrackerBinding(row), nil
}

// ListBindings lists all active project bindings in workspaceID, optionally scoped to projectID.
func (r *TrackerRepository) ListBindings(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]tracker.ProjectBinding, error) {
	const op = "postgres.TrackerRepository.ListBindings"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	var projFilter *uuid.UUID
	if projectID != nil && *projectID != uuid.Nil {
		p := *projectID
		projFilter = &p
	}
	rows, err := q.ListTrackerProjectBindings(ctx, sqlcgen.ListTrackerProjectBindingsParams{
		WorkspaceID: workspaceID,
		ProjectID:   projFilter,
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]tracker.ProjectBinding, 0, len(rows))
	for _, row := range rows {
		out = append(out, mapPostgresTrackerBinding(row))
	}
	return out, nil
}

// ListEnabledBindingsByConnection lists enabled project bindings associated with connID within workspaceID.
func (r *TrackerRepository) ListEnabledBindingsByConnection(ctx context.Context, workspaceID, connID uuid.UUID) ([]tracker.ProjectBinding, error) {
	const op = "postgres.TrackerRepository.ListEnabledBindingsByConnection"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListEnabledTrackerBindingsByConnection(ctx, sqlcgen.ListEnabledTrackerBindingsByConnectionParams{
		WorkspaceID:  workspaceID,
		ConnectionID: connID,
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]tracker.ProjectBinding, 0, len(rows))
	for _, row := range rows {
		out = append(out, mapPostgresTrackerBinding(row))
	}
	return out, nil
}

// UpdateBinding persists binding metadata, filters, direction, status mapping, and enabled state.
func (r *TrackerRepository) UpdateBinding(ctx context.Context, binding tracker.ProjectBinding) error {
	const op = "postgres.TrackerRepository.UpdateBinding"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	_, err = q.UpdateTrackerProjectBinding(ctx, sqlcgen.UpdateTrackerProjectBindingParams{
		ConnectionID:        binding.ConnectionID,
		ScopeKind:           string(normalizeBindingScope(string(binding.ScopeKind))),
		ExternalTeamID:      binding.ExternalTeamID,
		ExternalSpaceID:     binding.ExternalSpaceID,
		ExternalSpaceName:   binding.ExternalSpaceName,
		ExternalFolderID:    binding.ExternalFolderID,
		ExternalFolderName:  binding.ExternalFolderName,
		ExternalListID:      binding.ExternalListID,
		ExternalListName:    binding.ExternalListName,
		SyncDirection:       string(binding.SyncDirection),
		OnlyAssignedToMe:    binding.OnlyAssignedToMe,
		IncludeClosed:       binding.IncludeClosed,
		AutoArchiveUpstream: binding.AutoArchiveUpstream,
		StatusMapJson:       tracker.EncodeStatusMappingJSON(binding.StatusMapping),
		LastCursorMs:        binding.LastCursorMS,
		SyncStateJson:       tracker.EncodeBindingSyncStateJSON(binding.SyncState),
		Enabled:             binding.Enabled,
		WorkspaceID:         binding.WorkspaceID,
		ID:                  binding.ID,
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
	const op = "postgres.TrackerRepository.UpdateBindingSyncState"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return tracker.ProjectBinding{}, err
	}
	row, err := q.UpdateTrackerProjectBindingSyncState(ctx, sqlcgen.UpdateTrackerProjectBindingSyncStateParams{
		LastCursorMs:        lastCursorMS,
		SyncStateJson:       tracker.EncodeBindingSyncStateJSON(syncState),
		LastSyncedAt:        db.UTCTimePtr(lastSyncedAt),
		LastSyncStatus:      string(status),
		LastSyncSummaryJson: tracker.EncodeSyncSummaryJSON(summary),
		LastSyncError:       syncErr,
		WorkspaceID:         workspaceID,
		ID:                  bindingID,
	})
	if err != nil {
		return tracker.ProjectBinding{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresTrackerBinding(row), nil
}

// SoftDeleteBinding marks a single active project binding as deleted.
func (r *TrackerRepository) SoftDeleteBinding(ctx context.Context, workspaceID, bindingID uuid.UUID) error {
	const op = "postgres.TrackerRepository.SoftDeleteBinding"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	rows, err := q.SoftDeleteTrackerProjectBinding(ctx, sqlcgen.SoftDeleteTrackerProjectBindingParams{
		WorkspaceID: workspaceID,
		ID:          bindingID,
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
	const op = "postgres.TrackerRepository.SoftDeleteBindingsByConnection"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	_, err = q.SoftDeleteTrackerBindingsByConnection(ctx, sqlcgen.SoftDeleteTrackerBindingsByConnectionParams{
		WorkspaceID:  workspaceID,
		ConnectionID: connID,
	})
	return db.MapSQLDriverError(op, err)
}
