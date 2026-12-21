-- SQLite queries for workspace- and project-scoped open questions.
-- All queries strictly enforce workspace_id tenant isolation and soft-delete safety (deleted_at IS NULL).

-- NextQuestionSequenceNumber returns the next 1-based monotonic sequence number for minting a project question identifier (e.g. "FLW-Q12").
-- Considers all historical rows (including soft-deleted ones) so question keys are never reused.
-- name: NextQuestionSequenceNumber :one
SELECT CAST(COALESCE(MAX(sequence_number), 0) + 1 AS INTEGER) AS next_seq
FROM questions
WHERE workspace_id = sqlc.arg('workspace_id')
  AND project_id = sqlc.arg('project_id');

-- CreateQuestion inserts a new question record within a project and returns the persisted row.
-- name: CreateQuestion :one
INSERT INTO questions (
    id,
    workspace_id,
    project_id,
    objective_id,
    task_id,
    sequence_number,
    identifier,
    title,
    context,
    status,
    priority_rank,
    answer,
    answer_mode,
    options_json,
    allow_custom_answer,
    selected_option_ids_json,
    asked_by_actor_id,
    answered_by_actor_id,
    answered_at,
    submitted_at,
    submitted_note,
    external_provider,
    external_task_id,
    external_comment_id,
    external_comment_url,
    external_replies_json,
    external_last_synced_at,
    git_branch
) VALUES (
    sqlc.arg('id'),
    sqlc.arg('workspace_id'),
    sqlc.arg('project_id'),
    sqlc.narg('objective_id'),
    sqlc.narg('task_id'),
    sqlc.arg('sequence_number'),
    sqlc.arg('identifier'),
    sqlc.arg('title'),
    sqlc.arg('context'),
    sqlc.arg('status'),
    sqlc.arg('priority_rank'),
    sqlc.arg('answer'),
    sqlc.arg('answer_mode'),
    sqlc.arg('options_json'),
    sqlc.arg('allow_custom_answer'),
    sqlc.arg('selected_option_ids_json'),
    sqlc.narg('asked_by_actor_id'),
    sqlc.narg('answered_by_actor_id'),
    sqlc.narg('answered_at'),
    sqlc.narg('submitted_at'),
    sqlc.arg('submitted_note'),
    sqlc.arg('external_provider'),
    sqlc.arg('external_task_id'),
    sqlc.arg('external_comment_id'),
    sqlc.arg('external_comment_url'),
    sqlc.arg('external_replies_json'),
    sqlc.narg('external_last_synced_at'),
    sqlc.arg('git_branch')
)
RETURNING *;

-- GetQuestionByID retrieves a single active question within an active project by its UUID string.
-- name: GetQuestionByID :one
SELECT q.*
FROM questions q
WHERE q.workspace_id = sqlc.arg('workspace_id')
  AND q.id = sqlc.arg('id')
  AND q.deleted_at IS NULL
  AND EXISTS (
      SELECT 1
      FROM projects p
      WHERE p.id = q.project_id
        AND p.workspace_id = q.workspace_id
        AND p.deleted_at IS NULL
  );

-- GetQuestionByIdentifier retrieves a single active question within an active project by its compact key (e.g. "FLW-Q12").
-- name: GetQuestionByIdentifier :one
SELECT q.*
FROM questions q
WHERE q.workspace_id = sqlc.arg('workspace_id')
  AND q.identifier = sqlc.arg('identifier')
  AND q.deleted_at IS NULL
  AND EXISTS (
      SELECT 1
      FROM projects p
      WHERE p.id = q.project_id
        AND p.workspace_id = q.workspace_id
        AND p.deleted_at IS NULL
  );

-- ListQuestions returns active questions across active workspace projects with optional filters
-- for project, objective, task, status, and case-insensitive substring search.
-- name: ListQuestions :many
SELECT q.*
FROM questions q
JOIN projects p
    ON p.id = q.project_id
   AND p.workspace_id = q.workspace_id
   AND p.deleted_at IS NULL
