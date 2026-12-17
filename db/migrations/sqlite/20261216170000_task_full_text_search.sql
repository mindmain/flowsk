-- Migration 20261216170000_task_full_text_search provisions SQLite FTS5
-- full-text search indexing with weighted BM25 ranking across active tasks and
-- their active comments.
--
-- Architectural invariants:
-- 1. Companion map table (`task_search_fts_map`) assigns a monotonic explicit
--    `INTEGER PRIMARY KEY` (`doc_id`) per active task UUID so SQLite `VACUUM`
--    operations never renumber FTS5 `rowid` mappings.
-- 2. Envelope-aware extraction unwraps `<!--flowsk:v1-->\n` JSON payloads in
--    `tasks.description` (`$.text` and `$.meta.tags`) and `tasks.acceptance_criteria`
--    so internal metadata keys (such as `domain_kind` or `priority_scale`) are
--    never indexed as searchable user terms.
-- 3. `BEFORE DELETE ON tasks` removes FTS5 rows before `ON DELETE CASCADE`
--    purges the companion `task_search_fts_map` mapping row.
-- 4. Multi-tenant and soft-delete safety: only `deleted_at IS NULL` tasks and
--    comments remain indexed, and `SearchTasksFullText` queries re-verify
--    `workspace_id` and `deleted_at IS NULL` against `tasks`.

-- +goose Up
-- Companion map table binding each active task UUID to a VACUUM-stable INTEGER PRIMARY KEY `doc_id`.
-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS task_search_fts_map (
    -- Stable 64-bit integer rowid mirrored as `task_search_fts.rowid` (preserved across VACUUM).
    doc_id INTEGER PRIMARY KEY AUTOINCREMENT,
    -- Active task UUID; cascades physical task removal after BEFORE DELETE cleans FTS5.
    task_id TEXT NOT NULL UNIQUE REFERENCES tasks(id) ON DELETE CASCADE
);
-- +goose StatementEnd

-- FTS5 full-text search virtual table indexing task identifiers, external IDs,
-- titles, unwrapped descriptions, acceptance criteria, tags, and aggregated active comments.
-- +goose StatementBegin
CREATE VIRTUAL TABLE IF NOT EXISTS task_search_fts USING fts5(
    workspace_id UNINDEXED,
    project_id UNINDEXED,
    task_id UNINDEXED,
    identifier,
    external_id,
    title,
    description,
    acceptance_criteria,
    tags,
    comments,
    tokenize = 'unicode61 remove_diacritics 2'
);
-- +goose StatementEnd

-- Backfill `task_search_fts_map` with deterministic `doc_id` entries for all existing active tasks.
-- +goose StatementBegin
INSERT OR IGNORE INTO task_search_fts_map (task_id)
SELECT id
FROM tasks
WHERE deleted_at IS NULL;
-- +goose StatementEnd

-- Backfill `task_search_fts` for all existing active tasks and their active comments.
-- +goose StatementBegin
INSERT INTO task_search_fts (
    rowid,
    workspace_id,
    project_id,
    task_id,
    identifier,
    external_id,
    title,
    description,
    acceptance_criteria,
    tags,
    comments
)
SELECT
    m.doc_id,
    t.workspace_id,
    t.project_id,
    t.id,
    t.identifier,
    COALESCE(t.external_id, ''),
    t.title,
    CASE
        WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
             AND json_valid(substr(t.description, 18))
        THEN COALESCE(json_extract(substr(t.description, 18), '$.text'), '')
        ELSE t.description
    END,
    CASE
        WHEN substr(t.acceptance_criteria, 1, 17) = '<!--flowsk:v1-->' || char(10)
             AND json_valid(substr(t.acceptance_criteria, 18))
             AND json_type(substr(t.acceptance_criteria, 18)) = 'array'
        THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.acceptance_criteria, 18))), '')
        ELSE t.acceptance_criteria
    END,
    CASE
        WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
             AND json_valid(substr(t.description, 18))
             AND json_type(substr(t.description, 18), '$.meta.tags') = 'array'
        THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.description, 18), '$.meta.tags')), '')
        ELSE ''
    END,
    COALESCE((
        SELECT group_concat(c.body, ' ')
        FROM task_comments c
        WHERE c.workspace_id = t.workspace_id
          AND c.task_id = t.id
          AND c.deleted_at IS NULL
    ), '')
