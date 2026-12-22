-- SQLite queries for external tracker connections and per-project tracker list bindings.
-- Strictly workspace-scoped with soft-delete guards (deleted_at IS NULL).

-- CreateTrackerConnection inserts a new workspace external tracker connection and returns the row.
-- name: CreateTrackerConnection :one
INSERT INTO tracker_connections (
    id,
    workspace_id,
    provider,
    display_name,
    api_token,
    api_base_url,
    default_team_id,
    default_team_name,
    enabled,
    poll_interval_seconds,
    last_tested_at,
    last_error
) VALUES (
    sqlc.arg('id'),
    sqlc.arg('workspace_id'),
    sqlc.arg('provider'),
    sqlc.arg('display_name'),
    sqlc.arg('api_token'),
    sqlc.arg('api_base_url'),
    sqlc.arg('default_team_id'),
    sqlc.arg('default_team_name'),
    sqlc.arg('enabled'),
    sqlc.arg('poll_interval_seconds'),
    sqlc.narg('last_tested_at'),
    sqlc.arg('last_error')
)
RETURNING *;

-- GetTrackerConnectionByID fetches an active external tracker connection by workspace and connection UUID.
-- name: GetTrackerConnectionByID :one
SELECT *
FROM tracker_connections
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- GetTrackerConnectionByProvider fetches the earliest active external tracker connection for a workspace and provider slug.
-- name: GetTrackerConnectionByProvider :one
SELECT *
FROM tracker_connections
WHERE workspace_id = sqlc.arg('workspace_id')
  AND provider = sqlc.arg('provider')
  AND deleted_at IS NULL
ORDER BY created_at ASC
LIMIT 1;

-- ListTrackerConnectionsByWorkspace lists all active external tracker connections in a workspace.
-- name: ListTrackerConnectionsByWorkspace :many
SELECT *
FROM tracker_connections
WHERE workspace_id = sqlc.arg('workspace_id')
  AND deleted_at IS NULL
ORDER BY provider ASC, created_at ASC;

-- ListPollableTrackerConnections lists all enabled connections with background polling enabled across active workspaces.
-- name: ListPollableTrackerConnections :many
SELECT *
FROM tracker_connections
WHERE enabled = 1
  AND poll_interval_seconds >= 60
  AND deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM workspaces w WHERE w.id = tracker_connections.workspace_id AND w.deleted_at IS NULL)
ORDER BY workspace_id ASC, provider ASC;

