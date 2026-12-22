// File handler.go implements the Buf ConnectRPC TrackerServiceHandler transport
// adapter for workspace external tracker connections, hierarchy discovery,
// project list bindings, and manual or dry-run synchronization.

// Package trackerhandler implements the Buf ConnectRPC `TrackerServiceHandler`
// transport adapter for workspace external issue tracker integrations (ClickUp v2, etc.).
//
// Architectural Boundaries (`ocinsh-connectrpc-go-service`):
//   - Transport handlers perform strict wire validation, preserve `authctx` tenant identity,
//     delegate business logic exclusively to `tracker.Service`, serialize responses via
//     `.ToProto()` (guaranteed zero raw API token leakage), and translate errors through
//     `connectrpc.MapDomainError`.
//   - Dependencies are resolved immediately in `New` via `ServicesDependencies`.
package trackerhandler

import (
	"context"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_question_pb "github.com/mindmain/flowsk/gen/go/flowsk/question/v1"
	flowsk_tracker_pb "github.com/mindmain/flowsk/gen/go/flowsk/tracker/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/tracker/v1/flowsk_tracker_pbconnect"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
)

// ServicesDependencies defines the segregated application service provider contract
// consumed by `New` to extract the external tracker domain service.
type ServicesDependencies interface {
	// TrackerService returns the resolved external tracker domain service.
	TrackerService() tracker.Service
}

// SyncNotificationHook receives completed live sync summaries per workspace so the
// transport/runtime layer can publish real-time SSE workspace refreshes.
type SyncNotificationHook func(workspaceID uuid.UUID, summary tracker.SyncRunSummary)

// Handler implements `flowsk_tracker_pbconnect.TrackerServiceHandler`.
type Handler struct {
	svc           tracker.Service
	onSyncedHooks []SyncNotificationHook
}

var _ flowsk_tracker_pbconnect.TrackerServiceHandler = (*Handler)(nil)

// New resolves `ServicesDependencies` immediately at startup and returns a
// `TrackerServiceHandler`. All non-nil notification hooks fire after live `TriggerSync`
// commits at least one task mutation or drift detection.
func New(svcDeps ServicesDependencies, hooks ...SyncNotificationHook) *Handler {
	var svc tracker.Service
	if svcDeps != nil {
		svc = svcDeps.TrackerService()
	}
	var nonNilHooks []SyncNotificationHook
	for _, fn := range hooks {
		if fn != nil {
			nonNilHooks = append(nonNilHooks, fn)
		}
	}
	return &Handler{
		svc:           svc,
		onSyncedHooks: nonNilHooks,
	}
}

// Service returns the resolved `tracker.Service` bound to this handler.
func (h *Handler) Service() tracker.Service {
	if h == nil {
		return nil
	}
	return h.svc
}

func (h *Handler) ensureReady(op string) error {
	if h == nil || h.svc == nil {
		return errs.New(errs.ErrNotImplemented, op, "tracker service is not wired")
	}
	return nil
}

