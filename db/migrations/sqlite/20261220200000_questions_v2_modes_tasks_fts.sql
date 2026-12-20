-- Migration 20261220200000_questions_v2_modes_tasks_fts extends `questions`
-- with structured answer modes (`text`, `single_select`, `multi_select`),
-- option definitions, custom-answer toggle, selected option IDs, a multi-task
-- join table (`question_tasks`), and a VACUUM-safe SQLite FTS5 full-text index
-- (`question_search_fts`) across active question identifiers, titles, context,
-- option labels/descriptions (never raw JSON keys), and answers.

-- +goose Up
-- Add structured answer mode column (defaults to 'text' for backward compatibility).
ALTER TABLE questions
    ADD COLUMN answer_mode TEXT NOT NULL DEFAULT 'text'
    CHECK (answer_mode IN ('text', 'single_select', 'multi_select'));

-- Add JSON-encoded array of structured QuestionOption entries.
ALTER TABLE questions
    ADD COLUMN options_json TEXT NOT NULL DEFAULT '[]';

-- Add boolean-equivalent integer controlling whether custom notes/answers are permitted.
ALTER TABLE questions
    ADD COLUMN allow_custom_answer INTEGER NOT NULL DEFAULT 1
    CHECK (allow_custom_answer IN (0, 1));

-- Add JSON-encoded array of selected option identifiers recorded upon resolution.
ALTER TABLE questions
    ADD COLUMN selected_option_ids_json TEXT NOT NULL DEFAULT '[]';

-- Join table enabling one shared Question to link cleanly to multiple Tasks.
CREATE TABLE IF NOT EXISTS question_tasks (
    -- Owning tenant workspace UUID; cascades physical workspace removal.
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Linked question UUID; cascades physical question removal.
    question_id TEXT NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    -- Linked task UUID; cascades physical task removal.
    task_id TEXT NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    -- UTC creation timestamp in ISO-8601 format.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Composite primary key preventing duplicate (question_id, task_id) links.
    PRIMARY KEY (question_id, task_id)
);

-- Accelerate finding all questions linked to a given task inside a workspace.
CREATE INDEX IF NOT EXISTS idx_question_tasks_ws_task
    ON question_tasks (workspace_id, task_id);

-- Accelerate finding all tasks linked to a given question inside a workspace.
CREATE INDEX IF NOT EXISTS idx_question_tasks_ws_question
    ON question_tasks (workspace_id, question_id);

-- Backfill `question_tasks` from existing legacy single `questions.task_id` links.
INSERT OR IGNORE INTO question_tasks (workspace_id, question_id, task_id, created_at)
SELECT workspace_id, id, task_id, created_at
FROM questions
WHERE task_id IS NOT NULL
  AND deleted_at IS NULL;

-- Companion map table binding each active question UUID to a VACUUM-stable INTEGER PRIMARY KEY `doc_id`.
-- +goose StatementBegin
CREATE TABLE IF NOT EXISTS question_search_fts_map (
    -- Stable 64-bit integer rowid mirrored as `question_search_fts.rowid` (preserved across VACUUM).
    doc_id INTEGER PRIMARY KEY AUTOINCREMENT,
    -- Active question UUID; cascades physical question removal after BEFORE DELETE cleans FTS5.
    question_id TEXT NOT NULL UNIQUE REFERENCES questions(id) ON DELETE CASCADE
);
-- +goose StatementEnd

-- FTS5 full-text search virtual table indexing active question identifiers,
-- titles, context, extracted option labels/descriptions, and answers.
-- +goose StatementBegin
CREATE VIRTUAL TABLE IF NOT EXISTS question_search_fts USING fts5(
    workspace_id UNINDEXED,
    project_id UNINDEXED,
    question_id UNINDEXED,
    identifier,
    title,
    context,
    options_text,
    answer,
    tokenize = 'unicode61 remove_diacritics 2'
);
-- +goose StatementEnd

-- Backfill `question_search_fts_map` for all existing active questions.
-- +goose StatementBegin
INSERT OR IGNORE INTO question_search_fts_map (question_id)
SELECT id
FROM questions
WHERE deleted_at IS NULL;
-- +goose StatementEnd

-- Backfill `question_search_fts` extracting only option labels and descriptions (never JSON keys).
-- +goose StatementBegin
INSERT INTO question_search_fts (
    rowid,
    workspace_id,
    project_id,
    question_id,
    identifier,
    title,
    context,
    options_text,
    answer
)
SELECT
    m.doc_id,
    q.workspace_id,
    q.project_id,
    q.id,
    q.identifier,
    q.title,
    q.context,
    CASE
        WHEN json_valid(q.options_json) AND json_type(q.options_json) = 'array'
        THEN COALESCE((
            SELECT group_concat(
                trim(COALESCE(json_extract(value, '$.label'), '') || ' ' || COALESCE(json_extract(value, '$.description'), '')),
                ' '
            )
            FROM json_each(q.options_json)
        ), '')
        ELSE ''
    END,
    q.answer