-- UpdateTrackerConnection updates configuration, credentials, and polling interval on an active connection.
-- name: UpdateTrackerConnection :one
UPDATE tracker_connections
SET
    display_name = sqlc.arg('display_name'),
    api_token = sqlc.arg('api_token'),
    api_base_url = sqlc.arg('api_base_url'),
    default_team_id = sqlc.arg('default_team_id'),
    default_team_name = sqlc.arg('default_team_name'),
    enabled = sqlc.arg('enabled'),
    poll_interval_seconds = sqlc.arg('poll_interval_seconds'),
    last_tested_at = sqlc.narg('last_tested_at'),
    last_error = sqlc.arg('last_error'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- UpdateTrackerConnectionTestResult records the most recent credential verification check outcome.
-- name: UpdateTrackerConnectionTestResult :one
UPDATE tracker_connections
SET
    last_tested_at = sqlc.narg('last_tested_at'),
    last_error = sqlc.arg('last_error'),
    default_team_id = CASE WHEN sqlc.arg('default_team_id') != '' THEN sqlc.arg('default_team_id') ELSE default_team_id END,
    default_team_name = CASE WHEN sqlc.arg('default_team_name') != '' THEN sqlc.arg('default_team_name') ELSE default_team_name END,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- SoftDeleteTrackerConnection marks an active external tracker connection as deleted.
-- name: SoftDeleteTrackerConnection :execrows
UPDATE tracker_connections
SET
    deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- CreateTrackerProjectBinding inserts a new per-project external tracker list binding and returns the row.
-- name: CreateTrackerProjectBinding :one
INSERT INTO tracker_project_bindings (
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
    enabled
) VALUES (
    sqlc.arg('id'),
    sqlc.arg('workspace_id'),
    sqlc.arg('project_id'),
    sqlc.arg('connection_id'),
    sqlc.arg('provider'),
    sqlc.arg('scope_kind'),
    sqlc.arg('external_team_id'),
    sqlc.arg('external_space_id'),
    sqlc.arg('external_space_name'),
    sqlc.arg('external_folder_id'),
    sqlc.arg('external_folder_name'),
    sqlc.arg('external_list_id'),
    sqlc.arg('external_list_name'),
    sqlc.arg('sync_direction'),
    sqlc.arg('only_assigned_to_me'),
    sqlc.arg('include_closed'),
    sqlc.arg('auto_archive_upstream'),
    sqlc.arg('status_map_json'),
    sqlc.arg('last_cursor_ms'),
    sqlc.arg('sync_state_json'),
    sqlc.narg('last_synced_at'),
    sqlc.arg('last_sync_status'),
    sqlc.arg('last_sync_summary_json'),
    sqlc.arg('last_sync_error'),
    sqlc.arg('enabled')
)
RETURNING *;

-- GetTrackerProjectBindingByID fetches an active project binding by workspace and binding UUID.
-- name: GetTrackerProjectBindingByID :one
SELECT *
FROM tracker_project_bindings
WHERE tracker_project_bindings.workspace_id = sqlc.arg('workspace_id')
  AND tracker_project_bindings.id = sqlc.arg('id')
  AND tracker_project_bindings.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = tracker_project_bindings.project_id AND p.deleted_at IS NULL)
  AND EXISTS (SELECT 1 FROM tracker_connections c WHERE c.id = tracker_project_bindings.connection_id AND c.deleted_at IS NULL);

-- GetTrackerProjectBindingByUniqueList fetches an active list binding matching (workspace, project, provider, list).
-- name: GetTrackerProjectBindingByUniqueList :one
SELECT *
FROM tracker_project_bindings
WHERE tracker_project_bindings.workspace_id = sqlc.arg('workspace_id')
  AND tracker_project_bindings.project_id = sqlc.arg('project_id')
  AND tracker_project_bindings.provider = sqlc.arg('provider')
  AND tracker_project_bindings.scope_kind = 'list'
  AND tracker_project_bindings.external_list_id = sqlc.arg('external_list_id')
  AND tracker_project_bindings.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = tracker_project_bindings.project_id AND p.deleted_at IS NULL)
  AND EXISTS (SELECT 1 FROM tracker_connections c WHERE c.id = tracker_project_bindings.connection_id AND c.deleted_at IS NULL);

-- GetTrackerProjectBindingByUniqueFolder fetches an active folder binding matching (workspace, project, provider, folder).
-- name: GetTrackerProjectBindingByUniqueFolder :one
SELECT *
FROM tracker_project_bindings
WHERE tracker_project_bindings.workspace_id = sqlc.arg('workspace_id')
  AND tracker_project_bindings.project_id = sqlc.arg('project_id')
  AND tracker_project_bindings.provider = sqlc.arg('provider')
  AND tracker_project_bindings.scope_kind = 'folder'
  AND tracker_project_bindings.external_folder_id = sqlc.arg('external_folder_id')
  AND tracker_project_bindings.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = tracker_project_bindings.project_id AND p.deleted_at IS NULL)
  AND EXISTS (SELECT 1 FROM tracker_connections c WHERE c.id = tracker_project_bindings.connection_id AND c.deleted_at IS NULL);

