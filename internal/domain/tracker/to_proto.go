// File to_proto.go provides nil-safe outbound-only ToProto serialization helpers
// mapping pure domain tracker connections, project bindings, upstream hierarchy
// models, and sync summaries onto flowsk.tracker.v1 Protobuf contracts.
package tracker

import (
	"time"

	"github.com/google/uuid"
	flowsk_tracker_pb "github.com/mindmain/flowsk/gen/go/flowsk/tracker/v1"
	"google.golang.org/protobuf/types/known/timestamppb"
)

// ProviderToProto maps a canonical domain `ProviderKind` into `flowsk.tracker.v1.TrackerProvider`.
func ProviderToProto(p ProviderKind) flowsk_tracker_pb.TrackerProvider {
	switch p {
	case ProviderClickUp:
		return flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP
	default:
		return flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_UNSPECIFIED
	}
}

// SyncDirectionToProto maps a domain `SyncDirection` into `flowsk.tracker.v1.TrackerSyncDirection`.
func SyncDirectionToProto(d SyncDirection) flowsk_tracker_pb.TrackerSyncDirection {
	switch d {
	case SyncDirectionPullOnly:
		return flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_PULL_ONLY
	case SyncDirectionTwoWayStatus:
		return flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS
	default:
		return flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_UNSPECIFIED
	}
}

// SyncStatusToProto maps a domain `SyncStatus` into `flowsk.tracker.v1.TrackerSyncStatus`.
func SyncStatusToProto(s SyncStatus) flowsk_tracker_pb.TrackerSyncStatus {
	switch s {
	case SyncStatusIdle:
		return flowsk_tracker_pb.TrackerSyncStatus_TRACKER_SYNC_STATUS_IDLE
	case SyncStatusOK:
		return flowsk_tracker_pb.TrackerSyncStatus_TRACKER_SYNC_STATUS_OK
	case SyncStatusError:
		return flowsk_tracker_pb.TrackerSyncStatus_TRACKER_SYNC_STATUS_ERROR
	default:
		return flowsk_tracker_pb.TrackerSyncStatus_TRACKER_SYNC_STATUS_UNSPECIFIED
	}
}

// BindingScopeToProto maps a domain `BindingScope` into `flowsk.tracker.v1.TrackerBindingScope`.
func BindingScopeToProto(s BindingScope) flowsk_tracker_pb.TrackerBindingScope {
	switch s {
	case BindingScopeFolder:
		return flowsk_tracker_pb.TrackerBindingScope_TRACKER_BINDING_SCOPE_FOLDER
	case BindingScopeList:
		return flowsk_tracker_pb.TrackerBindingScope_TRACKER_BINDING_SCOPE_LIST
	default:
		return flowsk_tracker_pb.TrackerBindingScope_TRACKER_BINDING_SCOPE_LIST
	}
}

// ToProto serializes a redacted `ConnectionSummary` into `flowsk.tracker.v1.TrackerConnection`.
// Safely returns nil for nil receiver; never emits raw API token material.
func (c *ConnectionSummary) ToProto() *flowsk_tracker_pb.TrackerConnection {
	if c == nil {
		return nil
	}
	return &flowsk_tracker_pb.TrackerConnection{
		Id:                  c.ID.String(),
		WorkspaceId:         c.WorkspaceID.String(),
		Provider:            ProviderToProto(c.Provider),
		DisplayName:         c.DisplayName,
		HasApiToken:         c.HasAPIToken,
		ApiTokenHint:        c.APITokenHint,
		ApiBaseUrl:          c.APIBaseURL,
		DefaultTeamId:       c.DefaultTeamID,
		DefaultTeamName:     c.DefaultTeamName,
		Enabled:             c.Enabled,
		PollIntervalSeconds: c.PollIntervalSeconds,
		LastTestedAt:        timePtrToProto(c.LastTestedAt),
		LastError:           c.LastError,
		CreatedAt:           timeToProto(c.CreatedAt),
		UpdatedAt:           timeToProto(c.UpdatedAt),
	}
}

// ToProto serializes `StatusMapping` into `flowsk.tracker.v1.TrackerStatusMapping`.
func (m *StatusMapping) ToProto() *flowsk_tracker_pb.TrackerStatusMapping {
	if m == nil {
		return &flowsk_tracker_pb.TrackerStatusMapping{}
	}
	cloned := m.Clone()
	return &flowsk_tracker_pb.TrackerStatusMapping{
		PullMap: cloned.PullMap,
		PushMap: cloned.PushMap,
	}
}