FROM questions q
JOIN question_search_fts_map m ON m.question_id = q.id
WHERE q.deleted_at IS NULL;
-- +goose StatementEnd

-- Trigger syncing newly inserted active questions into `question_search_fts_map` and `question_search_fts`.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_questions_fts_ai
AFTER INSERT ON questions
WHEN NEW.deleted_at IS NULL
BEGIN
    INSERT OR IGNORE INTO question_search_fts_map (question_id) VALUES (NEW.id);
    DELETE FROM question_search_fts
    WHERE rowid = (SELECT doc_id FROM question_search_fts_map WHERE question_id = NEW.id);
    INSERT INTO question_search_fts (
        rowid,
        workspace_id,
        project_id,
        question_id,
        identifier,
        title,
        context,
        options_text,
        answer
    )
    SELECT
        m.doc_id,
        NEW.workspace_id,
        NEW.project_id,
        NEW.id,
        NEW.identifier,
        NEW.title,
        NEW.context,
        CASE
            WHEN json_valid(NEW.options_json) AND json_type(NEW.options_json) = 'array'
            THEN COALESCE((
                SELECT group_concat(
                    trim(COALESCE(json_extract(value, '$.label'), '') || ' ' || COALESCE(json_extract(value, '$.description'), '')),
                    ' '
                )
                FROM json_each(NEW.options_json)
            ), '')
            ELSE ''
        END,
        NEW.answer
    FROM question_search_fts_map m
    WHERE m.question_id = NEW.id;
END;
-- +goose StatementEnd

-- Trigger keeping `question_search_fts` synchronized across active updates, soft-deletes, and restores.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_questions_fts_au
AFTER UPDATE ON questions
BEGIN
    DELETE FROM question_search_fts
    WHERE rowid IN (SELECT doc_id FROM question_search_fts_map WHERE question_id = OLD.id);
    DELETE FROM question_search_fts_map
    WHERE question_id = OLD.id
      AND NEW.deleted_at IS NOT NULL;
    INSERT OR IGNORE INTO question_search_fts_map (question_id)
    SELECT NEW.id
    WHERE NEW.deleted_at IS NULL;
    INSERT INTO question_search_fts (
        rowid,
        workspace_id,
        project_id,
        question_id,
        identifier,
        title,
        context,
        options_text,
        answer
    )
    SELECT
        m.doc_id,
        NEW.workspace_id,
        NEW.project_id,
        NEW.id,
        NEW.identifier,
        NEW.title,
        NEW.context,
        CASE
            WHEN json_valid(NEW.options_json) AND json_type(NEW.options_json) = 'array'
            THEN COALESCE((
                SELECT group_concat(
                    trim(COALESCE(json_extract(value, '$.label'), '') || ' ' || COALESCE(json_extract(value, '$.description'), '')),
                    ' '
                )
                FROM json_each(NEW.options_json)
            ), '')
            ELSE ''
        END,
        NEW.answer
    FROM question_search_fts_map m
    WHERE m.question_id = NEW.id
      AND NEW.deleted_at IS NULL;
END;
-- +goose StatementEnd

-- Trigger purging the FTS5 row BEFORE physical question deletion cascades `question_search_fts_map`.
-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_questions_fts_bd
BEFORE DELETE ON questions
BEGIN
    DELETE FROM question_search_fts
    WHERE rowid IN (SELECT doc_id FROM question_search_fts_map WHERE question_id = OLD.id);
END;
-- +goose StatementEnd

-- +goose Down
-- Tear down FTS triggers, FTS5 table, map table, join table, and Questions v2 columns in reverse order.
-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_questions_fts_bd;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_questions_fts_au;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TRIGGER IF EXISTS trg_questions_fts_ai;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE IF EXISTS question_search_fts;
-- +goose StatementEnd

-- +goose StatementBegin
DROP TABLE IF EXISTS question_search_fts_map;
-- +goose StatementEnd

DROP INDEX IF EXISTS idx_question_tasks_ws_question;
DROP INDEX IF EXISTS idx_question_tasks_ws_task;
DROP TABLE IF EXISTS question_tasks;
ALTER TABLE questions DROP COLUMN selected_option_ids_json;
ALTER TABLE questions DROP COLUMN allow_custom_answer;
ALTER TABLE questions DROP COLUMN options_json;
ALTER TABLE questions DROP COLUMN answer_mode;
