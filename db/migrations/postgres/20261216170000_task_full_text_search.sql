-- Migration 20261216170000_task_full_text_search creates symmetrical PostgreSQL
-- partial GIN full-text search indexes over active tasks and active task comments
-- using the immutable 'simple' text search configuration.

-- +goose Up
-- Accelerate full-text searches across active task identifiers, external IDs,
-- titles, descriptions, and acceptance criteria (`WHERE deleted_at IS NULL`).
-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_tasks_fts_gin
    ON tasks
    USING GIN (
        to_tsvector(
            'simple',
            coalesce(identifier, '') || ' ' ||
            coalesce(external_id, '') || ' ' ||
            coalesce(title, '') || ' ' ||
            coalesce(description, '') || ' ' ||
            coalesce(acceptance_criteria, '')
        )
    )
    WHERE deleted_at IS NULL;
-- +goose StatementEnd

-- Accelerate full-text searches across active task comment bodies (`WHERE deleted_at IS NULL`).
-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_task_comments_fts_gin
    ON task_comments
    USING GIN (
        to_tsvector('simple', coalesce(body, ''))
    )
    WHERE deleted_at IS NULL;
-- +goose StatementEnd

-- +goose Down
-- Drop partial GIN full-text indexes on task_comments and tasks in reverse order.
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_task_comments_fts_gin;
-- +goose StatementEnd

-- +goose StatementBegin
DROP INDEX IF EXISTS idx_tasks_fts_gin;
-- +goose StatementEnd