// ToProto serializes a domain `SyncItemOutcome` into `flowsk.tracker.v1.TrackerSyncItemOutcome`.
func (o *SyncItemOutcome) ToProto() *flowsk_tracker_pb.TrackerSyncItemOutcome {
	if o == nil {
		return nil
	}
	return &flowsk_tracker_pb.TrackerSyncItemOutcome{
		TaskKey:     o.TaskKey,
		ExternalId:  o.ExternalID,
		ExternalUrl: o.ExternalURL,
		Title:       o.Title,
		Action:      o.Action,
		Reason:      o.Reason,
	}
}

// ToProto serializes a domain `SyncRunSummary` into `flowsk.tracker.v1.TrackerSyncRunSummary`.
func (s *SyncRunSummary) ToProto() *flowsk_tracker_pb.TrackerSyncRunSummary {
	if s == nil {
		return nil
	}
	items := make([]*flowsk_tracker_pb.TrackerSyncItemOutcome, 0, len(s.Items))
	for i := range s.Items {
		item := s.Items[i]
		items = append(items, item.ToProto())
	}
	return &flowsk_tracker_pb.TrackerSyncRunSummary{
		BindingId:   uuidToOptionalString(s.BindingID),
		ProjectId:   uuidToOptionalString(s.ProjectID),
		Provider:    ProviderToProto(s.Provider),
		DryRun:      s.DryRun,
		Fetched:     s.Fetched,
		Created:     s.Created,
		Updated:     s.Updated,
		Pushed:      s.Pushed,
		Drifted:     s.Drifted,
		Skipped:               s.Skipped,
		Errors:                s.Errors,
		QuestionRepliesSynced: s.QuestionRepliesSynced,
		Archived:              s.Archived,
		StartedAt:             timeToProto(s.StartedAt),
		CompletedAt: timeToProto(s.CompletedAt),
		Items:       items,
	}
}

// ToProto serializes a domain `ProjectBinding` into `flowsk.tracker.v1.TrackerProjectBinding`.
func (b *ProjectBinding) ToProto() *flowsk_tracker_pb.TrackerProjectBinding {
	if b == nil {
		return nil
	}
	return &flowsk_tracker_pb.TrackerProjectBinding{
		Id:                 b.ID.String(),
		WorkspaceId:        b.WorkspaceID.String(),
		ProjectId:          b.ProjectID.String(),
		ConnectionId:       b.ConnectionID.String(),
		Provider:            ProviderToProto(b.Provider),
		ScopeKind:           BindingScopeToProto(b.ScopeKind),
		ExternalTeamId:      b.ExternalTeamID,
		ExternalSpaceId:     b.ExternalSpaceID,
		ExternalSpaceName:   b.ExternalSpaceName,
		ExternalFolderId:    b.ExternalFolderID,
		ExternalFolderName:  b.ExternalFolderName,
		ExternalListId:      b.ExternalListID,
		ExternalListName:    b.ExternalListName,
		SyncDirection:       SyncDirectionToProto(b.SyncDirection),
		OnlyAssignedToMe:    b.OnlyAssignedToMe,
		IncludeClosed:       b.IncludeClosed,
		AutoArchiveUpstream: b.AutoArchiveUpstream,
		StatusMapping:      b.StatusMapping.ToProto(),
		LastCursorMs:       b.LastCursorMS,
		LastSyncedAt:       timePtrToProto(b.LastSyncedAt),
		LastSyncStatus:     SyncStatusToProto(b.LastSyncStatus),
		LastSyncSummary:    b.LastSyncSummary.ToProto(),
		LastSyncError:      b.LastSyncError,
		Enabled:            b.Enabled,
		CreatedAt:          timeToProto(b.CreatedAt),
		UpdatedAt:          timeToProto(b.UpdatedAt),
	}
}

// ToProto serializes a domain `ExternalUser` into `flowsk.tracker.v1.TrackerExternalUser`.
func (u *ExternalUser) ToProto() *flowsk_tracker_pb.TrackerExternalUser {
	if u == nil {
		return nil
	}
	return &flowsk_tracker_pb.TrackerExternalUser{
		Id:       u.ID,
		Username: u.Username,
		Email:    u.Email,
		Color:    u.Color,
	}
}

