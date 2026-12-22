-- Migration 20261224100000_tracker_folder_bindings extends tracker_project_bindings
-- for SQLite to support folder-level bindings that automatically track all lists/sprints
-- inside an upstream folder, upstream auto-archive reconciliation, and persisted per-list
-- incremental sync cursor state.

-- +goose Up
-- Rebuild tracker_project_bindings (leaf table with zero incoming foreign keys) to relax
-- external_list_id's non-empty check and enforce scope-specific target checks.
CREATE TABLE tracker_project_bindings_new (
    -- UUIDv7 primary key uniquely identifying this Flowsk project to external tracker binding.
    id TEXT PRIMARY KEY,
    -- Owning tenant workspace UUID referencing workspaces(id).
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Bound Flowsk logical project UUID referencing projects(id).
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- Parent tracker connection UUID referencing tracker_connections(id).
    connection_id TEXT NOT NULL REFERENCES tracker_connections(id) ON DELETE CASCADE,
    -- Canonical external tracker provider slug (for example, 'clickup').
    provider TEXT NOT NULL CHECK (length(trim(provider)) > 0),
    -- Binding scope granularity ('list' targets one list; 'folder' auto-tracks all lists/sprints in a folder).
    scope_kind TEXT NOT NULL DEFAULT 'list' CHECK (scope_kind IN ('list', 'folder')),
    -- Upstream team/workspace ID containing the bound space/folder/list.
    external_team_id TEXT NOT NULL DEFAULT '',
    -- Upstream space ID containing the bound folder/list.
    external_space_id TEXT NOT NULL DEFAULT '',
    -- Upstream space display name cached for Settings UI rendering.
    external_space_name TEXT NOT NULL DEFAULT '',
    -- Upstream folder ID (required when scope_kind = 'folder'; optional when scope_kind = 'list').
    external_folder_id TEXT NOT NULL DEFAULT '',
    -- Upstream folder display name cached for Settings UI rendering.
    external_folder_name TEXT NOT NULL DEFAULT '',
    -- Upstream list identifier (required when scope_kind = 'list'; empty when scope_kind = 'folder').
    external_list_id TEXT NOT NULL DEFAULT '',
    -- Upstream list display name cached for Settings UI rendering.
    external_list_name TEXT NOT NULL DEFAULT '',
    -- Synchronization mode ('pull_only' imports upstream; 'two_way_status' also pushes local status transitions; defaults to 'two_way_status').
    sync_direction TEXT NOT NULL DEFAULT 'two_way_status' CHECK (sync_direction IN ('pull_only', 'two_way_status')),
    -- Boolean flag (0/1) restricting imports to tasks assigned to the authenticated external user.
    only_assigned_to_me INTEGER NOT NULL DEFAULT 0 CHECK (only_assigned_to_me IN (0, 1)),
    -- Boolean flag (0/1) controlling whether closed/completed upstream tasks are fetched during sync.
    include_closed INTEGER NOT NULL DEFAULT 0 CHECK (include_closed IN (0, 1)),
    -- Boolean flag (0/1) controlling whether archived upstream lists/tasks auto-archive synced Flowsk tasks.
    auto_archive_upstream INTEGER NOT NULL DEFAULT 0 CHECK (auto_archive_upstream IN (0, 1)),
    -- JSON object encoding bidirectional pull_map and push_map status mappings.
    status_map_json TEXT NOT NULL DEFAULT '{}',
    -- High-water Unix millisecond timestamp cursor from the last completed upstream pull.
    last_cursor_ms INTEGER NOT NULL DEFAULT 0,
    -- JSON object encoding per-list incremental cursors, known lists, and task-to-list ownership.
    sync_state_json TEXT NOT NULL DEFAULT '{}',
    -- Optional ISO-8601 UTC timestamp of the last finished synchronization run.
    last_synced_at TEXT,
    -- Outcome status of the most recent synchronization run ('idle', 'ok', or 'error').
    last_sync_status TEXT NOT NULL DEFAULT 'idle' CHECK (last_sync_status IN ('idle', 'ok', 'error')),
    -- JSON summary of counts and item outcomes from the most recent synchronization run.
    last_sync_summary_json TEXT NOT NULL DEFAULT '{}',
    -- Redacted diagnostic error message when last_sync_status is 'error'.
    last_sync_error TEXT NOT NULL DEFAULT '',
    -- Boolean flag (0/1) enabling or pausing synchronization for this binding.
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    -- Creation timestamp in ISO-8601 UTC format.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Last modification timestamp in ISO-8601 UTC format.
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Optional ISO-8601 UTC soft-delete tombstone timestamp.
    deleted_at TEXT,
    -- Enforce scope-specific external target identifiers.
    CHECK (
        (scope_kind = 'list' AND length(trim(external_list_id)) > 0)
        OR (scope_kind = 'folder' AND length(trim(external_folder_id)) > 0)
    )
);

