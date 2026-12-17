-- External tracker synchronization metadata on tasks and workspace-scoped tracker
-- connection/binding tables for PostgreSQL.
-- Enables lightweight ClickUp/external issue tracker linkage without duplicating raw
-- upstream prose or leaking secrets across peer instances.

-- +goose Up
-- Canonical external provider identifier (for example, 'clickup') when linked to a remote tracker.
ALTER TABLE tasks ADD COLUMN external_provider TEXT;

-- Validated HTTP/HTTPS deep link pointing to the upstream task in the external tracker.
ALTER TABLE tasks ADD COLUMN external_url TEXT;

-- Raw status label last observed on or pushed to the upstream external tracker.
ALTER TABLE tasks ADD COLUMN external_status TEXT;

-- UTC-normalized TIMESTAMPTZ recording when the upstream external tracker task was last modified.
ALTER TABLE tasks ADD COLUMN external_updated_at TIMESTAMPTZ;

-- UTC-normalized TIMESTAMPTZ recording the last completed synchronization pass for this task.
ALTER TABLE tasks ADD COLUMN last_synced_at TIMESTAMPTZ;

-- Lowercase 64-character hex SHA-256 digest of upstream title and description for drift detection.
ALTER TABLE tasks ADD COLUMN external_content_hash TEXT;

-- Boolean flag indicating whether upstream title or description drifted after local edits.
ALTER TABLE tasks ADD COLUMN external_upstream_drifted BOOLEAN NOT NULL DEFAULT FALSE;

-- Partial index accelerating provider-scoped project sync lookups across active non-deleted tasks.
CREATE INDEX IF NOT EXISTS idx_tasks_project_external_provider
    ON tasks (workspace_id, project_id, external_provider)
    WHERE external_provider IS NOT NULL AND deleted_at IS NULL;

-- Workspace-scoped external tracker connection credentials and polling settings.
-- Strictly excluded from peer-to-peer Flowsk sync exports so API tokens stay local to this instance.
CREATE TABLE IF NOT EXISTS tracker_connections (
    -- UUIDv7 primary key uniquely identifying this workspace tracker connection.
    id UUID PRIMARY KEY,
    -- Owning tenant workspace UUID referencing workspaces(id).
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Canonical external tracker provider slug (for example, 'clickup').
    provider TEXT NOT NULL CHECK (length(trim(provider)) > 0),
    -- Optional human-friendly display label shown in the Settings UI.
    display_name TEXT NOT NULL DEFAULT '',
    -- Write-only Personal API Token; never returned over RPC, CLI, or Web UI responses.
    api_token TEXT NOT NULL DEFAULT '',
    -- Optional custom API base URL override validated to http/https (empty defaults to provider URL).
    api_base_url TEXT NOT NULL DEFAULT '',
    -- Optional default external team/workspace identifier resolved during discovery.
    default_team_id TEXT NOT NULL DEFAULT '',
    -- Optional human-readable name for the default external team/workspace.
    default_team_name TEXT NOT NULL DEFAULT '',
    -- Boolean flag enabling or pausing synchronization and background polling for this connection.
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    -- Background poll interval in seconds (0 disables automatic polling; non-zero must be >= 60).
    poll_interval_seconds INTEGER NOT NULL DEFAULT 0 CHECK (poll_interval_seconds = 0 OR poll_interval_seconds >= 60),
    -- Optional UTC-normalized TIMESTAMPTZ of the most recent credential verification check.
    last_tested_at TIMESTAMPTZ,
    -- Most recent connection verification error summary (empty when healthy).
    last_error TEXT NOT NULL DEFAULT '',
    -- Creation timestamp in UTC-normalized TIMESTAMPTZ.
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Last modification timestamp in UTC-normalized TIMESTAMPTZ.
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Optional soft-delete tombstone timestamp.
    deleted_at TIMESTAMPTZ
);

-- Enforce at most one active tracker connection per (workspace_id, provider).
CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_connections_workspace_provider
    ON tracker_connections (workspace_id, provider)
    WHERE deleted_at IS NULL;

