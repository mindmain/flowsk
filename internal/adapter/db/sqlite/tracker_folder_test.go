// File tracker_folder_test.go verifies SQLite Goose migration reversibility and
// repository persistence for folder-scoped tracker bindings, auto-archive flags,
// and per-list sync state JSON.
package sqlite_test

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

func TestTrackerFolderBindingMigrationAndRepo(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	dbPath := filepath.Join(t.TempDir(), "tracker-folder", "flowsk.db")
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    dbPath,
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
		Synchronous: sqlite.SynchronousNormal,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()

	const folderMigVer int64 = 20261224100000
	verUp, err := adapter.Migrations().Up(ctx)
	if err != nil || verUp < folderMigVer {
		t.Fatalf("Migrations().Up: ver=%d err=%v", verUp, err)
	}

	wsID := uuid.New()
	projID := uuid.New()
	connID := uuid.New()
	listBindID := uuid.New()
	folderBindID := uuid.New()
	now := time.Now().UTC().Truncate(time.Millisecond)

	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		if err := adapter.WorkspaceRepository().WithScope(scope).Create(txCtx, workspace.Workspace{
			ID: wsID, Slug: "ws-folder", Name: "Folder WS",
		}); err != nil {
			return err
		}
		if err := adapter.ProjectRepository().WithScope(scope).Create(txCtx, project.Project{
			ID: projID, WorkspaceID: wsID, KeyPrefix: "FLD", Slug: "fld", Name: "Folder Proj", Status: project.StatusActive,
		}); err != nil {
			return err
		}
		tRepo := adapter.TrackerRepository().WithScope(scope)
		if err := tRepo.CreateConnection(txCtx, tracker.Connection{
			ID: connID, WorkspaceID: wsID, Provider: tracker.ProviderClickUp, DisplayName: "CU", APIToken: "pk_test_123456", Enabled: true, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		if err := tRepo.CreateBinding(txCtx, tracker.ProjectBinding{
			ID: listBindID, WorkspaceID: wsID, ProjectID: projID, ConnectionID: connID, Provider: tracker.ProviderClickUp,
			ScopeKind: tracker.BindingScopeList, ExternalListID: "list-1", ExternalListName: "List 1",
			SyncDirection: tracker.SyncDirectionTwoWayStatus, LastSyncStatus: tracker.SyncStatusIdle, Enabled: true, CreatedAt: now, UpdatedAt: now,
		}); err != nil {
			return err
		}
		return tRepo.CreateBinding(txCtx, tracker.ProjectBinding{
			ID: folderBindID, WorkspaceID: wsID, ProjectID: projID, ConnectionID: connID, Provider: tracker.ProviderClickUp,
			ScopeKind: tracker.BindingScopeFolder, ExternalFolderID: "folder-901", ExternalFolderName: "Sprints",
			ExternalListID: "", ExternalListName: "", AutoArchiveUpstream: true,
			SyncDirection: tracker.SyncDirectionTwoWayStatus, LastSyncStatus: tracker.SyncStatusIdle, Enabled: true,
			SyncState: tracker.BindingSyncState{
				ListCursors: map[string]int64{"sp-1": 1000},
				KnownLists:  map[string]string{"sp-1": "Sprint 1"},
				TaskLists:   map[string]string{"CU-1": "sp-1"},
			},
			CreatedAt: now, UpdatedAt: now,
		})
	}); err != nil {
		t.Fatalf("seed bindings: %v", err)
	}

	tRepo := adapter.TrackerRepository()
	gotFolder, err := tRepo.GetBindingByUniqueFolder(ctx, wsID, projID, tracker.ProviderClickUp, "folder-901")
	if err != nil {
		t.Fatalf("GetBindingByUniqueFolder: %v", err)
	}
	if gotFolder.ScopeKind != tracker.BindingScopeFolder || !gotFolder.AutoArchiveUpstream || gotFolder.ExternalListID != "" {
		t.Fatalf("unexpected folder binding: %+v", gotFolder)
	}
	if gotFolder.SyncState.ListCursors["sp-1"] != 1000 || gotFolder.SyncState.TaskLists["CU-1"] != "sp-1" {
		t.Fatalf("unexpected folder sync state: %+v", gotFolder.SyncState)
	}

	nextState := gotFolder.SyncState.Clone()
	nextState.ListCursors["sp-2"] = 2000
	nextState.KnownLists["sp-2"] = "Sprint 2"
	syncedAt := now.Add(time.Minute)
	updated, err := tRepo.UpdateBindingSyncState(ctx, wsID, folderBindID, 2000, nextState, &syncedAt, tracker.SyncStatusOK, &tracker.SyncRunSummary{Archived: 3}, "")
	if err != nil {
		t.Fatalf("UpdateBindingSyncState: %v", err)
	}
	if updated.SyncState.ListCursors["sp-2"] != 2000 || updated.LastSyncSummary == nil || updated.LastSyncSummary.Archived != 3 {
		t.Fatalf("unexpected updated sync state: %+v", updated)
	}

	// Verify Down succeeds cleanly even when folder bindings exist, preserving the list binding.
	if _, err := adapter.Migrations().Down(ctx); err != nil {
		t.Fatalf("Migrations().Down with folder row present: %v", err)
	}
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations().Up re-apply: %v", err)
	}
	if _, err := tRepo.GetBindingByUniqueList(ctx, wsID, projID, tracker.ProviderClickUp, "list-1"); err != nil {
		t.Fatalf("expected list-1 binding preserved across Down/Up: %v", err)
	}
}