// ToProto serializes a domain `ExternalStatusOption` into `flowsk.tracker.v1.TrackerExternalStatusOption`.
func (o *ExternalStatusOption) ToProto() *flowsk_tracker_pb.TrackerExternalStatusOption {
	if o == nil {
		return nil
	}
	return &flowsk_tracker_pb.TrackerExternalStatusOption{
		Name:       o.Name,
		Type:       o.Type,
		Color:      o.Color,
		OrderIndex: o.OrderIndex,
	}
}

// ToProto serializes a domain `ExternalList` into `flowsk.tracker.v1.TrackerExternalList`.
func (l *ExternalList) ToProto() *flowsk_tracker_pb.TrackerExternalList {
	if l == nil {
		return nil
	}
	statuses := make([]*flowsk_tracker_pb.TrackerExternalStatusOption, 0, len(l.Statuses))
	for i := range l.Statuses {
		st := l.Statuses[i]
		statuses = append(statuses, st.ToProto())
	}
	return &flowsk_tracker_pb.TrackerExternalList{
		Id:       l.ID,
		Name:     l.Name,
		Statuses: statuses,
		Archived: l.Archived,
	}
}

// ToProto serializes a domain `ExternalFolder` into `flowsk.tracker.v1.TrackerExternalFolder`.
func (f *ExternalFolder) ToProto() *flowsk_tracker_pb.TrackerExternalFolder {
	if f == nil {
		return nil
	}
	lists := make([]*flowsk_tracker_pb.TrackerExternalList, 0, len(f.Lists))
	for i := range f.Lists {
		l := f.Lists[i]
		lists = append(lists, l.ToProto())
	}
	return &flowsk_tracker_pb.TrackerExternalFolder{
		Id:    f.ID,
		Name:  f.Name,
		Lists: lists,
	}
}

// ToProto serializes a domain `ExternalSpace` into `flowsk.tracker.v1.TrackerExternalSpace`.
func (sp *ExternalSpace) ToProto() *flowsk_tracker_pb.TrackerExternalSpace {
	if sp == nil {
		return nil
	}
	folders := make([]*flowsk_tracker_pb.TrackerExternalFolder, 0, len(sp.Folders))
	for i := range sp.Folders {
		f := sp.Folders[i]
		folders = append(folders, f.ToProto())
	}
	folderless := make([]*flowsk_tracker_pb.TrackerExternalList, 0, len(sp.FolderlessLists))
	for i := range sp.FolderlessLists {
		l := sp.FolderlessLists[i]
		folderless = append(folderless, l.ToProto())
	}
	return &flowsk_tracker_pb.TrackerExternalSpace{
		Id:              sp.ID,
		Name:            sp.Name,
		Folders:         folders,
		FolderlessLists: folderless,
	}
}

// ToProto serializes a domain `ExternalTeam` into `flowsk.tracker.v1.TrackerExternalTeam`.
func (tm *ExternalTeam) ToProto() *flowsk_tracker_pb.TrackerExternalTeam {
	if tm == nil {
		return nil
	}
	spaces := make([]*flowsk_tracker_pb.TrackerExternalSpace, 0, len(tm.Spaces))
	for i := range tm.Spaces {
		sp := tm.Spaces[i]
		spaces = append(spaces, sp.ToProto())
	}
	return &flowsk_tracker_pb.TrackerExternalTeam{
		Id:     tm.ID,
		Name:   tm.Name,
		Color:  tm.Color,
		Spaces: spaces,
	}
}

// ToProto serializes a domain `ExternalHierarchy` into `flowsk.tracker.v1.TrackerHierarchy`.
func (h *ExternalHierarchy) ToProto() *flowsk_tracker_pb.TrackerHierarchy {
	if h == nil {
		return nil
	}
	teams := make([]*flowsk_tracker_pb.TrackerExternalTeam, 0, len(h.Teams))
	for i := range h.Teams {
		tm := h.Teams[i]
		teams = append(teams, tm.ToProto())
	}
	u := h.User
	return &flowsk_tracker_pb.TrackerHierarchy{
		User:  u.ToProto(),
		Teams: teams,
	}
}

func uuidToOptionalString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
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
