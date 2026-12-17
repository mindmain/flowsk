-- Singleton instance identity and peer-sync tracking table for SQLite.
-- Ensures every local or containerized SQLite Flowsk database mints and
-- preserves a single permanent instance_id UUID without storing host paths.

-- +goose Up
-- Singleton table storing this Flowsk node's permanent instance_id UUID and most recent peer sync provenance.
CREATE TABLE IF NOT EXISTS instance_metadata (
    -- Fixed singleton primary key constrained to 1 so at most one metadata row can exist.
    singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
    -- Permanent immutable UUID identifying this Flowsk database instance across peer syncs, CLI, and Web UI.
    instance_id TEXT NOT NULL CHECK (length(trim(instance_id)) > 0),
    -- Optional UUID of the source peer instance from which the most recent sync snapshot was imported.
    last_synced_from_instance_id TEXT DEFAULT NULL,
    -- Optional ISO-8601 UTC timestamp recording when the most recent peer sync import completed.
    last_synced_at TEXT DEFAULT NULL,
    -- Creation timestamp in ISO-8601 UTC format recorded when instance_id was minted.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Last modification timestamp in ISO-8601 UTC format updated on sync metadata writes.
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

-- +goose Down
-- Drop the singleton instance_metadata table when rolling back this migration.
DROP TABLE IF EXISTS instance_metadata;