-- ListTrackerProjectBindings lists active bindings in a workspace, optionally filtered by project_id.
-- name: ListTrackerProjectBindings :many
SELECT *
FROM tracker_project_bindings
WHERE tracker_project_bindings.workspace_id = sqlc.arg('workspace_id')
  AND (sqlc.narg('project_id') IS NULL OR tracker_project_bindings.project_id = sqlc.narg('project_id'))
  AND tracker_project_bindings.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = tracker_project_bindings.project_id AND p.deleted_at IS NULL)
  AND EXISTS (SELECT 1 FROM tracker_connections c WHERE c.id = tracker_project_bindings.connection_id AND c.deleted_at IS NULL)
ORDER BY tracker_project_bindings.created_at ASC;

-- ListEnabledTrackerBindingsByConnection lists all enabled bindings linked to a connection.
-- name: ListEnabledTrackerBindingsByConnection :many
SELECT *
FROM tracker_project_bindings
WHERE tracker_project_bindings.workspace_id = sqlc.arg('workspace_id')
  AND tracker_project_bindings.connection_id = sqlc.arg('connection_id')
  AND tracker_project_bindings.enabled = 1
  AND tracker_project_bindings.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = tracker_project_bindings.project_id AND p.deleted_at IS NULL)
  AND EXISTS (SELECT 1 FROM tracker_connections c WHERE c.id = tracker_project_bindings.connection_id AND c.deleted_at IS NULL)
ORDER BY tracker_project_bindings.created_at ASC;

-- UpdateTrackerProjectBinding updates hierarchy, direction, filter flags, status mappings, cursor, and enabled state.
-- name: UpdateTrackerProjectBinding :one
UPDATE tracker_project_bindings
SET
    connection_id = sqlc.arg('connection_id'),
    scope_kind = sqlc.arg('scope_kind'),
    external_team_id = sqlc.arg('external_team_id'),
    external_space_id = sqlc.arg('external_space_id'),
    external_space_name = sqlc.arg('external_space_name'),
    external_folder_id = sqlc.arg('external_folder_id'),
    external_folder_name = sqlc.arg('external_folder_name'),
    external_list_id = sqlc.arg('external_list_id'),
    external_list_name = sqlc.arg('external_list_name'),
    sync_direction = sqlc.arg('sync_direction'),
    only_assigned_to_me = sqlc.arg('only_assigned_to_me'),
    include_closed = sqlc.arg('include_closed'),
    auto_archive_upstream = sqlc.arg('auto_archive_upstream'),
    status_map_json = sqlc.arg('status_map_json'),
    last_cursor_ms = sqlc.arg('last_cursor_ms'),
    sync_state_json = sqlc.arg('sync_state_json'),
    enabled = sqlc.arg('enabled'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- UpdateTrackerProjectBindingSyncState persists the incremental cursor and last synchronization run summary.
-- name: UpdateTrackerProjectBindingSyncState :one
UPDATE tracker_project_bindings
SET
    last_cursor_ms = sqlc.arg('last_cursor_ms'),
    sync_state_json = sqlc.arg('sync_state_json'),
    last_synced_at = sqlc.narg('last_synced_at'),
    last_sync_status = sqlc.arg('last_sync_status'),
    last_sync_summary_json = sqlc.arg('last_sync_summary_json'),
    last_sync_error = sqlc.arg('last_sync_error'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- SoftDeleteTrackerProjectBinding marks an active project binding as deleted.
-- name: SoftDeleteTrackerProjectBinding :execrows
UPDATE tracker_project_bindings
SET
    deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- SoftDeleteTrackerBindingsByConnection marks all active bindings for a connection as deleted.
-- name: SoftDeleteTrackerBindingsByConnection :execrows
UPDATE tracker_project_bindings
SET
    deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND connection_id = sqlc.arg('connection_id')
  AND deleted_at IS NULL;

-- SoftDeleteTrackerBindingsByProject marks all active bindings for a project as deleted.
-- name: SoftDeleteTrackerBindingsByProject :execrows
UPDATE tracker_project_bindings
SET
    deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND project_id = sqlc.arg('project_id')
  AND deleted_at IS NULL;