FROM tasks t
JOIN task_search_fts_map m ON m.task_id = t.id
WHERE t.deleted_at IS NULL;
-- +goose StatementEnd

-- Trigger `trg_tasks_fts_insert`: indexes newly inserted active tasks into `task_search_fts_map` and `task_search_fts`.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_tasks_fts_insert
AFTER INSERT ON tasks
FOR EACH ROW
WHEN NEW.deleted_at IS NULL
BEGIN
    INSERT OR IGNORE INTO task_search_fts_map (task_id)
    VALUES (NEW.id);

    INSERT INTO task_search_fts (
        rowid,
        workspace_id,
        project_id,
        task_id,
        identifier,
        external_id,
        title,
        description,
        acceptance_criteria,
        tags,
        comments
    )
    SELECT
        m.doc_id,
        NEW.workspace_id,
        NEW.project_id,
        NEW.id,
        NEW.identifier,
        COALESCE(NEW.external_id, ''),
        NEW.title,
        CASE
            WHEN substr(NEW.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(NEW.description, 18))
            THEN COALESCE(json_extract(substr(NEW.description, 18), '$.text'), '')
            ELSE NEW.description
        END,
        CASE
            WHEN substr(NEW.acceptance_criteria, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(NEW.acceptance_criteria, 18))
                 AND json_type(substr(NEW.acceptance_criteria, 18)) = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(NEW.acceptance_criteria, 18))), '')
            ELSE NEW.acceptance_criteria
        END,
        CASE
            WHEN substr(NEW.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(NEW.description, 18))
                 AND json_type(substr(NEW.description, 18), '$.meta.tags') = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(NEW.description, 18), '$.meta.tags')), '')
            ELSE ''
        END,
        COALESCE((
            SELECT group_concat(c.body, ' ')
            FROM task_comments c
            WHERE c.workspace_id = NEW.workspace_id
              AND c.task_id = NEW.id
              AND c.deleted_at IS NULL
        ), '')
    FROM task_search_fts_map m
    WHERE m.task_id = NEW.id;
END;
-- +goose StatementEnd

-- Trigger `trg_tasks_fts_update`: refreshes FTS5 content when searchable task columns change,
-- removes the FTS5 and map rows on soft-delete (`NEW.deleted_at IS NOT NULL`), and re-indexes on restore.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_tasks_fts_update
AFTER UPDATE OF identifier, external_id, title, description, acceptance_criteria, deleted_at, project_id ON tasks
FOR EACH ROW
BEGIN
    DELETE FROM task_search_fts
    WHERE rowid = (SELECT doc_id FROM task_search_fts_map WHERE task_id = OLD.id);

    DELETE FROM task_search_fts_map
    WHERE task_id = NEW.id
      AND NEW.deleted_at IS NOT NULL;

    INSERT OR IGNORE INTO task_search_fts_map (task_id)
    SELECT NEW.id
    WHERE NEW.deleted_at IS NULL;

    INSERT INTO task_search_fts (
        rowid,
        workspace_id,
        project_id,
        task_id,
        identifier,
        external_id,
        title,
        description,
        acceptance_criteria,
        tags,
        comments
    )
    SELECT
        m.doc_id,
        NEW.workspace_id,
        NEW.project_id,
        NEW.id,
        NEW.identifier,
        COALESCE(NEW.external_id, ''),
        NEW.title,
        CASE
            WHEN substr(NEW.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(NEW.description, 18))
            THEN COALESCE(json_extract(substr(NEW.description, 18), '$.text'), '')
            ELSE NEW.description
        END,
        CASE
            WHEN substr(NEW.acceptance_criteria, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(NEW.acceptance_criteria, 18))
                 AND json_type(substr(NEW.acceptance_criteria, 18)) = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(NEW.acceptance_criteria, 18))), '')
            ELSE NEW.acceptance_criteria
        END,
        CASE
            WHEN substr(NEW.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(NEW.description, 18))
                 AND json_type(substr(NEW.description, 18), '$.meta.tags') = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(NEW.description, 18), '$.meta.tags')), '')
            ELSE ''
        END,
        COALESCE((
            SELECT group_concat(c.body, ' ')
            FROM task_comments c
            WHERE c.workspace_id = NEW.workspace_id
              AND c.task_id = NEW.id
              AND c.deleted_at IS NULL
        ), '')
    FROM task_search_fts_map m
    WHERE m.task_id = NEW.id
      AND NEW.deleted_at IS NULL;
