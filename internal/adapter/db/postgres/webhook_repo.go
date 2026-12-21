// File webhook_repo.go implements `webhook.Repository` over PostgreSQL using pgxpool and sqlcgen.
package postgres

import (
	"context"
	"errors"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/postgres/sqlcgen"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/webhook"
)

// WebhookRepository implements `webhook.Repository` over PostgreSQL.
type WebhookRepository struct {
	adapter *Adapter
	scoped  bool
	scope   tx.Scope
}

var _ webhook.Repository = (*WebhookRepository)(nil)

// WithScope binds webhook repository operations to an active ACID PostgreSQL transaction scope.
func (r *WebhookRepository) WithScope(scope tx.Scope) webhook.Repository {
	return &WebhookRepository{
		adapter: r.adapter,
		scoped:  true,
		scope:   scope,
	}
}

func mapPostgresWebhookConfig(row sqlcgen.ProjectWebhookConfig) webhook.ProjectConfig {
	return webhook.ProjectConfig{
		ProjectID:    row.ProjectID,
		WorkspaceID:  row.WorkspaceID,
		SigningToken: row.SigningToken,
		CreatedAt:    row.CreatedAt.UTC(),
		UpdatedAt:    row.UpdatedAt.UTC(),
	}
}

func mapPostgresWebhook(row sqlcgen.ProjectWebhook) webhook.Webhook {
	return webhook.Webhook{
		ID:                 row.ID,
		WorkspaceID:        row.WorkspaceID,
		ProjectID:          row.ProjectID,
		Name:               row.Name,
		TargetURL:          row.TargetUrl,
		Events:             webhook.DecodeEventsJSON(row.EventsJson),
		Enabled:            row.Enabled,
		LastDeliveryStatus: row.LastDeliveryStatus,
		LastHTTPStatus:     row.LastHttpStatus,
		LastDeliveredAt:    db.UTCTimePtr(row.LastDeliveredAt),
		LastError:          row.LastError,
		CreatedAt:          row.CreatedAt.UTC(),
		UpdatedAt:          row.UpdatedAt.UTC(),
		DeletedAt:          db.UTCTimePtr(row.DeletedAt),
	}
}

func mapPostgresWebhookDelivery(row sqlcgen.WebhookDelivery) webhook.Delivery {
	return webhook.Delivery{
		ID:              row.ID,
		WorkspaceID:     row.WorkspaceID,
		ProjectID:       row.ProjectID,
		WebhookID:       row.WebhookID,
		EventType:       row.EventType,
		ResourceType:    row.ResourceType,
		ResourceID:      row.ResourceID,
		TargetURL:       row.TargetUrl,
		PayloadJSON:     row.PayloadJson,
		Status:          webhook.DeliveryStatus(row.Status),
		AttemptCount:    row.AttemptCount,
		MaxAttempts:     row.MaxAttempts,
		NextAttemptAt:   row.NextAttemptAt.UTC(),
		HTTPStatus:      row.HttpStatus,
		ResponseExcerpt: row.ResponseExcerpt,
		ErrorMessage:    row.ErrorMessage,
		DurationMS:      row.DurationMs,
		CreatedAt:       row.CreatedAt.UTC(),
		UpdatedAt:       row.UpdatedAt.UTC(),
		DeliveredAt:     db.UTCTimePtr(row.DeliveredAt),
	}
}

// EnsureProjectConfig idempotently inserts a project signing token row if absent.
func (r *WebhookRepository) EnsureProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID, signingToken string, now time.Time) error {
	const op = "postgres.WebhookRepository.EnsureProjectConfig"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	utc := now.UTC()
	return db.MapSQLDriverError(op, q.EnsureProjectWebhookConfig(ctx, sqlcgen.EnsureProjectWebhookConfigParams{
		ProjectID:    projectID,
		WorkspaceID:  workspaceID,
		SigningToken: signingToken,
		CreatedAt:    utc,
		UpdatedAt:    utc,
	}))
}