WHERE q.workspace_id = sqlc.arg('workspace_id')
  AND q.deleted_at IS NULL
  AND (q.project_id = sqlc.narg('project_id') OR sqlc.narg('project_id') IS NULL)
  AND (q.objective_id = sqlc.narg('objective_id') OR sqlc.narg('objective_id') IS NULL)
  AND (
      q.task_id = sqlc.narg('task_id')
      OR sqlc.narg('task_id') IS NULL
      OR EXISTS (
          SELECT 1
          FROM question_tasks qt
          WHERE qt.workspace_id = q.workspace_id
            AND qt.question_id = q.id
            AND qt.task_id = sqlc.narg('task_id')
      )
  )
  AND (q.status = sqlc.narg('status') OR sqlc.narg('status') IS NULL)
  AND (
      CAST(sqlc.narg('search_query') AS TEXT) IS NULL
      OR instr(lower(q.identifier), lower(CAST(sqlc.narg('search_query') AS TEXT))) > 0
      OR instr(lower(q.title), lower(CAST(sqlc.narg('search_query') AS TEXT))) > 0
      OR instr(lower(q.context), lower(CAST(sqlc.narg('search_query') AS TEXT))) > 0
      OR instr(lower(q.options_json), lower(CAST(sqlc.narg('search_query') AS TEXT))) > 0
      OR instr(lower(q.answer), lower(CAST(sqlc.narg('search_query') AS TEXT))) > 0
      OR instr(lower(q.submitted_note), lower(CAST(sqlc.narg('search_query') AS TEXT))) > 0
  )
ORDER BY
    CASE q.status
        WHEN 'open' THEN 0
        WHEN 'submitted' THEN 1
        WHEN 'answered' THEN 2
        ELSE 3
    END ASC,
    CASE WHEN q.priority_rank = 0 THEN 5 ELSE q.priority_rank END ASC,
    q.sequence_number ASC,
    q.id ASC;

-- UpdateQuestion performs an atomic update on mutable metadata and nullable objective/task links of an active question.
-- name: UpdateQuestion :one
UPDATE questions
SET
    objective_id = sqlc.narg('objective_id'),
    task_id = sqlc.narg('task_id'),
    title = COALESCE(sqlc.narg('title'), title),
    context = COALESCE(sqlc.narg('context'), context),
    priority_rank = COALESCE(sqlc.narg('priority_rank'), priority_rank),
    answer_mode = COALESCE(sqlc.narg('answer_mode'), answer_mode),
    options_json = COALESCE(sqlc.narg('options_json'), options_json),
    allow_custom_answer = COALESCE(sqlc.narg('allow_custom_answer'), allow_custom_answer),
    git_branch = COALESCE(sqlc.narg('git_branch'), git_branch),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- AnswerQuestion transitions an active question to 'answered' and records the authoritative answer and resolver metadata.