-- Copy existing list-scoped bindings cleanly into the rebuilt table.
INSERT INTO tracker_project_bindings_new (
    id,
    workspace_id,
    project_id,
    connection_id,
    provider,
    scope_kind,
    external_team_id,
    external_space_id,
    external_space_name,
    external_folder_id,
    external_folder_name,
    external_list_id,
    external_list_name,
    sync_direction,
    only_assigned_to_me,
    include_closed,
    auto_archive_upstream,
    status_map_json,
    last_cursor_ms,
    sync_state_json,
    last_synced_at,
    last_sync_status,
    last_sync_summary_json,
    last_sync_error,
    enabled,
    created_at,
    updated_at,
    deleted_at
)
SELECT
    id,
    workspace_id,
    project_id,
    connection_id,
    provider,
    'list',
    external_team_id,
    external_space_id,
    external_space_name,
    external_folder_id,
    external_folder_name,
    external_list_id,
    external_list_name,
    sync_direction,
    only_assigned_to_me,
    include_closed,
    0,
    status_map_json,
    last_cursor_ms,
    '{}',
    last_synced_at,
    last_sync_status,
    last_sync_summary_json,
    last_sync_error,
    enabled,
    created_at,
    updated_at,
    deleted_at
FROM tracker_project_bindings;

DROP TABLE tracker_project_bindings;
ALTER TABLE tracker_project_bindings_new RENAME TO tracker_project_bindings;

-- Enforce uniqueness for active list bindings on (workspace_id, project_id, provider, external_list_id).
CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_bindings_unique_list
    ON tracker_project_bindings (workspace_id, project_id, provider, external_list_id)
    WHERE deleted_at IS NULL AND scope_kind = 'list';

-- Enforce uniqueness for active folder bindings on (workspace_id, project_id, provider, external_folder_id).
CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_bindings_unique_folder
    ON tracker_project_bindings (workspace_id, project_id, provider, external_folder_id)
    WHERE deleted_at IS NULL AND scope_kind = 'folder';

-- Accelerate listing active tracker bindings for a given Flowsk project.
CREATE INDEX IF NOT EXISTS idx_tracker_bindings_workspace_project
    ON tracker_project_bindings (workspace_id, project_id)
    WHERE deleted_at IS NULL;

-- Accelerate resolving all bindings linked to a tracker connection during sync and polling.
CREATE INDEX IF NOT EXISTS idx_tracker_bindings_connection
    ON tracker_project_bindings (connection_id)
    WHERE deleted_at IS NULL;

