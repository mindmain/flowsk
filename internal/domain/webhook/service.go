// File service.go implements the pure domain application service for per-project
// outbound webhook token configuration, subscription CRUD, synchronous test
// delivery, delivery log inspection, and failed delivery retries.
package webhook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// Service defines pure domain operations for managing per-project webhooks.
type Service interface {
	// GetProjectConfig returns (creating lazily if missing) the shared signing
	// token config for projectID inside workspaceID.
	GetProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID) (ProjectConfig, error)

	// RotateProjectToken mints and persists a new shared signing token for projectID.
	RotateProjectToken(ctx context.Context, workspaceID, projectID uuid.UUID) (ProjectConfig, error)

	// ListEventCatalog returns the ordered catalog of supported webhook event descriptors.
	ListEventCatalog(ctx context.Context, workspaceID uuid.UUID) ([]EventDescriptor, error)

	// ListWebhooks returns active webhook subscriptions scoped to workspaceID (or one project).
	ListWebhooks(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]Webhook, error)

	// GetWebhook retrieves one active webhook subscription within workspaceID.
	GetWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID) (Webhook, error)

	// CreateWebhook creates a new webhook subscription and ensures the project token config exists.
	CreateWebhook(ctx context.Context, in CreateWebhookInput) (Webhook, ProjectConfig, error)

	// UpdateWebhook modifies mutable attributes of an existing webhook subscription.
	UpdateWebhook(ctx context.Context, in UpdateWebhookInput) (Webhook, error)

	// DeleteWebhook soft-deletes a webhook subscription.
	DeleteWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID) error

	// TestWebhook synchronously sends a synthetic `webhook.test` POST signed with the
	// project token, records the delivery log entry, and updates webhook health state.
	TestWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID) (Delivery, Webhook, error)

	// ListDeliveries returns recent delivery records for a project ordered newest-first.
	ListDeliveries(ctx context.Context, filter ListDeliveriesFilter) ([]Delivery, error)

	// RetryDelivery resets a failed delivery back to pending and wakes the dispatcher.
	RetryDelivery(ctx context.Context, workspaceID, deliveryID uuid.UUID) (Delivery, error)
}

// ServiceSkeleton implements Service with tenant ownership enforcement, strict
// input validation, defensive cloning, and atomic audit logging.
type ServiceSkeleton struct {
	repo       Repository
	txMgr      tx.Manager
	poster     HTTPPoster
	instanceID uuid.UUID

	mu     sync.RWMutex
	onWake func()
}

// Compile-time check ensuring *ServiceSkeleton satisfies Service.
var _ Service = (*ServiceSkeleton)(nil)

// NewService constructs a webhook ServiceSkeleton with resolved dependencies.
func NewService(repo Repository, txMgr tx.Manager, poster HTTPPoster, instanceID uuid.UUID) *ServiceSkeleton {
	return &ServiceSkeleton{
		repo:       repo,
		txMgr:      txMgr,
		poster:     poster,
		instanceID: instanceID,
	}
}

// SetWakeCallback registers an optional callback invoked after RetryDelivery
// re-queues a failed delivery (for example, `dispatcher.Wake`).
func (s *ServiceSkeleton) SetWakeCallback(fn func()) {
	if s == nil {
		return
	}
	s.mu.Lock()
	s.onWake = fn
	s.mu.Unlock()
}

func (s *ServiceSkeleton) triggerWake() {
	if s == nil {
		return
	}
	s.mu.RLock()
	fn := s.onWake
	s.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// GetProjectConfig returns the shared project signing token config, lazily
// initializing a cryptographically random token on first access.
func (s *ServiceSkeleton) GetProjectConfig(ctx context.Context, workspaceID, projectID uuid.UUID) (ProjectConfig, error) {
	const op = "webhook.Service.GetProjectConfig"
	if err := checkContext(ctx, op); err != nil {
		return ProjectConfig{}, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return ProjectConfig{}, err
	}
	if projectID == uuid.Nil {
		return ProjectConfig{}, errs.Validation(op, "project_id is required", errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be a non-nil UUID",
		})
	}
	if err := s.ensureWriteReady(op); err != nil {
		return ProjectConfig{}, err
	}

	var cfg ProjectConfig
	err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scoped := s.repo.WithScope(scope)
		if _, err := scoped.GetProjectSummary(ctx, workspaceID, projectID); err != nil {
			return err
		}
		tok, err := GenerateSigningToken()
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := scoped.EnsureProjectConfig(ctx, workspaceID, projectID, tok, now); err != nil {
			return err
		}
		loaded, err := scoped.GetProjectConfig(ctx, workspaceID, projectID)
		if err != nil {
			return err
		}
		cfg = loaded
		return nil
	})
	if err != nil {
		return ProjectConfig{}, err
	}
	return cfg.Clone(), nil
}

