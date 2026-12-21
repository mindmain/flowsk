-- PostgreSQL queries for per-project webhook security configurations, subscriptions,
-- transactional outbox deliveries, and outbox enrichment lookups.
-- Strictly workspace-scoped with soft-delete guards (deleted_at IS NULL).

-- EnsureProjectWebhookConfig idempotently inserts a project signing token config if absent.
-- name: EnsureProjectWebhookConfig :exec
INSERT INTO project_webhook_configs (
    project_id,
    workspace_id,
    signing_token,
    created_at,
    updated_at
) VALUES (
    sqlc.arg('project_id'),
    sqlc.arg('workspace_id'),
    sqlc.arg('signing_token'),
    sqlc.arg('created_at'),
    sqlc.arg('updated_at')
)
ON CONFLICT (project_id) DO NOTHING;

-- GetProjectWebhookConfig fetches the shared webhook signing token config for an active project.
-- name: GetProjectWebhookConfig :one
SELECT c.*
FROM project_webhook_configs c
WHERE c.workspace_id = sqlc.arg('workspace_id')
  AND c.project_id = sqlc.arg('project_id')
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = c.project_id AND p.workspace_id = c.workspace_id AND p.deleted_at IS NULL);

-- LockProjectWebhookConfigForUpdate acquires a row-level lock on the project's webhook config
-- row inside a transaction to serialize concurrent last-question-answered evaluations.
-- name: LockProjectWebhookConfigForUpdate :one
SELECT c.project_id
FROM project_webhook_configs c
WHERE c.workspace_id = sqlc.arg('workspace_id')
  AND c.project_id = sqlc.arg('project_id')
FOR UPDATE;

-- RotateProjectWebhookToken replaces the project's shared signing token and updates the timestamp.
-- name: RotateProjectWebhookToken :one
UPDATE project_webhook_configs
SET
    signing_token = sqlc.arg('signing_token'),
    updated_at = sqlc.arg('updated_at')
WHERE project_webhook_configs.workspace_id = sqlc.arg('workspace_id')
  AND project_webhook_configs.project_id = sqlc.arg('project_id')
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = project_webhook_configs.project_id AND p.workspace_id = project_webhook_configs.workspace_id AND p.deleted_at IS NULL)
RETURNING *;

-- CreateProjectWebhook inserts a new outbound webhook subscription for a project.
-- name: CreateProjectWebhook :one
INSERT INTO project_webhooks (
    id,
    workspace_id,
    project_id,
    name,
    target_url,
    events_json,
    enabled,
    last_delivery_status,
    last_http_status,
    last_delivered_at,
    last_error,
    created_at,
    updated_at
) VALUES (
    sqlc.arg('id'),
    sqlc.arg('workspace_id'),
    sqlc.arg('project_id'),
    sqlc.arg('name'),
    sqlc.arg('target_url'),
    sqlc.arg('events_json'),
    sqlc.arg('enabled'),
    'idle',
    0,
    NULL,
    '',
    sqlc.arg('created_at'),
    sqlc.arg('updated_at')
)
RETURNING *;

-- GetProjectWebhookByID fetches an active webhook subscription by workspace and webhook UUID.
-- name: GetProjectWebhookByID :one
SELECT w.*
FROM project_webhooks w
WHERE w.workspace_id = sqlc.arg('workspace_id')
  AND w.id = sqlc.arg('id')
  AND w.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = w.project_id AND p.deleted_at IS NULL);

-- ListProjectWebhooksByProject lists all active webhook subscriptions for a project.
-- name: ListProjectWebhooksByProject :many
SELECT w.*
FROM project_webhooks w
WHERE w.workspace_id = sqlc.arg('workspace_id')
  AND w.project_id = sqlc.arg('project_id')
  AND w.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = w.project_id AND p.deleted_at IS NULL)
ORDER BY w.created_at ASC, w.id ASC;

-- ListProjectWebhooksByWorkspace lists all active webhook subscriptions across a workspace.
-- name: ListProjectWebhooksByWorkspace :many
SELECT w.*
FROM project_webhooks w
WHERE w.workspace_id = sqlc.arg('workspace_id')
  AND w.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = w.project_id AND p.deleted_at IS NULL)
