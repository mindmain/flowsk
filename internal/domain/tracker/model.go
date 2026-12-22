// File model.go defines pure domain models, status mappings, sync summaries, and
// token redaction helpers for external issue tracker integrations.

// Package tracker defines the pure domain models, provider-agnostic external issue
// tracker client contracts, synchronization engine, and background poller for Flowsk.
//
// Strict Architectural Boundaries:
//   - Zero Transport or Adapter Coupling: Core domain logic never imports `net/http`,
//     `connectrpc`, SQL drivers, or provider SDKs (such as ClickUp).
//   - Secret Hygiene: Connection credentials (Personal API Tokens) are write-only and
//     never returned in `ConnectionSummary` views or audit snapshots.
package tracker

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/errs"
)

// ProviderKind identifies a supported external issue tracker backend.
type ProviderKind string

const (
	// ProviderClickUp identifies the ClickUp API v2 external tracker integration.
	ProviderClickUp ProviderKind = "clickup"
)

// IsValid reports whether p is a supported external tracker provider identifier.
func (p ProviderKind) IsValid() bool {
	return p == ProviderClickUp
}

// ParseProviderKind normalizes and validates a raw external tracker provider slug.
func ParseProviderKind(raw string) (ProviderKind, error) {
	norm := ProviderKind(strings.ToLower(strings.TrimSpace(raw)))
	if !norm.IsValid() {
		return "", errs.Validation(
			"tracker.ParseProviderKind",
			"unsupported tracker provider",
			errs.FieldViolation{
				Field:       "provider",
				Description: "provider must be one of: clickup",
			},
		)
	}
	return norm, nil
}

// SyncDirection controls whether Flowsk only imports changes or also pushes status transitions upstream.
type SyncDirection string

const (
	// SyncDirectionPullOnly imports new tasks and detects upstream drift/status without writing upstream.
	SyncDirectionPullOnly SyncDirection = "pull_only"

	// SyncDirectionTwoWayStatus imports upstream tasks cleanly and pushes Flowsk status changes upstream.
	SyncDirectionTwoWayStatus SyncDirection = "two_way_status"
)

// IsValid reports whether d is a recognized synchronization direction mode.
func (d SyncDirection) IsValid() bool {
	return d == SyncDirectionPullOnly || d == SyncDirectionTwoWayStatus
}

// ParseSyncDirection normalizes and validates a raw synchronization direction value.
// Empty inputs default to SyncDirectionTwoWayStatus per FLOWSK-Q6.
func ParseSyncDirection(raw string) (SyncDirection, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return SyncDirectionTwoWayStatus, nil
	}
	dir := SyncDirection(trimmed)
	if !dir.IsValid() {
		return "", errs.Validation(
			"tracker.ParseSyncDirection",
			"invalid sync_direction",
			errs.FieldViolation{
				Field:       "sync_direction",
				Description: "sync_direction must be pull_only or two_way_status",
			},
		)
	}
	return dir, nil
}

// BindingScope controls whether a project binding targets one explicit upstream list
// or automatically tracks all lists/sprints inside an upstream folder.
type BindingScope string

const (
	// BindingScopeList synchronizes a single upstream list identified by ExternalListID.
	BindingScopeList BindingScope = "list"

	// BindingScopeFolder automatically discovers and synchronizes all lists/sprints inside ExternalFolderID.
	BindingScopeFolder BindingScope = "folder"
)

// IsValid reports whether s is a recognized binding scope granularity.
func (s BindingScope) IsValid() bool {
	return s == BindingScopeList || s == BindingScopeFolder
}

// ParseBindingScope normalizes and validates a raw binding scope string.
// Empty inputs default to BindingScopeList for backward compatibility.
func ParseBindingScope(raw string) (BindingScope, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return BindingScopeList, nil
	}
	scope := BindingScope(trimmed)
	if !scope.IsValid() {
		return "", errs.Validation(
			"tracker.ParseBindingScope",
			"invalid scope_kind",
			errs.FieldViolation{
				Field:       "scope_kind",
				Description: "scope_kind must be list or folder",
			},
		)
	}
	return scope, nil
}

