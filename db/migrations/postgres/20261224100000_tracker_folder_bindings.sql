-- Migration 20261224100000_tracker_folder_bindings extends tracker_project_bindings
-- for PostgreSQL to support folder-level bindings that automatically track all lists/sprints
-- inside an upstream folder, upstream auto-archive reconciliation, and persisted per-list
-- incremental sync cursor state.

-- +goose Up
-- Relax the legacy list-only CHECK constraint and default external_list_id to empty string.
ALTER TABLE tracker_project_bindings DROP CONSTRAINT IF EXISTS tracker_project_bindings_external_list_id_check;
ALTER TABLE tracker_project_bindings ALTER COLUMN external_list_id SET DEFAULT '';

-- Binding scope granularity ('list' targets one list; 'folder' auto-tracks all lists/sprints in a folder).
ALTER TABLE tracker_project_bindings
    ADD COLUMN scope_kind TEXT NOT NULL DEFAULT 'list'
    CHECK (scope_kind IN ('list', 'folder'));

-- Controls whether archived upstream lists/tasks automatically archive synced Flowsk tasks.
ALTER TABLE tracker_project_bindings
    ADD COLUMN auto_archive_upstream BOOLEAN NOT NULL DEFAULT FALSE;

-- JSON object encoding per-list incremental cursors, known lists, and task-to-list ownership.
ALTER TABLE tracker_project_bindings
    ADD COLUMN sync_state_json TEXT NOT NULL DEFAULT '{}';

-- Enforce scope-specific external target identifiers.
ALTER TABLE tracker_project_bindings
    ADD CONSTRAINT tracker_project_bindings_scope_target_check
    CHECK (
        (scope_kind = 'list' AND length(trim(external_list_id)) > 0)
        OR (scope_kind = 'folder' AND length(trim(external_folder_id)) > 0)
    );

-- Scope list uniqueness strictly to active list bindings and add folder uniqueness for folder bindings.
DROP INDEX IF EXISTS idx_tracker_bindings_unique_list;
CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_bindings_unique_list
    ON tracker_project_bindings (workspace_id, project_id, provider, external_list_id)
    WHERE deleted_at IS NULL AND scope_kind = 'list';

CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_bindings_unique_folder
    ON tracker_project_bindings (workspace_id, project_id, provider, external_folder_id)
    WHERE deleted_at IS NULL AND scope_kind = 'folder';

-- +goose Down
-- Remove folder-scoped rows and restore the original list-only constraint and unique index.
DROP INDEX IF EXISTS idx_tracker_bindings_unique_folder;
DELETE FROM tracker_project_bindings WHERE scope_kind <> 'list';

ALTER TABLE tracker_project_bindings DROP CONSTRAINT IF EXISTS tracker_project_bindings_scope_target_check;
ALTER TABLE tracker_project_bindings DROP COLUMN IF EXISTS sync_state_json;
ALTER TABLE tracker_project_bindings DROP COLUMN IF EXISTS auto_archive_upstream;
ALTER TABLE tracker_project_bindings DROP COLUMN IF EXISTS scope_kind;

ALTER TABLE tracker_project_bindings ALTER COLUMN external_list_id DROP DEFAULT;
ALTER TABLE tracker_project_bindings
    ADD CONSTRAINT tracker_project_bindings_external_list_id_check
    CHECK (length(trim(external_list_id)) > 0);

DROP INDEX IF EXISTS idx_tracker_bindings_unique_list;
CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_bindings_unique_list
    ON tracker_project_bindings (workspace_id, project_id, provider, external_list_id)
    WHERE deleted_at IS NULL;