// RotateProjectToken replaces the project's shared signing token inside an audited
// transaction. Audit payloads intentionally record only rotation metadata without
// duplicating the raw token into audit_logs.
func (s *ServiceSkeleton) RotateProjectToken(ctx context.Context, workspaceID, projectID uuid.UUID) (ProjectConfig, error) {
	const op = "webhook.Service.RotateProjectToken"
	if err := checkContext(ctx, op); err != nil {
		return ProjectConfig{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return ProjectConfig{}, err
	}
	if projectID == uuid.Nil {
		return ProjectConfig{}, errs.Validation(op, "project_id is required", errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be a non-nil UUID",
		})
	}
	if err := s.ensureWriteReady(op); err != nil {
		return ProjectConfig{}, err
	}

	var rotated ProjectConfig
	err = s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scoped := s.repo.WithScope(scope)
		if _, err := scoped.GetProjectSummary(ctx, workspaceID, projectID); err != nil {
			return err
		}
		newTok, err := GenerateSigningToken()
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := scoped.EnsureProjectConfig(ctx, workspaceID, projectID, newTok, now); err != nil {
			return err
		}
		cfg, err := scoped.RotateProjectToken(ctx, workspaceID, projectID, newTok, now)
		if err != nil {
			return err
		}
		auditMeta, err := json.Marshal(map[string]any{
			"projectId": projectID.String(),
			"rotatedAt": now.Format(time.RFC3339Nano),
		})
		if err != nil {
			return errs.Wrap(errs.ErrValidation, op, "encode rotation audit snapshot", err)
		}
		if err := scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  workspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionUpdate,
			ResourceType: "webhook_config",
			ResourceID:   projectID.String(),
			NewValues:    auditMeta,
			OccurredAt:   now,
		}); err != nil {
			return err
		}
		rotated = cfg
		return nil
	})
	if err != nil {
		return ProjectConfig{}, err
	}
	return rotated.Clone(), nil
}

// ListEventCatalog returns the ordered catalog of supported webhook events.
func (s *ServiceSkeleton) ListEventCatalog(ctx context.Context, workspaceID uuid.UUID) ([]EventDescriptor, error) {
	const op = "webhook.Service.ListEventCatalog"
	if err := checkContext(ctx, op); err != nil {
		return nil, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	return EventCatalog(), nil
}

// ListWebhooks lists active webhook subscriptions in workspaceID (optionally restricted to projectID).
func (s *ServiceSkeleton) ListWebhooks(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]Webhook, error) {
	const op = "webhook.Service.ListWebhooks"
	if err := checkContext(ctx, op); err != nil {
		return nil, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	if projectID != nil && *projectID == uuid.Nil {
		return nil, errs.Validation(op, "project_id must be a valid non-nil UUID", errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be non-nil when supplied",
		})
	}
	if err := s.ensureReadReady(op); err != nil {
		return nil, err
	}
	items, err := s.repo.ListWebhooks(ctx, workspaceID, copyUUIDPtr(projectID))
	if err != nil {
		return nil, err
	}
	out := make([]Webhook, len(items))
	for i := range items {
		out[i] = items[i].Clone()
	}
	return out, nil
}

// GetWebhook retrieves one active webhook subscription by UUID.
func (s *ServiceSkeleton) GetWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID) (Webhook, error) {
	const op = "webhook.Service.GetWebhook"
	if err := checkContext(ctx, op); err != nil {
		return Webhook{}, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return Webhook{}, err
	}
	if webhookID == uuid.Nil {
		return Webhook{}, errs.Validation(op, "webhook_id is required", errs.FieldViolation{
			Field:       "webhook_id",
			Description: "webhook_id must be a non-nil UUID",
		})
	}
	if err := s.ensureReadReady(op); err != nil {
		return Webhook{}, err
	}
	w, err := s.repo.GetWebhookByID(ctx, workspaceID, webhookID)
	if err != nil {
		return Webhook{}, err
	}
	return w.Clone(), nil
}

