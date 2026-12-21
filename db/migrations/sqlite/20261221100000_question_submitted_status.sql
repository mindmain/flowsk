-- Migration 20261221100000_question_submitted_status extends SQLite `questions`
-- to allow the `'submitted'` lifecycle status (externally asked, e.g., on ClickUp,
-- awaiting client reply) and adds `submitted_at` and `submitted_note` columns.
-- Uses NO TRANSACTION so PRAGMA foreign_keys = OFF can safely rebuild `questions`
-- without cascading child rows in `question_tasks` or `question_search_fts_map`.

-- +goose NO TRANSACTION
-- +goose Up
PRAGMA foreign_keys = OFF;

-- Drop FTS5 triggers before replacing the `questions` table.
DROP TRIGGER IF EXISTS trg_questions_fts_bd;
DROP TRIGGER IF EXISTS trg_questions_fts_au;
DROP TRIGGER IF EXISTS trg_questions_fts_ai;

-- Rebuild `questions` with the expanded status CHECK constraint and external submission metadata.
CREATE TABLE questions_new (
    -- Globally unique question UUID string.
    id TEXT PRIMARY KEY,
    -- Owning workspace foreign key; cascades physical workspace removal.
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Owning project foreign key; cascades physical project removal.
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    -- Optional parent objective foreign key; clears link if the objective is physically deleted.
    objective_id TEXT DEFAULT NULL REFERENCES objectives(id) ON DELETE SET NULL,
    -- Optional linked task foreign key; clears link if the task is physically deleted.
    task_id TEXT DEFAULT NULL REFERENCES tasks(id) ON DELETE SET NULL,
    -- Per-project 1-based monotonic sequence integer used to mint question keys (e.g. "FLW-Q12").
    sequence_number INTEGER NOT NULL CHECK (sequence_number >= 1),
    -- Immutable human- and agent-friendly key combining project prefix and Q-sequence (e.g. "FLW-Q12").
    identifier TEXT NOT NULL,
    -- Concise single-line question headline.
    title TEXT NOT NULL,
    -- Detailed Markdown background context, options considered, and impact notes.
    context TEXT NOT NULL DEFAULT '',
    -- Resolution lifecycle state: 'open', 'submitted', 'answered', or 'dismissed'.
    status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'submitted', 'answered', 'dismissed')),
    -- Relative urgency rank within the project (0 = none, 1 = urgent .. 4 = low).
    priority_rank INTEGER NOT NULL DEFAULT 2 CHECK (priority_rank BETWEEN 0 AND 4),
    -- Markdown answer text or dismissal rationale recorded upon resolution.
    answer TEXT NOT NULL DEFAULT '',
    -- Optional actor who asked the question; cleared if the actor row is physically removed.
    asked_by_actor_id TEXT DEFAULT NULL REFERENCES actors(id) ON DELETE SET NULL,
    -- Optional actor who answered or dismissed the question; cleared if the actor row is physically removed.
    answered_by_actor_id TEXT DEFAULT NULL REFERENCES actors(id) ON DELETE SET NULL,
    -- ISO-8601 UTC timestamp when the question was answered or dismissed; NULL while open or submitted.
    answered_at TEXT DEFAULT NULL,
    -- Creation timestamp in ISO-8601 UTC format.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Last modification timestamp in ISO-8601 UTC format.
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Soft-delete timestamp in ISO-8601 UTC format; NULL means active.
    deleted_at TEXT DEFAULT NULL,
    -- Structured answer mode ('text', 'single_select', or 'multi_select').
    answer_mode TEXT NOT NULL DEFAULT 'text' CHECK (answer_mode IN ('text', 'single_select', 'multi_select')),
    -- JSON-encoded array of structured QuestionOption entries.
    options_json TEXT NOT NULL DEFAULT '[]',
    -- Boolean-equivalent integer controlling whether custom notes/answers are permitted.
    allow_custom_answer INTEGER NOT NULL DEFAULT 1 CHECK (allow_custom_answer IN (0, 1)),
    -- JSON-encoded array of selected option identifiers recorded upon resolution.
    selected_option_ids_json TEXT NOT NULL DEFAULT '[]',
    -- ISO-8601 UTC timestamp when the question was marked as externally submitted; NULL otherwise.
    submitted_at TEXT DEFAULT NULL,
    -- Optional external tracking note recorded when marked submitted (e.g., ClickUp ticket reference).
    submitted_note TEXT NOT NULL DEFAULT ''
);

-- Copy all existing question rows preserving primary keys and timestamps.
INSERT INTO questions_new (
    id, workspace_id, project_id, objective_id, task_id,
    sequence_number, identifier, title, context, status,
    priority_rank, answer, asked_by_actor_id, answered_by_actor_id, answered_at,
    created_at, updated_at, deleted_at,
    answer_mode, options_json, allow_custom_answer, selected_option_ids_json,
    submitted_at, submitted_note
)
SELECT
    id, workspace_id, project_id, objective_id, task_id,
    sequence_number, identifier, title, context, status,
    priority_rank, answer, asked_by_actor_id, answered_by_actor_id, answered_at,
    created_at, updated_at, deleted_at,
    answer_mode, options_json, allow_custom_answer, selected_option_ids_json,
    NULL, ''