ORDER BY w.project_id ASC, w.created_at ASC, w.id ASC;

-- ListEnabledProjectWebhooks lists active enabled webhook subscriptions for a project.
-- name: ListEnabledProjectWebhooks :many
SELECT w.*
FROM project_webhooks w
WHERE w.workspace_id = sqlc.arg('workspace_id')
  AND w.project_id = sqlc.arg('project_id')
  AND w.enabled = TRUE
  AND w.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = w.project_id AND p.deleted_at IS NULL)
ORDER BY w.created_at ASC, w.id ASC;

-- CountEnabledProjectWebhooks returns the number of enabled active webhooks configured on a project.
-- name: CountEnabledProjectWebhooks :one
SELECT COUNT(*)
FROM project_webhooks w
WHERE w.workspace_id = sqlc.arg('workspace_id')
  AND w.project_id = sqlc.arg('project_id')
  AND w.enabled = TRUE
  AND w.deleted_at IS NULL
  AND EXISTS (SELECT 1 FROM projects p WHERE p.id = w.project_id AND p.deleted_at IS NULL);

-- UpdateProjectWebhook updates mutable configuration fields on an active webhook subscription.
-- name: UpdateProjectWebhook :one
UPDATE project_webhooks
SET
    name = sqlc.arg('name'),
    target_url = sqlc.arg('target_url'),
    events_json = sqlc.arg('events_json'),
    enabled = sqlc.arg('enabled'),
    updated_at = sqlc.arg('updated_at')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- UpdateProjectWebhookDeliveryStatus records the latest completed delivery outcome on a webhook.
-- name: UpdateProjectWebhookDeliveryStatus :one
UPDATE project_webhooks
SET
    last_delivery_status = sqlc.arg('last_delivery_status'),
    last_http_status = sqlc.arg('last_http_status'),
    last_delivered_at = sqlc.narg('last_delivered_at'),
    last_error = sqlc.arg('last_error'),
    updated_at = sqlc.arg('updated_at')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL
RETURNING *;

-- SoftDeleteProjectWebhook marks an active project webhook subscription as deleted.
-- name: SoftDeleteProjectWebhook :execrows
UPDATE project_webhooks
SET
    deleted_at = sqlc.arg('deleted_at'),
    updated_at = sqlc.arg('updated_at')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND deleted_at IS NULL;

-- InsertWebhookDelivery inserts a new outbound delivery attempt record into the outbox.
-- name: InsertWebhookDelivery :one
INSERT INTO webhook_deliveries (
    id,
    workspace_id,
    project_id,
    webhook_id,
    event_type,
    resource_type,
    resource_id,
    target_url,
    payload_json,
    status,
    attempt_count,
    max_attempts,
    next_attempt_at,
    http_status,
    response_excerpt,
    error_message,
    duration_ms,
    created_at,
    updated_at,
    delivered_at
) VALUES (
    sqlc.arg('id'),
    sqlc.arg('workspace_id'),
    sqlc.arg('project_id'),
    sqlc.arg('webhook_id'),
    sqlc.arg('event_type'),
    sqlc.arg('resource_type'),
    sqlc.arg('resource_id'),
    sqlc.arg('target_url'),
    sqlc.arg('payload_json'),
    sqlc.arg('status'),
    sqlc.arg('attempt_count'),
    sqlc.arg('max_attempts'),
    sqlc.arg('next_attempt_at'),
    sqlc.arg('http_status'),
    sqlc.arg('response_excerpt'),
    sqlc.arg('error_message'),
    sqlc.arg('duration_ms'),
    sqlc.arg('created_at'),
    sqlc.arg('updated_at'),
    sqlc.narg('delivered_at')
)
RETURNING *;

-- ListDueWebhookDeliveries returns pending delivery rows whose next_attempt_at has elapsed.
-- name: ListDueWebhookDeliveries :many
SELECT d.*
FROM webhook_deliveries d
WHERE d.status = 'pending'
  AND d.next_attempt_at <= sqlc.arg('now')
