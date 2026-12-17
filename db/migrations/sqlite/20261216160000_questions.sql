-- +goose Up
-- Open questions table for SQLite tracking architectural, product, and
-- execution questions scoped to a workspace and project, with optional links
-- to objectives and tasks, soft-delete safety, and per-project sequential keys.
CREATE TABLE IF NOT EXISTS questions (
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
    -- Per-project 1-based monotonic sequence integer used to mint question keys (e.g. 12 -> "FLW-Q12").
    sequence_number INTEGER NOT NULL CHECK (sequence_number >= 1),
    -- Immutable human- and agent-friendly key combining project prefix and Q-sequence (e.g. "FLW-Q12").
    identifier TEXT NOT NULL,
    -- Concise single-line question headline.
    title TEXT NOT NULL,
    -- Detailed Markdown background context, options considered, and impact notes.
    context TEXT NOT NULL DEFAULT '',
    -- Resolution lifecycle state: 'open', 'answered', or 'dismissed'.
    status TEXT NOT NULL DEFAULT 'open' CHECK (status IN ('open', 'answered', 'dismissed')),
    -- Relative urgency rank within the project (0 = none, 1 = urgent .. 4 = low).
    priority_rank INTEGER NOT NULL DEFAULT 2 CHECK (priority_rank BETWEEN 0 AND 4),
    -- Markdown answer text or dismissal rationale recorded upon resolution.
    answer TEXT NOT NULL DEFAULT '',
    -- Optional actor who asked the question; cleared if the actor row is physically removed.
    asked_by_actor_id TEXT DEFAULT NULL REFERENCES actors(id) ON DELETE SET NULL,
    -- Optional actor who answered or dismissed the question; cleared if the actor row is physically removed.
    answered_by_actor_id TEXT DEFAULT NULL REFERENCES actors(id) ON DELETE SET NULL,
    -- ISO-8601 UTC timestamp when the question was answered or dismissed; NULL while open.
    answered_at TEXT DEFAULT NULL,
    -- Creation timestamp in ISO-8601 UTC format.
    created_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Last modification timestamp in ISO-8601 UTC format.
    updated_at TEXT NOT NULL DEFAULT (strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    -- Soft-delete timestamp in ISO-8601 UTC format; NULL means active.
    deleted_at TEXT DEFAULT NULL
);

-- Guarantee unique question identifiers (e.g. "FLW-Q12") per workspace across active questions.
CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_ws_identifier
    ON questions (workspace_id, identifier)
    WHERE deleted_at IS NULL;

-- Guarantee unique monotonic sequence numbers per project across all rows so historical keys are never reused.
CREATE UNIQUE INDEX IF NOT EXISTS idx_questions_project_seq
    ON questions (project_id, sequence_number);

-- Accelerate listing and counting active questions per workspace, project, and status.
CREATE INDEX IF NOT EXISTS idx_questions_ws_project_status
    ON questions (workspace_id, project_id, status)
    WHERE deleted_at IS NULL;

-- Accelerate lookups of active questions linked to a specific objective.
CREATE INDEX IF NOT EXISTS idx_questions_ws_objective
    ON questions (workspace_id, objective_id)
    WHERE deleted_at IS NULL AND objective_id IS NOT NULL;

-- Accelerate lookups of active questions linked to a specific task.
CREATE INDEX IF NOT EXISTS idx_questions_ws_task
    ON questions (workspace_id, task_id)
    WHERE deleted_at IS NULL AND task_id IS NOT NULL;

-- +goose Down
-- Tear down all question indexes and the questions table in reverse dependency order.
DROP INDEX IF EXISTS idx_questions_ws_task;
DROP INDEX IF EXISTS idx_questions_ws_objective;
DROP INDEX IF EXISTS idx_questions_ws_project_status;
DROP INDEX IF EXISTS idx_questions_project_seq;
DROP INDEX IF EXISTS idx_questions_ws_identifier;
DROP TABLE IF EXISTS questions;
