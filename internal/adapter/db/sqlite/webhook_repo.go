// File webhook_repo.go implements `webhook.Repository` over SQLite using sqlcgen queries.
package sqlite

import (
	"context"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite/sqlcgen"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/webhook"
)

// WebhookRepository implements `webhook.Repository` over SQLite.
type WebhookRepository struct {
	adapter *Adapter
	scoped  bool
	scope   tx.Scope
}

var _ webhook.Repository = (*WebhookRepository)(nil)

// WithScope binds webhook repository calls to an active ACID SQLite transaction scope.
func (r *WebhookRepository) WithScope(scope tx.Scope) webhook.Repository {
	return &WebhookRepository{
		adapter: r.adapter,
		scoped:  true,
		scope:   scope,
	}
}

func mapSQLiteWebhookConfig(row sqlcgen.ProjectWebhookConfig) (webhook.ProjectConfig, error) {
	projID, err := uuid.Parse(row.ProjectID)
	if err != nil {
		return webhook.ProjectConfig{}, err
	}
	wsID, err := uuid.Parse(row.WorkspaceID)
	if err != nil {
		return webhook.ProjectConfig{}, err
	}
	return webhook.ProjectConfig{
		ProjectID:    projID,
		WorkspaceID:  wsID,
		SigningToken: row.SigningToken,
		CreatedAt:    db.ParseSQLiteTime(row.CreatedAt),
		UpdatedAt:    db.ParseSQLiteTime(row.UpdatedAt),
	}, nil
}

func mapSQLiteWebhook(row sqlcgen.ProjectWebhook) (webhook.Webhook, error) {
	id, err := uuid.Parse(row.ID)
	if err != nil {
		return webhook.Webhook{}, err
	}
	wsID, err := uuid.Parse(row.WorkspaceID)
	if err != nil {
		return webhook.Webhook{}, err
	}
	projID, err := uuid.Parse(row.ProjectID)
	if err != nil {
		return webhook.Webhook{}, err
	}
	return webhook.Webhook{
		ID:                 id,
		WorkspaceID:        wsID,
		ProjectID:          projID,
		Name:               row.Name,
		TargetURL:          row.TargetUrl,
		Events:             webhook.DecodeEventsJSON(row.EventsJson),
		Enabled:            row.Enabled != 0,
		LastDeliveryStatus: row.LastDeliveryStatus,
		LastHTTPStatus:     int32(row.LastHttpStatus),
		LastDeliveredAt:    db.ParseSQLiteTimePtr(row.LastDeliveredAt),
		LastError:          row.LastError,
		CreatedAt:          db.ParseSQLiteTime(row.CreatedAt),
		UpdatedAt:          db.ParseSQLiteTime(row.UpdatedAt),
		DeletedAt:          db.ParseSQLiteTimePtr(row.DeletedAt),
	}, nil
}

func mapSQLiteWebhookDelivery(row sqlcgen.WebhookDelivery) (webhook.Delivery, error) {
	id, err := uuid.Parse(row.ID)
	if err != nil {
		return webhook.Delivery{}, err
	}
	wsID, err := uuid.Parse(row.WorkspaceID)
	if err != nil {
		return webhook.Delivery{}, err
	}
	projID, err := uuid.Parse(row.ProjectID)
	if err != nil {
		return webhook.Delivery{}, err
	}
	whID, err := uuid.Parse(row.WebhookID)
	if err != nil {
		return webhook.Delivery{}, err
	}
	return webhook.Delivery{
		ID:              id,
		WorkspaceID:     wsID,
		ProjectID:       projID,
		WebhookID:       whID,
		EventType:       row.EventType,
		ResourceType:    row.ResourceType,
		ResourceID:      row.ResourceID,
		TargetURL:       row.TargetUrl,
		PayloadJSON:     row.PayloadJson,
		Status:          webhook.DeliveryStatus(row.Status),
		AttemptCount:    int32(row.AttemptCount),
		MaxAttempts:     int32(row.MaxAttempts),
		NextAttemptAt:   db.ParseSQLiteTime(row.NextAttemptAt),
		HTTPStatus:      int32(row.HttpStatus),
		ResponseExcerpt: row.ResponseExcerpt,
		ErrorMessage:    row.ErrorMessage,
		DurationMS:      row.DurationMs,
		CreatedAt:       db.ParseSQLiteTime(row.CreatedAt),
		UpdatedAt:       db.ParseSQLiteTime(row.UpdatedAt),
		DeliveredAt:     db.ParseSQLiteTimePtr(row.DeliveredAt),
	}, nil
}