END;
-- +goose StatementEnd

-- Trigger `trg_tasks_fts_delete`: removes the task's FTS5 row BEFORE physical DELETE
-- so `task_search_fts_map` still holds `OLD.id` before `ON DELETE CASCADE` deletes it.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_tasks_fts_delete
BEFORE DELETE ON tasks
FOR EACH ROW
BEGIN
    DELETE FROM task_search_fts
    WHERE rowid = (SELECT doc_id FROM task_search_fts_map WHERE task_id = OLD.id);
END;
-- +goose StatementEnd

-- Trigger `trg_task_comments_fts_insert`: refreshes the parent task's FTS5 row
-- when a new active comment is appended.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_task_comments_fts_insert
AFTER INSERT ON task_comments
FOR EACH ROW
WHEN NEW.deleted_at IS NULL
BEGIN
    DELETE FROM task_search_fts
    WHERE rowid = (SELECT doc_id FROM task_search_fts_map WHERE task_id = NEW.task_id);

    INSERT OR IGNORE INTO task_search_fts_map (task_id)
    SELECT t.id
    FROM tasks t
    WHERE t.id = NEW.task_id
      AND t.deleted_at IS NULL;

    INSERT INTO task_search_fts (
        rowid,
        workspace_id,
        project_id,
        task_id,
        identifier,
        external_id,
        title,
        description,
        acceptance_criteria,
        tags,
        comments
    )
    SELECT
        m.doc_id,
        t.workspace_id,
        t.project_id,
        t.id,
        t.identifier,
        COALESCE(t.external_id, ''),
        t.title,
        CASE
            WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.description, 18))
            THEN COALESCE(json_extract(substr(t.description, 18), '$.text'), '')
            ELSE t.description
        END,
        CASE
            WHEN substr(t.acceptance_criteria, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.acceptance_criteria, 18))
                 AND json_type(substr(t.acceptance_criteria, 18)) = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.acceptance_criteria, 18))), '')
            ELSE t.acceptance_criteria
        END,
        CASE
            WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.description, 18))
                 AND json_type(substr(t.description, 18), '$.meta.tags') = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.description, 18), '$.meta.tags')), '')
            ELSE ''
        END,
        COALESCE((
            SELECT group_concat(c.body, ' ')
            FROM task_comments c
            WHERE c.workspace_id = t.workspace_id
              AND c.task_id = t.id
              AND c.deleted_at IS NULL
        ), '')
    FROM tasks t
    JOIN task_search_fts_map m ON m.task_id = t.id
    WHERE t.id = NEW.task_id
      AND t.deleted_at IS NULL;
END;
-- +goose StatementEnd

