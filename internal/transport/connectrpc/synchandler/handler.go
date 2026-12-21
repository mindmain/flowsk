// Package synchandler implements the Buf ConnectRPC `SyncServiceHandler`
// transport adapter for peer instance identity inspection, cross-dialect
// SHA-256 drift fingerprinting, snapshot export, and atomic full-mirror import.
//
// Architectural Boundaries:
//   - Thin Protocol Translation Only: Validates wire requests, rejects host
//     filesystem paths, converts inbound Protobuf snapshots to domain structs,
//     delegates execution to `sync.Service`, serializes responses strictly via
//     `ToProto()`, and maps domain errors through `connectrpc.MapDomainError`.
//   - Instance-Scoped Auth: Transport-edge bearer token / identity interceptors
//     authenticate callers prior to handler invocation; caller `authctx.Identity`
//     is preserved on `ctx` when present for local audit attribution.
package synchandler

import (
	"context"
	"fmt"
	"strings"
	"time"

	"connectrpc.com/connect"
	flowsk_sync_pb "github.com/mindmain/flowsk/gen/go/flowsk/sync/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/sync/v1/flowsk_sync_pbconnect"
	"github.com/mindmain/flowsk/internal/domain/errs"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const maxWorkspaceSlugLen = 64

// Handler implements `flowsk_sync_pbconnect.SyncServiceHandler` over a resolved
// `tx.Manager` and `domainsync.Service`.
type Handler struct {
	txMgr tx.Manager
	svc   domainsync.Service
}

// Compile-time assertion ensuring *Handler satisfies SyncServiceHandler.
var _ flowsk_sync_pbconnect.SyncServiceHandler = (*Handler)(nil)

// New constructs an immutable `SyncService` ConnectRPC handler bound to txMgr and svc.
func New(txMgr tx.Manager, svc domainsync.Service) *Handler {
	return &Handler{
		txMgr: txMgr,
		svc:   svc,
	}
}

// Service returns the resolved `sync.Service` bound to this handler.
func (h *Handler) Service() domainsync.Service {
	if h == nil {
		return nil
	}
	return h.svc
}

// TxManager returns the resolved `tx.Manager` bound to this handler.
func (h *Handler) TxManager() tx.Manager {
	if h == nil {
		return nil
	}
	return h.txMgr
}

// GetInstanceInfo returns permanent instance identity, peer sync provenance,
// and entity counts for the instance or optional workspace_slug scope.
func (h *Handler) GetInstanceInfo(
	ctx context.Context,
	req *connect.Request[flowsk_sync_pb.GetInstanceInfoRequest],
) (*connect.Response[flowsk_sync_pb.GetInstanceInfoResponse], error) {
	const op = "synchandler.GetInstanceInfo"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	slug, err := validateWorkspaceSlug(op, req.Msg.GetWorkspaceSlug())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	info, err := h.svc.GetInstanceInfo(ctx, slug)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(info.ToProto()), nil
}

// GetSyncFingerprint computes the deterministic cross-dialect SHA-256 digest
// and entity counts for the instance or optional workspace_slug scope.
func (h *Handler) GetSyncFingerprint(
	ctx context.Context,
	req *connect.Request[flowsk_sync_pb.GetSyncFingerprintRequest],
) (*connect.Response[flowsk_sync_pb.GetSyncFingerprintResponse], error) {
	const op = "synchandler.GetSyncFingerprint"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	slug, err := validateWorkspaceSlug(op, req.Msg.GetWorkspaceSlug())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	fp, err := h.svc.GetSyncFingerprint(ctx, slug)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(fp.ToProto()), nil
}

// ExportSnapshot exports a canonical full-instance or single-workspace snapshot.
func (h *Handler) ExportSnapshot(
	ctx context.Context,
	req *connect.Request[flowsk_sync_pb.ExportSnapshotRequest],
) (*connect.Response[flowsk_sync_pb.ExportSnapshotResponse], error) {
	const op = "synchandler.ExportSnapshot"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	slug, err := validateWorkspaceSlug(op, req.Msg.GetWorkspaceSlug())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	snap, err := h.svc.ExportSnapshot(ctx, slug)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(&flowsk_sync_pb.ExportSnapshotResponse{
		Snapshot: snap.ToProto(),
	}), nil
}

// ImportSnapshot validates an inbound peer snapshot and executes an atomic
// full-mirror import (or dry-run simulation) onto the target instance.
func (h *Handler) ImportSnapshot(
	ctx context.Context,
	req *connect.Request[flowsk_sync_pb.ImportSnapshotRequest],
) (*connect.Response[flowsk_sync_pb.ImportSnapshotResponse], error) {
	const op = "synchandler.ImportSnapshot"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	slug, err := validateWorkspaceSlug(op, req.Msg.GetWorkspaceSlug())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if req.Msg.GetSnapshot() == nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "snapshot is required", errs.FieldViolation{
			Field:       "snapshot",
			Description: "snapshot payload must not be nil",
		}))
	}

	source, err := protoToDomainSnapshot(op, req.Msg.GetSnapshot())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	res, err := h.svc.ImportSnapshot(ctx, source, domainsync.ImportOptions{
		WorkspaceSlug: slug,
		DryRun:        req.Msg.GetDryRun(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	return connect.NewResponse(res.ToProto()), nil
}

func checkRequestReady(ctx context.Context, op string, h *Handler, missingMsg bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if missingMsg {
		return errs.Validation(op, "request message is required")
	}
	if h == nil || h.svc == nil {
		return errs.New(errs.ErrPreconditionFailed, op, "sync service is not initialized")
	}
	return nil
}

func validateWorkspaceSlug(op, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if err := connectrpc.RejectHostFilesystemPath(op, "workspace_slug", trimmed); err != nil {
		return "", err
	}
	if len(trimmed) > maxWorkspaceSlugLen || strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") {
		return "", errs.Validation(op, "invalid workspace_slug", errs.FieldViolation{
			Field:       "workspace_slug",
			Description: "workspace_slug must be a valid slug up to 64 characters",
		})
	}
	return trimmed, nil
}

func protoToDomainSnapshot(op string, pb *flowsk_sync_pb.InstanceSnapshot) (domainsync.InstanceSnapshot, error) {
	instanceID, err := connectrpc.ParseRequiredUUID(op, "snapshot.instance_id", pb.GetInstanceId())
	if err != nil {
		return domainsync.InstanceSnapshot{}, err
	}
	slug, err := validateWorkspaceSlug(op, pb.GetWorkspaceSlug())
	if err != nil {
		return domainsync.InstanceSnapshot{}, err
	}

	out := domainsync.InstanceSnapshot{
		InstanceID:        instanceID,
		WorkspaceSlug:     slug,
		FingerprintSHA256: strings.TrimSpace(pb.GetFingerprintSha256()),
		ExportedAt:        protoToTime(pb.GetExportedAt()),
		Workspaces:        make([]domainsync.WorkspaceRow, 0, len(pb.GetWorkspaces())),
		Actors:            make([]domainsync.ActorRow, 0, len(pb.GetActors())),
		Projects:          make([]domainsync.ProjectRow, 0, len(pb.GetProjects())),
		ProjectBindings:   make([]domainsync.ProjectBindingRow, 0, len(pb.GetProjectBindings())),
		WorkflowStates:    make([]domainsync.WorkflowStateRow, 0, len(pb.GetWorkflowStates())),
		Labels:            make([]domainsync.LabelRow, 0, len(pb.GetLabels())),
		Objectives:        make([]domainsync.ObjectiveRow, 0, len(pb.GetObjectives())),
		Tasks:             make([]domainsync.TaskRow, 0, len(pb.GetTasks())),
		TaskLabels:        make([]domainsync.TaskLabelRow, 0, len(pb.GetTaskLabels())),
		TaskRelations:     make([]domainsync.TaskRelationRow, 0, len(pb.GetTaskRelations())),
		TaskComments:      make([]domainsync.TaskCommentRow, 0, len(pb.GetTaskComments())),
		Questions:         make([]domainsync.QuestionRow, 0, len(pb.GetQuestions())),
		QuestionTasks:     make([]domainsync.QuestionTaskRow, 0, len(pb.GetQuestionTasks())),
		ProjectDocs:       make([]domainsync.DocRecord, 0, len(pb.GetProjectDocs())),
		TaskDocs:          make([]domainsync.DocRecord, 0, len(pb.GetTaskDocs())),
	}

	for i, w := range pb.GetWorkspaces() {
		if w == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "workspaces", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("workspaces[%d].id", i), w.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Workspaces = append(out.Workspaces, domainsync.WorkspaceRow{
			ID:          id,
			Slug:        w.GetSlug(),
			Name:        w.GetName(),
			Description: w.GetDescription(),
			CreatedAt:   protoToTime(w.GetCreatedAt()),
			UpdatedAt:   protoToTime(w.GetUpdatedAt()),
			DeletedAt:   protoToTimePtr(w.GetDeletedAt()),
		})
	}

	for i, a := range pb.GetActors() {
		if a == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "actors", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("actors[%d].id", i), a.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("actors[%d].workspace_id", i), a.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Actors = append(out.Actors, domainsync.ActorRow{
			ID:               id,
			WorkspaceID:      wsID,
			Handle:           a.GetHandle(),
			DisplayName:      a.GetDisplayName(),
			Kind:             a.GetKind(),
			HarnessHint:      a.GetHarnessHint(),
			CapabilitiesJSON: a.GetCapabilitiesJson(),
			CreatedAt:        protoToTime(a.GetCreatedAt()),
			UpdatedAt:        protoToTime(a.GetUpdatedAt()),
			DeletedAt:        protoToTimePtr(a.GetDeletedAt()),
		})
	}

	for i, p := range pb.GetProjects() {
		if p == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "projects", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("projects[%d].id", i), p.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("projects[%d].workspace_id", i), p.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		createdBy, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("projects[%d].created_by_actor_id", i), p.CreatedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Projects = append(out.Projects, domainsync.ProjectRow{
			ID:               id,
			WorkspaceID:      wsID,
			KeyPrefix:        p.GetKeyPrefix(),
			Slug:             p.GetSlug(),
			Name:             p.GetName(),
			Description:      p.GetDescription(),
			Status:           p.GetStatus(),
			IssueCounter:     p.GetIssueCounter(),
			CreatedByActorID: createdBy,
			HasMarkdownDoc:   p.GetHasMarkdownDoc(),
			CreatedAt:        protoToTime(p.GetCreatedAt()),
			UpdatedAt:        protoToTime(p.GetUpdatedAt()),
			DeletedAt:        protoToTimePtr(p.GetDeletedAt()),
		})
	}

	for i, b := range pb.GetProjectBindings() {
		if b == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "project_bindings", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("project_bindings[%d].id", i), b.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("project_bindings[%d].workspace_id", i), b.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		parentID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("project_bindings[%d].parent_project_id", i), b.GetParentProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		childID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("project_bindings[%d].child_project_id", i), b.GetChildProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		createdBy, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("project_bindings[%d].created_by_actor_id", i), b.CreatedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.ProjectBindings = append(out.ProjectBindings, domainsync.ProjectBindingRow{
			ID:               id,
			WorkspaceID:      wsID,
			ParentProjectID:  parentID,
			ChildProjectID:   childID,
			ScopeSubpath:     b.GetScopeSubpath(),
			CreatedByActorID: createdBy,
			CreatedAt:        protoToTime(b.GetCreatedAt()),
			UpdatedAt:        protoToTime(b.GetUpdatedAt()),
		})
	}

	for i, ws := range pb.GetWorkflowStates() {
		if ws == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "workflow_states", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("workflow_states[%d].id", i), ws.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("workflow_states[%d].workspace_id", i), ws.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("workflow_states[%d].project_id", i), ws.GetProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.WorkflowStates = append(out.WorkflowStates, domainsync.WorkflowStateRow{
			ID:          id,
			WorkspaceID: wsID,
			ProjectID:   projID,
			Name:        ws.GetName(),
			Category:    ws.GetCategory(),
			Position:    ws.GetPosition(),
			Color:       ws.GetColor(),
			IsDefault:   ws.GetIsDefault(),
			CreatedAt:   protoToTime(ws.GetCreatedAt()),
			UpdatedAt:   protoToTime(ws.GetUpdatedAt()),
			DeletedAt:   protoToTimePtr(ws.GetDeletedAt()),
		})
	}

	for i, l := range pb.GetLabels() {
		if l == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "labels", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("labels[%d].id", i), l.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("labels[%d].workspace_id", i), l.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("labels[%d].project_id", i), l.ProjectId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Labels = append(out.Labels, domainsync.LabelRow{
			ID:          id,
			WorkspaceID: wsID,
			ProjectID:   projID,
			Name:        l.GetName(),
			Color:       l.GetColor(),
			Description: l.GetDescription(),
			CreatedAt:   protoToTime(l.GetCreatedAt()),
			UpdatedAt:   protoToTime(l.GetUpdatedAt()),
			DeletedAt:   protoToTimePtr(l.GetDeletedAt()),
		})
	}

	for i, o := range pb.GetObjectives() {
		if o == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "objectives", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("objectives[%d].id", i), o.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("objectives[%d].workspace_id", i), o.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("objectives[%d].project_id", i), o.GetProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		parentID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("objectives[%d].parent_objective_id", i), o.ParentObjectiveId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		createdBy, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("objectives[%d].created_by_actor_id", i), o.CreatedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Objectives = append(out.Objectives, domainsync.ObjectiveRow{
			ID:                id,
			WorkspaceID:       wsID,
			ProjectID:         projID,
			ParentObjectiveID: parentID,
			Title:             o.GetTitle(),
			Description:       o.GetDescription(),
			Kind:              o.GetKind(),
			Status:            o.GetStatus(),
			StartsAt:          protoToTimePtr(o.GetStartsAt()),
			TargetDate:        protoToTimePtr(o.GetTargetDate()),
			GitBranch:         o.GetGitBranch(),
			CreatedByActorID:  createdBy,
			CreatedAt:         protoToTime(o.GetCreatedAt()),
			UpdatedAt:         protoToTime(o.GetUpdatedAt()),
			DeletedAt:         protoToTimePtr(o.GetDeletedAt()),
		})
	}

	for i, t := range pb.GetTasks() {
		if t == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "tasks", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("tasks[%d].id", i), t.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("tasks[%d].workspace_id", i), t.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("tasks[%d].project_id", i), t.GetProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		objID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("tasks[%d].objective_id", i), t.ObjectiveId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		parentID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("tasks[%d].parent_task_id", i), t.ParentTaskId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		stateID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("tasks[%d].state_id", i), t.GetStateId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		repID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("tasks[%d].reporter_actor_id", i), t.ReporterActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		assID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("tasks[%d].assignee_actor_id", i), t.AssigneeActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		claimedID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("tasks[%d].claimed_by_actor_id", i), t.ClaimedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Tasks = append(out.Tasks, domainsync.TaskRow{
			ID:                 id,
			WorkspaceID:        wsID,
			ProjectID:          projID,
			ObjectiveID:        objID,
			ParentTaskID:       parentID,
			StateID:            stateID,
			SequenceNumber:     t.GetSequenceNumber(),
			Identifier:         t.GetIdentifier(),
			Kind:               t.GetKind(),
			Priority:           t.GetPriority(),
			Title:              t.GetTitle(),
			Description:        t.GetDescription(),
			AcceptanceCriteria: t.GetAcceptanceCriteria(),
			EstimatePoints:     cloneInt32Ptr(t.EstimatePoints),
			ReporterActorID:    repID,
			AssigneeActorID:    assID,
			ClaimedByActorID:   claimedID,
			ClaimToken:         cloneStringPtr(t.ClaimToken),
			ClaimExpiresAt:     protoToTimePtr(t.GetClaimExpiresAt()),
			CompletedAt:        protoToTimePtr(t.GetCompletedAt()),
			HasMarkdownDoc:     t.GetHasMarkdownDoc(),
			ExternalID:              cloneStringPtr(t.ExternalId),
			LastSignalAt:            protoToTimePtr(t.GetLastSignalAt()),
			ExternalProvider:        cloneStringPtr(t.ExternalProvider),
			ExternalURL:             cloneStringPtr(t.ExternalUrl),
			ExternalStatus:          cloneStringPtr(t.ExternalStatus),
			ExternalUpdatedAt:       protoToTimePtr(t.GetExternalUpdatedAt()),
			LastSyncedAt:            protoToTimePtr(t.GetLastSyncedAt()),
			ExternalContentHash:     cloneStringPtr(t.ExternalContentHash),
			ExternalUpstreamDrifted: t.GetExternalUpstreamDrifted(),
			GitBranch:               t.GetGitBranch(),
			CreatedAt:               protoToTime(t.GetCreatedAt()),
			UpdatedAt:          protoToTime(t.GetUpdatedAt()),
			DeletedAt:          protoToTimePtr(t.GetDeletedAt()),
		})
	}

	for i, tl := range pb.GetTaskLabels() {
		if tl == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "task_labels", i)
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_labels[%d].workspace_id", i), tl.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		taskID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_labels[%d].task_id", i), tl.GetTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		labelID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_labels[%d].label_id", i), tl.GetLabelId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.TaskLabels = append(out.TaskLabels, domainsync.TaskLabelRow{
			WorkspaceID: wsID,
			TaskID:      taskID,
			LabelID:     labelID,
			CreatedAt:   protoToTime(tl.GetCreatedAt()),
		})
	}

	for i, tr := range pb.GetTaskRelations() {
		if tr == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "task_relations", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_relations[%d].id", i), tr.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_relations[%d].workspace_id", i), tr.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		srcID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_relations[%d].source_task_id", i), tr.GetSourceTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		tgtID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_relations[%d].target_task_id", i), tr.GetTargetTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		createdBy, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("task_relations[%d].created_by_actor_id", i), tr.CreatedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.TaskRelations = append(out.TaskRelations, domainsync.TaskRelationRow{
			ID:               id,
			WorkspaceID:      wsID,
			SourceTaskID:     srcID,
			TargetTaskID:     tgtID,
			RelationType:     tr.GetRelationType(),
			CreatedByActorID: createdBy,
			CreatedAt:        protoToTime(tr.GetCreatedAt()),
		})
	}

	for i, tc := range pb.GetTaskComments() {
		if tc == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "task_comments", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_comments[%d].id", i), tc.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_comments[%d].workspace_id", i), tc.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		taskID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_comments[%d].task_id", i), tc.GetTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		authorID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("task_comments[%d].author_actor_id", i), tc.GetAuthorActorId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.TaskComments = append(out.TaskComments, domainsync.TaskCommentRow{
			ID:            id,
			WorkspaceID:   wsID,
			TaskID:        taskID,
			AuthorActorID: authorID,
			Kind:          tc.GetKind(),
			Body:          tc.GetBody(),
			MetadataJSON:  tc.GetMetadataJson(),
			CreatedAt:     protoToTime(tc.GetCreatedAt()),
			UpdatedAt:     protoToTime(tc.GetUpdatedAt()),
			DeletedAt:     protoToTimePtr(tc.GetDeletedAt()),
		})
	}

	for i, q := range pb.GetQuestions() {
		if q == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "questions", i)
		}
		id, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("questions[%d].id", i), q.GetId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("questions[%d].workspace_id", i), q.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		projID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("questions[%d].project_id", i), q.GetProjectId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		objID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("questions[%d].objective_id", i), q.ObjectiveId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		taskID, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("questions[%d].task_id", i), q.TaskId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		askedBy, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("questions[%d].asked_by_actor_id", i), q.AskedByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		answeredBy, pErr := connectrpc.ParseOptionalUUID(op, fmt.Sprintf("questions[%d].answered_by_actor_id", i), q.AnsweredByActorId)
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.Questions = append(out.Questions, domainsync.QuestionRow{
			ID:                id,
			WorkspaceID:       wsID,
			ProjectID:         projID,
			ObjectiveID:       objID,
			TaskID:            taskID,
			SequenceNumber:    q.GetSequenceNumber(),
			Identifier:        q.GetIdentifier(),
			Title:             q.GetTitle(),
			Context:           q.GetContext(),
			Status:            q.GetStatus(),
			PriorityRank:      q.GetPriorityRank(),
			Answer:                q.GetAnswer(),
			AnswerMode:            q.GetAnswerMode(),
			OptionsJSON:           q.GetOptionsJson(),
			AllowCustomAnswer:     q.GetAllowCustomAnswer(),
			SelectedOptionIDsJSON: q.GetSelectedOptionIdsJson(),
			AskedByActorID:        askedBy,
			AnsweredByActorID:     answeredBy,
			AnsweredAt:            protoToTimePtr(q.GetAnsweredAt()),
			GitBranch:             q.GetGitBranch(),
			CreatedAt:             protoToTime(q.GetCreatedAt()),
			UpdatedAt:             protoToTime(q.GetUpdatedAt()),
			DeletedAt:             protoToTimePtr(q.GetDeletedAt()),
		})
	}

	for i, qt := range pb.GetQuestionTasks() {
		if qt == nil {
			return domainsync.InstanceSnapshot{}, nilElementErr(op, "question_tasks", i)
		}
		wsID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("question_tasks[%d].workspace_id", i), qt.GetWorkspaceId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		qID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("question_tasks[%d].question_id", i), qt.GetQuestionId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		tID, pErr := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("question_tasks[%d].task_id", i), qt.GetTaskId())
		if pErr != nil {
			return domainsync.InstanceSnapshot{}, pErr
		}
		out.QuestionTasks = append(out.QuestionTasks, domainsync.QuestionTaskRow{
			WorkspaceID: wsID,
			QuestionID:  qID,
			TaskID:      tID,
			CreatedAt:   protoToTime(qt.GetCreatedAt()),
		})
	}

	for i, d := range pb.GetProjectDocs() {
		doc, dErr := protoToDocRecord(op, "project_docs", domainsync.DocKindProject, i, d)
		if dErr != nil {
			return domainsync.InstanceSnapshot{}, dErr
		}
		out.ProjectDocs = append(out.ProjectDocs, doc)
	}
	for i, d := range pb.GetTaskDocs() {
		doc, dErr := protoToDocRecord(op, "task_docs", domainsync.DocKindTask, i, d)
		if dErr != nil {
			return domainsync.InstanceSnapshot{}, dErr
		}
		out.TaskDocs = append(out.TaskDocs, doc)
	}

	return out, nil
}