// CreateWebhook validates and creates a new webhook subscription inside an atomic
// audited transaction, lazily initializing the project's signing token if absent.
func (s *ServiceSkeleton) CreateWebhook(ctx context.Context, in CreateWebhookInput) (Webhook, ProjectConfig, error) {
	const op = "webhook.Service.CreateWebhook"
	if err := checkContext(ctx, op); err != nil {
		return Webhook{}, ProjectConfig{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return Webhook{}, ProjectConfig{}, err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Webhook{}, ProjectConfig{}, err
	}
	if in.ProjectID == uuid.Nil {
		return Webhook{}, ProjectConfig{}, errs.Validation(op, "project_id is required", errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be a non-nil UUID",
		})
	}
	name := strings.TrimSpace(in.Name)
	if utf8.RuneCountInString(name) > MaxWebhookNameRunes {
		return Webhook{}, ProjectConfig{}, errs.Validation(op, "webhook name is too long", errs.FieldViolation{
			Field:       "name",
			Description: fmt.Sprintf("name must not exceed %d characters", MaxWebhookNameRunes),
		})
	}
	targetURL, err := ValidateTargetURL(in.TargetURL)
	if err != nil {
		return Webhook{}, ProjectConfig{}, err
	}
	events, err := ValidateEventTypes(in.Events)
	if err != nil {
		return Webhook{}, ProjectConfig{}, err
	}

	var (
		created Webhook
		cfg     ProjectConfig
	)
	err = s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scoped := s.repo.WithScope(scope)
		if _, err := scoped.GetProjectSummary(ctx, in.WorkspaceID, in.ProjectID); err != nil {
			return err
		}
		tok, err := GenerateSigningToken()
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := scoped.EnsureProjectConfig(ctx, in.WorkspaceID, in.ProjectID, tok, now); err != nil {
			return err
		}
		loadedCfg, err := scoped.GetProjectConfig(ctx, in.WorkspaceID, in.ProjectID)
		if err != nil {
			return err
		}
		wh := Webhook{
			ID:                 newUUID(),
			WorkspaceID:        in.WorkspaceID,
			ProjectID:          in.ProjectID,
			Name:               name,
			TargetURL:          targetURL,
			Events:             events,
			Enabled:            in.Enabled,
			LastDeliveryStatus: "idle",
			CreatedAt:          now,
			UpdatedAt:          now,
		}
		persisted, err := scoped.CreateWebhook(ctx, wh.Clone())
		if err != nil {
			return err
		}
		snap, err := marshalJSON(op, persisted)
		if err != nil {
			return err
		}
		if err := scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  in.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionCreate,
			ResourceType: "webhook",
			ResourceID:   persisted.ID.String(),
			NewValues:    snap,
			OccurredAt:   now,
		}); err != nil {
			return err
		}
		created = persisted
		cfg = loadedCfg
		return nil
	})
	if err != nil {
		return Webhook{}, ProjectConfig{}, err
	}
	return created.Clone(), cfg.Clone(), nil
}

