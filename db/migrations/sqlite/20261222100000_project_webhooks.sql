-- Migration 20261222100000_project_webhooks creates per-project outbound webhook
-- security configurations (shared visible signing token), webhook subscriptions,
-- and transactional outbox / delivery history tables for SQLite.
-- Strictly excluded from peer-to-peer Flowsk sync exports so project tokens and
-- local automation endpoints remain scoped to this instance.

-- +goose Up
-- Per-project shared webhook signing token configuration.
CREATE TABLE IF NOT EXISTS project_webhook_configs (
    -- Owning logical project UUID referencing projects(id).
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    -- Owning tenant workspace UUID referencing workspaces(id).
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Shared project signing token intentionally visible to internal operators for listener verification.
    signing_token TEXT NOT NULL CHECK (length(trim(signing_token)) > 0),
    -- Creation timestamp in ISO-8601 UTC format.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Last modification timestamp in ISO-8601 UTC format.
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now'))
);

-- Accelerate workspace-scoped lookups of project webhook token configurations.
CREATE INDEX IF NOT EXISTS idx_project_webhook_configs_ws
    ON project_webhook_configs (workspace_id, project_id);

-- Per-project outbound HTTP POST webhook subscriptions.
CREATE TABLE IF NOT EXISTS project_webhooks (
    -- UUIDv7 primary key uniquely identifying this webhook subscription.
    id TEXT PRIMARY KEY,
    -- Owning tenant workspace UUID referencing workspaces(id).
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Owning logical project UUID referencing projects(id).
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- Optional operator-friendly display name shown in Settings and CLI output.
    name TEXT NOT NULL DEFAULT '',
    -- Validated HTTP or HTTPS destination URL receiving JSON POST payloads.
    target_url TEXT NOT NULL CHECK (length(trim(target_url)) > 0),
    -- JSON-encoded array of subscribed event types (or ["*"] for all project events).
    events_json TEXT NOT NULL DEFAULT '[]',
    -- Boolean flag (0/1) enabling or pausing outbound deliveries for this webhook.
    enabled INTEGER NOT NULL DEFAULT 1 CHECK (enabled IN (0, 1)),
    -- Outcome summary of the latest delivery attempt ('idle', 'ok', or 'failed').
    last_delivery_status TEXT NOT NULL DEFAULT 'idle' CHECK (last_delivery_status IN ('idle', 'ok', 'failed')),
    -- Latest HTTP response status code returned by the listener (0 if none or network error).
    last_http_status INTEGER NOT NULL DEFAULT 0,
    -- Optional ISO-8601 UTC timestamp of the latest completed delivery attempt.
    last_delivered_at TEXT DEFAULT NULL,
    -- Truncated diagnostic error message from the latest failed delivery, if any.
    last_error TEXT NOT NULL DEFAULT '',
    -- Creation timestamp in ISO-8601 UTC format.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Last modification timestamp in ISO-8601 UTC format.
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Optional ISO-8601 UTC soft-delete tombstone timestamp.
    deleted_at TEXT DEFAULT NULL
);

-- Accelerate listing active webhook subscriptions for a project.
CREATE INDEX IF NOT EXISTS idx_project_webhooks_ws_project
    ON project_webhooks (workspace_id, project_id)
    WHERE deleted_at IS NULL;

-- Accelerate hot-path lookup of enabled webhooks inside transactional outbox hooks.
CREATE INDEX IF NOT EXISTS idx_project_webhooks_ws_project_enabled
    ON project_webhooks (workspace_id, project_id, enabled)
    WHERE deleted_at IS NULL AND enabled = 1;

-- Transactional outbox and recent delivery history log for outbound project webhooks.
CREATE TABLE IF NOT EXISTS webhook_deliveries (
    -- UUIDv7 primary key uniquely identifying this delivery (also sent as X-Flowsk-Delivery).
    id TEXT PRIMARY KEY,
    -- Owning tenant workspace UUID referencing workspaces(id).
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Owning logical project UUID referencing projects(id).
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- Parent webhook subscription UUID referencing project_webhooks(id).
    webhook_id TEXT NOT NULL REFERENCES project_webhooks(id) ON DELETE CASCADE,
    -- Canonical emitted event identifier (for example, 'plan.completed', 'question.all_answered').
    event_type TEXT NOT NULL CHECK (length(trim(event_type)) > 0),
    -- Optional bounded-context resource type associated with the event.
    resource_type TEXT NOT NULL DEFAULT '',
    -- Optional resource identifier associated with the event.
    resource_id TEXT NOT NULL DEFAULT '',
    -- Snapshot of destination target URL used when enqueuing the delivery.
    target_url TEXT NOT NULL CHECK (length(trim(target_url)) > 0),
    -- Serialized UTF-8 JSON webhook payload body.
    payload_json TEXT NOT NULL,
    -- Current delivery lifecycle state ('pending', 'delivering', 'succeeded', 'failed').
    status TEXT NOT NULL DEFAULT 'pending' CHECK (status IN ('pending', 'delivering', 'succeeded', 'failed')),
    -- Number of HTTP dispatch attempts executed so far.
    attempt_count INTEGER NOT NULL DEFAULT 0 CHECK (attempt_count >= 0),
    -- Maximum dispatch attempts allowed before transitioning to terminal 'failed'.
    max_attempts INTEGER NOT NULL DEFAULT 3 CHECK (max_attempts >= 1),
    -- ISO-8601 UTC timestamp when the delivery becomes eligible for dispatch.
    next_attempt_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- HTTP status code returned by the listener (0 if pending or transport error).
    http_status INTEGER NOT NULL DEFAULT 0,
    -- Truncated UTF-8 safe excerpt of the HTTP response body.
    response_excerpt TEXT NOT NULL DEFAULT '',
    -- Truncated error summary captured on transport or non-2xx failures.
    error_message TEXT NOT NULL DEFAULT '',
    -- Round-trip request latency in milliseconds for the latest attempt.
    duration_ms INTEGER NOT NULL DEFAULT 0,
    -- Creation timestamp in ISO-8601 UTC format.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Last modification timestamp in ISO-8601 UTC format.
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Optional ISO-8601 UTC timestamp when delivery succeeded or terminated.
    delivered_at TEXT DEFAULT NULL
);

-- Accelerate dispatcher scans for due pending deliveries.
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_due
    ON webhook_deliveries (status, next_attempt_at)
    WHERE status = 'pending';

-- Accelerate stale delivering recovery scans.
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_delivering
    ON webhook_deliveries (status, updated_at)
    WHERE status = 'delivering';

-- Accelerate listing recent deliveries for a project newest-first.
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_project
    ON webhook_deliveries (workspace_id, project_id, created_at DESC);

-- Accelerate listing recent deliveries filtered to a single webhook newest-first.
CREATE INDEX IF NOT EXISTS idx_webhook_deliveries_webhook
    ON webhook_deliveries (workspace_id, webhook_id, created_at DESC);

-- +goose Down
-- Drop webhook tables in dependency order.
DROP TABLE IF EXISTS webhook_deliveries;
DROP TABLE IF EXISTS project_webhooks;
DROP TABLE IF EXISTS project_webhook_configs;