func protoToDocRecord(
	op, field string,
	kind domainsync.DocKind,
	idx int,
	pb *flowsk_sync_pb.MarkdownDocRecord,
) (domainsync.DocRecord, error) {
	if pb == nil {
		return domainsync.DocRecord{}, nilElementErr(op, field, idx)
	}
	wsID, err := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("%s[%d].workspace_id", field, idx), pb.GetWorkspaceId())
	if err != nil {
		return domainsync.DocRecord{}, err
	}
	entityID, err := connectrpc.ParseRequiredUUID(op, fmt.Sprintf("%s[%d].entity_id", field, idx), pb.GetEntityId())
	if err != nil {
		return domainsync.DocRecord{}, err
	}
	return domainsync.DocRecord{
		Kind:        kind,
		WorkspaceID: wsID,
		EntityID:    entityID,
		Content:     pb.GetContent(),
		SHA256:      strings.TrimSpace(pb.GetSha256()),
	}, nil
}

func nilElementErr(op, field string, idx int) error {
	return errs.Validation(op, "nil snapshot element", errs.FieldViolation{
		Field:       fmt.Sprintf("%s[%d]", field, idx),
		Description: "snapshot row must not be nil",
	})
}

func protoToTime(ts *timestamppb.Timestamp) time.Time {
	if ts == nil || !ts.IsValid() {
		return time.Time{}
	}
	return ts.AsTime().UTC()
}

func protoToTimePtr(ts *timestamppb.Timestamp) *time.Time {
	if ts == nil || !ts.IsValid() {
		return nil
	}
	t := ts.AsTime().UTC()
	return &t
}

func cloneInt32Ptr(p *int32) *int32 {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneStringPtr(p *string) *string {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}