// UpdateWebhook updates mutable fields on an active webhook subscription.
func (s *ServiceSkeleton) UpdateWebhook(ctx context.Context, in UpdateWebhookInput) (Webhook, error) {
	const op = "webhook.Service.UpdateWebhook"
	if err := checkContext(ctx, op); err != nil {
		return Webhook{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return Webhook{}, err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Webhook{}, err
	}
	if in.WebhookID == uuid.Nil {
		return Webhook{}, errs.Validation(op, "webhook_id is required", errs.FieldViolation{
			Field:       "webhook_id",
			Description: "webhook_id must be a non-nil UUID",
		})
	}
	var validatedName *string
	if in.Name != nil {
		trimmed := strings.TrimSpace(*in.Name)
		if utf8.RuneCountInString(trimmed) > MaxWebhookNameRunes {
			return Webhook{}, errs.Validation(op, "webhook name is too long", errs.FieldViolation{
				Field:       "name",
				Description: fmt.Sprintf("name must not exceed %d characters", MaxWebhookNameRunes),
			})
		}
		validatedName = &trimmed
	}
	var validatedURL *string
	if in.TargetURL != nil {
		u, err := ValidateTargetURL(*in.TargetURL)
		if err != nil {
			return Webhook{}, err
		}
		validatedURL = &u
	}
	var validatedEvents []string
	if in.ReplaceEvents {
		evts, err := ValidateEventTypes(in.Events)
		if err != nil {
			return Webhook{}, err
		}
		validatedEvents = evts
	}

	var updated Webhook
	err = s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scoped := s.repo.WithScope(scope)
		current, err := scoped.GetWebhookByID(ctx, in.WorkspaceID, in.WebhookID)
		if err != nil {
			return err
		}
		oldSnap, err := marshalJSON(op, current)
		if err != nil {
			return err
		}
		next := current.Clone()
		if validatedName != nil {
			next.Name = *validatedName
		}
		if validatedURL != nil {
			next.TargetURL = *validatedURL
		}
		if in.ReplaceEvents {
			next.Events = validatedEvents
		}
		if in.Enabled != nil {
			next.Enabled = *in.Enabled
		}
		now := time.Now().UTC()
		next.UpdatedAt = now
		persisted, err := scoped.UpdateWebhook(ctx, next.Clone())
		if err != nil {
			return err
		}
		newSnap, err := marshalJSON(op, persisted)
		if err != nil {
			return err
		}
		if err := scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  in.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionUpdate,
			ResourceType: "webhook",
			ResourceID:   persisted.ID.String(),
			OldValues:    oldSnap,
			NewValues:    newSnap,
			OccurredAt:   now,
		}); err != nil {
			return err
		}
		updated = persisted
		return nil
	})
	if err != nil {
		return Webhook{}, err
	}
	return updated.Clone(), nil
}

// DeleteWebhook soft-deletes an active project webhook subscription.
func (s *ServiceSkeleton) DeleteWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID) error {
	const op = "webhook.Service.DeleteWebhook"
	if err := checkContext(ctx, op); err != nil {
		return err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return err
	}
	if webhookID == uuid.Nil {
		return errs.Validation(op, "webhook_id is required", errs.FieldViolation{
			Field:       "webhook_id",
			Description: "webhook_id must be a non-nil UUID",
		})
	}
	return s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scoped := s.repo.WithScope(scope)
		current, err := scoped.GetWebhookByID(ctx, workspaceID, webhookID)
		if err != nil {
			return err
		}
		oldSnap, err := marshalJSON(op, current)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := scoped.SoftDeleteWebhook(ctx, workspaceID, webhookID, now); err != nil {
			return err
		}
		deleted := current.Clone()
		deleted.UpdatedAt = now
		deleted.DeletedAt = &now
		newSnap, err := marshalJSON(op, deleted)
		if err != nil {
			return err
		}
		return scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  workspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionDelete,
			ResourceType: "webhook",
			ResourceID:   webhookID.String(),
			OldValues:    oldSnap,
			NewValues:    newSnap,
			OccurredAt:   now,
		})
	})
}