-- +goose Down
-- Rebuild tracker_project_bindings back to its original list-only schema, filtering out
-- folder-scoped rows so rollback succeeds cleanly even when folder bindings exist.
CREATE TABLE tracker_project_bindings_old (
    -- UUIDv7 primary key uniquely identifying this Flowsk project to external list binding.
    id TEXT PRIMARY KEY,
    -- Owning tenant workspace UUID referencing workspaces(id).
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Bound Flowsk logical project UUID referencing projects(id).
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- Parent tracker connection UUID referencing tracker_connections(id).
    connection_id TEXT NOT NULL REFERENCES tracker_connections(id) ON DELETE CASCADE,
    -- Canonical external tracker provider slug (for example, 'clickup').
    provider TEXT NOT NULL CHECK (length(trim(provider)) > 0),
    -- Upstream team/workspace ID containing the bound space/list.
    external_team_id TEXT NOT NULL DEFAULT '',
    -- Upstream space ID containing the bound folder/list.
    external_space_id TEXT NOT NULL DEFAULT '',
    -- Upstream space display name cached for Settings UI rendering.
    external_space_name TEXT NOT NULL DEFAULT '',
    -- Optional upstream folder ID when the bound list resides inside a folder.
    external_folder_id TEXT NOT NULL DEFAULT '',
    -- Optional upstream folder display name cached for Settings UI rendering.
    external_folder_name TEXT NOT NULL DEFAULT '',
    -- Required upstream list identifier synchronized into this Flowsk project.
    external_list_id TEXT NOT NULL CHECK (length(trim(external_list_id)) > 0),
    -- Upstream list display name cached for Settings UI rendering.
    external_list_name TEXT NOT NULL DEFAULT '',
    -- Synchronization mode ('pull_only' imports upstream; 'two_way_status' also pushes local status transitions; defaults to 'two_way_status').
    sync_direction TEXT NOT NULL DEFAULT 'two_way_status' CHECK (sync_direction IN ('pull_only', 'two_way_status')),
    -- Boolean flag (0/1) restricting imports to tasks assigned to the authenticated external user.
    only_assigned_to_me INTEGER NOT NULL DEFAULT 0 CHECK (only_assigned_to_me IN (0, 1)),
    -- Boolean flag (0/1) controlling whether closed/completed upstream tasks are fetched during sync.
    include_closed INTEGER NOT NULL DEFAULT 0 CHECK (include_closed IN (0, 1)),
    -- JSON object encoding bidirectional pull_map and push_map status mappings.
    status_map_json TEXT NOT NULL DEFAULT '{}',
    -- High-water Unix millisecond timestamp cursor from the last completed upstream pull.
    last_cursor_ms INTEGER NOT NULL DEFAULT 0,
    -- Optional ISO-8601 UTC timestamp of the last finished synchronization run.
    last_synced_at TEXT,
    -- Outcome status of the most recent synchronization run ('idle', 'ok', or 'error').
    last_sync_status TEXT NOT NULL DEFAULT 'idle' CHECK (last_sync_status IN ('idle', 'ok', 'error')),
    -- JSON summary of counts and item outcomes from the most recent synchronization run.
    last_sync_summary_json TEXT NOT NULL DEFAULT '{}',
    -- Redacted diagnostic error message when last_sync_status is 'error'.
    last_sync_error TEXT NOT NULL DEFAULT '',
    -- Boolean flag (0/1) enabling or pausing synchronization for this binding.
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    -- Creation timestamp in ISO-8601 UTC format.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Last modification timestamp in ISO-8601 UTC format.
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Optional ISO-8601 UTC soft-delete tombstone timestamp.
    deleted_at TEXT
);

INSERT INTO tracker_project_bindings_old (
    id,
    workspace_id,
    project_id,
    connection_id,
    provider,
    external_team_id,
    external_space_id,
    external_space_name,
    external_folder_id,
    external_folder_name,
    external_list_id,
    external_list_name,
    sync_direction,
    only_assigned_to_me,
    include_closed,
    status_map_json,
    last_cursor_ms,
    last_synced_at,
    last_sync_status,
    last_sync_summary_json,
    last_sync_error,
    enabled,
    created_at,
    updated_at,
    deleted_at
)
SELECT
    id,
    workspace_id,
    project_id,
    connection_id,
    provider,
    external_team_id,
    external_space_id,
    external_space_name,
    external_folder_id,
    external_folder_name,
    external_list_id,
    external_list_name,
    sync_direction,
    only_assigned_to_me,
    include_closed,
    status_map_json,
    last_cursor_ms,
    last_synced_at,
    last_sync_status,
    last_sync_summary_json,
    last_sync_error,
    enabled,
    created_at,
    updated_at,
    deleted_at
FROM tracker_project_bindings
WHERE scope_kind = 'list' AND length(trim(external_list_id)) > 0;

DROP TABLE tracker_project_bindings;
ALTER TABLE tracker_project_bindings_old RENAME TO tracker_project_bindings;

-- Restore original indexes.
CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_bindings_unique_list
    ON tracker_project_bindings (workspace_id, project_id, provider, external_list_id)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_tracker_bindings_workspace_project
    ON tracker_project_bindings (workspace_id, project_id)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_tracker_bindings_connection
    ON tracker_project_bindings (connection_id)
    WHERE deleted_at IS NULL;