-- Trigger `trg_task_comments_fts_update`: refreshes the parent task's FTS5 row
-- (and previous parent task if `task_id` changed) when a comment body or `deleted_at` changes.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_task_comments_fts_update
AFTER UPDATE OF body, deleted_at, task_id ON task_comments
FOR EACH ROW
BEGIN
    DELETE FROM task_search_fts
    WHERE rowid = (SELECT doc_id FROM task_search_fts_map WHERE task_id = OLD.task_id);

    INSERT INTO task_search_fts (
        rowid,
        workspace_id,
        project_id,
        task_id,
        identifier,
        external_id,
        title,
        description,
        acceptance_criteria,
        tags,
        comments
    )
    SELECT
        m.doc_id,
        t.workspace_id,
        t.project_id,
        t.id,
        t.identifier,
        COALESCE(t.external_id, ''),
        t.title,
        CASE
            WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.description, 18))
            THEN COALESCE(json_extract(substr(t.description, 18), '$.text'), '')
            ELSE t.description
        END,
        CASE
            WHEN substr(t.acceptance_criteria, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.acceptance_criteria, 18))
                 AND json_type(substr(t.acceptance_criteria, 18)) = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.acceptance_criteria, 18))), '')
            ELSE t.acceptance_criteria
        END,
        CASE
            WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.description, 18))
                 AND json_type(substr(t.description, 18), '$.meta.tags') = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.description, 18), '$.meta.tags')), '')
            ELSE ''
        END,
        COALESCE((
            SELECT group_concat(c.body, ' ')
            FROM task_comments c
            WHERE c.workspace_id = t.workspace_id
              AND c.task_id = t.id
              AND c.deleted_at IS NULL
        ), '')
    FROM tasks t
    JOIN task_search_fts_map m ON m.task_id = t.id
    WHERE t.id = OLD.task_id
      AND t.deleted_at IS NULL;

    DELETE FROM task_search_fts
    WHERE NEW.task_id <> OLD.task_id
      AND rowid = (SELECT doc_id FROM task_search_fts_map WHERE task_id = NEW.task_id);

    INSERT INTO task_search_fts (
        rowid,
        workspace_id,
        project_id,
        task_id,
        identifier,
        external_id,
        title,
        description,
        acceptance_criteria,
        tags,
        comments
    )
    SELECT
        m.doc_id,
        t.workspace_id,
        t.project_id,
        t.id,
        t.identifier,
        COALESCE(t.external_id, ''),
        t.title,
        CASE
            WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.description, 18))
            THEN COALESCE(json_extract(substr(t.description, 18), '$.text'), '')
            ELSE t.description
        END,
        CASE
            WHEN substr(t.acceptance_criteria, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.acceptance_criteria, 18))
                 AND json_type(substr(t.acceptance_criteria, 18)) = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.acceptance_criteria, 18))), '')
            ELSE t.acceptance_criteria
        END,
        CASE
            WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.description, 18))
                 AND json_type(substr(t.description, 18), '$.meta.tags') = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.description, 18), '$.meta.tags')), '')
            ELSE ''
        END,
        COALESCE((
            SELECT group_concat(c.body, ' ')
            FROM task_comments c
            WHERE c.workspace_id = t.workspace_id
              AND c.task_id = t.id
              AND c.deleted_at IS NULL
        ), '')
    FROM tasks t
    JOIN task_search_fts_map m ON m.task_id = t.id
    WHERE NEW.task_id <> OLD.task_id
      AND t.id = NEW.task_id
      AND t.deleted_at IS NULL;
END;
-- +goose StatementEnd

-- Trigger `trg_task_comments_fts_delete`: refreshes the parent task's FTS5 row
-- when a comment row is physically deleted while the parent task remains active.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_task_comments_fts_delete
AFTER DELETE ON task_comments
FOR EACH ROW
BEGIN
    DELETE FROM task_search_fts
    WHERE rowid = (SELECT doc_id FROM task_search_fts_map WHERE task_id = OLD.task_id);

    INSERT INTO task_search_fts (
        rowid,
        workspace_id,
        project_id,
        task_id,
        identifier,
        external_id,
        title,
        description,
        acceptance_criteria,
        tags,
        comments
    )
    SELECT
        m.doc_id,
        t.workspace_id,
        t.project_id,
        t.id,
        t.identifier,
        COALESCE(t.external_id, ''),
        t.title,
        CASE
            WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.description, 18))
            THEN COALESCE(json_extract(substr(t.description, 18), '$.text'), '')
            ELSE t.description
        END,
        CASE
            WHEN substr(t.acceptance_criteria, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.acceptance_criteria, 18))
                 AND json_type(substr(t.acceptance_criteria, 18)) = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.acceptance_criteria, 18))), '')
            ELSE t.acceptance_criteria
        END,
        CASE
            WHEN substr(t.description, 1, 17) = '<!--flowsk:v1-->' || char(10)
                 AND json_valid(substr(t.description, 18))
                 AND json_type(substr(t.description, 18), '$.meta.tags') = 'array'
            THEN COALESCE((SELECT group_concat(value, ' ') FROM json_each(substr(t.description, 18), '$.meta.tags')), '')
            ELSE ''
        END,
        COALESCE((
            SELECT group_concat(c.body, ' ')
            FROM task_comments c
            WHERE c.workspace_id = t.workspace_id
              AND c.task_id = t.id
              AND c.deleted_at IS NULL
        ), '')
    FROM tasks t
    JOIN task_search_fts_map m ON m.task_id = t.id
    WHERE t.id = OLD.task_id
      AND t.deleted_at IS NULL;
END;
-- +goose StatementEnd

-- +goose Down
-- Tear down all six FTS synchronization triggers, the FTS5 virtual table,
-- and the companion `task_search_fts_map` table in strict dependency order.
-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_task_comments_fts_delete;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_task_comments_fts_update;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_task_comments_fts_insert;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_tasks_fts_delete;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_tasks_fts_update;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_tasks_fts_insert;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE IF EXISTS task_search_fts;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE IF EXISTS task_search_fts_map;
-- +goose StatementEnd