-- name: AnswerQuestion :one
UPDATE questions
SET
    status = 'answered',
    answer = sqlc.arg('answer'),
    selected_option_ids_json = sqlc.arg('selected_option_ids_json'),
    answered_by_actor_id = sqlc.narg('answered_by_actor_id'),
    answered_at = COALESCE(sqlc.narg('answered_at'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- SubmitQuestion transitions an active question to 'submitted' and records external submission metadata.
-- name: SubmitQuestion :one
UPDATE questions
SET
    status = 'submitted',
    submitted_at = COALESCE(sqlc.narg('submitted_at'), submitted_at, strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    submitted_note = sqlc.arg('submitted_note'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- LinkQuestionExternalComment attaches an external tracker comment ID to a question and marks it submitted.
-- name: LinkQuestionExternalComment :one
UPDATE questions
SET
    status = 'submitted',
    submitted_at = COALESCE(submitted_at, sqlc.narg('submitted_at'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    submitted_note = CASE WHEN sqlc.arg('submitted_note') != '' THEN sqlc.arg('submitted_note') ELSE submitted_note END,
    external_provider = sqlc.arg('external_provider'),
    external_task_id = sqlc.arg('external_task_id'),
    external_comment_id = sqlc.arg('external_comment_id'),
    external_comment_url = sqlc.arg('external_comment_url'),
    external_last_synced_at = COALESCE(sqlc.narg('external_last_synced_at'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- UpdateQuestionExternalReplies persists synchronized external comment thread replies and timestamp.
-- name: UpdateQuestionExternalReplies :one
UPDATE questions
SET
    external_replies_json = sqlc.arg('external_replies_json'),
    external_last_synced_at = COALESCE(sqlc.narg('external_last_synced_at'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- ListQuestionsWithExternalComment returns submitted active questions linked to external comment threads.
-- name: ListQuestionsWithExternalComment :many
SELECT q.*
FROM questions q
JOIN projects p
    ON p.id = q.project_id
   AND p.workspace_id = q.workspace_id
   AND p.deleted_at IS NULL
WHERE q.workspace_id = sqlc.arg('workspace_id')
  AND q.deleted_at IS NULL
  AND q.status = 'submitted'
  AND q.external_comment_id != ''
  AND (q.project_id = sqlc.narg('project_id') OR sqlc.narg('project_id') IS NULL)
  AND (q.external_provider = sqlc.narg('external_provider') OR sqlc.narg('external_provider') IS NULL)
ORDER BY q.sequence_number ASC, q.id ASC;

-- ReopenQuestion transitions an active question back to 'open', clears answer and submission metadata, and optionally updates context.
-- name: ReopenQuestion :one
UPDATE questions
SET
    status = 'open',
    answer = '',
    selected_option_ids_json = '[]',
    submitted_at = NULL,
    submitted_note = '',
    context = COALESCE(sqlc.narg('context'), context),
    answered_by_actor_id = NULL,
    answered_at = NULL,
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- DismissQuestion transitions an active question to 'dismissed' and records the dismissal rationale and actor metadata.
-- name: DismissQuestion :one
UPDATE questions
SET
    status = 'dismissed',
    answer = sqlc.arg('answer'),
    selected_option_ids_json = '[]',
    answered_by_actor_id = sqlc.narg('answered_by_actor_id'),
    answered_at = COALESCE(sqlc.narg('answered_at'), strftime('%Y-%m-%dT%H:%M:%fZ', 'now')),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- SoftDeleteQuestion marks an active question within a workspace as soft-deleted.
-- name: SoftDeleteQuestion :execrows
UPDATE questions
SET
    deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- SoftDeleteQuestionsByProject soft-deletes all active questions belonging to a project.
-- name: SoftDeleteQuestionsByProject :exec
UPDATE questions
SET
    deleted_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now'),
    updated_at = strftime('%Y-%m-%dT%H:%M:%fZ', 'now')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND project_id = sqlc.arg('project_id')
  AND deleted_at IS NULL;

-- CountOpenQuestionsByProject returns the number of active open questions inside a workspace project.
-- name: CountOpenQuestionsByProject :one
SELECT CAST(COUNT(*) AS INTEGER) AS open_count
FROM questions
WHERE workspace_id = sqlc.arg('workspace_id')
  AND project_id = sqlc.arg('project_id')
  AND status = 'open'
  AND deleted_at IS NULL;

-- InsertQuestionTask links an active question and active task inside the same workspace idempotently.
-- name: InsertQuestionTask :exec
INSERT INTO question_tasks (
    workspace_id,
    question_id,
    task_id
) VALUES (
    sqlc.arg('workspace_id'),
    sqlc.arg('question_id'),
    sqlc.arg('task_id')
)
ON CONFLICT (question_id, task_id) DO NOTHING;

-- DeleteQuestionTasksByQuestion removes all task link rows for a question within a workspace.
-- name: DeleteQuestionTasksByQuestion :exec
DELETE FROM question_tasks
WHERE workspace_id = sqlc.arg('workspace_id')
  AND question_id = sqlc.arg('question_id');

-- ListQuestionTaskLinksByWorkspace returns all active question-to-task links inside a workspace ordered deterministically.
-- name: ListQuestionTaskLinksByWorkspace :many
SELECT qt.*
FROM question_tasks qt
JOIN tasks t
    ON t.id = qt.task_id
   AND t.workspace_id = qt.workspace_id
   AND t.deleted_at IS NULL
WHERE qt.workspace_id = sqlc.arg('workspace_id')
ORDER BY qt.question_id ASC, qt.created_at ASC, qt.task_id ASC;

-- ListQuestionTaskLinksByQuestion returns all active task links for a single question inside a workspace.
-- name: ListQuestionTaskLinksByQuestion :many
SELECT qt.*
FROM question_tasks qt
JOIN tasks t
    ON t.id = qt.task_id
   AND t.workspace_id = qt.workspace_id
   AND t.deleted_at IS NULL
WHERE qt.workspace_id = sqlc.arg('workspace_id')
  AND qt.question_id = sqlc.arg('question_id')
ORDER BY qt.created_at ASC, qt.task_id ASC;