// TestWebhook sends a synthetic `webhook.test` POST synchronously to the webhook's
// target URL without holding a database write transaction open during network I/O,
// then persists the delivery record and updates the webhook health summary.
func (s *ServiceSkeleton) TestWebhook(ctx context.Context, workspaceID, webhookID uuid.UUID) (Delivery, Webhook, error) {
	const op = "webhook.Service.TestWebhook"
	if err := checkContext(ctx, op); err != nil {
		return Delivery{}, Webhook{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return Delivery{}, Webhook{}, err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Delivery{}, Webhook{}, err
	}
	if s.poster == nil {
		return Delivery{}, Webhook{}, errs.New(errs.ErrPreconditionFailed, op, "webhook HTTP poster is not configured")
	}
	if webhookID == uuid.Nil {
		return Delivery{}, Webhook{}, errs.Validation(op, "webhook_id is required", errs.FieldViolation{
			Field:       "webhook_id",
			Description: "webhook_id must be a non-nil UUID",
		})
	}

	wh, err := s.repo.GetWebhookByID(ctx, workspaceID, webhookID)
	if err != nil {
		return Delivery{}, Webhook{}, err
	}
	proj, err := s.repo.GetProjectSummary(ctx, workspaceID, wh.ProjectID)
	if err != nil {
		return Delivery{}, Webhook{}, err
	}
	cfg, err := s.GetProjectConfig(ctx, workspaceID, wh.ProjectID)
	if err != nil {
		return Delivery{}, Webhook{}, err
	}

	now := time.Now().UTC()
	deliveryID := newUUID()
	actor := &ActorSummary{
		ID:     caller.ActorID.String(),
		Handle: caller.Handle,
		Kind:   string(caller.Kind),
	}
	envelope := EventPayload{
		Event:       string(EventWebhookTest),
		DeliveryID:  deliveryID.String(),
		Timestamp:   now.Format(time.RFC3339Nano),
		WorkspaceID: workspaceID.String(),
		Project:     proj,
		Actor:       actor,
		Data: map[string]any{
			"message":     "Synthetic connectivity test from Flowsk",
			"webhookId":   wh.ID.String(),
			"webhookName": wh.Name,
		},
	}
	if s.instanceID != uuid.Nil {
		envelope.InstanceID = s.instanceID.String()
	}
	body, err := json.Marshal(envelope)
	if err != nil {
		return Delivery{}, Webhook{}, errs.Wrap(errs.ErrValidation, op, "marshal test webhook payload", err)
	}

	headers := BuildHeaders(string(EventWebhookTest), deliveryID.String(), now.Unix(), proj.Key, cfg.SigningToken, body)
	resp, postErr := s.poster.Post(ctx, PostRequest{
		URL:     wh.TargetURL,
		Headers: headers,
		Body:    body,
	})
	finishedAt := time.Now().UTC()
	status := DeliveryStatusFailed
	whStatus := "failed"
	errMsg := ""
	if postErr != nil {
		errMsg = TruncateRunes(postErr.Error(), 512)
	} else if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		status = DeliveryStatusSucceeded
		whStatus = "ok"
	} else {
		errMsg = fmt.Sprintf("listener returned HTTP %d", resp.StatusCode)
	}

	var (
		savedDelivery Delivery
		savedWebhook  Webhook
	)
	err = s.txMgr.WithNoAuditTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scoped := s.repo.WithScope(scope)
		d := Delivery{
			ID:              deliveryID,
			WorkspaceID:     workspaceID,
			ProjectID:       wh.ProjectID,
			WebhookID:       wh.ID,
			EventType:       string(EventWebhookTest),
			ResourceType:    "webhook",
			ResourceID:      wh.ID.String(),
			TargetURL:       wh.TargetURL,
			PayloadJSON:     string(body),
			Status:          status,
			AttemptCount:    1,
			MaxAttempts:     1,
			NextAttemptAt:   now,
			HTTPStatus:      int32(resp.StatusCode),
			ResponseExcerpt: resp.ResponseExcerpt,
			ErrorMessage:    errMsg,
			DurationMS:      resp.DurationMS,
			CreatedAt:       now,
			UpdatedAt:       finishedAt,
			DeliveredAt:     &finishedAt,
		}
		persistedD, iErr := scoped.InsertDelivery(ctx, d)
		if iErr != nil {
			return iErr
		}
		if uErr := scoped.UpdateWebhookDeliveryStatus(ctx, workspaceID, wh.ID, whStatus, int32(resp.StatusCode), &finishedAt, errMsg, finishedAt); uErr != nil {
			return uErr
		}
		reloadedWh, gErr := scoped.GetWebhookByID(ctx, workspaceID, wh.ID)
		if gErr != nil {
			reloadedWh = wh
			reloadedWh.LastDeliveryStatus = whStatus
			reloadedWh.LastHTTPStatus = int32(resp.StatusCode)
			reloadedWh.LastDeliveredAt = &finishedAt
			reloadedWh.LastError = errMsg
			reloadedWh.UpdatedAt = finishedAt
		}
		savedDelivery = persistedD
		savedWebhook = reloadedWh
		return nil
	})
	if err != nil {
		return Delivery{}, Webhook{}, err
	}
	return savedDelivery.Clone(), savedWebhook.Clone(), nil
}