-- Accelerate listing active tracker connections within a workspace.
CREATE INDEX IF NOT EXISTS idx_tracker_connections_workspace
    ON tracker_connections (workspace_id)
    WHERE deleted_at IS NULL;

-- Per-project external tracker list binding, status mapping, and incremental sync cursor state.
-- Strictly excluded from peer-to-peer Flowsk sync exports.
CREATE TABLE IF NOT EXISTS tracker_project_bindings (
    -- UUIDv7 primary key uniquely identifying this Flowsk project to external list binding.
    id UUID PRIMARY KEY,
    -- Owning tenant workspace UUID referencing workspaces(id).
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Bound Flowsk logical project UUID referencing projects(id).
    project_id UUID NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- Parent tracker connection UUID referencing tracker_connections(id).
    connection_id UUID NOT NULL REFERENCES tracker_connections(id) ON DELETE CASCADE,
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
    -- Boolean flag restricting imports to tasks assigned to the authenticated external user.
    only_assigned_to_me BOOLEAN NOT NULL DEFAULT FALSE,
    -- Boolean flag controlling whether closed/completed upstream tasks are fetched during sync.
    include_closed BOOLEAN NOT NULL DEFAULT FALSE,
    -- JSON object encoding bidirectional pull_map and push_map status mappings.
    status_map_json TEXT NOT NULL DEFAULT '{}',
    -- High-water Unix millisecond timestamp cursor from the last completed upstream pull.
    last_cursor_ms BIGINT NOT NULL DEFAULT 0,
    -- Optional UTC-normalized TIMESTAMPTZ of the last finished synchronization run.
    last_synced_at TIMESTAMPTZ,
    -- Outcome status of the most recent synchronization run ('idle', 'ok', or 'error').
    last_sync_status TEXT NOT NULL DEFAULT 'idle' CHECK (last_sync_status IN ('idle', 'ok', 'error')),
    -- JSON summary of counts and item outcomes from the most recent synchronization run.
    last_sync_summary_json TEXT NOT NULL DEFAULT '{}',
    -- Redacted diagnostic error message when last_sync_status is 'error'.
    last_sync_error TEXT NOT NULL DEFAULT '',
    -- Boolean flag enabling or pausing synchronization for this binding.
    enabled BOOLEAN NOT NULL DEFAULT TRUE,
    -- Creation timestamp in UTC-normalized TIMESTAMPTZ.
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Last modification timestamp in UTC-normalized TIMESTAMPTZ.
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Optional soft-delete tombstone timestamp.
    deleted_at TIMESTAMPTZ
);

-- Enforce uniqueness for active bindings on (workspace_id, project_id, provider, external_list_id).
CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_bindings_unique_list
    ON tracker_project_bindings (workspace_id, project_id, provider, external_list_id)
    WHERE deleted_at IS NULL;

-- Accelerate listing active tracker bindings for a given Flowsk project.
CREATE INDEX IF NOT EXISTS idx_tracker_bindings_workspace_project
    ON tracker_project_bindings (workspace_id, project_id)
    WHERE deleted_at IS NULL;

-- Accelerate resolving all bindings linked to a tracker connection during sync and polling.
CREATE INDEX IF NOT EXISTS idx_tracker_bindings_connection
    ON tracker_project_bindings (connection_id)
    WHERE deleted_at IS NULL;

-- +goose Down
-- Drop binding and connection tables in dependency order, then remove task external index and columns.
DROP TABLE IF EXISTS tracker_project_bindings;
DROP TABLE IF EXISTS tracker_connections;
DROP INDEX IF EXISTS idx_tasks_project_external_provider;
ALTER TABLE tasks DROP COLUMN IF EXISTS external_upstream_drifted;
ALTER TABLE tasks DROP COLUMN IF EXISTS external_content_hash;
ALTER TABLE tasks DROP COLUMN IF EXISTS last_synced_at;
ALTER TABLE tasks DROP COLUMN IF EXISTS external_updated_at;
ALTER TABLE tasks DROP COLUMN IF EXISTS external_status;
ALTER TABLE tasks DROP COLUMN IF EXISTS external_url;
ALTER TABLE tasks DROP COLUMN IF EXISTS external_provider;
