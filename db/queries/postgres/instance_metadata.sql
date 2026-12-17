-- PostgreSQL queries for the singleton instance_metadata identity and peer-sync ledger.
-- The permanent instance_id is minted once on initialization and never mutated by sync updates.

-- GetInstanceMetadata retrieves the singleton instance metadata row.
-- name: GetInstanceMetadata :one
SELECT
    singleton_key,
    instance_id,
    last_synced_from_instance_id,
    last_synced_at,
    created_at,
    updated_at
FROM instance_metadata
WHERE singleton_key = 1;

-- InsertInstanceMetadataIfAbsent atomically initializes the permanent singleton instance_id if absent.
-- Concurrent startups settle safely via ON CONFLICT (singleton_key) DO NOTHING without overwriting instance_id.
-- name: InsertInstanceMetadataIfAbsent :exec
INSERT INTO instance_metadata (
    singleton_key,
    instance_id,
    created_at,
    updated_at
) VALUES (
    1,
    sqlc.arg('instance_id'),
    sqlc.arg('created_at'),
    sqlc.arg('updated_at')
)
ON CONFLICT (singleton_key) DO NOTHING;

-- UpdateInstanceSyncMetadata records the source peer instance UUID and timestamp of the latest sync import.
-- Never modifies the permanent instance_id column.
-- name: UpdateInstanceSyncMetadata :one
UPDATE instance_metadata
SET
    last_synced_from_instance_id = sqlc.narg('last_synced_from_instance_id'),
    last_synced_at = sqlc.narg('last_synced_at'),
    updated_at = sqlc.arg('updated_at')
WHERE singleton_key = 1
RETURNING
    singleton_key,
    instance_id,
    last_synced_from_instance_id,
    last_synced_at,
    created_at,
    updated_at;
