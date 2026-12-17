-- Singleton instance identity and peer-sync tracking table for PostgreSQL.
-- Ensures every PostgreSQL Flowsk database mints and preserves a single
-- permanent instance_id UUID without storing host filesystem paths.

-- +goose Up
-- Singleton table storing this Flowsk cluster's permanent instance_id UUID and most recent peer sync provenance.
CREATE TABLE IF NOT EXISTS instance_metadata (
    -- Fixed singleton primary key constrained to 1 so at most one metadata row can exist.
    singleton_key INTEGER PRIMARY KEY CHECK (singleton_key = 1),
    -- Permanent immutable UUID identifying this Flowsk database instance across peer syncs, CLI, and Web UI.
    instance_id UUID NOT NULL,
    -- Optional UUID of the source peer instance from which the most recent sync snapshot was imported.
    last_synced_from_instance_id UUID DEFAULT NULL,
    -- Optional UTC-normalized timestamp recording when the most recent peer sync import completed.
    last_synced_at TIMESTAMPTZ DEFAULT NULL,
    -- Creation timestamp in UTC-normalized TIMESTAMPTZ recorded when instance_id was minted.
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    -- Last modification timestamp in UTC-normalized TIMESTAMPTZ updated on sync metadata writes.
    updated_at TIMESTAMPTZ NOT NULL DEFAULT NOW()
);

-- +goose Down
-- Drop the singleton instance_metadata table when rolling back this migration.
DROP TABLE IF EXISTS instance_metadata;