// BindingSyncState persists per-list incremental cursors, previously observed list names,
// and task-to-list ownership across synchronization runs so folder bindings never miss
// tasks inside newly discovered sprints and can detect rolled-over or archived sprint items.
type BindingSyncState struct {
	// ListCursors maps active upstream list IDs to their high-water Unix millisecond updated cursor.
	ListCursors map[string]int64 `json:"list_cursors,omitempty"`

	// ArchivedListCursors maps active upstream list IDs to their archived-task Unix millisecond cursor.
	ArchivedListCursors map[string]int64 `json:"archived_list_cursors,omitempty"`

	// KnownLists maps previously synchronized upstream list IDs to their cached display names.
	KnownLists map[string]string `json:"known_lists,omitempty"`

	// TaskLists maps canonical Flowsk external task IDs (for example, "CU-869abc") to their latest upstream list ID.
	TaskLists map[string]string `json:"task_lists,omitempty"`
}

// Clone returns a defensive deep copy of BindingSyncState with cloned internal maps.
func (s BindingSyncState) Clone() BindingSyncState {
	var out BindingSyncState
	if len(s.ListCursors) > 0 {
		out.ListCursors = make(map[string]int64, len(s.ListCursors))
		for k, v := range s.ListCursors {
			out.ListCursors[k] = v
		}
	}
	if len(s.ArchivedListCursors) > 0 {
		out.ArchivedListCursors = make(map[string]int64, len(s.ArchivedListCursors))
		for k, v := range s.ArchivedListCursors {
			out.ArchivedListCursors[k] = v
		}
	}
	if len(s.KnownLists) > 0 {
		out.KnownLists = make(map[string]string, len(s.KnownLists))
		for k, v := range s.KnownLists {
			out.KnownLists[k] = v
		}
	}
	if len(s.TaskLists) > 0 {
		out.TaskLists = make(map[string]string, len(s.TaskLists))
		for k, v := range s.TaskLists {
			out.TaskLists[k] = v
		}
	}
	return out
}

// EncodeBindingSyncStateJSON serializes BindingSyncState cleanly as JSON (`{}` when empty).
func EncodeBindingSyncStateJSON(s BindingSyncState) string {
	b, err := json.Marshal(s)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}

// DecodeBindingSyncStateJSON decodes a persisted sync_state_json string safely into BindingSyncState.
func DecodeBindingSyncStateJSON(raw string) BindingSyncState {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return BindingSyncState{}
	}
	var out BindingSyncState
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return BindingSyncState{}
	}
	return out.Clone()
}

// SyncStatus summarizes the completion state of the most recent sync run on a binding.
type SyncStatus string

const (
	// SyncStatusIdle indicates no synchronization run has completed yet for this binding.
	SyncStatusIdle SyncStatus = "idle"

	// SyncStatusOK indicates the most recent synchronization run finished without fatal errors.
	SyncStatusOK SyncStatus = "ok"

	// SyncStatusError indicates the most recent synchronization run encountered a failure.
	SyncStatusError SyncStatus = "error"
)

// IsValid reports whether s is a valid persisted binding sync status.
func (s SyncStatus) IsValid() bool {
	return s == SyncStatusIdle || s == SyncStatusOK || s == SyncStatusError
}

// StatusMapping defines configurable bidirectional status translation dictionaries
// between upstream tracker status names (for example, ClickUp "to do") and Flowsk
// canonical workflow statuses (such as "ready", "in_progress", "in_review", "done").
type StatusMapping struct {
	// PullMap maps lowercased or exact upstream tracker status names to Flowsk canonical statuses.
	PullMap map[string]string `json:"pull_map,omitempty"`

	// PushMap maps Flowsk canonical statuses to upstream tracker status names when pushing status.
	PushMap map[string]string `json:"push_map,omitempty"`
}

// Clone returns a defensive deep copy of the bidirectional status mapping dictionaries.
func (m StatusMapping) Clone() StatusMapping {
	var out StatusMapping
	if len(m.PullMap) > 0 {
		out.PullMap = make(map[string]string, len(m.PullMap))
		for k, v := range m.PullMap {
			out.PullMap[k] = v
		}
	}
	if len(m.PushMap) > 0 {
		out.PushMap = make(map[string]string, len(m.PushMap))
		for k, v := range m.PushMap {
			out.PushMap[k] = v
		}
	}
	return out
}

// EncodeStatusMappingJSON serializes StatusMapping cleanly as JSON (`{}` when empty).
func EncodeStatusMappingJSON(m StatusMapping) string {
	b, err := json.Marshal(m)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}