ORDER BY d.next_attempt_at ASC, d.created_at ASC
LIMIT sqlc.arg('limit');

-- ClaimWebhookDelivery atomically transitions one due pending delivery into delivering status.
-- name: ClaimWebhookDelivery :execrows
UPDATE webhook_deliveries
SET
    status = 'delivering',
    attempt_count = attempt_count + 1,
    updated_at = sqlc.arg('updated_at')
WHERE id = sqlc.arg('id')
  AND status = 'pending'
  AND next_attempt_at <= sqlc.arg('now');

-- RecoverStaleDeliveringWebhooks returns deliveries stuck in delivering status back to pending.
-- name: RecoverStaleDeliveringWebhooks :execrows
UPDATE webhook_deliveries
SET
    status = 'pending',
    next_attempt_at = sqlc.arg('now'),
    updated_at = sqlc.arg('now')
WHERE status = 'delivering'
  AND updated_at <= sqlc.arg('stale_before');

-- MarkWebhookDeliverySucceeded records a successful HTTP 2xx webhook delivery outcome.
-- name: MarkWebhookDeliverySucceeded :one
UPDATE webhook_deliveries
SET
    status = 'succeeded',
    http_status = sqlc.arg('http_status'),
    response_excerpt = sqlc.arg('response_excerpt'),
    error_message = '',
    duration_ms = sqlc.arg('duration_ms'),
    updated_at = sqlc.arg('updated_at'),
    delivered_at = sqlc.arg('delivered_at')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
RETURNING *;

-- MarkWebhookDeliveryFailed records either a scheduled retry (pending) or terminal failure (failed).
-- name: MarkWebhookDeliveryFailed :one
UPDATE webhook_deliveries
SET
    status = sqlc.arg('status'),
    next_attempt_at = sqlc.arg('next_attempt_at'),
    http_status = sqlc.arg('http_status'),
    response_excerpt = sqlc.arg('response_excerpt'),
    error_message = sqlc.arg('error_message'),
    duration_ms = sqlc.arg('duration_ms'),
    updated_at = sqlc.arg('updated_at'),
    delivered_at = sqlc.narg('delivered_at')
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
RETURNING *;

-- GetWebhookDeliveryByID fetches a delivery record scoped to workspace_id.
-- name: GetWebhookDeliveryByID :one
SELECT *
FROM webhook_deliveries
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id');

-- ResetWebhookDeliveryForRetry resets a failed delivery back to pending status for immediate retry.
-- name: ResetWebhookDeliveryForRetry :one
UPDATE webhook_deliveries
SET
    status = 'pending',
    attempt_count = 0,
    next_attempt_at = sqlc.arg('next_attempt_at'),
    error_message = '',
    updated_at = sqlc.arg('updated_at'),
    delivered_at = NULL
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('id')
  AND status = 'failed'
RETURNING *;

-- ListWebhookDeliveriesByProject returns recent delivery logs for a project ordered newest-first.
-- name: ListWebhookDeliveriesByProject :many
SELECT *
FROM webhook_deliveries
WHERE workspace_id = sqlc.arg('workspace_id')
  AND project_id = sqlc.arg('project_id')
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('limit');

-- ListWebhookDeliveriesByWebhook returns recent delivery logs for one webhook ordered newest-first.
-- name: ListWebhookDeliveriesByWebhook :many
SELECT *
FROM webhook_deliveries
WHERE workspace_id = sqlc.arg('workspace_id')
  AND project_id = sqlc.arg('project_id')
  AND webhook_id = sqlc.arg('webhook_id')
ORDER BY created_at DESC, id DESC
LIMIT sqlc.arg('limit');

-- ListProjectsWithWebhookDeliveries returns distinct (workspace_id, project_id) pairs present in delivery logs.
-- name: ListProjectsWithWebhookDeliveries :many
SELECT DISTINCT workspace_id, project_id
FROM webhook_deliveries;