// ListDeliveries returns recent delivery records for a project ordered newest-first.
func (s *ServiceSkeleton) ListDeliveries(ctx context.Context, filter ListDeliveriesFilter) ([]Delivery, error) {
	const op = "webhook.Service.ListDeliveries"
	if err := checkContext(ctx, op); err != nil {
		return nil, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, filter.WorkspaceID); err != nil {
		return nil, err
	}
	if filter.ProjectID == uuid.Nil {
		return nil, errs.Validation(op, "project_id is required", errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be a non-nil UUID",
		})
	}
	if filter.WebhookID != nil && *filter.WebhookID == uuid.Nil {
		return nil, errs.Validation(op, "webhook_id must be non-nil when supplied", errs.FieldViolation{
			Field:       "webhook_id",
			Description: "webhook_id must be a valid UUID",
		})
	}
	if err := s.ensureReadReady(op); err != nil {
		return nil, err
	}
	limit := filter.Limit
	if limit <= 0 {
		limit = DefaultListDeliveriesLimit
	}
	if limit > MaxListDeliveriesLimit {
		limit = MaxListDeliveriesLimit
	}
	items, err := s.repo.ListDeliveries(ctx, ListDeliveriesFilter{
		WorkspaceID: filter.WorkspaceID,
		ProjectID:   filter.ProjectID,
		WebhookID:   copyUUIDPtr(filter.WebhookID),
		Limit:       limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]Delivery, len(items))
	for i := range items {
		out[i] = items[i].Clone()
	}
	return out, nil
}

// RetryDelivery resets a failed delivery back to pending and wakes the dispatcher.
func (s *ServiceSkeleton) RetryDelivery(ctx context.Context, workspaceID, deliveryID uuid.UUID) (Delivery, error) {
	const op = "webhook.Service.RetryDelivery"
	if err := checkContext(ctx, op); err != nil {
		return Delivery{}, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return Delivery{}, err
	}
	if deliveryID == uuid.Nil {
		return Delivery{}, errs.Validation(op, "delivery_id is required", errs.FieldViolation{
			Field:       "delivery_id",
			Description: "delivery_id must be a non-nil UUID",
		})
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Delivery{}, err
	}

	var retried Delivery
	err := s.txMgr.WithNoAuditTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scoped := s.repo.WithScope(scope)
		current, err := scoped.GetDeliveryByID(ctx, workspaceID, deliveryID)
		if err != nil {
			return err
		}
		if current.Status != DeliveryStatusFailed {
			return errs.New(errs.ErrPreconditionFailed, op, "only failed deliveries can be retried")
		}
		updated, err := scoped.ResetDeliveryForRetry(ctx, workspaceID, deliveryID, time.Now().UTC())
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				return errs.New(errs.ErrPreconditionFailed, op, "only failed deliveries can be retried")
			}
			return err
		}
		retried = updated
		return nil
	})
	if err != nil {
		return Delivery{}, err
	}
	s.triggerWake()
	return retried.Clone(), nil
}

func (s *ServiceSkeleton) ensureReadReady(op string) error {
	if s == nil || s.repo == nil {
		return errs.New(errs.ErrPreconditionFailed, op, "webhook repository is not initialized")
	}
	return nil
}

func (s *ServiceSkeleton) ensureWriteReady(op string) error {
	if err := s.ensureReadReady(op); err != nil {
		return err
	}
	if s.txMgr == nil {
		return errs.New(errs.ErrPreconditionFailed, op, "transaction manager is not initialized")
	}
	return nil
}

func checkContext(ctx context.Context, op string) error {
	if ctx == nil {
		return errs.New(errs.ErrUnauthenticated, op, "missing request context")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

func marshalJSON(op string, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, errs.Wrap(errs.ErrValidation, op, "failed to encode audit snapshot", err)
	}
	return b, nil
}

func copyUUIDPtr(id *uuid.UUID) *uuid.UUID {
	if id == nil {
		return nil
	}
	v := *id
	return &v
}

func newUUID() uuid.UUID {
	if id, err := uuid.NewV7(); err == nil {
		return id
	}
	return uuid.New()
}