// DecodeStatusMappingJSON decodes a persisted status_map_json string safely into StatusMapping.
func DecodeStatusMappingJSON(raw string) StatusMapping {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return StatusMapping{}
	}
	var out StatusMapping
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return StatusMapping{}
	}
	return out.Clone()
}

// Connection represents a workspace-scoped external tracker connection stored in local persistence.
// APIToken is write-only at transport boundaries and must NEVER be serialized directly to clients or audit logs.
type Connection struct {
	// ID uniquely identifies this tracker connection record.
	ID uuid.UUID
	// WorkspaceID scopes this connection to an owning Flowsk workspace tenant.
	WorkspaceID uuid.UUID
	// Provider identifies the external tracker implementation (for example, ProviderClickUp).
	Provider ProviderKind
	// DisplayName is an optional operator-friendly label displayed in the Settings UI.
	DisplayName string
	// APIToken stores the Personal API Token for server/worker execution only (never returned over API).
	APIToken string `json:"-"`
	// APIBaseURL optionally overrides the default provider API endpoint base URL.
	APIBaseURL string
	// DefaultTeamID caches the default upstream team/workspace identifier discovered from ClickUp.
	DefaultTeamID string
	// DefaultTeamName caches the display name of the default upstream team/workspace.
	DefaultTeamName string
	// Enabled toggles synchronization and background polling for this workspace connection.
	Enabled bool
	// PollIntervalSeconds configures automatic background polling cadence (0 disables; non-zero >= 60).
	PollIntervalSeconds int32
	// LastTestedAt records when credential verification last completed.
	LastTestedAt *time.Time
	// LastError records the redacted diagnostic error message from the last failed credential test.
	LastError string
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC last-modification timestamp.
	UpdatedAt time.Time
	// DeletedAt marks soft deletion when non-nil.
	DeletedAt *time.Time
}

// Clone returns a defensive deep copy of Connection (preserving internal APIToken for server use).
func (c Connection) Clone() Connection {
	out := c
	if c.LastTestedAt != nil {
		t := c.LastTestedAt.UTC()
		out.LastTestedAt = &t
	}
	if c.DeletedAt != nil {
		d := c.DeletedAt.UTC()
		out.DeletedAt = &d
	}
	return out
}

// Redacted returns a secret-free diagnostic string representing this Connection.
func (c Connection) Redacted() string {
	return fmt.Sprintf(
		"Connection{id=%s, workspaceID=%s, provider=%q, displayName=%q, token=%q, baseURL=%q, enabled=%t, pollIntervalSeconds=%d}",
		c.ID,
		c.WorkspaceID,
		c.Provider,
		c.DisplayName,
		MaskToken(c.APIToken),
		strings.TrimSpace(c.APIBaseURL),
		c.Enabled,
		c.PollIntervalSeconds,
	)
}

// String implements fmt.Stringer without disclosing APIToken (protects %s, %v, and %+v formatting).
func (c Connection) String() string {
	return c.Redacted()
}

// GoString implements fmt.GoStringer without disclosing APIToken (protects %#v formatting).
func (c Connection) GoString() string {
	return c.Redacted()
}

// Summary produces the non-secret ConnectionSummary safe for RPC responses, CLI rendering,
// Code Mode inspection, and audit log snapshots.
func (c Connection) Summary() ConnectionSummary {
	var lastTested *time.Time
	if c.LastTestedAt != nil {
		t := c.LastTestedAt.UTC()
		lastTested = &t
	}
	tokenSet := strings.TrimSpace(c.APIToken) != ""
	return ConnectionSummary{
		ID:                  c.ID,
		WorkspaceID:         c.WorkspaceID,
		Provider:            c.Provider,
		DisplayName:         c.DisplayName,
		HasAPIToken:         tokenSet,
		APITokenHint:        MaskToken(c.APIToken),
		APIBaseURL:          c.APIBaseURL,
		DefaultTeamID:       c.DefaultTeamID,
		DefaultTeamName:     c.DefaultTeamName,
		Enabled:             c.Enabled,
		PollIntervalSeconds: c.PollIntervalSeconds,
		LastTestedAt:        lastTested,
		LastError:           c.LastError,
		CreatedAt:           c.CreatedAt,
		UpdatedAt:           c.UpdatedAt,
	}
}

