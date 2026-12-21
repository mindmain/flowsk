-- Migration 20261223100000_git_branch_scoping adds first-class logical Git
-- branch metadata (`git_branch`) to objectives, tasks, and questions so CLI,
-- MCP, Code Mode, and Web UI isolate feature-branch work by default while
-- keeping base branches showing all items. Only logical branch names are stored
-- (never host filesystem paths).

-- +goose Up
-- Logical Git branch name associated with an objective (empty = unassigned/all base views).
ALTER TABLE objectives ADD COLUMN git_branch TEXT NOT NULL DEFAULT '';

-- Logical Git branch name associated with a task (empty = inherits linked objective or unassigned).
ALTER TABLE tasks ADD COLUMN git_branch TEXT NOT NULL DEFAULT '';

-- Logical Git branch name associated with a question (empty = inherits linked objective/task or unassigned).
ALTER TABLE questions ADD COLUMN git_branch TEXT NOT NULL DEFAULT '';

-- Partial index accelerating branch-scoped objective lookups per project.
CREATE INDEX IF NOT EXISTS idx_objectives_ws_proj_branch
    ON objectives (workspace_id, project_id, git_branch)
    WHERE deleted_at IS NULL AND git_branch != '';

-- Partial index accelerating branch-scoped task lookups per project.
CREATE INDEX IF NOT EXISTS idx_tasks_ws_proj_branch
    ON tasks (workspace_id, project_id, git_branch)
    WHERE deleted_at IS NULL AND git_branch != '';

-- Partial index accelerating branch-scoped question lookups per project.
CREATE INDEX IF NOT EXISTS idx_questions_ws_proj_branch
    ON questions (workspace_id, project_id, git_branch)
    WHERE deleted_at IS NULL AND git_branch != '';

-- +goose Down
-- Remove branch-scoping partial indexes and columns from questions, tasks, and objectives.
DROP INDEX IF EXISTS idx_questions_ws_proj_branch;
DROP INDEX IF EXISTS idx_tasks_ws_proj_branch;
DROP INDEX IF EXISTS idx_objectives_ws_proj_branch;
ALTER TABLE questions DROP COLUMN IF EXISTS git_branch;
ALTER TABLE tasks DROP COLUMN IF EXISTS git_branch;
ALTER TABLE objectives DROP COLUMN IF EXISTS git_branch;
