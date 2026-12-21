-- Migration 20261221100000_question_submitted_status extends PostgreSQL `questions`
-- to allow the `'submitted'` lifecycle status (externally asked, e.g., on ClickUp,
-- awaiting client reply) and adds `submitted_at` and `submitted_note` columns.

-- +goose Up
-- Expand the status CHECK constraint to include 'submitted'.
ALTER TABLE questions DROP CONSTRAINT IF EXISTS questions_status_check;
ALTER TABLE questions
    ADD CONSTRAINT questions_status_check
    CHECK (status IN ('open', 'submitted', 'answered', 'dismissed'));

-- Timestamp when the question was marked as externally submitted; NULL otherwise.
ALTER TABLE questions
    ADD COLUMN submitted_at TIMESTAMPTZ DEFAULT NULL;

-- Optional external tracking note recorded when marked submitted (e.g., ClickUp ticket reference).
ALTER TABLE questions
    ADD COLUMN submitted_note TEXT NOT NULL DEFAULT '';

-- +goose Down
-- Map any 'submitted' rows safely back to 'open' before tightening the CHECK constraint.
UPDATE questions SET status = 'open' WHERE status = 'submitted';
ALTER TABLE questions DROP COLUMN submitted_note;
ALTER TABLE questions DROP COLUMN submitted_at;
ALTER TABLE questions DROP CONSTRAINT IF EXISTS questions_status_check;
ALTER TABLE questions
    ADD CONSTRAINT questions_status_check
    CHECK (status IN ('open', 'answered', 'dismissed'));
