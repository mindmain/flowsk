// File to_proto.go provides nil-safe outbound ToProto serialization helpers
// mapping pure domain sync models onto flowsk.sync.v1 Protobuf contracts.
package sync

import (
	"slices"
	"time"

	"github.com/google/uuid"
	flowsk_sync_pb "github.com/mindmain/flowsk/gen/go/flowsk/sync/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ToProto serializes EntityCounts into flowsk.sync.v1.InstanceEntityCounts.
func (c *EntityCounts) ToProto() *flowsk_sync_pb.InstanceEntityCounts {
	if c == nil {
		return nil
	}
	return &flowsk_sync_pb.InstanceEntityCounts{
		Workspaces:      c.Workspaces,
		Actors:          c.Actors,
		Projects:        c.Projects,
		ProjectBindings: c.ProjectBindings,
		WorkflowStates:  c.WorkflowStates,
		Labels:          c.Labels,
		Objectives:      c.Objectives,
		Tasks:           c.Tasks,
		TaskLabels:      c.TaskLabels,
		TaskRelations:   c.TaskRelations,
		TaskComments:    c.TaskComments,
		Questions:       c.Questions,
		QuestionTasks:   c.QuestionTasks,
		ProjectDocs:     c.ProjectDocs,
		TaskDocs:        c.TaskDocs,
	}
}

// ToProto serializes InstanceInfo into flowsk.sync.v1.GetInstanceInfoResponse.
func (i *InstanceInfo) ToProto() *flowsk_sync_pb.GetInstanceInfoResponse {
	if i == nil {
		return nil
	}
	return &flowsk_sync_pb.GetInstanceInfoResponse{
		InstanceId:               uuidToString(i.InstanceID),
		LastSyncedFromInstanceId: uuidPtrToStringPtr(i.LastSyncedFromInstanceID),
		LastSyncedAt:             timePtrToProto(i.LastSyncedAt),
		CreatedAt:                timeToProto(i.CreatedAt),
		UpdatedAt:                timeToProto(i.UpdatedAt),
		Counts:                   i.Counts.ToProto(),
		ServerVersion:            i.ServerVersion,
	}
}

// ToProto serializes SyncFingerprint into flowsk.sync.v1.GetSyncFingerprintResponse.
func (f *SyncFingerprint) ToProto() *flowsk_sync_pb.GetSyncFingerprintResponse {
	if f == nil {
		return nil
	}
	return &flowsk_sync_pb.GetSyncFingerprintResponse{
		InstanceId:        uuidToString(f.InstanceID),
		WorkspaceSlug:     f.WorkspaceSlug,
		FingerprintSha256: f.FingerprintSHA256,
		Counts:            f.Counts.ToProto(),
		GeneratedAt:       timeToProto(f.GeneratedAt),
	}
}

// ToProto serializes EntityDiffCounts into flowsk.sync.v1.SyncEntityDiffCounts.
func (d *EntityDiffCounts) ToProto() *flowsk_sync_pb.SyncEntityDiffCounts {
	if d == nil {
		return nil
	}
	return &flowsk_sync_pb.SyncEntityDiffCounts{
		Created: d.Created,
		Updated: d.Updated,
		Deleted: d.Deleted,
	}
}

// ToProto serializes SyncDiffSummary into flowsk.sync.v1.SyncDiffSummary.
func (d *SyncDiffSummary) ToProto() *flowsk_sync_pb.SyncDiffSummary {
	if d == nil {
		return nil
	}
	return &flowsk_sync_pb.SyncDiffSummary{
		Created:         d.Created,
		Updated:         d.Updated,
		Deleted:         d.Deleted,
		Workspaces:      d.Workspaces.ToProto(),
		Actors:          d.Actors.ToProto(),
		Projects:        d.Projects.ToProto(),
		ProjectBindings: d.ProjectBindings.ToProto(),
		WorkflowStates:  d.WorkflowStates.ToProto(),
		Labels:          d.Labels.ToProto(),
		Objectives:      d.Objectives.ToProto(),
		Tasks:           d.Tasks.ToProto(),
		TaskLabels:      d.TaskLabels.ToProto(),
		TaskRelations:   d.TaskRelations.ToProto(),
		TaskComments:    d.TaskComments.ToProto(),
		Questions:       d.Questions.ToProto(),
		QuestionTasks:   d.QuestionTasks.ToProto(),
		ProjectDocs:     d.ProjectDocs.ToProto(),
		TaskDocs:        d.TaskDocs.ToProto(),
		SampleKeys:      slices.Clone(d.SampleKeys),
	}
}

// ToProto serializes ImportResult into flowsk.sync.v1.ImportSnapshotResponse.
func (r *ImportResult) ToProto() *flowsk_sync_pb.ImportSnapshotResponse {
	if r == nil {
		return nil
	}
	return &flowsk_sync_pb.ImportSnapshotResponse{
		TargetInstanceId:              uuidToString(r.TargetInstanceID),
		SourceInstanceId:              uuidToString(r.SourceInstanceID),
		SourceFingerprintSha256:       r.SourceFingerprintSHA256,
		TargetFingerprintBeforeSha256: r.TargetFingerprintBeforeSHA256,
		TargetFingerprintAfterSha256:  r.TargetFingerprintAfterSHA256,
		Diff:                          r.Diff.ToProto(),
		DryRun:                        r.DryRun,
		Applied:                       r.Applied,
		ImportedAt:                    timeToProto(r.ImportedAt),
	}
}

// ToProto serializes InstanceSnapshot into flowsk.sync.v1.InstanceSnapshot.
func (s *InstanceSnapshot) ToProto() *flowsk_sync_pb.InstanceSnapshot {
	if s == nil {
		return nil
	}
	out := &flowsk_sync_pb.InstanceSnapshot{
		InstanceId:        uuidToString(s.InstanceID),
		WorkspaceSlug:     s.WorkspaceSlug,
		FingerprintSha256: s.FingerprintSHA256,
		ExportedAt:        timeToProto(s.ExportedAt),
		Counts:            s.Counts.ToProto(),
		Workspaces:        make([]*flowsk_sync_pb.SyncWorkspace, len(s.Workspaces)),
		Actors:            make([]*flowsk_sync_pb.SyncActor, len(s.Actors)),
		Projects:          make([]*flowsk_sync_pb.SyncProject, len(s.Projects)),
		ProjectBindings:   make([]*flowsk_sync_pb.SyncProjectBinding, len(s.ProjectBindings)),
		WorkflowStates:    make([]*flowsk_sync_pb.SyncWorkflowState, len(s.WorkflowStates)),
		Labels:            make([]*flowsk_sync_pb.SyncLabel, len(s.Labels)),
		Objectives:        make([]*flowsk_sync_pb.SyncObjective, len(s.Objectives)),
		Tasks:             make([]*flowsk_sync_pb.SyncTask, len(s.Tasks)),
		TaskLabels:        make([]*flowsk_sync_pb.SyncTaskLabel, len(s.TaskLabels)),
		TaskRelations:     make([]*flowsk_sync_pb.SyncTaskRelation, len(s.TaskRelations)),
		TaskComments:      make([]*flowsk_sync_pb.SyncTaskComment, len(s.TaskComments)),
		Questions:         make([]*flowsk_sync_pb.SyncQuestion, len(s.Questions)),
		QuestionTasks:     make([]*flowsk_sync_pb.SyncQuestionTask, len(s.QuestionTasks)),
		ProjectDocs:       make([]*flowsk_sync_pb.MarkdownDocRecord, len(s.ProjectDocs)),
		TaskDocs:          make([]*flowsk_sync_pb.MarkdownDocRecord, len(s.TaskDocs)),
	}

	for i, r := range s.Workspaces {
		out.Workspaces[i] = &flowsk_sync_pb.SyncWorkspace{
			Id:          uuidToString(r.ID),
			Slug:        r.Slug,
			Name:        r.Name,
			Description: r.Description,
			CreatedAt:   timeToProto(r.CreatedAt),
			UpdatedAt:   timeToProto(r.UpdatedAt),
			DeletedAt:   timePtrToProto(r.DeletedAt),
		}
	}
	for i, r := range s.Actors {
		out.Actors[i] = &flowsk_sync_pb.SyncActor{
			Id:               uuidToString(r.ID),
			WorkspaceId:      uuidToString(r.WorkspaceID),
			Handle:           r.Handle,
			DisplayName:      r.DisplayName,
			Kind:             r.Kind,
			HarnessHint:      r.HarnessHint,
			CapabilitiesJson: r.CapabilitiesJSON,
			CreatedAt:        timeToProto(r.CreatedAt),
			UpdatedAt:        timeToProto(r.UpdatedAt),
			DeletedAt:        timePtrToProto(r.DeletedAt),
		}
	}
	for i, r := range s.Projects {
		out.Projects[i] = &flowsk_sync_pb.SyncProject{
			Id:               uuidToString(r.ID),
			WorkspaceId:      uuidToString(r.WorkspaceID),
			KeyPrefix:        r.KeyPrefix,
			Slug:             r.Slug,
			Name:             r.Name,
			Description:      r.Description,
			Status:           r.Status,
			IssueCounter:     r.IssueCounter,
			CreatedByActorId: uuidPtrToStringPtr(r.CreatedByActorID),
			HasMarkdownDoc:   r.HasMarkdownDoc,
			CreatedAt:        timeToProto(r.CreatedAt),
			UpdatedAt:        timeToProto(r.UpdatedAt),
			DeletedAt:        timePtrToProto(r.DeletedAt),
		}
	}
	for i, r := range s.ProjectBindings {
		out.ProjectBindings[i] = &flowsk_sync_pb.SyncProjectBinding{
			Id:               uuidToString(r.ID),
			WorkspaceId:      uuidToString(r.WorkspaceID),
			ParentProjectId:  uuidToString(r.ParentProjectID),
			ChildProjectId:   uuidToString(r.ChildProjectID),
			ScopeSubpath:     r.ScopeSubpath,
			CreatedByActorId: uuidPtrToStringPtr(r.CreatedByActorID),
			CreatedAt:        timeToProto(r.CreatedAt),
			UpdatedAt:        timeToProto(r.UpdatedAt),
		}
	}
	for i, r := range s.WorkflowStates {
		out.WorkflowStates[i] = &flowsk_sync_pb.SyncWorkflowState{
			Id:          uuidToString(r.ID),
			WorkspaceId: uuidToString(r.WorkspaceID),
			ProjectId:   uuidToString(r.ProjectID),
			Name:        r.Name,
			Category:    r.Category,
			Position:    r.Position,
			Color:       r.Color,
			IsDefault:   r.IsDefault,
			CreatedAt:   timeToProto(r.CreatedAt),
			UpdatedAt:   timeToProto(r.UpdatedAt),
			DeletedAt:   timePtrToProto(r.DeletedAt),
		}
	}
	for i, r := range s.Labels {
		out.Labels[i] = &flowsk_sync_pb.SyncLabel{
			Id:          uuidToString(r.ID),
			WorkspaceId: uuidToString(r.WorkspaceID),
			ProjectId:   uuidPtrToStringPtr(r.ProjectID),
			Name:        r.Name,
			Color:       r.Color,
			Description: r.Description,
			CreatedAt:   timeToProto(r.CreatedAt),
			UpdatedAt:   timeToProto(r.UpdatedAt),
			DeletedAt:   timePtrToProto(r.DeletedAt),
		}
	}
	for i, r := range s.Objectives {
		out.Objectives[i] = &flowsk_sync_pb.SyncObjective{
			Id:                uuidToString(r.ID),
			WorkspaceId:       uuidToString(r.WorkspaceID),
			ProjectId:         uuidToString(r.ProjectID),
			ParentObjectiveId: uuidPtrToStringPtr(r.ParentObjectiveID),
			Title:             r.Title,
			Description:       r.Description,
			Kind:              r.Kind,
			Status:            r.Status,
			StartsAt:          timePtrToProto(r.StartsAt),
			TargetDate:        timePtrToProto(r.TargetDate),
			CreatedByActorId:  uuidPtrToStringPtr(r.CreatedByActorID),
			GitBranch:         r.GitBranch,
			CreatedAt:         timeToProto(r.CreatedAt),
			UpdatedAt:         timeToProto(r.UpdatedAt),
			DeletedAt:         timePtrToProto(r.DeletedAt),
		}
	}
	for i, r := range s.Tasks {
		out.Tasks[i] = &flowsk_sync_pb.SyncTask{
			Id:                 uuidToString(r.ID),
			WorkspaceId:        uuidToString(r.WorkspaceID),
			ProjectId:          uuidToString(r.ProjectID),
			ObjectiveId:        uuidPtrToStringPtr(r.ObjectiveID),
			ParentTaskId:       uuidPtrToStringPtr(r.ParentTaskID),
			StateId:            uuidToString(r.StateID),
			SequenceNumber:     r.SequenceNumber,
			Identifier:         r.Identifier,
			Kind:               r.Kind,
			Priority:           r.Priority,
			Title:              r.Title,
			Description:        r.Description,
			AcceptanceCriteria: r.AcceptanceCriteria,
			EstimatePoints:     cloneInt32Ptr(r.EstimatePoints),
			ReporterActorId:    uuidPtrToStringPtr(r.ReporterActorID),
			AssigneeActorId:    uuidPtrToStringPtr(r.AssigneeActorID),
			ClaimedByActorId:   uuidPtrToStringPtr(r.ClaimedByActorID),
			ClaimToken:         cloneStringPtr(r.ClaimToken),
			ClaimExpiresAt:     timePtrToProto(r.ClaimExpiresAt),
			CompletedAt:        timePtrToProto(r.CompletedAt),
			HasMarkdownDoc:     r.HasMarkdownDoc,
			ExternalId:              cloneStringPtr(r.ExternalID),
			LastSignalAt:            timePtrToProto(r.LastSignalAt),
			CreatedAt:               timeToProto(r.CreatedAt),
			UpdatedAt:               timeToProto(r.UpdatedAt),
			DeletedAt:               timePtrToProto(r.DeletedAt),
			ExternalProvider:        cloneStringPtr(r.ExternalProvider),
			ExternalUrl:             cloneStringPtr(r.ExternalURL),
			ExternalStatus:          cloneStringPtr(r.ExternalStatus),
			ExternalUpdatedAt:       timePtrToProto(r.ExternalUpdatedAt),
			LastSyncedAt:            timePtrToProto(r.LastSyncedAt),
			ExternalContentHash:     cloneStringPtr(r.ExternalContentHash),
			ExternalUpstreamDrifted: r.ExternalUpstreamDrifted,
			GitBranch:               r.GitBranch,
		}
	}
	for i, r := range s.TaskLabels {
		out.TaskLabels[i] = &flowsk_sync_pb.SyncTaskLabel{
			WorkspaceId: uuidToString(r.WorkspaceID),
			TaskId:      uuidToString(r.TaskID),
			LabelId:     uuidToString(r.LabelID),
			CreatedAt:   timeToProto(r.CreatedAt),
		}
	}
	for i, r := range s.TaskRelations {
		out.TaskRelations[i] = &flowsk_sync_pb.SyncTaskRelation{
			Id:               uuidToString(r.ID),
			WorkspaceId:      uuidToString(r.WorkspaceID),
			SourceTaskId:     uuidToString(r.SourceTaskID),
			TargetTaskId:     uuidToString(r.TargetTaskID),
			RelationType:     r.RelationType,
			CreatedByActorId: uuidPtrToStringPtr(r.CreatedByActorID),
			CreatedAt:        timeToProto(r.CreatedAt),
		}
	}
	for i, r := range s.TaskComments {
		out.TaskComments[i] = &flowsk_sync_pb.SyncTaskComment{
			Id:            uuidToString(r.ID),
			WorkspaceId:   uuidToString(r.WorkspaceID),
			TaskId:        uuidToString(r.TaskID),
			AuthorActorId: uuidToString(r.AuthorActorID),
			Kind:          r.Kind,
			Body:          r.Body,
			MetadataJson:  r.MetadataJSON,
			CreatedAt:     timeToProto(r.CreatedAt),
			UpdatedAt:     timeToProto(r.UpdatedAt),
			DeletedAt:     timePtrToProto(r.DeletedAt),
		}
	}
	for i, r := range s.Questions {
		out.Questions[i] = &flowsk_sync_pb.SyncQuestion{
			Id:                uuidToString(r.ID),
			WorkspaceId:       uuidToString(r.WorkspaceID),
			ProjectId:         uuidToString(r.ProjectID),
			ObjectiveId:       uuidPtrToStringPtr(r.ObjectiveID),
			TaskId:            uuidPtrToStringPtr(r.TaskID),
			SequenceNumber:    r.SequenceNumber,
			Identifier:        r.Identifier,
			Title:             r.Title,
			Context:           r.Context,
			Status:            r.Status,
			PriorityRank:      r.PriorityRank,
			Answer:                r.Answer,
			AnswerMode:            r.AnswerMode,
			OptionsJson:           r.OptionsJSON,
			AllowCustomAnswer:     r.AllowCustomAnswer,
			SelectedOptionIdsJson: r.SelectedOptionIDsJSON,
			AskedByActorId:        uuidPtrToStringPtr(r.AskedByActorID),
			AnsweredByActorId:     uuidPtrToStringPtr(r.AnsweredByActorID),
			AnsweredAt:            timePtrToProto(r.AnsweredAt),
			SubmittedAt:           timePtrToProto(r.SubmittedAt),
			SubmittedNote:         r.SubmittedNote,
			ExternalProvider:      r.ExternalProvider,
			ExternalTaskId:        r.ExternalTaskID,
			ExternalCommentId:     r.ExternalCommentID,
			ExternalCommentUrl:    r.ExternalCommentURL,
			ExternalRepliesJson:   r.ExternalRepliesJSON,
			ExternalLastSyncedAt:  timePtrToProto(r.ExternalLastSyncedAt),
			GitBranch:             r.GitBranch,
			CreatedAt:             timeToProto(r.CreatedAt),
			UpdatedAt:             timeToProto(r.UpdatedAt),
			DeletedAt:             timePtrToProto(r.DeletedAt),
		}
	}
	for i, r := range s.QuestionTasks {
		out.QuestionTasks[i] = &flowsk_sync_pb.SyncQuestionTask{
			WorkspaceId: uuidToString(r.WorkspaceID),
			QuestionId:  uuidToString(r.QuestionID),
			TaskId:      uuidToString(r.TaskID),
			CreatedAt:   timeToProto(r.CreatedAt),
		}
	}
	for i, d := range s.ProjectDocs {
		out.ProjectDocs[i] = docToProto(d)
	}
	for i, d := range s.TaskDocs {
		out.TaskDocs[i] = docToProto(d)
	}
	return out
}

func docToProto(d DocRecord) *flowsk_sync_pb.MarkdownDocRecord {
	sha := d.SHA256
	if sha == "" {
		sha = ComputeSHA256Hex(d.Content)
	}
	return &flowsk_sync_pb.MarkdownDocRecord{
		WorkspaceId: uuidToString(d.WorkspaceID),
		EntityId:    uuidToString(d.EntityID),
		Content:     d.Content,
		Sha256:      sha,
	}
}

func uuidToString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

func uuidPtrToStringPtr(id *uuid.UUID) *string {
	if id == nil || *id == uuid.Nil {
		return nil
	}
	s := id.String()
	return &s
}

func timeToProto(t time.Time) *timestamppb.Timestamp {
	if t.IsZero() {
		return nil
	}
	return timestamppb.New(t.UTC())
}

func timePtrToProto(t *time.Time) *timestamppb.Timestamp {
	if t == nil || t.IsZero() {
		return nil
	}
	return timestamppb.New(t.UTC())
}
