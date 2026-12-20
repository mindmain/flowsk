-- Migration 20261220200000_questions_v2_modes_tasks_fts extends `questions`
-- with structured answer modes (`text`, `single_select`, `multi_select`),
-- option definitions, custom-answer toggle, selected option IDs, a multi-task
-- join table (`question_tasks`), and a partial GIN full-text index
-- (`idx_questions_fts_gin`) across active questions.

-- +goose Up
-- Add structured answer mode column (defaults to 'text' for backward compatibility).
ALTER TABLE questions
    ADD COLUMN answer_mode TEXT NOT NULL DEFAULT 'text'
    CHECK (answer_mode IN ('text', 'single_select', 'multi_select'));

-- Add JSON-encoded array of structured QuestionOption entries.
ALTER TABLE questions
    ADD COLUMN options_json TEXT NOT NULL DEFAULT '[]';

-- Add boolean flag controlling whether custom notes/answers are permitted.
ALTER TABLE questions
    ADD COLUMN allow_custom_answer BOOLEAN NOT NULL DEFAULT TRUE;

-- Add JSON-encoded array of selected option identifiers recorded upon resolution.
ALTER TABLE questions
    ADD COLUMN selected_option_ids_json TEXT NOT NULL DEFAULT '[]';

-- Join table enabling one shared Question to link cleanly to multiple Tasks.
CREATE TABLE IF NOT EXISTS question_tasks (
    -- Owning tenant workspace UUID; cascades physical workspace removal.
    workspace_id UUID NOT NULL REFERENCES workspaces(id) ON DELETE CASCADE,
    -- Linked question UUID; cascades physical question removal.
    question_id UUID NOT NULL REFERENCES questions(id) ON DELETE CASCADE,
    -- Linked task UUID; cascades physical task removal.
    task_id UUID NOT NULL REFERENCES tasks(id) ON DELETE CASCADE,
    -- UTC creation timestamp.
    created_at TIMESTAMPTZ NOT NULL DEFAULT NOW(),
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
INSERT INTO question_tasks (workspace_id, question_id, task_id, created_at)
SELECT workspace_id, id, task_id, created_at
FROM questions
WHERE task_id IS NOT NULL
  AND deleted_at IS NULL
ON CONFLICT (question_id, task_id) DO NOTHING;

-- Accelerate full-text searches across active question identifiers, titles, context, options, and answers.
-- +goose StatementBegin
CREATE INDEX IF NOT EXISTS idx_questions_fts_gin
    ON questions
    USING GIN (
        to_tsvector(
            'simple',
            coalesce(identifier, '') || ' ' ||
            coalesce(title, '') || ' ' ||
            coalesce(context, '') || ' ' ||
            coalesce(options_json, '') || ' ' ||
            coalesce(answer, '')
        )
    )
    WHERE deleted_at IS NULL;
-- +goose StatementEnd

-- +goose Down
-- Drop GIN full-text index, join table, and Questions v2 columns in reverse order.
-- +goose StatementBegin
DROP INDEX IF EXISTS idx_questions_fts_gin;
-- +goose StatementEnd

DROP INDEX IF EXISTS idx_question_tasks_ws_question;
DROP INDEX IF EXISTS idx_question_tasks_ws_task;
DROP TABLE IF EXISTS question_tasks;
ALTER TABLE questions DROP COLUMN selected_option_ids_json;
ALTER TABLE questions DROP COLUMN allow_custom_answer;
ALTER TABLE questions DROP COLUMN options_json;
ALTER TABLE questions DROP COLUMN answer_mode;