FROM questions;

-- Replace the original table atomically.
DROP TABLE questions;
ALTER TABLE questions_new RENAME TO questions;

-- Recreate all question indexes.
CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_ws_identifier
    ON questions (workspace_id, identifier)
    WHERE deleted_at IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_project_seq
    ON questions (project_id, sequence_number);

CREATE INDEX IF NOT EXISTS idx_questions_ws_project_status
    ON questions (workspace_id, project_id, status)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_questions_ws_objective
    ON questions (workspace_id, objective_id)
    WHERE deleted_at IS NULL AND objective_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_questions_ws_task
    ON questions (workspace_id, task_id)
    WHERE deleted_at IS NULL AND task_id IS NOT NULL;

-- Recreate FTS5 triggers on the rebuilt `questions` table.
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

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_questions_fts_bd
BEFORE DELETE ON questions
BEGIN
    DELETE FROM question_search_fts
    WHERE rowid IN (SELECT doc_id FROM question_search_fts_map WHERE question_id = OLD.id);
END;
-- +goose StatementEnd

PRAGMA foreign_keys = ON;

-- +goose Down
PRAGMA foreign_keys = OFF;

-- Drop FTS5 triggers before rebuilding the previous `questions` schema.
DROP TRIGGER IF EXISTS trg_questions_fts_bd;
DROP TRIGGER IF EXISTS trg_questions_fts_au;
DROP TRIGGER IF EXISTS trg_questions_fts_ai;

-- Restore `questions` without `submitted` status, `submitted_at`, or `submitted_note`.
CREATE TABLE questions_old (
    id TEXT PRIMARY KEY,
    workspace_id TEXT NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    project_id TEXT NOT NULL REFERENCES projects(id) ON DELETE CASCADE,
    objective_id TEXT DEFAULT NULL REFERENCES objectives(id) ON DELETE SET NULL,
    task_id TEXT DEFAULT NULL REFERENCES tasks(id) ON DELETE SET NULL,
    sequence_number INTEGER NOT NULL CHECK (sequence_number >= 1),
    identifier TEXT NOT NULL,
    title TEXT NOT NULL,
    context TEXT NOT NULL DEFAULT '',
    status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'answered', 'dismissed')),
    priority_rank INTEGER NOT NULL DEFAULT 2 CHECK (priority_rank BETWEEN 0 AND 4),
    answer TEXT NOT NULL DEFAULT '',
    asked_by_actor_id TEXT DEFAULT NULL REFERENCES actors(id) ON DELETE SET NULL,
    answered_by_actor_id TEXT DEFAULT NULL REFERENCES actors(id) ON DELETE SET NULL,
    answered_at TEXT DEFAULT NULL,
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    deleted_at TEXT DEFAULT NULL,
    answer_mode TEXT NOT NULL DEFAULT 'text' CHECK (answer_mode IN ('text', 'single_select', 'multi_select')),
    options_json TEXT NOT NULL DEFAULT '[]',
    allow_custom_answer INTEGER NOT NULL DEFAULT 1 CHECK (allow_custom_answer IN (0, 1)),
    selected_option_ids_json TEXT NOT NULL DEFAULT '[]'
);

-- Map any `'submitted'` rows safely back to `'open'` when rolling back.
INSERT INTO questions_old (
    id, workspace_id, project_id, objective_id, task_id,
    sequence_number, identifier, title, context, status,
    priority_rank, answer, asked_by_actor_id, answered_by_actor_id, answered_at,
    created_at, updated_at, deleted_at,
    answer_mode, options_json, allow_custom_answer, selected_option_ids_json
)
SELECT
    id, workspace_id, project_id, objective_id, task_id,
    sequence_number, identifier, title, context,
    CASE WHEN status = 'submitted' THEN 'open' ELSE status END,
    priority_rank, answer, asked_by_actor_id, answered_by_actor_id, answered_at,
    created_at, updated_at, deleted_at,
    answer_mode, options_json, allow_custom_answer, selected_option_ids_json
FROM questions;

DROP TABLE questions;
ALTER TABLE questions_old RENAME TO questions;

CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_ws_identifier
    ON questions (workspace_id, identifier)
    WHERE deleted_at IS NULL;

CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_project_seq
    ON questions (project_id, sequence_number);

CREATE INDEX IF NOT EXISTS idx_questions_ws_project_status
    ON questions (workspace_id, project_id, status)
    WHERE deleted_at IS NULL;

CREATE INDEX IF NOT EXISTS idx_questions_ws_objective
    ON questions (workspace_id, objective_id)
    WHERE deleted_at IS NULL AND objective_id IS NOT NULL;

CREATE INDEX IF NOT EXISTS idx_questions_ws_task
    ON questions (workspace_id, task_id)
    WHERE deleted_at IS NULL AND task_id IS NOT NULL;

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

-- +goose StatementBegin
CREATE TRIGGER IF NOT EXISTS trg_questions_fts_bd
BEFORE DELETE ON questions
BEGIN
    DELETE FROM question_search_fts
    WHERE rowid IN (SELECT doc_id FROM question_search_fts_map WHERE question_id = OLD.id);
END;
-- +goose StatementEnd

PRAGMA foreign_keys = ON;