// ConnectionSummary is the redacted, secret-free view of a workspace external tracker connection.
type ConnectionSummary struct {
	// ID uniquely identifies this tracker connection record.
	ID uuid.UUID `json:"id"`
	// WorkspaceID scopes this connection to an owning Flowsk workspace tenant.
	WorkspaceID uuid.UUID `json:"workspace_id"`
	// Provider identifies the external tracker implementation.
	Provider ProviderKind `json:"provider"`
	// DisplayName is an optional operator-friendly label shown in Settings.
	DisplayName string `json:"display_name"`
	// HasAPIToken reports whether a Personal API Token is configured without disclosing its value.
	HasAPIToken bool `json:"has_api_token"`
	// APITokenHint shows a heavily masked prefix/suffix hint (for example, "pk_...EF99") when configured.
	APITokenHint string `json:"api_token_hint"`
	// APIBaseURL holds the optional custom API endpoint URL override.
	APIBaseURL string `json:"api_base_url"`
	// DefaultTeamID holds the default upstream team/workspace identifier.
	DefaultTeamID string `json:"default_team_id"`
	// DefaultTeamName holds the display name of the default upstream team/workspace.
	DefaultTeamName string `json:"default_team_name"`
	// Enabled reports whether synchronization and background polling are active.
	Enabled bool `json:"enabled"`
	// PollIntervalSeconds reports automatic background poll cadence in seconds (0 = manual only).
	PollIntervalSeconds int32 `json:"poll_interval_seconds"`
	// LastTestedAt records when the connection was last tested against upstream.
	LastTestedAt *time.Time `json:"last_tested_at,omitempty"`
	// LastError carries the redacted error from the last failed connectivity check.
	LastError string `json:"last_error"`
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`
	// UpdatedAt is the UTC last-modification timestamp.
	UpdatedAt time.Time `json:"updated_at"`
}

// ProjectBinding links a single Flowsk logical project to an external tracker list with
// bidirectional status mappings and incremental synchronization cursor state.
type ProjectBinding struct {
	// ID uniquely identifies this project-to-list binding.
	ID uuid.UUID
	// WorkspaceID owns both the project and this binding.
	WorkspaceID uuid.UUID
	// ProjectID identifies the target Flowsk logical project.
	ProjectID uuid.UUID
	// ConnectionID references the parent workspace tracker connection supplying credentials.
	ConnectionID uuid.UUID
	// Provider identifies the external tracker backend.
	Provider ProviderKind
	// ScopeKind defines whether this binding tracks one list or all lists/sprints in a folder.
	ScopeKind BindingScope
	// ExternalTeamID stores the upstream ClickUp Team/Workspace ID.
	ExternalTeamID string
	// ExternalSpaceID stores the upstream ClickUp Space ID.
	ExternalSpaceID string
	// ExternalSpaceName caches the upstream Space display name.
	ExternalSpaceName string
	// ExternalFolderID stores the upstream ClickUp Folder ID (required for folder scope; optional for list scope).
	ExternalFolderID string
	// ExternalFolderName caches the optional upstream Folder display name.
	ExternalFolderName string
	// ExternalListID stores the upstream ClickUp List ID (required for list scope; empty for folder scope).
	ExternalListID string
	// ExternalListName caches the upstream List display name.
	ExternalListName string
	// SyncDirection configures pull-only import versus 2-way status synchronization.
	SyncDirection SyncDirection
	// OnlyAssignedToMe restricts pulls to upstream tasks assigned to the authenticated user.
	OnlyAssignedToMe bool
	// IncludeClosed determines whether closed/completed upstream tasks are fetched during sync.
	IncludeClosed bool
	// AutoArchiveUpstream archives synced Flowsk tasks when their upstream list or task is archived.
	AutoArchiveUpstream bool
	// StatusMapping stores explicit upstream<->Flowsk status translations.
	StatusMapping StatusMapping
	// LastCursorMS stores the high-water Unix millisecond updated timestamp from the last pull.
	LastCursorMS int64
	// SyncState stores per-list cursors, known list names, and task-to-list ownership across syncs.
	SyncState BindingSyncState
	// LastSyncedAt records when the last synchronization run finished.
	LastSyncedAt *time.Time
	// LastSyncStatus holds the outcome status of the last run ("idle", "ok", or "error").
	LastSyncStatus SyncStatus
	// LastSyncSummary stores the persisted outcome summary from the last run.
	LastSyncSummary *SyncRunSummary
	// LastSyncError holds the redacted failure description when LastSyncStatus is SyncStatusError.
	LastSyncError string
	// Enabled toggles active synchronization for this binding.
	Enabled bool
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC last-modification timestamp.
	UpdatedAt time.Time
	// DeletedAt marks soft deletion when non-nil.
	DeletedAt *time.Time
}

// Clone returns a defensive deep copy of ProjectBinding.
func (b ProjectBinding) Clone() ProjectBinding {
	out := b
	out.StatusMapping = b.StatusMapping.Clone()
	out.SyncState = b.SyncState.Clone()
	if b.LastSyncedAt != nil {
		t := b.LastSyncedAt.UTC()
		out.LastSyncedAt = &t
	}
	if b.LastSyncSummary != nil {
		s := b.LastSyncSummary.Clone()
		out.LastSyncSummary = &s
	}
	if b.DeletedAt != nil {
		d := b.DeletedAt.UTC()
		out.DeletedAt = &d
	}
	return out
}

// SyncItemOutcome records the per-task result produced during a synchronization run.
type SyncItemOutcome struct {
	// TaskKey holds the Flowsk human-readable task key (for example, "CORE-12"), if known.
	TaskKey string `json:"task_key,omitempty"`
	// ExternalID holds the canonical Flowsk external_id (for example, "CU-869abc").
	ExternalID string `json:"external_id,omitempty"`
	// ExternalURL holds the validated upstream deep link to the external task.
	ExternalURL string `json:"external_url,omitempty"`
	// Title summarizes the affected task title.
	Title string `json:"title,omitempty"`
	// Action classifies what happened ("created", "updated", "pushed", "drifted", "skipped", "error").
	Action string `json:"action"`
	// Reason provides a clear human/agent explanation (especially for "skipped" or "error" items).
	Reason string `json:"reason,omitempty"`
}

// SyncRunSummary reports aggregate counters and sample item outcomes for a binding or multi-binding sync run.
type SyncRunSummary struct {
	// BindingID identifies the synchronized project binding when scoped to one binding.
	BindingID uuid.UUID `json:"binding_id,omitempty"`
	// ProjectID identifies the target Flowsk project when scoped to one binding/project.
	ProjectID uuid.UUID `json:"project_id,omitempty"`
	// Provider identifies the external tracker backend.
	Provider ProviderKind `json:"provider,omitempty"`
	// DryRun reports whether the run executed as a non-mutating simulation.
	DryRun bool `json:"dry_run,omitempty"`
	// Fetched counts upstream tasks retrieved matching incremental cursor and filter parameters.
	Fetched int32 `json:"fetched"`
	// Created counts new Flowsk tasks imported from upstream.
	Created int32 `json:"created"`
	// Updated counts existing Flowsk tasks whose status or metadata updated from upstream.
	Updated int32 `json:"updated"`
	// Pushed counts Flowsk status transitions pushed upstream via 2-way status sync.
	Pushed int32 `json:"pushed"`
	// Drifted counts existing Flowsk tasks flagged because upstream prose changed while preserving local specs.
	Drifted int32 `json:"drifted"`
	// Skipped counts tasks skipped safely (for example, active ClaimLease, blocker precondition, or unmapped status).
	Skipped int32 `json:"skipped"`
	// Errors counts per-task errors encountered without aborting unaffected items.
	Errors int32 `json:"errors"`
	// QuestionRepliesSynced counts newly discovered external replies synced onto submitted questions.
	QuestionRepliesSynced int32 `json:"question_replies_synced,omitempty"`
	// Archived counts synced Flowsk tasks automatically archived because their upstream list or task was archived.
	Archived int32 `json:"archived,omitempty"`
	// StartedAt records the UTC start timestamp of the synchronization run.
	StartedAt time.Time `json:"started_at"`
	// CompletedAt records the UTC completion timestamp of the synchronization run.
	CompletedAt time.Time `json:"completed_at"`
	// Items holds bounded item-level outcome details from the synchronization pass.
	Items []SyncItemOutcome `json:"items,omitempty"`
}

// Clone returns a defensive copy of SyncRunSummary including a cloned Items slice.
func (s SyncRunSummary) Clone() SyncRunSummary {
	out := s
	out.Items = slices.Clone(s.Items)
	return out
}

// EncodeSyncSummaryJSON serializes SyncRunSummary cleanly as JSON (`{}` when nil).
func EncodeSyncSummaryJSON(s *SyncRunSummary) string {
	if s == nil {
		return "{}"
	}
	b, err := json.Marshal(s)
	if err != nil || len(b) == 0 {
		return "{}"
	}
	return string(b)
}

// DecodeSyncSummaryJSON decodes a persisted last_sync_summary_json string into *SyncRunSummary.
func DecodeSyncSummaryJSON(raw string) *SyncRunSummary {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "{}" {
		return nil
	}
	var out SyncRunSummary
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return &out
}

// ExternalUser describes an authenticated external tracker account returned during credential verification.
type ExternalUser struct {
	// ID holds the provider-native user identifier string.
	ID string `json:"id"`
	// Username holds the provider display handle or username.
	Username string `json:"username"`
	// Email holds the optional account email address reported by the provider.
	Email string `json:"email,omitempty"`
	// Color holds an optional hex avatar accent color returned by ClickUp.
	Color string `json:"color,omitempty"`
}

// ExternalStatusOption describes one status configured on an external tracker list/workflow.
type ExternalStatusOption struct {
	// Name is the exact upstream status label (for example, "in progress").
	Name string `json:"name"`
	// Type classifies the status semantics upstream (for example, "open", "custom", "closed", "done").
	Type string `json:"type"`
	// Color stores an optional hex badge color returned by ClickUp.
	Color string `json:"color,omitempty"`
	// OrderIndex reflects upstream column display ordering.
	OrderIndex int32 `json:"order_index"`
}

// ExternalList represents a selectable external tracker list (for example, a ClickUp List) and its statuses.
type ExternalList struct {
	// ID holds the provider-native list identifier.
	ID string `json:"id"`
	// Name holds the human-readable list name.
	Name string `json:"name"`
	// Statuses lists available upstream workflow statuses on this list in order.
	Statuses []ExternalStatusOption `json:"statuses,omitempty"`
	// Archived reports whether this upstream list is currently archived.
	Archived bool `json:"archived,omitempty"`
}

// ExternalFolder represents a container folder inside an external Space grouping lists.
type ExternalFolder struct {
	// ID holds the provider-native folder identifier.
	ID string `json:"id"`
	// Name holds the human-readable folder name.
	Name string `json:"name"`
	// Lists holds the lists belonging to this folder.
	Lists []ExternalList `json:"lists,omitempty"`
}

// ExternalSpace represents a Space inside an external Team containing folders and folderless lists.
type ExternalSpace struct {
	// ID holds the provider-native space identifier.
	ID string `json:"id"`
	// Name holds the human-readable space name.
	Name string `json:"name"`
	// Folders holds the folders inside this space.
	Folders []ExternalFolder `json:"folders,omitempty"`
	// FolderlessLists holds top-level lists directly inside this space outside folders.
	FolderlessLists []ExternalList `json:"folderless_lists,omitempty"`
}

// ExternalTeam represents an upstream workspace/team returned by the provider.
type ExternalTeam struct {
	// ID holds the provider-native team/workspace identifier.
	ID string `json:"id"`
	// Name holds the human-readable team/workspace name.
	Name string `json:"name"`
	// Color holds an optional accent color from ClickUp.
	Color string `json:"color,omitempty"`
	// Spaces holds discovered spaces when hierarchy discovery expands this team.
	Spaces []ExternalSpace `json:"spaces,omitempty"`
}

// ExternalHierarchy bundles the authenticated user and discovered workspace/space/folder/list tree.
type ExternalHierarchy struct {
	// User identifies the authenticated external tracker account.
	User ExternalUser `json:"user"`
	// Teams lists discovered teams/workspaces and their nested hierarchy.
	Teams []ExternalTeam `json:"teams"`
}

// ExternalTask represents one normalized task fetched from an external tracker list.
type ExternalTask struct {
	// ID is the raw upstream task identifier (for example, ClickUp "869abc").
	ID string
	// CustomID holds an optional custom task identifier if enabled upstream.
	CustomID string
	// Name holds the upstream task title.
	Name string
	// Description holds upstream Markdown or plain-text description used strictly for initial import
	// and SHA-256 drift detection (never persisted as duplicate raw external columns).
	Description string
	// URL holds the validated HTTP/HTTPS deep link to open the task upstream.
	URL string
	// StatusName holds the raw upstream status label (for example, "in progress").
	StatusName string
	// StatusType holds the upstream status semantic category ("open", "custom", "closed", "done").
	StatusType string
	// ListID identifies the upstream list containing this task.
	ListID string
	// ParentID holds an optional upstream parent task ID for subtasks.
	ParentID string
	// Priority maps upstream priority onto Flowsk's unified 0..4 scale (0=None, 1=Urgent..4=Low).
	Priority int32
	// Tags holds upstream tag names normalized as strings.
	Tags []string
	// AssigneeIDs lists upstream assignee user ID strings.
	AssigneeIDs []string
	// CreatedAt holds the UTC creation timestamp reported upstream.
	CreatedAt time.Time
	// UpdatedAt holds the UTC last-updated timestamp reported upstream.
	UpdatedAt time.Time
	// Closed reports whether upstream classifies this task in a closed/done status.
	Closed bool
	// Archived reports whether upstream has explicitly archived this task.
	Archived bool
}

// ListTasksOptions configures incremental, filtered fetching of tasks from an upstream list.
type ListTasksOptions struct {
	// ListID identifies the upstream list to query.
	ListID string
	// IncludeClosed includes closed/completed upstream tasks when true.
	IncludeClosed bool
	// Archived requests archived upstream tasks when true (ClickUp returns archived tasks separately from active tasks).
	Archived bool
	// Subtasks includes subtasks in the upstream list query when true.
	Subtasks bool
	// DateUpdatedGT filters for tasks updated strictly after this Unix millisecond timestamp (0 = fetch all).
	DateUpdatedGT int64
	// Assignees optionally restricts returned tasks to matching upstream user IDs.
	Assignees []string
	// MaxPages bounds pagination safety (defaults to 50 pages when <= 0).
	MaxPages int
}

// ExternalComment models a top-level comment returned after posting to an external tracker task.
type ExternalComment struct {
	// ID is the provider-native comment identifier.
	ID string
	// TaskID is the provider-native task identifier owning the comment.
	TaskID string
	// Body is the posted comment text.
	Body string
	// CreatedAt records the UTC timestamp reported by the provider when available.
	CreatedAt time.Time
}

// ExternalCommentReply models a single reply inside an external tracker comment thread.
type ExternalCommentReply struct {
	// ID is the provider-native reply identifier.
	ID string
	// AuthorID is the provider-native author user identifier string.
	AuthorID string
	// AuthorName is the human-readable author username or email.
	AuthorName string
	// Body is the plain-text or Markdown reply text.
	Body string
	// CreatedAt records the UTC creation timestamp reported by the provider.
	CreatedAt time.Time
}

// ComputeContentHash normalizes line endings (CRLF -> LF), trims trailing whitespace,
// and computes a lowercase hex SHA-256 digest of `title + "\n\n" + description`
// so upstream prose changes can be detected without overwriting local Flowsk specs.
func ComputeContentHash(title, description string) string {
	norm := func(s string) string {
		s = strings.ReplaceAll(s, "\r\n", "\n")
		s = strings.ReplaceAll(s, "\r", "\n")
		return strings.TrimRight(s, " \t\n")
	}
	normTitle := strings.TrimSpace(norm(title))
	normDesc := norm(description)
	sum := sha256.Sum256([]byte(normTitle + "\n\n" + normDesc))
	return hex.EncodeToString(sum[:])
}

// MaskToken redacts an API token for safe display (for example, "pk_123456_ABCDEF99" -> "pk_...EF99").
// Tokens shorter than 8 runes mask to "****"; empty input returns "".
func MaskToken(token string) string {
	trimmed := strings.TrimSpace(token)
	if trimmed == "" {
		return ""
	}
	runes := []rune(trimmed)
	if len(runes) < 8 {
		return "****"
	}
	suffix := string(runes[len(runes)-4:])
	if strings.HasPrefix(trimmed, "pk_") {
		return "pk_..." + suffix
	}
	return string(runes[:3]) + "..." + suffix
}
