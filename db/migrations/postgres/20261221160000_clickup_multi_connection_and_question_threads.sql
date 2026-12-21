-- Migration 20261221160000_clickup_multi_connection_and_question_threads enables
-- multiple external tracker connections per (workspace_id, provider) so each project
-- can bind to its own ClickUp account/token, and extends `questions` with external
-- comment thread linkage and synchronized discussion reply storage.

-- +goose Up
-- Allow multiple active tracker connections for the same provider within one workspace.
DROP INDEX IF EXISTS idx_tracker_connections_workspace_provider;
CREATE INDEX IF NOT EXISTS idx_tracker_connections_workspace_provider
    ON tracker_connections (workspace_id, provider)
    WHERE deleted_at IS NULL;

-- Canonical external tracker provider owning the linked comment thread (for example, 'clickup').
ALTER TABLE questions ADD COLUMN external_provider TEXT NOT NULL DEFAULT '';

-- Provider-native external task identifier where the question comment was posted.
ALTER TABLE questions ADD COLUMN external_task_id TEXT NOT NULL DEFAULT '';

-- Provider-native comment identifier returned by the external tracker upon publishing.
ALTER TABLE questions ADD COLUMN external_comment_id TEXT NOT NULL DEFAULT '';

-- Validated HTTP/HTTPS deep link to the external task or comment thread.
ALTER TABLE questions ADD COLUMN external_comment_url TEXT NOT NULL DEFAULT '';

-- JSON-encoded ordered array of synchronized external discussion reply records.
ALTER TABLE questions ADD COLUMN external_replies_json TEXT NOT NULL DEFAULT '[]';

-- Optional UTC timestamp recording when external replies were last fetched.
ALTER TABLE questions ADD COLUMN external_last_synced_at TIMESTAMPTZ DEFAULT NULL;

-- Partial index accelerating lookup of active questions linked to external comment threads.
CREATE INDEX IF NOT EXISTS idx_questions_ws_external_comment
    ON questions (workspace_id, project_id, external_provider)
    WHERE deleted_at IS NULL AND external_comment_id != '';

-- +goose Down
-- Remove external comment index and columns from `questions`, then restore the unique connection index.
DROP INDEX IF EXISTS idx_questions_ws_external_comment;
ALTER TABLE questions DROP COLUMN IF EXISTS external_last_synced_at;
ALTER TABLE questions DROP COLUMN IF EXISTS external_replies_json;
ALTER TABLE questions DROP COLUMN IF EXISTS external_comment_url;
ALTER TABLE questions DROP COLUMN IF EXISTS external_comment_id;
ALTER TABLE questions DROP COLUMN IF EXISTS external_task_id;
ALTER TABLE questions DROP COLUMN IF EXISTS external_provider;

DROP INDEX IF EXISTS idx_tracker_connections_workspace_provider;
CREATE UNIQUE INDEX IF NOT EXISTS idx_tracker_connections_workspace_provider
    ON tracker_connections (workspace_id, provider)
    WHERE deleted_at IS NULL;