// GetConnection retrieves the redacted workspace tracker connection for the requested provider.
func (h *Handler) GetConnection(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.GetConnectionRequest],
) (*connect.Response[flowsk_tracker_pb.GetConnectionResponse], error) {
	const op = "trackerhandler.GetConnection"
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
	connID, cErr := connectrpc.ParseOptionalUUID(op, "connection_id", req.Msg.ConnectionId)
	if cErr != nil {
		return nil, connectrpc.MapDomainError(cErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	var (
		summary tracker.ConnectionSummary
		getErr  error
	)
	if connID != nil && *connID != uuid.Nil {
		summary, getErr = h.svc.GetConnectionByID(ctx, wsID, *connID)
	} else {
		summary, getErr = h.svc.GetConnection(ctx, wsID, protoToProvider(req.Msg.GetProvider()))
	}
	if getErr != nil {
		return nil, connectrpc.MapDomainError(getErr)
	}
	return connect.NewResponse(&flowsk_tracker_pb.GetConnectionResponse{
		Connection: summary.ToProto(),
	}), nil
}

// ListConnections lists all active redacted tracker connections configured in a workspace.
func (h *Handler) ListConnections(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.ListConnectionsRequest],
) (*connect.Response[flowsk_tracker_pb.ListConnectionsResponse], error) {
	const op = "trackerhandler.ListConnections"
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
	items, err := h.svc.ListConnections(ctx, wsID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	out := make([]*flowsk_tracker_pb.TrackerConnection, 0, len(items))
	for i := range items {
		item := items[i]
		out = append(out, item.ToProto())
	}
	return connect.NewResponse(&flowsk_tracker_pb.ListConnectionsResponse{
		Connections: out,
	}), nil
}

// UpsertConnection creates or updates workspace tracker settings and write-only API token.
func (h *Handler) UpsertConnection(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.UpsertConnectionRequest],
) (*connect.Response[flowsk_tracker_pb.UpsertConnectionResponse], error) {
	const op = "trackerhandler.UpsertConnection"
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
	connID, cErr := connectrpc.ParseOptionalUUID(op, "connection_id", req.Msg.ConnectionId)
	if cErr != nil {
		return nil, connectrpc.MapDomainError(cErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	saved, err := h.svc.UpsertConnection(ctx, tracker.UpsertConnectionInput{
		WorkspaceID:         wsID,
		ConnectionID:        connID,
		CreateNew:           req.Msg.GetCreateNew(),
		Provider:            protoToProvider(req.Msg.GetProvider()),
		DisplayName:         req.Msg.GetDisplayName(),
		APIToken:            req.Msg.GetApiToken(),
		ClearAPIToken:       req.Msg.GetClearApiToken(),
		APIBaseURL:          req.Msg.GetApiBaseUrl(),
		DefaultTeamID:       req.Msg.GetDefaultTeamId(),
		DefaultTeamName:     req.Msg.GetDefaultTeamName(),
		Enabled:             req.Msg.GetEnabled(),
		PollIntervalSeconds: req.Msg.GetPollIntervalSeconds(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_tracker_pb.UpsertConnectionResponse{
		Connection: saved.ToProto(),
	}), nil
}

// DeleteConnection soft-deletes a workspace tracker connection and cascades removal to its bindings.
func (h *Handler) DeleteConnection(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.DeleteConnectionRequest],
) (*connect.Response[flowsk_tracker_pb.DeleteConnectionResponse], error) {
	const op = "trackerhandler.DeleteConnection"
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
	connID, cErr := connectrpc.ParseOptionalUUID(op, "connection_id", req.Msg.ConnectionId)
	if cErr != nil {
		return nil, connectrpc.MapDomainError(cErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	var (
		deleted bool
		delErr  error
	)
	if connID != nil && *connID != uuid.Nil {
		deleted, delErr = h.svc.DeleteConnectionByID(ctx, wsID, *connID)
	} else {
		deleted, delErr = h.svc.DeleteConnection(ctx, wsID, protoToProvider(req.Msg.GetProvider()))
	}
	if delErr != nil {
		return nil, connectrpc.MapDomainError(delErr)
	}
	return connect.NewResponse(&flowsk_tracker_pb.DeleteConnectionResponse{
		Deleted: deleted,
	}), nil
}

// TestConnection validates stored or ad-hoc candidate credentials against upstream without returning tokens.
func (h *Handler) TestConnection(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.TestConnectionRequest],
) (*connect.Response[flowsk_tracker_pb.TestConnectionResponse], error) {
	const op = "trackerhandler.TestConnection"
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
	connID, cErr := connectrpc.ParseOptionalUUID(op, "connection_id", req.Msg.ConnectionId)
	if cErr != nil {
		return nil, connectrpc.MapDomainError(cErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	res, err := h.svc.TestConnection(ctx, tracker.TestConnectionInput{
		WorkspaceID:  wsID,
		ConnectionID: connID,
		Provider:     protoToProvider(req.Msg.GetProvider()),
		APIToken:    req.Msg.GetApiToken(),
		APIBaseURL:  req.Msg.GetApiBaseUrl(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	teams := make([]*flowsk_tracker_pb.TrackerExternalTeam, 0, len(res.Teams))
	for i := range res.Teams {
		tm := res.Teams[i]
		teams = append(teams, tm.ToProto())
	}
	return connect.NewResponse(&flowsk_tracker_pb.TestConnectionResponse{
		Ok:         res.OK,
		User:       res.User.ToProto(),
		Teams:      teams,
		Connection: res.Connection.ToProto(),
	}), nil
}

// DiscoverHierarchy retrieves teams, spaces, folders, lists, and workflow statuses from upstream.
func (h *Handler) DiscoverHierarchy(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.DiscoverHierarchyRequest],
) (*connect.Response[flowsk_tracker_pb.DiscoverHierarchyResponse], error) {
	const op = "trackerhandler.DiscoverHierarchy"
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
	connID, cErr := connectrpc.ParseOptionalUUID(op, "connection_id", req.Msg.ConnectionId)
	if cErr != nil {
		return nil, connectrpc.MapDomainError(cErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	hierarchy, err := h.svc.DiscoverHierarchy(ctx, tracker.DiscoverHierarchyInput{
		WorkspaceID:  wsID,
		ConnectionID: connID,
		Provider:     protoToProvider(req.Msg.GetProvider()),
		TeamID:      req.Msg.GetTeamId(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_tracker_pb.DiscoverHierarchyResponse{
		Hierarchy: hierarchy.ToProto(),
	}), nil
}

// ListProjectBindings lists configured project-to-external-list bindings in a workspace.
func (h *Handler) ListProjectBindings(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.ListProjectBindingsRequest],
) (*connect.Response[flowsk_tracker_pb.ListProjectBindingsResponse], error) {
	const op = "trackerhandler.ListProjectBindings"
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
	projID, pErr := connectrpc.ParseOptionalUUID(op, "project_id", req.Msg.ProjectId)
	if pErr != nil {
		return nil, connectrpc.MapDomainError(pErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	bindings, err := h.svc.ListProjectBindings(ctx, wsID, projID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	out := make([]*flowsk_tracker_pb.TrackerProjectBinding, 0, len(bindings))
	for i := range bindings {
		b := bindings[i]
		out = append(out, b.ToProto())
	}
	return connect.NewResponse(&flowsk_tracker_pb.ListProjectBindingsResponse{
		Bindings: out,
	}), nil
}

// UpsertProjectBinding creates or updates a Flowsk project to external list binding.
func (h *Handler) UpsertProjectBinding(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.UpsertProjectBindingRequest],
) (*connect.Response[flowsk_tracker_pb.UpsertProjectBindingResponse], error) {
	const op = "trackerhandler.UpsertProjectBinding"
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
	bindingID, bErr := connectrpc.ParseOptionalUUID(op, "binding_id", req.Msg.BindingId)
	if bErr != nil {
		return nil, connectrpc.MapDomainError(bErr)
	}
	connID, cErr := connectrpc.ParseOptionalUUID(op, "connection_id", req.Msg.ConnectionId)
	if cErr != nil {
		return nil, connectrpc.MapDomainError(cErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	saved, err := h.svc.UpsertProjectBinding(ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:         wsID,
		BindingID:           bindingID,
		ConnectionID:        connID,
		ProjectID:           projID,
		Provider:            protoToProvider(req.Msg.GetProvider()),
		ScopeKind:           protoToBindingScope(req.Msg.GetScopeKind()),
		ExternalTeamID:      req.Msg.GetExternalTeamId(),
		ExternalSpaceID:     req.Msg.GetExternalSpaceId(),
		ExternalSpaceName:   req.Msg.GetExternalSpaceName(),
		ExternalFolderID:    req.Msg.GetExternalFolderId(),
		ExternalFolderName:  req.Msg.GetExternalFolderName(),
		ExternalListID:      req.Msg.GetExternalListId(),
		ExternalListName:    req.Msg.GetExternalListName(),
		SyncDirection:       protoToSyncDirection(req.Msg.GetSyncDirection()),
		OnlyAssignedToMe:    req.Msg.GetOnlyAssignedToMe(),
		IncludeClosed:       req.Msg.GetIncludeClosed(),
		AutoArchiveUpstream: req.Msg.AutoArchiveUpstream,
		StatusMapping:       statusMappingFromProto(req.Msg.GetStatusMapping()),
		Enabled:             req.Msg.GetEnabled(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_tracker_pb.UpsertProjectBindingResponse{
		Binding: saved.ToProto(),
	}), nil
}

// DeleteProjectBinding soft-deletes a project binding within workspace_id.
func (h *Handler) DeleteProjectBinding(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.DeleteProjectBindingRequest],
) (*connect.Response[flowsk_tracker_pb.DeleteProjectBindingResponse], error) {
	const op = "trackerhandler.DeleteProjectBinding"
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
	bindingID, err := connectrpc.ParseRequiredUUID(op, "binding_id", req.Msg.GetBindingId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	deleted, err := h.svc.DeleteProjectBinding(ctx, wsID, bindingID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_tracker_pb.DeleteProjectBindingResponse{
		Deleted: deleted,
	}), nil
}

// TriggerSync runs immediate manual or dry-run synchronization across matching enabled bindings.
func (h *Handler) TriggerSync(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.TriggerSyncRequest],
) (*connect.Response[flowsk_tracker_pb.TriggerSyncResponse], error) {
	const op = "trackerhandler.TriggerSync"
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
	projID, pErr := connectrpc.ParseOptionalUUID(op, "project_id", req.Msg.ProjectId)
	if pErr != nil {
		return nil, connectrpc.MapDomainError(pErr)
	}
	bindingID, bErr := connectrpc.ParseOptionalUUID(op, "binding_id", req.Msg.BindingId)
	if bErr != nil {
		return nil, connectrpc.MapDomainError(bErr)
	}
	connID, cErr := connectrpc.ParseOptionalUUID(op, "connection_id", req.Msg.ConnectionId)
	if cErr != nil {
		return nil, connectrpc.MapDomainError(cErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	res, err := h.svc.TriggerSync(ctx, tracker.TriggerSyncInput{
		WorkspaceID:  wsID,
		Provider:     protoToProvider(req.Msg.GetProvider()),
		ProjectID:    projID,
		BindingID:    bindingID,
		ConnectionID: connID,
		DryRun:       req.Msg.GetDryRun(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if !res.Summary.DryRun && (res.Summary.Created > 0 || res.Summary.Updated > 0 || res.Summary.Pushed > 0 || res.Summary.Drifted > 0 || res.Summary.Archived > 0 || res.Summary.QuestionRepliesSynced > 0) {
		for _, hook := range h.onSyncedHooks {
			if hook != nil {
				hook(wsID, res.Summary)
			}
		}
	}

	perBinding := make([]*flowsk_tracker_pb.TrackerSyncRunSummary, 0, len(res.Bindings))
	for i := range res.Bindings {
		b := res.Bindings[i]
		perBinding = append(perBinding, b.ToProto())
	}
	sum := res.Summary
	return connect.NewResponse(&flowsk_tracker_pb.TriggerSyncResponse{
		Summary:  sum.ToProto(),
		Bindings: perBinding,
	}), nil
}

// PublishQuestionComment posts a neutral comment to the linked ClickUp task and links it to the Question.
func (h *Handler) PublishQuestionComment(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.PublishQuestionCommentRequest],
) (*connect.Response[flowsk_tracker_pb.PublishQuestionCommentResponse], error) {
	const op = "trackerhandler.PublishQuestionComment"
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
	qID, err := connectrpc.ParseRequiredUUID(op, "question_id", req.Msg.GetQuestionId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	connID, cErr := connectrpc.ParseOptionalUUID(op, "connection_id", req.Msg.ConnectionId)
	if cErr != nil {
		return nil, connectrpc.MapDomainError(cErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	res, err := h.svc.PublishQuestionComment(ctx, tracker.PublishQuestionCommentInput{
		WorkspaceID:    wsID,
		QuestionID:     qID,
		ConnectionID:   connID,
		ExternalTaskID: req.Msg.GetExternalTaskId(),
		CommentBody:    req.Msg.GetCommentBody(),
		NotifyAll:      req.Msg.GetNotifyAll(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	for _, hook := range h.onSyncedHooks {
		if hook != nil {
			hook(wsID, tracker.SyncRunSummary{ProjectID: res.Question.ProjectID})
		}
	}
	return connect.NewResponse(&flowsk_tracker_pb.PublishQuestionCommentResponse{
		Question:           res.Question.ToProto(),
		ExternalCommentId:  res.ExternalCommentID,
		ExternalTaskId:     res.ExternalTaskID,
		ExternalCommentUrl: res.ExternalCommentURL,
	}), nil
}

// SyncQuestionReplies pulls threaded replies for submitted externally-linked questions.
func (h *Handler) SyncQuestionReplies(
	ctx context.Context,
	req *connect.Request[flowsk_tracker_pb.SyncQuestionRepliesRequest],
) (*connect.Response[flowsk_tracker_pb.SyncQuestionRepliesResponse], error) {
	const op = "trackerhandler.SyncQuestionReplies"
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
	projID, pErr := connectrpc.ParseOptionalUUID(op, "project_id", req.Msg.ProjectId)
	if pErr != nil {
		return nil, connectrpc.MapDomainError(pErr)
	}
	qID, qErr := connectrpc.ParseOptionalUUID(op, "question_id", req.Msg.QuestionId)
	if qErr != nil {
		return nil, connectrpc.MapDomainError(qErr)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, wsID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	res, err := h.svc.SyncQuestionReplies(ctx, tracker.SyncQuestionRepliesInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		QuestionID:  qID,
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if res.UpdatedCount > 0 || res.NewRepliesCount > 0 {
		sum := tracker.SyncRunSummary{QuestionRepliesSynced: res.NewRepliesCount}
		if projID != nil {
			sum.ProjectID = *projID
		}
		for _, hook := range h.onSyncedHooks {
			if hook != nil {
				hook(wsID, sum)
			}
		}
	}
	outQs := make([]*flowsk_question_pb.Question, 0, len(res.Questions))
	for i := range res.Questions {
		q := res.Questions[i]
		outQs = append(outQs, q.ToProto())
	}
	return connect.NewResponse(&flowsk_tracker_pb.SyncQuestionRepliesResponse{
		CheckedCount:    res.CheckedCount,
		UpdatedCount:    res.UpdatedCount,
		NewRepliesCount: res.NewRepliesCount,
		Questions:       outQs,
	}), nil
}

func protoToProvider(p flowsk_tracker_pb.TrackerProvider) tracker.ProviderKind {
	switch p {
	case flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP:
		return tracker.ProviderClickUp
	default:
		return ""
	}
}

func protoToSyncDirection(d flowsk_tracker_pb.TrackerSyncDirection) tracker.SyncDirection {
	switch d {
	case flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_PULL_ONLY:
		return tracker.SyncDirectionPullOnly
	case flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS:
		return tracker.SyncDirectionTwoWayStatus
	default:
		return ""
	}
}

func protoToBindingScope(s flowsk_tracker_pb.TrackerBindingScope) tracker.BindingScope {
	switch s {
	case flowsk_tracker_pb.TrackerBindingScope_TRACKER_BINDING_SCOPE_FOLDER:
		return tracker.BindingScopeFolder
	case flowsk_tracker_pb.TrackerBindingScope_TRACKER_BINDING_SCOPE_LIST:
		return tracker.BindingScopeList
	default:
		return ""
	}
}

func statusMappingFromProto(pb *flowsk_tracker_pb.TrackerStatusMapping) tracker.StatusMapping {
	if pb == nil {
		return tracker.StatusMapping{}
	}
	return tracker.StatusMapping{
		PullMap: pb.GetPullMap(),
		PushMap: pb.GetPushMap(),
	}.Clone()
}