-- PruneOldWebhookDeliveriesForProject deletes terminal deliveries beyond the retention window per project.
-- name: PruneOldWebhookDeliveriesForProject :execrows
DELETE FROM webhook_deliveries
WHERE webhook_deliveries.workspace_id = sqlc.arg('workspace_id')
  AND webhook_deliveries.project_id = sqlc.arg('project_id')
  AND webhook_deliveries.status IN ('succeeded', 'failed')
  AND webhook_deliveries.id NOT IN (
      SELECT keep.id
      FROM webhook_deliveries keep
      WHERE keep.workspace_id = sqlc.arg('workspace_id')
        AND keep.project_id = sqlc.arg('project_id')
      ORDER BY keep.created_at DESC, keep.id DESC
      LIMIT sqlc.arg('keep_count')
  );

-- CountUnresolvedQuestionsByProject counts active open or submitted questions in a project.
-- name: CountUnresolvedQuestionsByProject :one
SELECT COUNT(*)
FROM questions
WHERE workspace_id = sqlc.arg('workspace_id')
  AND project_id = sqlc.arg('project_id')
  AND deleted_at IS NULL
  AND status IN ('open', 'submitted');

-- CountUnresolvedQuestionsByObjective counts distinct active open or submitted questions
-- linked directly to an objective or indirectly via question_tasks -> tasks.objective_id.
-- name: CountUnresolvedQuestionsByObjective :one
SELECT COUNT(DISTINCT q.id)
FROM questions q
LEFT JOIN question_tasks qt
    ON qt.workspace_id = q.workspace_id
   AND qt.question_id = q.id
LEFT JOIN tasks t
    ON t.workspace_id = qt.workspace_id
   AND t.id = qt.task_id
   AND t.deleted_at IS NULL
WHERE q.workspace_id = sqlc.arg('workspace_id')
  AND q.project_id = sqlc.arg('project_id')
  AND q.deleted_at IS NULL
  AND q.status IN ('open', 'submitted')
  AND (q.objective_id = sqlc.arg('objective_id') OR t.objective_id = sqlc.arg('objective_id'));

-- ListObjectiveIDsForQuestionTasks returns distinct active objective UUIDs linked via a question's tasks.
-- name: ListObjectiveIDsForQuestionTasks :many
SELECT DISTINCT t.objective_id
FROM question_tasks qt
JOIN tasks t
    ON t.workspace_id = qt.workspace_id
   AND t.id = qt.task_id
   AND t.deleted_at IS NULL
WHERE qt.workspace_id = sqlc.arg('workspace_id')
  AND qt.question_id = sqlc.arg('question_id')
  AND t.objective_id IS NOT NULL;

-- GetProjectSummaryForWebhook fetches compact logical project identity fields for webhook payloads.
-- name: GetProjectSummaryForWebhook :one
SELECT id, key_prefix, slug, name
FROM projects
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('project_id')
  AND deleted_at IS NULL;

-- GetObjectiveSummaryForWebhook fetches compact objective fields for webhook payloads.
-- name: GetObjectiveSummaryForWebhook :one
SELECT id, project_id, title, kind, status, description
FROM objectives
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('objective_id')
  AND deleted_at IS NULL;

-- GetTaskSummaryForWebhook fetches compact task fields and resolved workflow state for webhook payloads.
-- name: GetTaskSummaryForWebhook :one
SELECT t.id, t.project_id, t.identifier, t.title, ws.name AS state_name, ws.category AS state_category, t.objective_id
FROM tasks t
JOIN workflow_states ws ON ws.id = t.state_id
WHERE t.workspace_id = sqlc.arg('workspace_id')
  AND t.id = sqlc.arg('task_id')
  AND t.deleted_at IS NULL;

-- GetActorSummaryForWebhook fetches compact actor metadata for webhook payload attribution.
-- name: GetActorSummaryForWebhook :one
SELECT id, handle, kind, display_name
FROM actors
WHERE workspace_id = sqlc.arg('workspace_id')
  AND id = sqlc.arg('actor_id')
  AND deleted_at IS NULL;
