// File repository.go defines the workspace-scoped persistence contract for external
// tracker connections and project-to-list bindings.

package tracker

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// Repository defines workspace-scoped persistence operations for external tracker
// connections and per-project tracker list bindings.
//
// Implementations must live in `internal/adapter/db/*`, enforce soft-delete guards
// (`deleted_at IS NULL`) and `workspace_id` isolation on every query, and honor
// `WithScope` so domain mutations and audit entries commit or roll back atomically.
type Repository interface {
	// WithScope binds repository calls to an active ACID database transaction scope.
	WithScope(scope tx.Scope) Repository

	// CreateConnection inserts a new workspace external tracker connection record.
	CreateConnection(ctx context.Context, conn Connection) error

	// GetConnectionByID fetches an active connection within workspaceID by connection UUID.
	GetConnectionByID(ctx context.Context, workspaceID, connID uuid.UUID) (Connection, error)

	// GetConnectionByProvider fetches the active connection for (workspaceID, provider).
	GetConnectionByProvider(ctx context.Context, workspaceID uuid.UUID, provider ProviderKind) (Connection, error)

	// ListConnectionsByWorkspace lists all active connections belonging to workspaceID.
	ListConnectionsByWorkspace(ctx context.Context, workspaceID uuid.UUID) ([]Connection, error)

	// ListPollableConnections returns all enabled connections configured with poll_interval_seconds >= 60.
	ListPollableConnections(ctx context.Context) ([]Connection, error)

	// UpdateConnection updates credentials, URL override, polling settings, and status on an active connection.
	UpdateConnection(ctx context.Context, conn Connection) error

	// UpdateConnectionTestResult updates credential test timestamp, error string, and discovered default team info.
	UpdateConnectionTestResult(
		ctx context.Context,
		workspaceID, connID uuid.UUID,
		testedAt time.Time,
		lastErr, defaultTeamID, defaultTeamName string,
	) (Connection, error)

	// SoftDeleteConnection marks an active connection as deleted.
	SoftDeleteConnection(ctx context.Context, workspaceID, connID uuid.UUID) error

	// CreateBinding inserts a new project-to-external-list binding record.
	CreateBinding(ctx context.Context, binding ProjectBinding) error

	// GetBindingByID fetches an active binding within workspaceID by binding UUID.
	GetBindingByID(ctx context.Context, workspaceID, bindingID uuid.UUID) (ProjectBinding, error)

	// GetBindingByUniqueList fetches an active list-scoped binding matching (workspaceID, projectID, provider, externalListID).
	GetBindingByUniqueList(
		ctx context.Context,
		workspaceID, projectID uuid.UUID,
		provider ProviderKind,
		externalListID string,
	) (ProjectBinding, error)

	// GetBindingByUniqueFolder fetches an active folder-scoped binding matching (workspaceID, projectID, provider, externalFolderID).
	GetBindingByUniqueFolder(
		ctx context.Context,
		workspaceID, projectID uuid.UUID,
		provider ProviderKind,
		externalFolderID string,
	) (ProjectBinding, error)

	// ListBindings returns all active bindings in workspaceID, optionally filtered to projectID.
	ListBindings(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]ProjectBinding, error)

	// ListEnabledBindingsByConnection returns all enabled bindings linked to connectionID within workspaceID.
	ListEnabledBindingsByConnection(ctx context.Context, workspaceID, connID uuid.UUID) ([]ProjectBinding, error)

	// UpdateBinding updates hierarchy, direction, filter flags, status mapping, and enabled state on a binding.
	UpdateBinding(ctx context.Context, binding ProjectBinding) error

	// UpdateBindingSyncState persists the incremental cursor, per-list sync state, last sync timestamp, outcome status, summary, and error.
	UpdateBindingSyncState(
		ctx context.Context,
		workspaceID, bindingID uuid.UUID,
		lastCursorMS int64,
		syncState BindingSyncState,
		lastSyncedAt *time.Time,
		status SyncStatus,
		summary *SyncRunSummary,
		syncErr string,
	) (ProjectBinding, error)

	// SoftDeleteBinding marks an active project binding as deleted.
	SoftDeleteBinding(ctx context.Context, workspaceID, bindingID uuid.UUID) error

	// SoftDeleteBindingsByConnection marks all active bindings linked to connID as deleted.
	SoftDeleteBindingsByConnection(ctx context.Context, workspaceID, connID uuid.UUID) error
}
