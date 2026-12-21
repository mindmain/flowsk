// Package webhookhandler implements the Buf ConnectRPC `WebhookServiceHandler`
// transport adapter for per-project outbound HTTP POST webhook configuration,
// visible project security tokens, event catalog discovery, delivery logs, and
// retries.
package webhookhandler

import (
	"context"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_webhook_pb "github.com/mindmain/flowsk/gen/go/flowsk/webhook/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/webhook/v1/flowsk_webhook_pbconnect"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/webhook"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ServicesDependencies defines the segregated dependency accessor consumed by
// `New` to resolve `webhook.Service` eagerly at startup.
type ServicesDependencies interface {
	// WebhookService returns the resolved outbound webhook domain service.
	WebhookService() webhook.Service
}

// Handler implements `flowsk_webhook_pbconnect.WebhookServiceHandler`.
type Handler struct {
	svc webhook.Service
}

var _ flowsk_webhook_pbconnect.WebhookServiceHandler = (*Handler)(nil)

// New constructs a `WebhookServiceHandler` resolving `ServicesDependencies` immediately.
func New(deps ServicesDependencies) *Handler {
	var svc webhook.Service
	if deps != nil {
		svc = deps.WebhookService()
	}
	return &Handler{svc: svc}
}

func (h *Handler) ensureReady(op string) error {
	if h == nil || h.svc == nil {
		return errs.New(errs.ErrNotImplemented, op, "webhook service is not wired")
	}
	return nil
}

// GetProjectWebhookConfig returns (lazily initializing if absent) the project's shared signing token config.
func (h *Handler) GetProjectWebhookConfig(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.GetProjectWebhookConfigRequest],
) (*connect.Response[flowsk_webhook_pb.GetProjectWebhookConfigResponse], error) {
	const op = "webhookhandler.GetProjectWebhookConfig"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	projID, err := connectrpc.ParseRequiredUUID(op, "project_id", req.Msg.GetProjectId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	cfg, err := h.svc.GetProjectConfig(ctx, wsID, projID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_webhook_pb.GetProjectWebhookConfigResponse{
		Config: cfg.ToProto(),
	}), nil
}

// RotateProjectWebhookToken rotates the project's shared signing token and returns the updated config.
func (h *Handler) RotateProjectWebhookToken(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.RotateProjectWebhookTokenRequest],
) (*connect.Response[flowsk_webhook_pb.RotateProjectWebhookTokenResponse], error) {
	const op = "webhookhandler.RotateProjectWebhookToken"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	projID, err := connectrpc.ParseRequiredUUID(op, "project_id", req.Msg.GetProjectId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	cfg, err := h.svc.RotateProjectToken(ctx, wsID, projID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_webhook_pb.RotateProjectWebhookTokenResponse{
		Config: cfg.ToProto(),
	}), nil
}

// ListWebhookEventCatalog returns the ordered catalog of supported outbound webhook events.
func (h *Handler) ListWebhookEventCatalog(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.ListWebhookEventCatalogRequest],
) (*connect.Response[flowsk_webhook_pb.ListWebhookEventCatalogResponse], error) {
	const op = "webhookhandler.ListWebhookEventCatalog"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	items, err := h.svc.ListEventCatalog(ctx, wsID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	out := make([]*flowsk_webhook_pb.WebhookEventDescriptor, len(items))
	for i := range items {
		out[i] = items[i].ToProto()
	}
	return connect.NewResponse(&flowsk_webhook_pb.ListWebhookEventCatalogResponse{
		Events: out,
	}), nil
}

// ListWebhooks lists active webhook subscriptions scoped to a workspace or one project.
func (h *Handler) ListWebhooks(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.ListWebhooksRequest],
) (*connect.Response[flowsk_webhook_pb.ListWebhooksResponse], error) {
	const op = "webhookhandler.ListWebhooks"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	projID, err := connectrpc.ParseOptionalUUID(op, "project_id", req.Msg.ProjectId)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	items, err := h.svc.ListWebhooks(ctx, wsID, projID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	out := make([]*flowsk_webhook_pb.ProjectWebhook, len(items))
	for i := range items {
		out[i] = items[i].ToProto()
	}
	return connect.NewResponse(&flowsk_webhook_pb.ListWebhooksResponse{
		Webhooks: out,
	}), nil
}

// CreateWebhook validates and persists a new project webhook subscription.
func (h *Handler) CreateWebhook(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.CreateWebhookRequest],
) (*connect.Response[flowsk_webhook_pb.CreateWebhookResponse], error) {
	const op = "webhookhandler.CreateWebhook"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	projID, err := connectrpc.ParseRequiredUUID(op, "project_id", req.Msg.GetProjectId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	wh, cfg, err := h.svc.CreateWebhook(ctx, webhook.CreateWebhookInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Name:        req.Msg.GetName(),
		TargetURL:   req.Msg.GetTargetUrl(),
		Events:      req.Msg.GetEvents(),
		Enabled:     req.Msg.GetEnabled(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_webhook_pb.CreateWebhookResponse{
		Webhook: wh.ToProto(),
		Config:  cfg.ToProto(),
	}), nil
}

// UpdateWebhook applies partial updates to an existing project webhook subscription.
func (h *Handler) UpdateWebhook(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.UpdateWebhookRequest],
) (*connect.Response[flowsk_webhook_pb.UpdateWebhookResponse], error) {
	const op = "webhookhandler.UpdateWebhook"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	whID, err := connectrpc.ParseRequiredUUID(op, "webhook_id", req.Msg.GetWebhookId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	updated, err := h.svc.UpdateWebhook(ctx, webhook.UpdateWebhookInput{
		WorkspaceID:   wsID,
		WebhookID:     whID,
		Name:          req.Msg.Name,
		TargetURL:     req.Msg.TargetUrl,
		Events:        req.Msg.GetEvents(),
		ReplaceEvents: req.Msg.GetReplaceEvents(),
		Enabled:       req.Msg.Enabled,
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_webhook_pb.UpdateWebhookResponse{
		Webhook: updated.ToProto(),
	}), nil
}

// DeleteWebhook soft-deletes an active project webhook subscription.
func (h *Handler) DeleteWebhook(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.DeleteWebhookRequest],
) (*connect.Response[flowsk_webhook_pb.DeleteWebhookResponse], error) {
	const op = "webhookhandler.DeleteWebhook"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	whID, err := connectrpc.ParseRequiredUUID(op, "webhook_id", req.Msg.GetWebhookId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.svc.DeleteWebhook(ctx, wsID, whID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_webhook_pb.DeleteWebhookResponse{
		DeletedWebhookId: whID.String(),
		DeletedAt:        timestamppb.New(time.Now().UTC()),
	}), nil
}

// TestWebhook sends a synthetic `webhook.test` POST immediately and returns the delivery result.
func (h *Handler) TestWebhook(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.TestWebhookRequest],
) (*connect.Response[flowsk_webhook_pb.TestWebhookResponse], error) {
	const op = "webhookhandler.TestWebhook"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	whID, err := connectrpc.ParseRequiredUUID(op, "webhook_id", req.Msg.GetWebhookId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	del, wh, err := h.svc.TestWebhook(ctx, wsID, whID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_webhook_pb.TestWebhookResponse{
		Delivery: del.ToProto(),
		Webhook:  wh.ToProto(),
	}), nil
}

// ListWebhookDeliveries lists recent delivery records for a project (optionally filtered to one webhook).
func (h *Handler) ListWebhookDeliveries(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.ListWebhookDeliveriesRequest],
) (*connect.Response[flowsk_webhook_pb.ListWebhookDeliveriesResponse], error) {
	const op = "webhookhandler.ListWebhookDeliveries"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	projID, err := connectrpc.ParseRequiredUUID(op, "project_id", req.Msg.GetProjectId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	var whID *uuid.UUID
	if req.Msg.WebhookId != nil {
		parsed, pErr := connectrpc.ParseOptionalUUID(op, "webhook_id", req.Msg.WebhookId)
		if pErr != nil {
			return nil, connectrpc.MapDomainError(pErr)
		}
		whID = parsed
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	items, err := h.svc.ListDeliveries(ctx, webhook.ListDeliveriesFilter{
		WorkspaceID: wsID,
		ProjectID:   projID,
		WebhookID:   whID,
		Limit:       req.Msg.GetLimit(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	out := make([]*flowsk_webhook_pb.WebhookDelivery, len(items))
	for i := range items {
		out[i] = items[i].ToProto()
	}
	return connect.NewResponse(&flowsk_webhook_pb.ListWebhookDeliveriesResponse{
		Deliveries: out,
	}), nil
}

// RetryWebhookDelivery resets a failed delivery back to pending status for immediate retry.
func (h *Handler) RetryWebhookDelivery(
	ctx context.Context,
	req *connect.Request[flowsk_webhook_pb.RetryWebhookDeliveryRequest],
) (*connect.Response[flowsk_webhook_pb.RetryWebhookDeliveryResponse], error) {
	const op = "webhookhandler.RetryWebhookDelivery"
	if err := ctx.Err(); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if err := h.ensureReady(op); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req == nil || req.Msg == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "request message is required"))
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	delID, err := connectrpc.ParseRequiredUUID(op, "delivery_id", req.Msg.GetDeliveryId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	retried, err := h.svc.RetryDelivery(ctx, wsID, delID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_webhook_pb.RetryWebhookDeliveryResponse{
		Delivery: retried.ToProto(),
	}), nil
}