// GetProjectConfig retrieves the signing token configuration for an active project.
func (r *WebhookRepository) GetProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID) (webhook.ProjectConfig, error) {
	const op = "postgres.WebhookRepository.GetProjectConfig"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ProjectConfig{}, err
	}
	row, err := q.GetProjectWebhookConfig(ctx, sqlcgen.GetProjectWebhookConfigParams{
		WorkspaceID: workspaceID,
		ProjectID:   projectID,
	})
	if err != nil {
		return webhook.ProjectConfig{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhookConfig(row), nil
}

// LockProjectConfig acquires a PostgreSQL FOR UPDATE lock on the project's webhook
// config row inside the active transaction to serialize last-question checks.
func (r *WebhookRepository) LockProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID) error {
	const op = "postgres.WebhookRepository.LockProjectConfig"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	_, err = q.LockProjectWebhookConfigForUpdate(ctx, sqlcgen.LockProjectWebhookConfigForUpdateParams{
		WorkspaceID: workspaceID,
		ProjectID:   projectID,
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return nil
	}
	return db.MapSQLDriverError(op, err)
}

// RotateProjectToken replaces the project's shared signing token.
func (r *WebhookRepository) RotateProjectToken(ctx context.Context, workspaceID, projectID uuid.UUID, newToken string, now time.Time) (webhook.ProjectConfig, error) {
	const op = "postgres.WebhookRepository.RotateProjectToken"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ProjectConfig{}, err
	}
	row, err := q.RotateProjectWebhookToken(ctx, sqlcgen.RotateProjectWebhookTokenParams{
		WorkspaceID:  workspaceID,
		ProjectID:    projectID,
		SigningToken: newToken,
		UpdatedAt:    now.UTC(),
	})
	if err != nil {
		return webhook.ProjectConfig{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhookConfig(row), nil
}

// CreateWebhook inserts a new outbound webhook subscription into PostgreSQL.
func (r *WebhookRepository) CreateWebhook(ctx context.Context, w webhook.Webhook) (webhook.Webhook, error) {
	const op = "postgres.WebhookRepository.CreateWebhook"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Webhook{}, err
	}
	row, err := q.CreateProjectWebhook(ctx, sqlcgen.CreateProjectWebhookParams{
		ID:          w.ID,
		WorkspaceID: w.WorkspaceID,
		ProjectID:   w.ProjectID,
		Name:        w.Name,
		TargetUrl:   w.TargetURL,
		EventsJson:  webhook.EncodeEventsJSON(w.Events),
		Enabled:     w.Enabled,
		CreatedAt:   w.CreatedAt.UTC(),
		UpdatedAt:   w.UpdatedAt.UTC(),
	})
	if err != nil {
		return webhook.Webhook{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhook(row), nil
}

// GetWebhookByID fetches an active webhook subscription by workspace and webhook UUID.
func (r *WebhookRepository) GetWebhookByID(ctx context.Context, workspaceID, webhookID uuid.UUID) (webhook.Webhook, error) {
	const op = "postgres.WebhookRepository.GetWebhookByID"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Webhook{}, err
	}
	row, err := q.GetProjectWebhookByID(ctx, sqlcgen.GetProjectWebhookByIDParams{
		WorkspaceID: workspaceID,
		ID:          webhookID,
	})
	if err != nil {
		return webhook.Webhook{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhook(row), nil
}

// ListWebhooks lists active webhook subscriptions in workspaceID (optionally restricted to projectID).
func (r *WebhookRepository) ListWebhooks(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]webhook.Webhook, error) {
	const op = "postgres.WebhookRepository.ListWebhooks"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	var rows []sqlcgen.ProjectWebhook
	if projectID != nil && *projectID != uuid.Nil {
		rows, err = q.ListProjectWebhooksByProject(ctx, sqlcgen.ListProjectWebhooksByProjectParams{
			WorkspaceID: workspaceID,
			ProjectID:   *projectID,
		})
	} else {
		rows, err = q.ListProjectWebhooksByWorkspace(ctx, workspaceID)
	}
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]webhook.Webhook, len(rows))
	for i, row := range rows {
		out[i] = mapPostgresWebhook(row)
	}
	return out, nil
}

// ListEnabledWebhooks lists active enabled webhook subscriptions for a project.
func (r *WebhookRepository) ListEnabledWebhooks(ctx context.Context, workspaceID, projectID uuid.UUID) ([]webhook.Webhook, error) {
	const op = "postgres.WebhookRepository.ListEnabledWebhooks"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListEnabledProjectWebhooks(ctx, sqlcgen.ListEnabledProjectWebhooksParams{
		WorkspaceID: workspaceID,
		ProjectID:   projectID,
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]webhook.Webhook, len(rows))
	for i, row := range rows {
		out[i] = mapPostgresWebhook(row)
	}
	return out, nil
}

// CountEnabledWebhooks returns the number of enabled active webhooks on a project.
func (r *WebhookRepository) CountEnabledWebhooks(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error) {
	const op = "postgres.WebhookRepository.CountEnabledWebhooks"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	n, err := q.CountEnabledProjectWebhooks(ctx, sqlcgen.CountEnabledProjectWebhooksParams{
		WorkspaceID: workspaceID,
		ProjectID:   projectID,
	})
	if err != nil {
		return 0, db.MapSQLDriverError(op, err)
	}
	return n, nil
}

// UpdateWebhook updates mutable fields on an active webhook subscription.
func (r *WebhookRepository) UpdateWebhook(ctx context.Context, w webhook.Webhook) (webhook.Webhook, error) {
	const op = "postgres.WebhookRepository.UpdateWebhook"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Webhook{}, err
	}
	row, err := q.UpdateProjectWebhook(ctx, sqlcgen.UpdateProjectWebhookParams{
		WorkspaceID: w.WorkspaceID,
		ID:          w.ID,
		Name:        w.Name,
		TargetUrl:   w.TargetURL,
		EventsJson:  webhook.EncodeEventsJSON(w.Events),
		Enabled:     w.Enabled,
		UpdatedAt:   w.UpdatedAt.UTC(),
	})
	if err != nil {
		return webhook.Webhook{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhook(row), nil
}

// UpdateWebhookDeliveryStatus updates latest delivery status fields on a webhook.
func (r *WebhookRepository) UpdateWebhookDeliveryStatus(
	ctx context.Context,
	workspaceID, webhookID uuid.UUID,
	status string,
	httpStatus int32,
	deliveredAt *time.Time,
	lastErr string,
	now time.Time,
) error {
	const op = "postgres.WebhookRepository.UpdateWebhookDeliveryStatus"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	_, err = q.UpdateProjectWebhookDeliveryStatus(ctx, sqlcgen.UpdateProjectWebhookDeliveryStatusParams{
		WorkspaceID:        workspaceID,
		ID:                 webhookID,
		LastDeliveryStatus: status,
		LastHttpStatus:     httpStatus,
		LastDeliveredAt:    db.UTCTimePtr(deliveredAt),
		LastError:          lastErr,
		UpdatedAt:          now.UTC(),
	})
	return db.MapSQLDriverError(op, err)
}

// SoftDeleteWebhook marks an active project webhook as deleted.
func (r *WebhookRepository) SoftDeleteWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID, now time.Time) error {
	const op = "postgres.WebhookRepository.SoftDeleteWebhook"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	ts := now.UTC()
	affected, err := q.SoftDeleteProjectWebhook(ctx, sqlcgen.SoftDeleteProjectWebhookParams{
		WorkspaceID: workspaceID,
		ID:          webhookID,
		DeletedAt:   &ts,
		UpdatedAt:   ts,
	})
	if err != nil {
		return db.MapSQLDriverError(op, err)
	}
	if affected == 0 {
		return errs.New(errs.ErrNotFound, op, "webhook not found")
	}
	return nil
}

// InsertDelivery appends a new delivery row to webhook_deliveries.
func (r *WebhookRepository) InsertDelivery(ctx context.Context, d webhook.Delivery) (webhook.Delivery, error) {
	const op = "postgres.WebhookRepository.InsertDelivery"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	row, err := q.InsertWebhookDelivery(ctx, sqlcgen.InsertWebhookDeliveryParams{
		ID:              d.ID,
		WorkspaceID:     d.WorkspaceID,
		ProjectID:       d.ProjectID,
		WebhookID:       d.WebhookID,
		EventType:       d.EventType,
		ResourceType:    d.ResourceType,
		ResourceID:      d.ResourceID,
		TargetUrl:       d.TargetURL,
		PayloadJson:     d.PayloadJSON,
		Status:          string(d.Status),
		AttemptCount:    d.AttemptCount,
		MaxAttempts:     d.MaxAttempts,
		NextAttemptAt:   d.NextAttemptAt.UTC(),
		HttpStatus:      d.HTTPStatus,
		ResponseExcerpt: d.ResponseExcerpt,
		ErrorMessage:    d.ErrorMessage,
		DurationMs:      d.DurationMS,
		CreatedAt:       d.CreatedAt.UTC(),
		UpdatedAt:       d.UpdatedAt.UTC(),
		DeliveredAt:     db.UTCTimePtr(d.DeliveredAt),
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhookDelivery(row), nil
}

// ListDueDeliveries returns pending deliveries eligible for dispatch at now.
func (r *WebhookRepository) ListDueDeliveries(ctx context.Context, now time.Time, limit int32) ([]webhook.Delivery, error) {
	const op = "postgres.WebhookRepository.ListDueDeliveries"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListDueWebhookDeliveries(ctx, sqlcgen.ListDueWebhookDeliveriesParams{
		Now:   now.UTC(),
		Limit: limit,
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]webhook.Delivery, len(rows))
	for i, row := range rows {
		out[i] = mapPostgresWebhookDelivery(row)
	}
	return out, nil
}

// ClaimDelivery atomically acquires one pending delivery row for dispatch.
func (r *WebhookRepository) ClaimDelivery(ctx context.Context, deliveryID uuid.UUID, now time.Time) (bool, error) {
	const op = "postgres.WebhookRepository.ClaimDelivery"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return false, err
	}
	ts := now.UTC()
	affected, err := q.ClaimWebhookDelivery(ctx, sqlcgen.ClaimWebhookDeliveryParams{
		ID:        deliveryID,
		Now:       ts,
		UpdatedAt: ts,
	})
	if err != nil {
		return false, db.MapSQLDriverError(op, err)
	}
	return affected > 0, nil
}

// RecoverStaleDelivering resets deliveries stuck in delivering status back to pending.
func (r *WebhookRepository) RecoverStaleDelivering(ctx context.Context, staleBefore, now time.Time) (int64, error) {
	const op = "postgres.WebhookRepository.RecoverStaleDelivering"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	n, err := q.RecoverStaleDeliveringWebhooks(ctx, sqlcgen.RecoverStaleDeliveringWebhooksParams{
		StaleBefore: staleBefore.UTC(),
		Now:         now.UTC(),
	})
	if err != nil {
		return 0, db.MapSQLDriverError(op, err)
	}
	return n, nil
}

// MarkDeliverySucceeded records a successful HTTP 2xx delivery outcome.
func (r *WebhookRepository) MarkDeliverySucceeded(
	ctx context.Context,
	workspaceID, deliveryID uuid.UUID,
	httpStatus int32,
	excerpt string,
	durationMS int64,
	deliveredAt time.Time,
) (webhook.Delivery, error) {
	const op = "postgres.WebhookRepository.MarkDeliverySucceeded"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	ts := deliveredAt.UTC()
	row, err := q.MarkWebhookDeliverySucceeded(ctx, sqlcgen.MarkWebhookDeliverySucceededParams{
		WorkspaceID:     workspaceID,
		ID:              deliveryID,
		HttpStatus:      httpStatus,
		ResponseExcerpt: excerpt,
		DurationMs:      durationMS,
		UpdatedAt:       ts,
		DeliveredAt:     &ts,
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhookDelivery(row), nil
}

// MarkDeliveryFailed records either a scheduled retry or a terminal failure.
func (r *WebhookRepository) MarkDeliveryFailed(
	ctx context.Context,
	workspaceID, deliveryID uuid.UUID,
	nextStatus webhook.DeliveryStatus,
	nextAttemptAt time.Time,
	httpStatus int32,
	excerpt, errMsg string,
	durationMS int64,
	deliveredAt *time.Time,
	now time.Time,
) (webhook.Delivery, error) {
	const op = "postgres.WebhookRepository.MarkDeliveryFailed"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	row, err := q.MarkWebhookDeliveryFailed(ctx, sqlcgen.MarkWebhookDeliveryFailedParams{
		WorkspaceID:     workspaceID,
		ID:              deliveryID,
		Status:          string(nextStatus),
		NextAttemptAt:   nextAttemptAt.UTC(),
		HttpStatus:      httpStatus,
		ResponseExcerpt: excerpt,
		ErrorMessage:    errMsg,
		DurationMs:      durationMS,
		UpdatedAt:       now.UTC(),
		DeliveredAt:     db.UTCTimePtr(deliveredAt),
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhookDelivery(row), nil
}

// GetDeliveryByID retrieves one delivery record scoped to workspaceID.
func (r *WebhookRepository) GetDeliveryByID(ctx context.Context, workspaceID, deliveryID uuid.UUID) (webhook.Delivery, error) {
	const op = "postgres.WebhookRepository.GetDeliveryByID"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	row, err := q.GetWebhookDeliveryByID(ctx, sqlcgen.GetWebhookDeliveryByIDParams{
		WorkspaceID: workspaceID,
		ID:          deliveryID,
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhookDelivery(row), nil
}

// ResetDeliveryForRetry re-queues a failed delivery for immediate retry.
func (r *WebhookRepository) ResetDeliveryForRetry(ctx context.Context, workspaceID, deliveryID uuid.UUID, now time.Time) (webhook.Delivery, error) {
	const op = "postgres.WebhookRepository.ResetDeliveryForRetry"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	ts := now.UTC()
	row, err := q.ResetWebhookDeliveryForRetry(ctx, sqlcgen.ResetWebhookDeliveryForRetryParams{
		WorkspaceID:   workspaceID,
		ID:            deliveryID,
		NextAttemptAt: ts,
		UpdatedAt:     ts,
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapPostgresWebhookDelivery(row), nil
}

// ListDeliveries lists recent delivery records matching filter ordered newest-first.
func (r *WebhookRepository) ListDeliveries(ctx context.Context, filter webhook.ListDeliveriesFilter) ([]webhook.Delivery, error) {
	const op = "postgres.WebhookRepository.ListDeliveries"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	var rows []sqlcgen.WebhookDelivery
	if filter.WebhookID != nil && *filter.WebhookID != uuid.Nil {
		rows, err = q.ListWebhookDeliveriesByWebhook(ctx, sqlcgen.ListWebhookDeliveriesByWebhookParams{
			WorkspaceID: filter.WorkspaceID,
			ProjectID:   filter.ProjectID,
			WebhookID:   *filter.WebhookID,
			Limit:       filter.Limit,
		})
	} else {
		rows, err = q.ListWebhookDeliveriesByProject(ctx, sqlcgen.ListWebhookDeliveriesByProjectParams{
			WorkspaceID: filter.WorkspaceID,
			ProjectID:   filter.ProjectID,
			Limit:       filter.Limit,
		})
	}
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]webhook.Delivery, len(rows))
	for i, row := range rows {
		out[i] = mapPostgresWebhookDelivery(row)
	}
	return out, nil
}

// PruneOldDeliveries retains only the newest keepCount rows per project.
func (r *WebhookRepository) PruneOldDeliveries(ctx context.Context, keepCount int32) (int64, error) {
	const op = "postgres.WebhookRepository.PruneOldDeliveries"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	pairs, err := q.ListProjectsWithWebhookDeliveries(ctx)
	if err != nil || len(pairs) == 0 {
		return 0, db.MapSQLDriverError(op, err)
	}
	var deleted int64
	for _, p := range pairs {
		n, pErr := q.PruneOldWebhookDeliveriesForProject(ctx, sqlcgen.PruneOldWebhookDeliveriesForProjectParams{
			WorkspaceID: p.WorkspaceID,
			ProjectID:   p.ProjectID,
			KeepCount:   keepCount,
		})
		if pErr != nil {
			return deleted, db.MapSQLDriverError(op, pErr)
		}
		deleted += n
	}
	return deleted, nil
}

// CountUnresolvedQuestionsByProject counts open or submitted active questions in a project.
func (r *WebhookRepository) CountUnresolvedQuestionsByProject(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error) {
	const op = "postgres.WebhookRepository.CountUnresolvedQuestionsByProject"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	n, err := q.CountUnresolvedQuestionsByProject(ctx, sqlcgen.CountUnresolvedQuestionsByProjectParams{
		WorkspaceID: workspaceID,
		ProjectID:   projectID,
	})
	if err != nil {
		return 0, db.MapSQLDriverError(op, err)
	}
	return n, nil
}

// CountUnresolvedQuestionsByObjective counts distinct active open or submitted questions
// linked directly to objectiveID or via question_tasks -> tasks.objective_id.
func (r *WebhookRepository) CountUnresolvedQuestionsByObjective(ctx context.Context, workspaceID, projectID, objectiveID uuid.UUID) (int64, error) {
	const op = "postgres.WebhookRepository.CountUnresolvedQuestionsByObjective"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	n, err := q.CountUnresolvedQuestionsByObjective(ctx, sqlcgen.CountUnresolvedQuestionsByObjectiveParams{
		WorkspaceID: workspaceID,
		ProjectID:   projectID,
		ObjectiveID: &objectiveID,
	})
	if err != nil {
		return 0, db.MapSQLDriverError(op, err)
	}
	return n, nil
}

// ListObjectiveIDsForQuestionTasks returns distinct active objective UUIDs linked via question_tasks.
func (r *WebhookRepository) ListObjectiveIDsForQuestionTasks(ctx context.Context, workspaceID, questionID uuid.UUID) ([]uuid.UUID, error) {
	const op = "postgres.WebhookRepository.ListObjectiveIDsForQuestionTasks"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rawIDs, err := q.ListObjectiveIDsForQuestionTasks(ctx, sqlcgen.ListObjectiveIDsForQuestionTasksParams{
		WorkspaceID: workspaceID,
		QuestionID:  questionID,
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]uuid.UUID, 0, len(rawIDs))
	for _, ptr := range rawIDs {
		if ptr != nil && *ptr != uuid.Nil {
			out = append(out, *ptr)
		}
	}
	return out, nil
}

// GetProjectSummary fetches compact project identity metadata for webhook payloads.
func (r *WebhookRepository) GetProjectSummary(ctx context.Context, workspaceID, projectID uuid.UUID) (webhook.ProjectSummary, error) {
	const op = "postgres.WebhookRepository.GetProjectSummary"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ProjectSummary{}, err
	}
	row, err := q.GetProjectSummaryForWebhook(ctx, sqlcgen.GetProjectSummaryForWebhookParams{
		WorkspaceID: workspaceID,
		ProjectID:   projectID,
	})
	if err != nil {
		return webhook.ProjectSummary{}, db.MapSQLDriverError(op, err)
	}
	return webhook.ProjectSummary{
		ID:   row.ID.String(),
		Key:  row.KeyPrefix,
		Slug: row.Slug,
		Name: row.Name,
	}, nil
}

// GetObjectiveSummary fetches compact objective fields for webhook payloads.
func (r *WebhookRepository) GetObjectiveSummary(ctx context.Context, workspaceID, objectiveID uuid.UUID) (webhook.ObjectiveSummary, error) {
	const op = "postgres.WebhookRepository.GetObjectiveSummary"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ObjectiveSummary{}, err
	}
	row, err := q.GetObjectiveSummaryForWebhook(ctx, sqlcgen.GetObjectiveSummaryForWebhookParams{
		WorkspaceID: workspaceID,
		ObjectiveID: objectiveID,
	})
	if err != nil {
		return webhook.ObjectiveSummary{}, db.MapSQLDriverError(op, err)
	}
	_, meta := db.DecodeObjectiveDescription(row.Description, false)
	return webhook.ObjectiveSummary{
		ID:        row.ID.String(),
		ProjectID: row.ProjectID.String(),
		Slug:      meta.Slug,
		Title:     row.Title,
		Kind:      row.Kind,
		Status:    row.Status,
	}, nil
}

// GetTaskSummary fetches compact task fields for webhook enrichment.
func (r *WebhookRepository) GetTaskSummary(ctx context.Context, workspaceID, taskID uuid.UUID) (webhook.TaskSummary, error) {
	const op = "postgres.WebhookRepository.GetTaskSummary"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.TaskSummary{}, err
	}
	row, err := q.GetTaskSummaryForWebhook(ctx, sqlcgen.GetTaskSummaryForWebhookParams{
		WorkspaceID: workspaceID,
		TaskID:      taskID,
	})
	if err != nil {
		return webhook.TaskSummary{}, db.MapSQLDriverError(op, err)
	}
	return webhook.TaskSummary{
		ID:          row.ID.String(),
		ProjectID:   row.ProjectID.String(),
		Key:         row.Identifier,
		Title:       row.Title,
		Status:      string(db.TaskStatusFromWorkflowState(row.StateName, row.StateCategory)),
		ObjectiveID: row.ObjectiveID,
	}, nil
}

// GetActorSummary fetches compact actor attribution metadata for webhook payloads.
func (r *WebhookRepository) GetActorSummary(ctx context.Context, workspaceID, actorID uuid.UUID) (webhook.ActorSummary, error) {
	const op = "postgres.WebhookRepository.GetActorSummary"
	q, err := resolvePostgresQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ActorSummary{}, err
	}
	row, err := q.GetActorSummaryForWebhook(ctx, sqlcgen.GetActorSummaryForWebhookParams{
		WorkspaceID: workspaceID,
		ActorID:     actorID,
	})
	if err != nil {
		return webhook.ActorSummary{}, db.MapSQLDriverError(op, err)
	}
	return webhook.ActorSummary{
		ID:          row.ID.String(),
		Handle:      row.Handle,
		Kind:        row.Kind,
		DisplayName: row.DisplayName,
	}, nil
}
