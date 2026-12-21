// File repository.go defines the consumer-owned persistence contract required by
// the pure webhook domain service, transactional outbox hook, and dispatcher.
package webhook

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// Repository abstracts dual-engine SQLite/PostgreSQL persistence for per-project
// webhook configurations, subscriptions, delivery outbox records, and compact
// enrichment queries executed strictly inside transaction scopes when needed.
type Repository interface {
	// WithScope returns a repository handle bound to the enclosing ACID tx.Scope.
	WithScope(scope tx.Scope) Repository

	// EnsureProjectConfig idempotently inserts a project signing token row if absent.
	EnsureProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID, signingToken string, now time.Time) error

	// GetProjectConfig retrieves the signing token configuration for an active project.
	GetProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID) (ProjectConfig, error)

	// LockProjectConfig serializes concurrent outbox checks on a project (row lock on
	// PostgreSQL; no-op on SQLite where transactions hold a single writer lock).
	LockProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID) error

	// RotateProjectToken replaces the project's shared signing token and returns the updated config.
	RotateProjectToken(ctx context.Context, workspaceID, projectID uuid.UUID, newToken string, now time.Time) (ProjectConfig, error)

	// CreateWebhook persists a new project webhook subscription.
	CreateWebhook(ctx context.Context, w Webhook) (Webhook, error)

	// GetWebhookByID fetches an active webhook subscription by (workspaceID, webhookID).
	GetWebhookByID(ctx context.Context, workspaceID, webhookID uuid.UUID) (Webhook, error)

	// ListWebhooks lists active webhook subscriptions in workspaceID (filtered to projectID when non-nil).
	ListWebhooks(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]Webhook, error)

	// ListEnabledWebhooks lists active enabled webhook subscriptions for a project.
	ListEnabledWebhooks(ctx context.Context, workspaceID, projectID uuid.UUID) ([]Webhook, error)

	// CountEnabledWebhooks returns the count of active enabled webhooks on a project.
	CountEnabledWebhooks(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error)

	// UpdateWebhook updates mutable fields on an active webhook subscription.
	UpdateWebhook(ctx context.Context, w Webhook) (Webhook, error)

	// UpdateWebhookDeliveryStatus updates the webhook's latest delivery health summary.
	UpdateWebhookDeliveryStatus(ctx context.Context, workspaceID, webhookID uuid.UUID, status string, httpStatus int32, deliveredAt *time.Time, lastErr string, now time.Time) error

	// SoftDeleteWebhook marks an active webhook subscription as deleted.
	SoftDeleteWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID, now time.Time) error

	// InsertDelivery appends a new delivery row into the outbox / delivery history table.
	InsertDelivery(ctx context.Context, d Delivery) (Delivery, error)

	// ListDueDeliveries returns pending deliveries whose next_attempt_at <= now.
	ListDueDeliveries(ctx context.Context, now time.Time, limit int32) ([]Delivery, error)

	// ClaimDelivery atomically transitions a due pending delivery into delivering status,
	// returning true if this worker acquired ownership of the attempt.
	ClaimDelivery(ctx context.Context, deliveryID uuid.UUID, now time.Time) (bool, error)

	// RecoverStaleDelivering resets deliveries stuck in delivering since staleBefore back to pending.
	RecoverStaleDelivering(ctx context.Context, staleBefore, now time.Time) (int64, error)

	// MarkDeliverySucceeded records a successful HTTP 2xx delivery outcome.
	MarkDeliverySucceeded(ctx context.Context, workspaceID, deliveryID uuid.UUID, httpStatus int32, excerpt string, durationMS int64, deliveredAt time.Time) (Delivery, error)

	// MarkDeliveryFailed records either a scheduled retry (pending) or terminal failure (failed).
	MarkDeliveryFailed(ctx context.Context, workspaceID, deliveryID uuid.UUID, nextStatus DeliveryStatus, nextAttemptAt time.Time, httpStatus int32, excerpt, errMsg string, durationMS int64, deliveredAt *time.Time, now time.Time) (Delivery, error)

	// GetDeliveryByID retrieves one delivery record scoped to workspaceID.
	GetDeliveryByID(ctx context.Context, workspaceID, deliveryID uuid.UUID) (Delivery, error)

	// ResetDeliveryForRetry resets a failed delivery back to pending for immediate re-delivery.
	ResetDeliveryForRetry(ctx context.Context, workspaceID, deliveryID uuid.UUID, now time.Time) (Delivery, error)

	// ListDeliveries returns recent delivery logs matching filter ordered newest-first.
	ListDeliveries(ctx context.Context, filter ListDeliveriesFilter) ([]Delivery, error)

	// PruneOldDeliveries retains only the newest keepCount deliveries per project (pruning terminal rows).
	PruneOldDeliveries(ctx context.Context, keepCount int32) (int64, error)

	// CountUnresolvedQuestionsByProject counts active open or submitted questions in a project.
	CountUnresolvedQuestionsByProject(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error)

	// CountUnresolvedQuestionsByObjective counts distinct active open or submitted questions
	// linked directly to objectiveID or via question_tasks -> tasks.objective_id.
	CountUnresolvedQuestionsByObjective(ctx context.Context, workspaceID, projectID, objectiveID uuid.UUID) (int64, error)

	// ListObjectiveIDsForQuestionTasks returns distinct active objective UUIDs linked via a question's tasks.
	ListObjectiveIDsForQuestionTasks(ctx context.Context, workspaceID, questionID uuid.UUID) ([]uuid.UUID, error)

	// GetProjectSummary fetches compact logical project identity fields for payloads.
	GetProjectSummary(ctx context.Context, workspaceID, projectID uuid.UUID) (ProjectSummary, error)

	// GetObjectiveSummary fetches compact objective metadata for payloads.
	GetObjectiveSummary(ctx context.Context, workspaceID, objectiveID uuid.UUID) (ObjectiveSummary, error)

	// GetTaskSummary fetches compact task metadata (including owning project & objective) for payloads.
	GetTaskSummary(ctx context.Context, workspaceID, taskID uuid.UUID) (TaskSummary, error)

	// GetActorSummary fetches compact actor attribution metadata for payloads.
	GetActorSummary(ctx context.Context, workspaceID, actorID uuid.UUID) (ActorSummary, error)
}