// EnsureProjectConfig idempotently inserts a project signing token row if absent.
func (r *WebhookRepository) EnsureProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID, signingToken string, now time.Time) error {
	const op = "sqlite.WebhookRepository.EnsureProjectConfig"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()
	ts := db.FormatSQLiteTime(now)
	return db.MapSQLDriverError(op, q.EnsureProjectWebhookConfig(ctx, sqlcgen.EnsureProjectWebhookConfigParams{
		ProjectID:    projectID.String(),
		WorkspaceID:  workspaceID.String(),
		SigningToken: signingToken,
		CreatedAt:    ts,
		UpdatedAt:    ts,
	}))
}

// GetProjectConfig retrieves the signing token configuration for an active project.
func (r *WebhookRepository) GetProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID) (webhook.ProjectConfig, error) {
	const op = "sqlite.WebhookRepository.GetProjectConfig"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ProjectConfig{}, err
	}
	row, err := q.GetProjectWebhookConfig(ctx, sqlcgen.GetProjectWebhookConfigParams{
		WorkspaceID: workspaceID.String(),
		ProjectID:   projectID.String(),
	})
	if err != nil {
		return webhook.ProjectConfig{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhookConfig(row)
}

// LockProjectConfig is a no-op on SQLite because writer transactions hold a serialized lock.
func (r *WebhookRepository) LockProjectConfig(context.Context, uuid.UUID, uuid.UUID) error {
	return nil
}

// RotateProjectToken replaces the project's shared signing token.
func (r *WebhookRepository) RotateProjectToken(ctx context.Context, workspaceID, projectID uuid.UUID, newToken string, now time.Time) (webhook.ProjectConfig, error) {
	const op = "sqlite.WebhookRepository.RotateProjectToken"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ProjectConfig{}, err
	}
	defer release()
	row, err := q.RotateProjectWebhookToken(ctx, sqlcgen.RotateProjectWebhookTokenParams{
		WorkspaceID:  workspaceID.String(),
		ProjectID:    projectID.String(),
		SigningToken: newToken,
		UpdatedAt:    db.FormatSQLiteTime(now),
	})
	if err != nil {
		return webhook.ProjectConfig{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhookConfig(row)
}

// CreateWebhook inserts a new outbound webhook subscription into SQLite.
func (r *WebhookRepository) CreateWebhook(ctx context.Context, w webhook.Webhook) (webhook.Webhook, error) {
	const op = "sqlite.WebhookRepository.CreateWebhook"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Webhook{}, err
	}
	defer release()
	row, err := q.CreateProjectWebhook(ctx, sqlcgen.CreateProjectWebhookParams{
		ID:          w.ID.String(),
		WorkspaceID: w.WorkspaceID.String(),
		ProjectID:   w.ProjectID.String(),
		Name:        w.Name,
		TargetUrl:   w.TargetURL,
		EventsJson:  webhook.EncodeEventsJSON(w.Events),
		Enabled:     boolToSQLiteInt(w.Enabled),
		CreatedAt:   db.FormatSQLiteTime(w.CreatedAt),
		UpdatedAt:   db.FormatSQLiteTime(w.UpdatedAt),
	})
	if err != nil {
		return webhook.Webhook{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhook(row)
}

// GetWebhookByID fetches an active webhook subscription by workspace and webhook UUID.
func (r *WebhookRepository) GetWebhookByID(ctx context.Context, workspaceID, webhookID uuid.UUID) (webhook.Webhook, error) {
	const op = "sqlite.WebhookRepository.GetWebhookByID"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Webhook{}, err
	}
	row, err := q.GetProjectWebhookByID(ctx, sqlcgen.GetProjectWebhookByIDParams{
		WorkspaceID: workspaceID.String(),
		ID:          webhookID.String(),
	})
	if err != nil {
		return webhook.Webhook{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhook(row)
}

// ListWebhooks lists active webhook subscriptions in workspaceID (optionally restricted to projectID).
func (r *WebhookRepository) ListWebhooks(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]webhook.Webhook, error) {
	const op = "sqlite.WebhookRepository.ListWebhooks"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	var rows []sqlcgen.ProjectWebhook
	if projectID != nil && *projectID != uuid.Nil {
		rows, err = q.ListProjectWebhooksByProject(ctx, sqlcgen.ListProjectWebhooksByProjectParams{
			WorkspaceID: workspaceID.String(),
			ProjectID:   projectID.String(),
		})
	} else {
		rows, err = q.ListProjectWebhooksByWorkspace(ctx, workspaceID.String())
	}
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]webhook.Webhook, 0, len(rows))
	for _, row := range rows {
		mapped, mErr := mapSQLiteWebhook(row)
		if mErr != nil {
			return nil, mErr
		}
		out = append(out, mapped)
	}
	return out, nil
}

// ListEnabledWebhooks lists active enabled webhook subscriptions for a project.
func (r *WebhookRepository) ListEnabledWebhooks(ctx context.Context, workspaceID, projectID uuid.UUID) ([]webhook.Webhook, error) {
	const op = "sqlite.WebhookRepository.ListEnabledWebhooks"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListEnabledProjectWebhooks(ctx, sqlcgen.ListEnabledProjectWebhooksParams{
		WorkspaceID: workspaceID.String(),
		ProjectID:   projectID.String(),
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]webhook.Webhook, 0, len(rows))
	for _, row := range rows {
		mapped, mErr := mapSQLiteWebhook(row)
		if mErr != nil {
			return nil, mErr
		}
		out = append(out, mapped)
	}
	return out, nil
}

// CountEnabledWebhooks returns the number of enabled active webhooks on a project.
func (r *WebhookRepository) CountEnabledWebhooks(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error) {
	const op = "sqlite.WebhookRepository.CountEnabledWebhooks"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	n, err := q.CountEnabledProjectWebhooks(ctx, sqlcgen.CountEnabledProjectWebhooksParams{
		WorkspaceID: workspaceID.String(),
		ProjectID:   projectID.String(),
	})
	if err != nil {
		return 0, db.MapSQLDriverError(op, err)
	}
	return n, nil
}

// UpdateWebhook updates mutable fields on an active webhook subscription.
func (r *WebhookRepository) UpdateWebhook(ctx context.Context, w webhook.Webhook) (webhook.Webhook, error) {
	const op = "sqlite.WebhookRepository.UpdateWebhook"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Webhook{}, err
	}
	defer release()
	row, err := q.UpdateProjectWebhook(ctx, sqlcgen.UpdateProjectWebhookParams{
		WorkspaceID: w.WorkspaceID.String(),
		ID:          w.ID.String(),
		Name:        w.Name,
		TargetUrl:   w.TargetURL,
		EventsJson:  webhook.EncodeEventsJSON(w.Events),
		Enabled:     boolToSQLiteInt(w.Enabled),
		UpdatedAt:   db.FormatSQLiteTime(w.UpdatedAt),
	})
	if err != nil {
		return webhook.Webhook{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhook(row)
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
	const op = "sqlite.WebhookRepository.UpdateWebhookDeliveryStatus"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()
	_, err = q.UpdateProjectWebhookDeliveryStatus(ctx, sqlcgen.UpdateProjectWebhookDeliveryStatusParams{
		WorkspaceID:        workspaceID.String(),
		ID:                 webhookID.String(),
		LastDeliveryStatus: status,
		LastHttpStatus:     int64(httpStatus),
		LastDeliveredAt:    db.FormatSQLiteTimePtr(deliveredAt),
		LastError:          lastErr,
		UpdatedAt:          db.FormatSQLiteTime(now),
	})
	return db.MapSQLDriverError(op, err)
}

// SoftDeleteWebhook marks an active project webhook as deleted.
func (r *WebhookRepository) SoftDeleteWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID, now time.Time) error {
	const op = "sqlite.WebhookRepository.SoftDeleteWebhook"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return err
	}
	defer release()
	ts := db.FormatSQLiteTime(now)
	affected, err := q.SoftDeleteProjectWebhook(ctx, sqlcgen.SoftDeleteProjectWebhookParams{
		WorkspaceID: workspaceID.String(),
		ID:          webhookID.String(),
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
	const op = "sqlite.WebhookRepository.InsertDelivery"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	defer release()
	row, err := q.InsertWebhookDelivery(ctx, sqlcgen.InsertWebhookDeliveryParams{
		ID:              d.ID.String(),
		WorkspaceID:     d.WorkspaceID.String(),
		ProjectID:       d.ProjectID.String(),
		WebhookID:       d.WebhookID.String(),
		EventType:       d.EventType,
		ResourceType:    d.ResourceType,
		ResourceID:      d.ResourceID,
		TargetUrl:       d.TargetURL,
		PayloadJson:     d.PayloadJSON,
		Status:          string(d.Status),
		AttemptCount:    int64(d.AttemptCount),
		MaxAttempts:     int64(d.MaxAttempts),
		NextAttemptAt:   db.FormatSQLiteTime(d.NextAttemptAt),
		HttpStatus:      int64(d.HTTPStatus),
		ResponseExcerpt: d.ResponseExcerpt,
		ErrorMessage:    d.ErrorMessage,
		DurationMs:      d.DurationMS,
		CreatedAt:       db.FormatSQLiteTime(d.CreatedAt),
		UpdatedAt:       db.FormatSQLiteTime(d.UpdatedAt),
		DeliveredAt:     db.FormatSQLiteTimePtr(d.DeliveredAt),
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhookDelivery(row)
}

// ListDueDeliveries returns pending deliveries eligible for dispatch at now.
func (r *WebhookRepository) ListDueDeliveries(ctx context.Context, now time.Time, limit int32) ([]webhook.Delivery, error) {
	const op = "sqlite.WebhookRepository.ListDueDeliveries"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rows, err := q.ListDueWebhookDeliveries(ctx, sqlcgen.ListDueWebhookDeliveriesParams{
		Now:   db.FormatSQLiteTime(now),
		Limit: int64(limit),
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]webhook.Delivery, 0, len(rows))
	for _, row := range rows {
		mapped, mErr := mapSQLiteWebhookDelivery(row)
		if mErr != nil {
			return nil, mErr
		}
		out = append(out, mapped)
	}
	return out, nil
}

// ClaimDelivery atomically acquires one pending delivery row for dispatch.
func (r *WebhookRepository) ClaimDelivery(ctx context.Context, deliveryID uuid.UUID, now time.Time) (bool, error) {
	const op = "sqlite.WebhookRepository.ClaimDelivery"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return false, err
	}
	defer release()
	ts := db.FormatSQLiteTime(now)
	affected, err := q.ClaimWebhookDelivery(ctx, sqlcgen.ClaimWebhookDeliveryParams{
		ID:        deliveryID.String(),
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
	const op = "sqlite.WebhookRepository.RecoverStaleDelivering"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	defer release()
	n, err := q.RecoverStaleDeliveringWebhooks(ctx, sqlcgen.RecoverStaleDeliveringWebhooksParams{
		StaleBefore: db.FormatSQLiteTime(staleBefore),
		Now:         db.FormatSQLiteTime(now),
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
	const op = "sqlite.WebhookRepository.MarkDeliverySucceeded"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	defer release()
	ts := db.FormatSQLiteTime(deliveredAt)
	row, err := q.MarkWebhookDeliverySucceeded(ctx, sqlcgen.MarkWebhookDeliverySucceededParams{
		WorkspaceID:     workspaceID.String(),
		ID:              deliveryID.String(),
		HttpStatus:      int64(httpStatus),
		ResponseExcerpt: excerpt,
		DurationMs:      durationMS,
		UpdatedAt:       ts,
		DeliveredAt:     &ts,
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhookDelivery(row)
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
	const op = "sqlite.WebhookRepository.MarkDeliveryFailed"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	defer release()
	row, err := q.MarkWebhookDeliveryFailed(ctx, sqlcgen.MarkWebhookDeliveryFailedParams{
		WorkspaceID:     workspaceID.String(),
		ID:              deliveryID.String(),
		Status:          string(nextStatus),
		NextAttemptAt:   db.FormatSQLiteTime(nextAttemptAt),
		HttpStatus:      int64(httpStatus),
		ResponseExcerpt: excerpt,
		ErrorMessage:    errMsg,
		DurationMs:      durationMS,
		UpdatedAt:       db.FormatSQLiteTime(now),
		DeliveredAt:     db.FormatSQLiteTimePtr(deliveredAt),
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhookDelivery(row)
}

// GetDeliveryByID retrieves one delivery record scoped to workspaceID.
func (r *WebhookRepository) GetDeliveryByID(ctx context.Context, workspaceID, deliveryID uuid.UUID) (webhook.Delivery, error) {
	const op = "sqlite.WebhookRepository.GetDeliveryByID"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	row, err := q.GetWebhookDeliveryByID(ctx, sqlcgen.GetWebhookDeliveryByIDParams{
		WorkspaceID: workspaceID.String(),
		ID:          deliveryID.String(),
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhookDelivery(row)
}

// ResetDeliveryForRetry re-queues a failed delivery for immediate retry.
func (r *WebhookRepository) ResetDeliveryForRetry(ctx context.Context, workspaceID, deliveryID uuid.UUID, now time.Time) (webhook.Delivery, error) {
	const op = "sqlite.WebhookRepository.ResetDeliveryForRetry"
	q, release, err := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.Delivery{}, err
	}
	defer release()
	ts := db.FormatSQLiteTime(now)
	row, err := q.ResetWebhookDeliveryForRetry(ctx, sqlcgen.ResetWebhookDeliveryForRetryParams{
		WorkspaceID:   workspaceID.String(),
		ID:            deliveryID.String(),
		NextAttemptAt: ts,
		UpdatedAt:     ts,
	})
	if err != nil {
		return webhook.Delivery{}, db.MapSQLDriverError(op, err)
	}
	return mapSQLiteWebhookDelivery(row)
}

// ListDeliveries lists recent delivery records matching filter ordered newest-first.
func (r *WebhookRepository) ListDeliveries(ctx context.Context, filter webhook.ListDeliveriesFilter) ([]webhook.Delivery, error) {
	const op = "sqlite.WebhookRepository.ListDeliveries"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	var rows []sqlcgen.WebhookDelivery
	if filter.WebhookID != nil && *filter.WebhookID != uuid.Nil {
		rows, err = q.ListWebhookDeliveriesByWebhook(ctx, sqlcgen.ListWebhookDeliveriesByWebhookParams{
			WorkspaceID: filter.WorkspaceID.String(),
			ProjectID:   filter.ProjectID.String(),
			WebhookID:   filter.WebhookID.String(),
			Limit:       int64(filter.Limit),
		})
	} else {
		rows, err = q.ListWebhookDeliveriesByProject(ctx, sqlcgen.ListWebhookDeliveriesByProjectParams{
			WorkspaceID: filter.WorkspaceID.String(),
			ProjectID:   filter.ProjectID.String(),
			Limit:       int64(filter.Limit),
		})
	}
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]webhook.Delivery, 0, len(rows))
	for _, row := range rows {
		mapped, mErr := mapSQLiteWebhookDelivery(row)
		if mErr != nil {
			return nil, mErr
		}
		out = append(out, mapped)
	}
	return out, nil
}

// PruneOldDeliveries retains only the newest keepCount rows per project.
func (r *WebhookRepository) PruneOldDeliveries(ctx context.Context, keepCount int32) (int64, error) {
	const op = "sqlite.WebhookRepository.PruneOldDeliveries"
	qRead, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	pairs, err := qRead.ListProjectsWithWebhookDeliveries(ctx)
	if err != nil || len(pairs) == 0 {
		return 0, db.MapSQLDriverError(op, err)
	}
	var deleted int64
	for _, p := range pairs {
		qWrite, release, wErr := resolveWriteQuerier(ctx, op, r.adapter, r.scoped, r.scope)
		if wErr != nil {
			return deleted, wErr
		}
		n, pErr := qWrite.PruneOldWebhookDeliveriesForProject(ctx, sqlcgen.PruneOldWebhookDeliveriesForProjectParams{
			WorkspaceID: p.WorkspaceID,
			ProjectID:   p.ProjectID,
			KeepCount:   int64(keepCount),
		})
		release()
		if pErr != nil {
			return deleted, db.MapSQLDriverError(op, pErr)
		}
		deleted += n
	}
	return deleted, nil
}

// CountUnresolvedQuestionsByProject counts open or submitted active questions in a project.
func (r *WebhookRepository) CountUnresolvedQuestionsByProject(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error) {
	const op = "sqlite.WebhookRepository.CountUnresolvedQuestionsByProject"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	n, err := q.CountUnresolvedQuestionsByProject(ctx, sqlcgen.CountUnresolvedQuestionsByProjectParams{
		WorkspaceID: workspaceID.String(),
		ProjectID:   projectID.String(),
	})
	if err != nil {
		return 0, db.MapSQLDriverError(op, err)
	}
	return n, nil
}

// CountUnresolvedQuestionsByObjective counts distinct active open or submitted questions
// linked directly to objectiveID or via question_tasks -> tasks.objective_id.
func (r *WebhookRepository) CountUnresolvedQuestionsByObjective(ctx context.Context, workspaceID, projectID, objectiveID uuid.UUID) (int64, error) {
	const op = "sqlite.WebhookRepository.CountUnresolvedQuestionsByObjective"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return 0, err
	}
	objStr := objectiveID.String()
	n, err := q.CountUnresolvedQuestionsByObjective(ctx, sqlcgen.CountUnresolvedQuestionsByObjectiveParams{
		WorkspaceID: workspaceID.String(),
		ProjectID:   projectID.String(),
		ObjectiveID: &objStr,
	})
	if err != nil {
		return 0, db.MapSQLDriverError(op, err)
	}
	return n, nil
}

// ListObjectiveIDsForQuestionTasks returns distinct active objective UUIDs linked via question_tasks.
func (r *WebhookRepository) ListObjectiveIDsForQuestionTasks(ctx context.Context, workspaceID, questionID uuid.UUID) ([]uuid.UUID, error) {
	const op = "sqlite.WebhookRepository.ListObjectiveIDsForQuestionTasks"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return nil, err
	}
	rawIDs, err := q.ListObjectiveIDsForQuestionTasks(ctx, sqlcgen.ListObjectiveIDsForQuestionTasksParams{
		WorkspaceID: workspaceID.String(),
		QuestionID:  questionID.String(),
	})
	if err != nil {
		return nil, db.MapSQLDriverError(op, err)
	}
	out := make([]uuid.UUID, 0, len(rawIDs))
	for _, ptr := range rawIDs {
		if ptr == nil {
			continue
		}
		if id, pErr := uuid.Parse(strings.TrimSpace(*ptr)); pErr == nil && id != uuid.Nil {
			out = append(out, id)
		}
	}
	return out, nil
}

// GetProjectSummary fetches compact project identity metadata for webhook payloads.
func (r *WebhookRepository) GetProjectSummary(ctx context.Context, workspaceID, projectID uuid.UUID) (webhook.ProjectSummary, error) {
	const op = "sqlite.WebhookRepository.GetProjectSummary"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ProjectSummary{}, err
	}
	row, err := q.GetProjectSummaryForWebhook(ctx, sqlcgen.GetProjectSummaryForWebhookParams{
		WorkspaceID: workspaceID.String(),
		ProjectID:   projectID.String(),
	})
	if err != nil {
		return webhook.ProjectSummary{}, db.MapSQLDriverError(op, err)
	}
	return webhook.ProjectSummary{
		ID:   row.ID,
		Key:  row.KeyPrefix,
		Slug: row.Slug,
		Name: row.Name,
	}, nil
}

// GetObjectiveSummary fetches compact objective fields for webhook payloads.
func (r *WebhookRepository) GetObjectiveSummary(ctx context.Context, workspaceID, objectiveID uuid.UUID) (webhook.ObjectiveSummary, error) {
	const op = "sqlite.WebhookRepository.GetObjectiveSummary"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ObjectiveSummary{}, err
	}
	row, err := q.GetObjectiveSummaryForWebhook(ctx, sqlcgen.GetObjectiveSummaryForWebhookParams{
		WorkspaceID: workspaceID.String(),
		ObjectiveID: objectiveID.String(),
	})
	if err != nil {
		return webhook.ObjectiveSummary{}, db.MapSQLDriverError(op, err)
	}
	_, meta := db.DecodeObjectiveDescription(row.Description, false)
	return webhook.ObjectiveSummary{
		ID:        row.ID,
		ProjectID: row.ProjectID,
		Slug:      meta.Slug,
		Title:     row.Title,
		Kind:      row.Kind,
		Status:    row.Status,
	}, nil
}

// GetTaskSummary fetches compact task fields for webhook enrichment.
func (r *WebhookRepository) GetTaskSummary(ctx context.Context, workspaceID, taskID uuid.UUID) (webhook.TaskSummary, error) {
	const op = "sqlite.WebhookRepository.GetTaskSummary"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.TaskSummary{}, err
	}
	row, err := q.GetTaskSummaryForWebhook(ctx, sqlcgen.GetTaskSummaryForWebhookParams{
		WorkspaceID: workspaceID.String(),
		TaskID:      taskID.String(),
	})
	if err != nil {
		return webhook.TaskSummary{}, db.MapSQLDriverError(op, err)
	}
	var objPtr *uuid.UUID
	if row.ObjectiveID != nil {
		if id, pErr := uuid.Parse(strings.TrimSpace(*row.ObjectiveID)); pErr == nil && id != uuid.Nil {
			objPtr = &id
		}
	}
	return webhook.TaskSummary{
		ID:          row.ID,
		ProjectID:   row.ProjectID,
		Key:         row.Identifier,
		Title:       row.Title,
		Status:      string(db.TaskStatusFromWorkflowState(row.StateName, row.StateCategory)),
		ObjectiveID: objPtr,
	}, nil
}

// GetActorSummary fetches compact actor attribution metadata for webhook payloads.
func (r *WebhookRepository) GetActorSummary(ctx context.Context, workspaceID, actorID uuid.UUID) (webhook.ActorSummary, error) {
	const op = "sqlite.WebhookRepository.GetActorSummary"
	q, err := resolveReadQuerier(r.adapter, r.scoped, r.scope)
	if err != nil {
		return webhook.ActorSummary{}, err
	}
	row, err := q.GetActorSummaryForWebhook(ctx, sqlcgen.GetActorSummaryForWebhookParams{
		WorkspaceID: workspaceID.String(),
		ActorID:     actorID.String(),
	})
	if err != nil {
		return webhook.ActorSummary{}, db.MapSQLDriverError(op, err)
	}
	return webhook.ActorSummary{
		ID:          row.ID,
		Handle:      row.Handle,
		Kind:        row.Kind,
		DisplayName: row.DisplayName,
	}, nil
}
