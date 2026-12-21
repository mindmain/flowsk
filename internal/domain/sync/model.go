// Package sync implements pure domain models, deterministic cross-dialect
// canonicalization and SHA-256 drift fingerprinting, entity-level diffing, and
// atomic peer-to-peer mirror sync orchestration across Flowsk instances.
//
// Architectural Invariants:
//   - Zero Transport & Driver Imports: Pure standard-library Go plus domain
//     primitives (`errs`, `tx`) and `github.com/google/uuid`.
//   - Cross-Dialect Determinism: Timestamps are canonicalized to UTC millisecond
//     precision, JSON payloads (`capabilities_json`, `metadata_json`) are normalized
//     to sorted-key compact JSON, and all collections are sorted deterministically
//     so identical logical state in SQLite and PostgreSQL yields the exact same
//     SHA-256 fingerprint.
//   - Excluded Local State: `audit_logs`, `dsl_execution_batches`, `local_paths.json`,
//     and `config.yaml` are never exported, fingerprinted, or overwritten across peers,
//     and each node's permanent `instance_id` is strictly immutable.
package sync

import (
	"cmp"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/google/uuid"
)

const (
	// TimestampLayout is the canonical UTC millisecond ISO-8601 layout used for
	// deterministic cross-dialect fingerprinting.
	TimestampLayout = "2006-01-02T15:04:05.000Z"

	// MaxSnapshotEntities bounds the total number of relational rows accepted in
	// one ImportSnapshot call to protect server memory and transaction bounds.
	MaxSnapshotEntities = 100000

	// MaxSnapshotMarkdownBytes bounds total UTF-8 Markdown payload bytes accepted
	// across project_docs and task_docs in one ImportSnapshot call (64 MiB).
	MaxSnapshotMarkdownBytes = 64 << 20

	// MaxDiffSampleKeys caps the number of sample diff identifiers collected in SyncDiffSummary.
	MaxDiffSampleKeys = 50
)

// DocKind identifies the mdstore collection owning a MarkdownDocRecord.
type DocKind string

const (
	// DocKindProject identifies an extended project Markdown document (`projects/<ws>/<id>.md`).
	DocKindProject DocKind = "project"

	// DocKindTask identifies an extended task Markdown document (`tasks/<ws>/<id>.md`).
	DocKindTask DocKind = "task"
)

// EntityCounts summarizes row counts across all 12 mirrored relational tables
// plus project and task Markdown documents stored in mdstore.
type EntityCounts struct {
	// Workspaces is the count of rows in `workspaces`.
	Workspaces int64
	// Actors is the count of rows in `actors`.
	Actors int64
	// Projects is the count of rows in `projects`.
	Projects int64
	// ProjectBindings is the count of rows in `project_bindings`.
	ProjectBindings int64
	// WorkflowStates is the count of rows in `workflow_states`.
	WorkflowStates int64
	// Labels is the count of rows in `labels`.
	Labels int64
	// Objectives is the count of rows in `objectives`.
	Objectives int64
	// Tasks is the count of rows in `tasks`.
	Tasks int64
	// TaskLabels is the count of rows in `task_labels`.
	TaskLabels int64
	// TaskRelations is the count of rows in `task_relations`.
	TaskRelations int64
	// TaskComments is the count of rows in `task_comments`.
	TaskComments int64
	// Questions is the count of rows in `questions`.
	Questions int64
	// QuestionTasks is the count of rows in `question_tasks`.
	QuestionTasks int64
	// ProjectDocs is the count of extended project Markdown files in mdstore.
	ProjectDocs int64
	// TaskDocs is the count of extended task Markdown files in mdstore.
	TaskDocs int64
}

// TotalSQL returns the sum of row counts across the 13 mirrored SQL tables.
func (c EntityCounts) TotalSQL() int64 {
	return c.Workspaces +
		c.Actors +
		c.Projects +
		c.ProjectBindings +
		c.WorkflowStates +
		c.Labels +
		c.Objectives +
		c.Tasks +
		c.TaskLabels +
		c.TaskRelations +
		c.TaskComments +
		c.Questions +
		c.QuestionTasks
}

// Total returns the sum across all 14 mirrored collections (12 SQL tables + 2 mdstore collections).
func (c EntityCounts) Total() int64 {
	return c.TotalSQL() + c.ProjectDocs + c.TaskDocs
}

// InstanceInfo describes a Flowsk node's permanent identity, latest peer sync
// provenance, and current mirrored entity counts.
type InstanceInfo struct {
	// InstanceID is the permanent immutable UUID of this Flowsk database node.
	InstanceID uuid.UUID

	// LastSyncedFromInstanceID is the optional UUID of the peer from the last sync import.
	LastSyncedFromInstanceID *uuid.UUID

	// LastSyncedAt is the optional UTC timestamp of the last sync import.
	LastSyncedAt *time.Time

	// CreatedAt is the UTC timestamp when InstanceID was minted.
	CreatedAt time.Time

	// UpdatedAt is the UTC timestamp of the latest instance metadata update.
	UpdatedAt time.Time

	// ServerVersion is the optional normalized version string of the server.
	ServerVersion string

	// ScopedWorkspaceID records the resolved workspace UUID when filtered by workspace_slug.
	ScopedWorkspaceID *uuid.UUID

	// Counts holds current counts across the 12 SQL tables and mdstore docs.
	Counts EntityCounts
}

// SyncFingerprint represents the deterministic cross-dialect SHA-256 hash and
// entity count summary for an instance or single workspace.
type SyncFingerprint struct {
	// InstanceID is the permanent immutable UUID of the fingerprinted instance.
	InstanceID uuid.UUID

	// WorkspaceSlug is the optional workspace slug scope (empty for full instance).
	WorkspaceSlug string

	// FingerprintSHA256 is the lowercase hex SHA-256 digest of the canonical snapshot.
	FingerprintSHA256 string

	// Counts holds entity counts across all 14 mirrored collections.
	Counts EntityCounts

	// GeneratedAt is the UTC timestamp when the fingerprint was calculated.
	GeneratedAt time.Time
}

// EntityDiffCounts holds created, updated, and deleted counts for a single collection.
type EntityDiffCounts struct {
	// Created is the count of records present in source and absent in target.
	Created int64
	// Updated is the count of records present in both with different canonical fields.
	Updated int64
	// Deleted is the count of records present in target scope and absent in source.
	Deleted int64
}

// SyncDiffSummary aggregates total and per-collection mutation counts between a
// source snapshot and a target instance.
type SyncDiffSummary struct {
	// Created is the sum of created records across all 14 collections.
	Created int64
	// Updated is the sum of updated records across all 14 collections.
	Updated int64
	// Deleted is the sum of deleted records across all 14 collections.
	Deleted int64
	// Workspaces breaks down workspace row diffs.
	Workspaces EntityDiffCounts
	// Actors breaks down actor row diffs.
	Actors EntityDiffCounts
	// Projects breaks down project row diffs.
	Projects EntityDiffCounts
	// ProjectBindings breaks down project_bindings row diffs.
	ProjectBindings EntityDiffCounts
	// WorkflowStates breaks down workflow_states row diffs.
	WorkflowStates EntityDiffCounts
	// Labels breaks down labels row diffs.
	Labels EntityDiffCounts
	// Objectives breaks down objectives row diffs.
	Objectives EntityDiffCounts
	// Tasks breaks down tasks row diffs.
	Tasks EntityDiffCounts
	// TaskLabels breaks down task_labels row diffs.
	TaskLabels EntityDiffCounts
	// TaskRelations breaks down task_relations row diffs.
	TaskRelations EntityDiffCounts
	// TaskComments breaks down task_comments row diffs.
	TaskComments EntityDiffCounts
	// Questions breaks down questions row diffs.
	Questions EntityDiffCounts
	// QuestionTasks breaks down question_tasks row diffs.
	QuestionTasks EntityDiffCounts
	// ProjectDocs breaks down project Markdown doc diffs.
	ProjectDocs EntityDiffCounts
	// TaskDocs breaks down task Markdown doc diffs.
	TaskDocs EntityDiffCounts
	// SampleKeys lists up to MaxDiffSampleKeys affected entity descriptors (+/~/-).
	SampleKeys []string
}

// HasChanges reports whether any created, updated, or deleted entities exist.
func (d SyncDiffSummary) HasChanges() bool {
	return d.Created > 0 || d.Updated > 0 || d.Deleted > 0
}

// DocRecord captures one workspace-scoped extended Markdown document in mdstore.
type DocRecord struct {
	// Kind identifies whether this document belongs to a project or a task.
	Kind DocKind

	// WorkspaceID is the owning tenant workspace UUID.
	WorkspaceID uuid.UUID

	// EntityID is the owning project or task UUID.
	EntityID uuid.UUID

	// Content is the UTF-8 Markdown document text.
	Content string

	// SHA256 is the lowercase hex SHA-256 digest of Content.
	SHA256 string
}

// WorkspaceRow mirrors a single row in the `workspaces` relational table.
type WorkspaceRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// Slug is the workspace URL/CLI slug.
	Slug string
	// Name is the workspace display name.
	Name string
	// Description holds raw text or lossless metadata envelope.
	Description string
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// ActorRow mirrors a single row in the `actors` relational table.
type ActorRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// Handle is the workspace-scoped actor handle.
	Handle string
	// DisplayName is the human-readable actor name.
	DisplayName string
	// Kind is `human` or `agent`.
	Kind string
	// HarnessHint identifies the optional agent harness.
	HarnessHint string
	// CapabilitiesJSON holds canonicalized JSON role/capability metadata.
	CapabilitiesJSON string
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// ProjectRow mirrors a single row in the `projects` relational table.
type ProjectRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// KeyPrefix is the uppercase task key prefix (e.g., `FLW`).
	KeyPrefix string
	// Slug is the workspace-scoped project slug.
	Slug string
	// Name is the project display name.
	Name string
	// Description holds raw text or lossless metadata envelope.
	Description string
	// Status is the project lifecycle status.
	Status string
	// IssueCounter is the monotonic sequence counter.
	IssueCounter int64
	// CreatedByActorID is the optional creator actor row UUID.
	CreatedByActorID *uuid.UUID
	// HasMarkdownDoc indicates whether an extended `<project_id>.md` file exists.
	HasMarkdownDoc bool
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// ProjectBindingRow mirrors a single row in the `project_bindings` DAG table.
type ProjectBindingRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// ParentProjectID is the macro project UUID.
	ParentProjectID uuid.UUID
	// ChildProjectID is the nested sub-project UUID.
	ChildProjectID uuid.UUID
	// ScopeSubpath is the optional relative repository subpath.
	ScopeSubpath string
	// CreatedByActorID is the optional creator actor row UUID.
	CreatedByActorID *uuid.UUID
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
}

// WorkflowStateRow mirrors a single row in the `workflow_states` table.
type WorkflowStateRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// ProjectID is the owning project UUID.
	ProjectID uuid.UUID
	// Name is the state column label.
	Name string
	// Category is the canonical category (`triage`, `backlog`, `unstarted`, `started`, `completed`, `canceled`).
	Category string
	// Position orders columns deterministically.
	Position int32
	// Color is the hex badge color.
	Color string
	// IsDefault marks the default state for new tasks.
	IsDefault bool
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// LabelRow mirrors a single row in the `labels` table.
type LabelRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// ProjectID is the optional owning project UUID (nil for workspace-global labels).
	ProjectID *uuid.UUID
	// Name is the label display name.
	Name string
	// Color is the hex color code.
	Color string
	// Description explains when to apply this label.
	Description string
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// ObjectiveRow mirrors a single row in the `objectives` table.
type ObjectiveRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// ProjectID is the owning project UUID.
	ProjectID uuid.UUID
	// ParentObjectiveID optionally links to a parent objective.
	ParentObjectiveID *uuid.UUID
	// Title is the concise objective title.
	Title string
	// Description holds raw text or lossless metadata envelope.
	Description string
	// Kind is `milestone`, `cycle`, or `goal`.
	Kind string
	// Status is the objective lifecycle status.
	Status string
	// StartsAt is the optional scheduled start time.
	StartsAt *time.Time
	// TargetDate is the optional target completion date.
	TargetDate *time.Time
	// GitBranch is the optional logical Git branch name associated with this objective.
	GitBranch string
	// CreatedByActorID is the optional creator actor row UUID.
	CreatedByActorID *uuid.UUID
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// TaskRow mirrors a single row in the `tasks` table.
type TaskRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// ProjectID is the owning project UUID.
	ProjectID uuid.UUID
	// ObjectiveID is the optional aligned objective UUID.
	ObjectiveID *uuid.UUID
	// ParentTaskID is the optional parent task UUID.
	ParentTaskID *uuid.UUID
	// StateID is the current workflow state UUID.
	StateID uuid.UUID
	// SequenceNumber is the 1-based monotonic per-project number.
	SequenceNumber int64
	// Identifier is the project-prefixed task key (e.g., `FLW-42`).
	Identifier string
	// Kind is `task`, `bug`, `feature`, `issue`, or `epic`.
	Kind string
	// Priority is the unified rank (0..4).
	Priority int32
	// Title is the concise task headline.
	Title string
	// Description holds raw text or lossless metadata envelope.
	Description string
	// AcceptanceCriteria holds raw text or encoded verification checklist.
	AcceptanceCriteria string
	// EstimatePoints holds optional story-point estimate.
	EstimatePoints *int32
	// ReporterActorID is the optional reporter actor row UUID.
	ReporterActorID *uuid.UUID
	// AssigneeActorID is the optional assignee actor row UUID.
	AssigneeActorID *uuid.UUID
	// ClaimedByActorID is the optional active lease holder actor row UUID.
	ClaimedByActorID *uuid.UUID
	// ClaimToken holds optional encoded optimistic lease token metadata.
	ClaimToken *string
	// ClaimExpiresAt holds optional UTC lease expiration timestamp.
	ClaimExpiresAt *time.Time
	// CompletedAt holds optional UTC completion timestamp.
	CompletedAt *time.Time
	// HasMarkdownDoc indicates whether an extended `<task_id>.md` file exists.
	HasMarkdownDoc bool
	// ExternalID holds optional project-scoped external tracker identifier.
	ExternalID *string
	// LastSignalAt holds optional UTC timestamp of the last agent/CLI/MCP activity signal.
	LastSignalAt *time.Time
	// ExternalProvider holds optional normalized upstream tracker provider slug (for example, "clickup").
	ExternalProvider *string
	// ExternalURL holds optional validated HTTP/HTTPS deep link pointing to the upstream task.
	ExternalURL *string
	// ExternalStatus holds optional cached raw status label observed on the upstream tracker.
	ExternalStatus *string
	// ExternalUpdatedAt holds optional UTC timestamp when the upstream tracker last modified the task.
	ExternalUpdatedAt *time.Time
	// LastSyncedAt holds optional UTC timestamp of the last completed external synchronization pass.
	LastSyncedAt *time.Time
	// ExternalContentHash holds optional lowercase SHA-256 digest of upstream title and description.
	ExternalContentHash *string
	// ExternalUpstreamDrifted marks whether upstream content drifted since import.
	ExternalUpstreamDrifted bool
	// GitBranch is the optional logical Git branch name associated with this task.
	GitBranch string
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// TaskLabelRow mirrors a single row in the `task_labels` join table.
type TaskLabelRow struct {
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// TaskID is the target task UUID.
	TaskID uuid.UUID
	// LabelID is the attached label UUID.
	LabelID uuid.UUID
	// CreatedAt is the UTC attachment timestamp.
	CreatedAt time.Time
}

// TaskRelationRow mirrors a single row in the `task_relations` edge table.
type TaskRelationRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// SourceTaskID is the origin task UUID.
	SourceTaskID uuid.UUID
	// TargetTaskID is the destination task UUID.
	TargetTaskID uuid.UUID
	// RelationType is `blocks`, `duplicates`, or `relates_to`.
	RelationType string
	// CreatedByActorID is the optional creator actor row UUID.
	CreatedByActorID *uuid.UUID
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
}

// TaskCommentRow mirrors a single row in the `task_comments` table.
type TaskCommentRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// TaskID is the parent task UUID.
	TaskID uuid.UUID
	// AuthorActorID is the authoring actor row UUID.
	AuthorActorID uuid.UUID
	// Kind is `comment`, `blocker_report`, `handoff`, or `resolution`.
	Kind string
	// Body is the Markdown comment content.
	Body string
	// MetadataJSON holds canonicalized JSON comment metadata.
	MetadataJSON string
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// QuestionRow mirrors a single row in the `questions` table.
type QuestionRow struct {
	// ID is the primary key UUID.
	ID uuid.UUID
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// ProjectID is the owning project UUID.
	ProjectID uuid.UUID
	// ObjectiveID optionally links to an objective.
	ObjectiveID *uuid.UUID
	// TaskID optionally links to a task.
	TaskID *uuid.UUID
	// SequenceNumber is the 1-based monotonic per-project sequence integer.
	SequenceNumber int64
	// Identifier is the immutable compact key (e.g., `FLW-Q12`).
	Identifier string
	// Title is the concise question headline.
	Title string
	// Context is the Markdown background context.
	Context string
	// Status is `open`, `submitted`, `answered`, or `dismissed`.
	Status string
	// PriorityRank is urgency rank (0..4).
	PriorityRank int32
	// Answer is the authoritative answer or dismissal rationale.
	Answer string
	// AnswerMode is `text`, `single_select`, or `multi_select`.
	AnswerMode string
	// OptionsJSON holds the canonicalized JSON array of structured options.
	OptionsJSON string
	// AllowCustomAnswer indicates whether custom notes/answers are permitted.
	AllowCustomAnswer bool
	// SelectedOptionIDsJSON holds the canonicalized JSON array of selected option IDs.
	SelectedOptionIDsJSON string
	// AskedByActorID is the optional asking actor row UUID.
	AskedByActorID *uuid.UUID
	// AnsweredByActorID is the optional answering actor row UUID.
	AnsweredByActorID *uuid.UUID
	// AnsweredAt is the optional UTC resolution timestamp.
	AnsweredAt *time.Time
	// SubmittedAt is the optional UTC timestamp when marked externally submitted.
	SubmittedAt *time.Time
	// SubmittedNote holds the optional external tracking reference note.
	SubmittedNote string
	// ExternalProvider identifies the linked external tracker provider (for example, "clickup").
	ExternalProvider string
	// ExternalTaskID identifies the upstream task hosting the published question comment.
	ExternalTaskID string
	// ExternalCommentID identifies the top-level upstream comment thread root.
	ExternalCommentID string
	// ExternalCommentURL holds the optional upstream task/comment link.
	ExternalCommentURL string
	// ExternalRepliesJSON holds the canonicalized JSON array of synchronized external replies.
	ExternalRepliesJSON string
	// ExternalLastSyncedAt holds the optional UTC timestamp of the last reply sync.
	ExternalLastSyncedAt *time.Time
	// GitBranch is the optional logical Git branch name associated with this question.
	GitBranch string
	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt is the UTC modification timestamp.
	UpdatedAt time.Time
	// DeletedAt is the optional UTC soft-deletion timestamp.
	DeletedAt *time.Time
}

// QuestionTaskRow mirrors a single row in the `question_tasks` join table.
type QuestionTaskRow struct {
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID uuid.UUID
	// QuestionID is the linked question UUID.
	QuestionID uuid.UUID
	// TaskID is the linked task UUID.
	TaskID uuid.UUID
	// CreatedAt is the UTC link creation timestamp.
	CreatedAt time.Time
}

// InstanceSnapshot captures the complete canonical state of a Flowsk instance (or
// single workspace) across all 13 mirrored tables and mdstore Markdown files.
type InstanceSnapshot struct {
	// InstanceID is the permanent immutable UUID of the source Flowsk node.
	InstanceID uuid.UUID
	// WorkspaceSlug is the optional workspace slug scope (empty for full instance).
	WorkspaceSlug string
	// FingerprintSHA256 is the deterministic SHA-256 hex digest of the canonical payload.
	FingerprintSHA256 string
	// ExportedAt is the UTC timestamp when the snapshot was exported.
	ExportedAt time.Time
	// Counts summarizes entity counts across all 14 collections.
	Counts EntityCounts
	// Workspaces holds exported `workspaces` rows.
	Workspaces []WorkspaceRow
	// Actors holds exported `actors` rows.
	Actors []ActorRow
	// Projects holds exported `projects` rows.
	Projects []ProjectRow
	// ProjectBindings holds exported `project_bindings` rows.
	ProjectBindings []ProjectBindingRow
	// WorkflowStates holds exported `workflow_states` rows.
	WorkflowStates []WorkflowStateRow
	// Labels holds exported `labels` rows.
	Labels []LabelRow
	// Objectives holds exported `objectives` rows.
	Objectives []ObjectiveRow
	// Tasks holds exported `tasks` rows.
	Tasks []TaskRow
	// TaskLabels holds exported `task_labels` rows.
	TaskLabels []TaskLabelRow
	// TaskRelations holds exported `task_relations` rows.
	TaskRelations []TaskRelationRow
	// TaskComments holds exported `task_comments` rows.
	TaskComments []TaskCommentRow
	// Questions holds exported `questions` rows.
	Questions []QuestionRow
	// QuestionTasks holds exported `question_tasks` rows.
	QuestionTasks []QuestionTaskRow
	// ProjectDocs holds exported project Markdown files from mdstore.
	ProjectDocs []DocRecord
	// TaskDocs holds exported task Markdown files from mdstore.
	TaskDocs []DocRecord
}

// ImportOptions configures peer mirror import scoping and simulation mode.
type ImportOptions struct {
	// WorkspaceSlug optionally restricts mirroring to one workspace slug on both peers.
	WorkspaceSlug string
	// DryRun simulates the import inside a rolled-back transaction without touching mdstore.
	DryRun bool
}

// ImportResult describes the outcome, diff, and fingerprints of an ImportSnapshot run.
type ImportResult struct {
	// TargetInstanceID is the permanent immutable instance_id of the target node.
	TargetInstanceID uuid.UUID
	// SourceInstanceID is the permanent immutable instance_id of the source node.
	SourceInstanceID uuid.UUID
	// SourceFingerprintSHA256 is the SHA-256 digest of the normalized source snapshot.
	SourceFingerprintSHA256 string
	// TargetFingerprintBeforeSHA256 is the SHA-256 digest of target scope before import.
	TargetFingerprintBeforeSHA256 string
	// TargetFingerprintAfterSHA256 is the SHA-256 digest of target scope after import.
	TargetFingerprintAfterSHA256 string
	// Diff captures created/updated/deleted counts across all 14 collections.
	Diff SyncDiffSummary
	// DryRun reports whether the import was rolled back without persistence changes.
	DryRun bool
	// Applied reports whether changes were committed to SQL and mdstore.
	Applied bool
	// ImportedAt is the UTC timestamp when the import completed or was simulated.
	ImportedAt time.Time
}

// Clone returns a deep copy of InstanceSnapshot with independent slices and pointers.
func (s InstanceSnapshot) Clone() InstanceSnapshot {
	out := s
	out.ExportedAt = CanonicalizeTime(s.ExportedAt)
	out.Workspaces = cloneSliceWith(s.Workspaces, func(r WorkspaceRow) WorkspaceRow {
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.Actors = cloneSliceWith(s.Actors, func(r ActorRow) ActorRow {
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.Projects = cloneSliceWith(s.Projects, func(r ProjectRow) ProjectRow {
		r.CreatedByActorID = cloneUUIDPtr(r.CreatedByActorID)
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.ProjectBindings = cloneSliceWith(s.ProjectBindings, func(r ProjectBindingRow) ProjectBindingRow {
		r.CreatedByActorID = cloneUUIDPtr(r.CreatedByActorID)
		return r
	})
	out.WorkflowStates = cloneSliceWith(s.WorkflowStates, func(r WorkflowStateRow) WorkflowStateRow {
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.Labels = cloneSliceWith(s.Labels, func(r LabelRow) LabelRow {
		r.ProjectID = cloneUUIDPtr(r.ProjectID)
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.Objectives = cloneSliceWith(s.Objectives, func(r ObjectiveRow) ObjectiveRow {
		r.ParentObjectiveID = cloneUUIDPtr(r.ParentObjectiveID)
		r.StartsAt = cloneTimePtr(r.StartsAt)
		r.TargetDate = cloneTimePtr(r.TargetDate)
		r.CreatedByActorID = cloneUUIDPtr(r.CreatedByActorID)
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.Tasks = cloneSliceWith(s.Tasks, func(r TaskRow) TaskRow {
		r.ObjectiveID = cloneUUIDPtr(r.ObjectiveID)
		r.ParentTaskID = cloneUUIDPtr(r.ParentTaskID)
		r.EstimatePoints = cloneInt32Ptr(r.EstimatePoints)
		r.ReporterActorID = cloneUUIDPtr(r.ReporterActorID)
		r.AssigneeActorID = cloneUUIDPtr(r.AssigneeActorID)
		r.ClaimedByActorID = cloneUUIDPtr(r.ClaimedByActorID)
		r.ClaimToken = cloneStringPtr(r.ClaimToken)
		r.ClaimExpiresAt = cloneTimePtr(r.ClaimExpiresAt)
		r.CompletedAt = cloneTimePtr(r.CompletedAt)
		r.ExternalID = cloneStringPtr(r.ExternalID)
		r.LastSignalAt = cloneTimePtr(r.LastSignalAt)
		r.ExternalProvider = cloneStringPtr(r.ExternalProvider)
		r.ExternalURL = cloneStringPtr(r.ExternalURL)
		r.ExternalStatus = cloneStringPtr(r.ExternalStatus)
		r.ExternalUpdatedAt = cloneTimePtr(r.ExternalUpdatedAt)
		r.LastSyncedAt = cloneTimePtr(r.LastSyncedAt)
		r.ExternalContentHash = cloneStringPtr(r.ExternalContentHash)
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.TaskLabels = slices.Clone(s.TaskLabels)
	out.TaskRelations = cloneSliceWith(s.TaskRelations, func(r TaskRelationRow) TaskRelationRow {
		r.CreatedByActorID = cloneUUIDPtr(r.CreatedByActorID)
		return r
	})
	out.TaskComments = cloneSliceWith(s.TaskComments, func(r TaskCommentRow) TaskCommentRow {
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.Questions = cloneSliceWith(s.Questions, func(r QuestionRow) QuestionRow {
		r.ObjectiveID = cloneUUIDPtr(r.ObjectiveID)
		r.TaskID = cloneUUIDPtr(r.TaskID)
		r.AskedByActorID = cloneUUIDPtr(r.AskedByActorID)
		r.AnsweredByActorID = cloneUUIDPtr(r.AnsweredByActorID)
		r.AnsweredAt = cloneTimePtr(r.AnsweredAt)
		r.SubmittedAt = cloneTimePtr(r.SubmittedAt)
		r.ExternalLastSyncedAt = cloneTimePtr(r.ExternalLastSyncedAt)
		r.DeletedAt = cloneTimePtr(r.DeletedAt)
		return r
	})
	out.QuestionTasks = slices.Clone(s.QuestionTasks)
	out.ProjectDocs = slices.Clone(s.ProjectDocs)
	out.TaskDocs = slices.Clone(s.TaskDocs)
	return out
}

// ComputeCounts computes EntityCounts directly from snap's slices.
func (s InstanceSnapshot) ComputeCounts() EntityCounts {
	return EntityCounts{
		Workspaces:      int64(len(s.Workspaces)),
		Actors:          int64(len(s.Actors)),
		Projects:        int64(len(s.Projects)),
		ProjectBindings: int64(len(s.ProjectBindings)),
		WorkflowStates:  int64(len(s.WorkflowStates)),
		Labels:          int64(len(s.Labels)),
		Objectives:      int64(len(s.Objectives)),
		Tasks:           int64(len(s.Tasks)),
		TaskLabels:      int64(len(s.TaskLabels)),
		TaskRelations:   int64(len(s.TaskRelations)),
		TaskComments:    int64(len(s.TaskComments)),
		Questions:       int64(len(s.Questions)),
		QuestionTasks:   int64(len(s.QuestionTasks)),
		ProjectDocs:     int64(len(s.ProjectDocs)),
		TaskDocs:        int64(len(s.TaskDocs)),
	}
}

// CanonicalizeTime normalizes t to UTC millisecond precision (zero stays zero).
func CanonicalizeTime(t time.Time) time.Time {
	if t.IsZero() {
		return time.Time{}
	}
	return t.UTC().Truncate(time.Millisecond)
}

// CanonicalizeTimePtr normalizes an optional timestamp pointer to UTC millisecond precision.
func CanonicalizeTimePtr(t *time.Time) *time.Time {
	if t == nil || t.IsZero() {
		return nil
	}
	c := t.UTC().Truncate(time.Millisecond)
	return &c
}

// FormatCanonicalTime formats t in fixed-width UTC millisecond ISO-8601 format.
func FormatCanonicalTime(t time.Time) string {
	if t.IsZero() {
		return ""
	}
	return t.UTC().Truncate(time.Millisecond).Format(TimestampLayout)
}

// FormatCanonicalTimePtr formats an optional timestamp pointer, returning nil when unset or zero.
func FormatCanonicalTimePtr(t *time.Time) *string {
	if t == nil || t.IsZero() {
		return nil
	}
	s := FormatCanonicalTime(*t)
	return &s
}

// CanonicalizeJSON parses raw JSON (SQLite TEXT or PostgreSQL JSONB) and
// re-serializes it compactly with sorted object keys so whitespace and key-order
// differences between dialects never alter fingerprints.
func CanonicalizeJSON(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "{}"
	}
	dec := json.NewDecoder(strings.NewReader(trimmed))
	dec.UseNumber()
	var val any
	if err := dec.Decode(&val); err != nil || val == nil {
		if trimmed == "null" {
			return "{}"
		}
		return trimmed
	}
	if dec.More() {
		return trimmed
	}
	out, err := json.Marshal(val)
	if err != nil {
		return trimmed
	}
	return string(out)
}

// ComputeSHA256Hex returns the lowercase hexadecimal SHA-256 digest of content.
func ComputeSHA256Hex(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

// NormalizeSnapshot returns a deep copy of snap with all timestamps truncated to
// UTC millisecond precision, all JSON fields canonicalized, all document SHA-256
// checksums populated, every collection sorted deterministically by primary key,
// Counts updated, and FingerprintSHA256 recomputed.
func NormalizeSnapshot(snap InstanceSnapshot) InstanceSnapshot {
	out := snap.Clone()

	for i := range out.Workspaces {
		out.Workspaces[i].CreatedAt = CanonicalizeTime(out.Workspaces[i].CreatedAt)
		out.Workspaces[i].UpdatedAt = CanonicalizeTime(out.Workspaces[i].UpdatedAt)
		out.Workspaces[i].DeletedAt = CanonicalizeTimePtr(out.Workspaces[i].DeletedAt)
	}
	slices.SortFunc(out.Workspaces, func(a, b WorkspaceRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.Actors {
		out.Actors[i].CapabilitiesJSON = CanonicalizeJSON(out.Actors[i].CapabilitiesJSON)
		out.Actors[i].CreatedAt = CanonicalizeTime(out.Actors[i].CreatedAt)
		out.Actors[i].UpdatedAt = CanonicalizeTime(out.Actors[i].UpdatedAt)
		out.Actors[i].DeletedAt = CanonicalizeTimePtr(out.Actors[i].DeletedAt)
	}
	slices.SortFunc(out.Actors, func(a, b ActorRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.Projects {
		out.Projects[i].CreatedAt = CanonicalizeTime(out.Projects[i].CreatedAt)
		out.Projects[i].UpdatedAt = CanonicalizeTime(out.Projects[i].UpdatedAt)
		out.Projects[i].DeletedAt = CanonicalizeTimePtr(out.Projects[i].DeletedAt)
	}
	slices.SortFunc(out.Projects, func(a, b ProjectRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.ProjectBindings {
		out.ProjectBindings[i].CreatedAt = CanonicalizeTime(out.ProjectBindings[i].CreatedAt)
		out.ProjectBindings[i].UpdatedAt = CanonicalizeTime(out.ProjectBindings[i].UpdatedAt)
	}
	slices.SortFunc(out.ProjectBindings, func(a, b ProjectBindingRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.WorkflowStates {
		out.WorkflowStates[i].CreatedAt = CanonicalizeTime(out.WorkflowStates[i].CreatedAt)
		out.WorkflowStates[i].UpdatedAt = CanonicalizeTime(out.WorkflowStates[i].UpdatedAt)
		out.WorkflowStates[i].DeletedAt = CanonicalizeTimePtr(out.WorkflowStates[i].DeletedAt)
	}
	slices.SortFunc(out.WorkflowStates, func(a, b WorkflowStateRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.Labels {
		out.Labels[i].CreatedAt = CanonicalizeTime(out.Labels[i].CreatedAt)
		out.Labels[i].UpdatedAt = CanonicalizeTime(out.Labels[i].UpdatedAt)
		out.Labels[i].DeletedAt = CanonicalizeTimePtr(out.Labels[i].DeletedAt)
	}
	slices.SortFunc(out.Labels, func(a, b LabelRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.Objectives {
		out.Objectives[i].StartsAt = CanonicalizeTimePtr(out.Objectives[i].StartsAt)
		out.Objectives[i].TargetDate = CanonicalizeTimePtr(out.Objectives[i].TargetDate)
		out.Objectives[i].CreatedAt = CanonicalizeTime(out.Objectives[i].CreatedAt)
		out.Objectives[i].UpdatedAt = CanonicalizeTime(out.Objectives[i].UpdatedAt)
		out.Objectives[i].DeletedAt = CanonicalizeTimePtr(out.Objectives[i].DeletedAt)
	}
	slices.SortFunc(out.Objectives, func(a, b ObjectiveRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.Tasks {
		out.Tasks[i].ClaimExpiresAt = CanonicalizeTimePtr(out.Tasks[i].ClaimExpiresAt)
		out.Tasks[i].CompletedAt = CanonicalizeTimePtr(out.Tasks[i].CompletedAt)
		out.Tasks[i].LastSignalAt = CanonicalizeTimePtr(out.Tasks[i].LastSignalAt)
		out.Tasks[i].ExternalUpdatedAt = CanonicalizeTimePtr(out.Tasks[i].ExternalUpdatedAt)
		out.Tasks[i].LastSyncedAt = CanonicalizeTimePtr(out.Tasks[i].LastSyncedAt)
		out.Tasks[i].CreatedAt = CanonicalizeTime(out.Tasks[i].CreatedAt)
		out.Tasks[i].UpdatedAt = CanonicalizeTime(out.Tasks[i].UpdatedAt)
		out.Tasks[i].DeletedAt = CanonicalizeTimePtr(out.Tasks[i].DeletedAt)
	}
	slices.SortFunc(out.Tasks, func(a, b TaskRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.TaskLabels {
		out.TaskLabels[i].CreatedAt = CanonicalizeTime(out.TaskLabels[i].CreatedAt)
	}
	slices.SortFunc(out.TaskLabels, func(a, b TaskLabelRow) int {
		if c := cmp.Compare(a.WorkspaceID.String(), b.WorkspaceID.String()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.TaskID.String(), b.TaskID.String()); c != 0 {
			return c
		}
		return cmp.Compare(a.LabelID.String(), b.LabelID.String())
	})

	for i := range out.TaskRelations {
		out.TaskRelations[i].CreatedAt = CanonicalizeTime(out.TaskRelations[i].CreatedAt)
	}
	slices.SortFunc(out.TaskRelations, func(a, b TaskRelationRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.TaskComments {
		out.TaskComments[i].MetadataJSON = CanonicalizeJSON(out.TaskComments[i].MetadataJSON)
		out.TaskComments[i].CreatedAt = CanonicalizeTime(out.TaskComments[i].CreatedAt)
		out.TaskComments[i].UpdatedAt = CanonicalizeTime(out.TaskComments[i].UpdatedAt)
		out.TaskComments[i].DeletedAt = CanonicalizeTimePtr(out.TaskComments[i].DeletedAt)
	}
	slices.SortFunc(out.TaskComments, func(a, b TaskCommentRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.Questions {
		out.Questions[i].ExternalRepliesJSON = canonicalizeSyncJSONArray(out.Questions[i].ExternalRepliesJSON)
		out.Questions[i].AnsweredAt = CanonicalizeTimePtr(out.Questions[i].AnsweredAt)
		out.Questions[i].SubmittedAt = CanonicalizeTimePtr(out.Questions[i].SubmittedAt)
		out.Questions[i].ExternalLastSyncedAt = CanonicalizeTimePtr(out.Questions[i].ExternalLastSyncedAt)
		out.Questions[i].CreatedAt = CanonicalizeTime(out.Questions[i].CreatedAt)
		out.Questions[i].UpdatedAt = CanonicalizeTime(out.Questions[i].UpdatedAt)
		out.Questions[i].DeletedAt = CanonicalizeTimePtr(out.Questions[i].DeletedAt)
	}
	slices.SortFunc(out.Questions, func(a, b QuestionRow) int {
		return cmp.Compare(a.ID.String(), b.ID.String())
	})

	for i := range out.QuestionTasks {
		out.QuestionTasks[i].CreatedAt = CanonicalizeTime(out.QuestionTasks[i].CreatedAt)
	}
	slices.SortFunc(out.QuestionTasks, func(a, b QuestionTaskRow) int {
		if c := cmp.Compare(a.WorkspaceID.String(), b.WorkspaceID.String()); c != 0 {
			return c
		}
		if c := cmp.Compare(a.QuestionID.String(), b.QuestionID.String()); c != 0 {
			return c
		}
		return cmp.Compare(a.TaskID.String(), b.TaskID.String())
	})

	for i := range out.ProjectDocs {
		out.ProjectDocs[i].Kind = DocKindProject
		out.ProjectDocs[i].SHA256 = ComputeSHA256Hex(out.ProjectDocs[i].Content)
	}
	slices.SortFunc(out.ProjectDocs, compareDocRecord)

	for i := range out.TaskDocs {
		out.TaskDocs[i].Kind = DocKindTask
		out.TaskDocs[i].SHA256 = ComputeSHA256Hex(out.TaskDocs[i].Content)
	}
	slices.SortFunc(out.TaskDocs, compareDocRecord)

	out.Counts = out.ComputeCounts()
	out.FingerprintSHA256 = computeNormalizedFingerprint(out)
	return out
}

func compareDocRecord(a, b DocRecord) int {
	if c := cmp.Compare(a.WorkspaceID.String(), b.WorkspaceID.String()); c != 0 {
		return c
	}
	return cmp.Compare(a.EntityID.String(), b.EntityID.String())
}

// ComputeFingerprint normalizes snap and computes its deterministic SHA-256 hex digest.
// InstanceID, WorkspaceSlug, ExportedAt, and FingerprintSHA256 are excluded so
// identical logical data across SQLite and PostgreSQL produces identical digests.
func ComputeFingerprint(snap InstanceSnapshot) string {
	return NormalizeSnapshot(snap).FingerprintSHA256
}

func computeNormalizedFingerprint(norm InstanceSnapshot) string {
	payload := buildCanonicalPayload(norm)
	raw, err := json.Marshal(payload)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:])
}

type canonicalSnapshotPayload struct {
	Workspaces      []canonicalWorkspace      `json:"workspaces"`
	Actors          []canonicalActor          `json:"actors"`
	Projects        []canonicalProject        `json:"projects"`
	ProjectBindings []canonicalProjectBinding `json:"project_bindings"`
	WorkflowStates  []canonicalWorkflowState  `json:"workflow_states"`
	Labels          []canonicalLabel          `json:"labels"`
	Objectives      []canonicalObjective      `json:"objectives"`
	Tasks           []canonicalTask           `json:"tasks"`
	TaskLabels      []canonicalTaskLabel      `json:"task_labels"`
	TaskRelations   []canonicalTaskRelation   `json:"task_relations"`
	TaskComments    []canonicalTaskComment    `json:"task_comments"`
	Questions       []canonicalQuestion       `json:"questions"`
	QuestionTasks   []canonicalQuestionTask   `json:"question_tasks"`
	ProjectDocs     []canonicalDoc            `json:"project_docs"`
	TaskDocs        []canonicalDoc            `json:"task_docs"`
}

type canonicalWorkspace struct {
	ID          string  `json:"id"`
	Slug        string  `json:"slug"`
	Name        string  `json:"name"`
	Description string  `json:"description"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	DeletedAt   *string `json:"deleted_at"`
}

type canonicalActor struct {
	ID               string  `json:"id"`
	WorkspaceID      string  `json:"workspace_id"`
	Handle           string  `json:"handle"`
	DisplayName      string  `json:"display_name"`
	Kind             string  `json:"kind"`
	HarnessHint      string  `json:"harness_hint"`
	CapabilitiesJSON string  `json:"capabilities_json"`
	CreatedAt        string  `json:"created_at"`
	UpdatedAt        string  `json:"updated_at"`
	DeletedAt        *string `json:"deleted_at"`
}

type canonicalProject struct {
	ID               string  `json:"id"`
	WorkspaceID      string  `json:"workspace_id"`
	KeyPrefix        string  `json:"key_prefix"`
	Slug             string  `json:"slug"`
	Name             string  `json:"name"`
	Description      string  `json:"description"`
	Status           string  `json:"status"`
	IssueCounter     int64   `json:"issue_counter"`
	CreatedByActorID *string `json:"created_by_actor_id"`
	HasMarkdownDoc   bool    `json:"has_markdown_doc"`
	CreatedAt        string  `json:"created_at"`
	UpdatedAt        string  `json:"updated_at"`
	DeletedAt        *string `json:"deleted_at"`
}

type canonicalProjectBinding struct {
	ID               string  `json:"id"`
	WorkspaceID      string  `json:"workspace_id"`
	ParentProjectID  string  `json:"parent_project_id"`
	ChildProjectID   string  `json:"child_project_id"`
	ScopeSubpath     string  `json:"scope_subpath"`
	CreatedByActorID *string `json:"created_by_actor_id"`
	CreatedAt        string  `json:"created_at"`
	UpdatedAt        string  `json:"updated_at"`
}

type canonicalWorkflowState struct {
	ID          string  `json:"id"`
	WorkspaceID string  `json:"workspace_id"`
	ProjectID   string  `json:"project_id"`
	Name        string  `json:"name"`
	Category    string  `json:"category"`
	Position    int32   `json:"position"`
	Color       string  `json:"color"`
	IsDefault   bool    `json:"is_default"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	DeletedAt   *string `json:"deleted_at"`
}

type canonicalLabel struct {
	ID          string  `json:"id"`
	WorkspaceID string  `json:"workspace_id"`
	ProjectID   *string `json:"project_id"`
	Name        string  `json:"name"`
	Color       string  `json:"color"`
	Description string  `json:"description"`
	CreatedAt   string  `json:"created_at"`
	UpdatedAt   string  `json:"updated_at"`
	DeletedAt   *string `json:"deleted_at"`
}

type canonicalObjective struct {
	ID                string  `json:"id"`
	WorkspaceID       string  `json:"workspace_id"`
	ProjectID         string  `json:"project_id"`
	ParentObjectiveID *string `json:"parent_objective_id"`
	Title             string  `json:"title"`
	Description       string  `json:"description"`
	Kind              string  `json:"kind"`
	Status            string  `json:"status"`
	StartsAt          *string `json:"starts_at"`
	TargetDate        *string `json:"target_date"`
	GitBranch         string  `json:"git_branch"`
	CreatedByActorID  *string `json:"created_by_actor_id"`
	CreatedAt         string  `json:"created_at"`
	UpdatedAt         string  `json:"updated_at"`
	DeletedAt         *string `json:"deleted_at"`
}

type canonicalTask struct {
	ID                 string  `json:"id"`
	WorkspaceID        string  `json:"workspace_id"`
	ProjectID          string  `json:"project_id"`
	ObjectiveID        *string `json:"objective_id"`
	ParentTaskID       *string `json:"parent_task_id"`
	StateID            string  `json:"state_id"`
	SequenceNumber     int64   `json:"sequence_number"`
	Identifier         string  `json:"identifier"`
	Kind               string  `json:"kind"`
	Priority           int32   `json:"priority"`
	Title              string  `json:"title"`
	Description        string  `json:"description"`
	AcceptanceCriteria string  `json:"acceptance_criteria"`
	EstimatePoints     *int32  `json:"estimate_points"`
	ReporterActorID    *string `json:"reporter_actor_id"`
	AssigneeActorID    *string `json:"assignee_actor_id"`
	ClaimedByActorID   *string `json:"claimed_by_actor_id"`
	ClaimToken         *string `json:"claim_token"`
	ClaimExpiresAt     *string `json:"claim_expires_at"`
	CompletedAt        *string `json:"completed_at"`
	HasMarkdownDoc     bool    `json:"has_markdown_doc"`
	ExternalID              *string `json:"external_id"`
	LastSignalAt            *string `json:"last_signal_at"`
	ExternalProvider        *string `json:"external_provider"`
	ExternalURL             *string `json:"external_url"`
	ExternalStatus          *string `json:"external_status"`
	ExternalUpdatedAt       *string `json:"external_updated_at"`
	LastSyncedAt            *string `json:"last_synced_at"`
	ExternalContentHash     *string `json:"external_content_hash"`
	ExternalUpstreamDrifted bool    `json:"external_upstream_drifted"`
	GitBranch               string  `json:"git_branch"`
	CreatedAt               string  `json:"created_at"`
	UpdatedAt          string  `json:"updated_at"`
	DeletedAt          *string `json:"deleted_at"`
}

type canonicalTaskLabel struct {
	WorkspaceID string `json:"workspace_id"`
	TaskID      string `json:"task_id"`
	LabelID     string `json:"label_id"`
	CreatedAt   string `json:"created_at"`
}

type canonicalTaskRelation struct {
	ID               string  `json:"id"`
	WorkspaceID      string  `json:"workspace_id"`
	SourceTaskID     string  `json:"source_task_id"`
	TargetTaskID     string  `json:"target_task_id"`
	RelationType     string  `json:"relation_type"`
	CreatedByActorID *string `json:"created_by_actor_id"`
	CreatedAt        string  `json:"created_at"`
}

type canonicalTaskComment struct {
	ID            string  `json:"id"`
	WorkspaceID   string  `json:"workspace_id"`
	TaskID        string  `json:"task_id"`
	AuthorActorID string  `json:"author_actor_id"`
	Kind          string  `json:"kind"`
	Body          string  `json:"body"`
	MetadataJSON  string  `json:"metadata_json"`
	CreatedAt     string  `json:"created_at"`
	UpdatedAt     string  `json:"updated_at"`
	DeletedAt     *string `json:"deleted_at"`
}

type canonicalQuestion struct {
	ID                string  `json:"id"`
	WorkspaceID       string  `json:"workspace_id"`
	ProjectID         string  `json:"project_id"`
	ObjectiveID       *string `json:"objective_id"`
	TaskID            *string `json:"task_id"`
	SequenceNumber    int64   `json:"sequence_number"`
	Identifier        string  `json:"identifier"`
	Title             string  `json:"title"`
	Context           string  `json:"context"`
	Status            string  `json:"status"`
	PriorityRank      int32   `json:"priority_rank"`
	Answer                string  `json:"answer"`
	AnswerMode            string  `json:"answer_mode"`
	OptionsJSON           string  `json:"options_json"`
	AllowCustomAnswer     bool    `json:"allow_custom_answer"`
	SelectedOptionIDsJSON string  `json:"selected_option_ids_json"`
	AskedByActorID        *string `json:"asked_by_actor_id"`
	AnsweredByActorID *string `json:"answered_by_actor_id"`
	AnsweredAt        *string `json:"answered_at"`
	SubmittedAt          *string `json:"submitted_at"`
	SubmittedNote        string  `json:"submitted_note"`
	ExternalProvider     string  `json:"external_provider"`
	ExternalTaskID       string  `json:"external_task_id"`
	ExternalCommentID    string  `json:"external_comment_id"`
	ExternalCommentURL   string  `json:"external_comment_url"`
	ExternalRepliesJSON  string  `json:"external_replies_json"`
	ExternalLastSyncedAt *string `json:"external_last_synced_at"`
	GitBranch            string  `json:"git_branch"`
	CreatedAt            string  `json:"created_at"`
	UpdatedAt         string  `json:"updated_at"`
	DeletedAt         *string `json:"deleted_at"`
}

type canonicalQuestionTask struct {
	WorkspaceID string `json:"workspace_id"`
	QuestionID  string `json:"question_id"`
	TaskID      string `json:"task_id"`
	CreatedAt   string `json:"created_at"`
}

type canonicalDoc struct {
	Kind          string `json:"kind"`
	WorkspaceID   string `json:"workspace_id"`
	EntityID      string `json:"entity_id"`
	ContentSHA256 string `json:"content_sha256"`
}

func buildCanonicalPayload(norm InstanceSnapshot) canonicalSnapshotPayload {
	payload := canonicalSnapshotPayload{
		Workspaces:      make([]canonicalWorkspace, len(norm.Workspaces)),
		Actors:          make([]canonicalActor, len(norm.Actors)),
		Projects:        make([]canonicalProject, len(norm.Projects)),
		ProjectBindings: make([]canonicalProjectBinding, len(norm.ProjectBindings)),
		WorkflowStates:  make([]canonicalWorkflowState, len(norm.WorkflowStates)),
		Labels:          make([]canonicalLabel, len(norm.Labels)),
		Objectives:      make([]canonicalObjective, len(norm.Objectives)),
		Tasks:           make([]canonicalTask, len(norm.Tasks)),
		TaskLabels:      make([]canonicalTaskLabel, len(norm.TaskLabels)),
		TaskRelations:   make([]canonicalTaskRelation, len(norm.TaskRelations)),
		TaskComments:    make([]canonicalTaskComment, len(norm.TaskComments)),
		Questions:       make([]canonicalQuestion, len(norm.Questions)),
		QuestionTasks:   make([]canonicalQuestionTask, len(norm.QuestionTasks)),
		ProjectDocs:     make([]canonicalDoc, len(norm.ProjectDocs)),
		TaskDocs:        make([]canonicalDoc, len(norm.TaskDocs)),
	}
	for i, r := range norm.Workspaces {
		payload.Workspaces[i] = toCanonicalWorkspace(r)
	}
	for i, r := range norm.Actors {
		payload.Actors[i] = toCanonicalActor(r)
	}
	for i, r := range norm.Projects {
		payload.Projects[i] = toCanonicalProject(r)
	}
	for i, r := range norm.ProjectBindings {
		payload.ProjectBindings[i] = toCanonicalProjectBinding(r)
	}
	for i, r := range norm.WorkflowStates {
		payload.WorkflowStates[i] = toCanonicalWorkflowState(r)
	}
	for i, r := range norm.Labels {
		payload.Labels[i] = toCanonicalLabel(r)
	}
	for i, r := range norm.Objectives {
		payload.Objectives[i] = toCanonicalObjective(r)
	}
	for i, r := range norm.Tasks {
		payload.Tasks[i] = toCanonicalTask(r)
	}
	for i, r := range norm.TaskLabels {
		payload.TaskLabels[i] = toCanonicalTaskLabel(r)
	}
	for i, r := range norm.TaskRelations {
		payload.TaskRelations[i] = toCanonicalTaskRelation(r)
	}
	for i, r := range norm.TaskComments {
		payload.TaskComments[i] = toCanonicalTaskComment(r)
	}
	for i, r := range norm.Questions {
		payload.Questions[i] = toCanonicalQuestion(r)
	}
	for i, r := range norm.QuestionTasks {
		payload.QuestionTasks[i] = toCanonicalQuestionTask(r)
	}
	for i, d := range norm.ProjectDocs {
		payload.ProjectDocs[i] = toCanonicalDoc(DocKindProject, d)
	}
	for i, d := range norm.TaskDocs {
		payload.TaskDocs[i] = toCanonicalDoc(DocKindTask, d)
	}
	return payload
}

func toCanonicalWorkspace(r WorkspaceRow) canonicalWorkspace {
	return canonicalWorkspace{
		ID:          r.ID.String(),
		Slug:        r.Slug,
		Name:        r.Name,
		Description: r.Description,
		CreatedAt:   FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:   FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:   FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func toCanonicalActor(r ActorRow) canonicalActor {
	return canonicalActor{
		ID:               r.ID.String(),
		WorkspaceID:      r.WorkspaceID.String(),
		Handle:           r.Handle,
		DisplayName:      r.DisplayName,
		Kind:             r.Kind,
		HarnessHint:      r.HarnessHint,
		CapabilitiesJSON: CanonicalizeJSON(r.CapabilitiesJSON),
		CreatedAt:        FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:        FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:        FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func toCanonicalProject(r ProjectRow) canonicalProject {
	return canonicalProject{
		ID:               r.ID.String(),
		WorkspaceID:      r.WorkspaceID.String(),
		KeyPrefix:        r.KeyPrefix,
		Slug:             r.Slug,
		Name:             r.Name,
		Description:      r.Description,
		Status:           r.Status,
		IssueCounter:     r.IssueCounter,
		CreatedByActorID: formatUUIDPtr(r.CreatedByActorID),
		HasMarkdownDoc:   r.HasMarkdownDoc,
		CreatedAt:        FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:        FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:        FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func toCanonicalProjectBinding(r ProjectBindingRow) canonicalProjectBinding {
	return canonicalProjectBinding{
		ID:               r.ID.String(),
		WorkspaceID:      r.WorkspaceID.String(),
		ParentProjectID:  r.ParentProjectID.String(),
		ChildProjectID:   r.ChildProjectID.String(),
		ScopeSubpath:     r.ScopeSubpath,
		CreatedByActorID: formatUUIDPtr(r.CreatedByActorID),
		CreatedAt:        FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:        FormatCanonicalTime(r.UpdatedAt),
	}
}

func toCanonicalWorkflowState(r WorkflowStateRow) canonicalWorkflowState {
	return canonicalWorkflowState{
		ID:          r.ID.String(),
		WorkspaceID: r.WorkspaceID.String(),
		ProjectID:   r.ProjectID.String(),
		Name:        r.Name,
		Category:    r.Category,
		Position:    r.Position,
		Color:       r.Color,
		IsDefault:   r.IsDefault,
		CreatedAt:   FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:   FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:   FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func toCanonicalLabel(r LabelRow) canonicalLabel {
	return canonicalLabel{
		ID:          r.ID.String(),
		WorkspaceID: r.WorkspaceID.String(),
		ProjectID:   formatUUIDPtr(r.ProjectID),
		Name:        r.Name,
		Color:       r.Color,
		Description: r.Description,
		CreatedAt:   FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:   FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:   FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func toCanonicalObjective(r ObjectiveRow) canonicalObjective {
	return canonicalObjective{
		ID:                r.ID.String(),
		WorkspaceID:       r.WorkspaceID.String(),
		ProjectID:         r.ProjectID.String(),
		ParentObjectiveID: formatUUIDPtr(r.ParentObjectiveID),
		Title:             r.Title,
		Description:       r.Description,
		Kind:              r.Kind,
		Status:            r.Status,
		StartsAt:          FormatCanonicalTimePtr(r.StartsAt),
		TargetDate:        FormatCanonicalTimePtr(r.TargetDate),
		GitBranch:         r.GitBranch,
		CreatedByActorID:  formatUUIDPtr(r.CreatedByActorID),
		CreatedAt:         FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:         FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:         FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func toCanonicalTask(r TaskRow) canonicalTask {
	return canonicalTask{
		ID:                 r.ID.String(),
		WorkspaceID:        r.WorkspaceID.String(),
		ProjectID:          r.ProjectID.String(),
		ObjectiveID:        formatUUIDPtr(r.ObjectiveID),
		ParentTaskID:       formatUUIDPtr(r.ParentTaskID),
		StateID:            r.StateID.String(),
		SequenceNumber:     r.SequenceNumber,
		Identifier:         r.Identifier,
		Kind:               r.Kind,
		Priority:           r.Priority,
		Title:              r.Title,
		Description:        r.Description,
		AcceptanceCriteria: r.AcceptanceCriteria,
		EstimatePoints:     cloneInt32Ptr(r.EstimatePoints),
		ReporterActorID:    formatUUIDPtr(r.ReporterActorID),
		AssigneeActorID:    formatUUIDPtr(r.AssigneeActorID),
		ClaimedByActorID:   formatUUIDPtr(r.ClaimedByActorID),
		ClaimToken:         cloneStringPtr(r.ClaimToken),
		ClaimExpiresAt:     FormatCanonicalTimePtr(r.ClaimExpiresAt),
		CompletedAt:        FormatCanonicalTimePtr(r.CompletedAt),
		HasMarkdownDoc:     r.HasMarkdownDoc,
		ExternalID:              cloneStringPtr(r.ExternalID),
		LastSignalAt:            FormatCanonicalTimePtr(r.LastSignalAt),
		ExternalProvider:        cloneStringPtr(r.ExternalProvider),
		ExternalURL:             cloneStringPtr(r.ExternalURL),
		ExternalStatus:          cloneStringPtr(r.ExternalStatus),
		ExternalUpdatedAt:       FormatCanonicalTimePtr(r.ExternalUpdatedAt),
		LastSyncedAt:            FormatCanonicalTimePtr(r.LastSyncedAt),
		ExternalContentHash:     cloneStringPtr(r.ExternalContentHash),
		ExternalUpstreamDrifted: r.ExternalUpstreamDrifted,
		GitBranch:               r.GitBranch,
		CreatedAt:               FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:          FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:          FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func toCanonicalTaskLabel(r TaskLabelRow) canonicalTaskLabel {
	return canonicalTaskLabel{
		WorkspaceID: r.WorkspaceID.String(),
		TaskID:      r.TaskID.String(),
		LabelID:     r.LabelID.String(),
		CreatedAt:   FormatCanonicalTime(r.CreatedAt),
	}
}

func toCanonicalTaskRelation(r TaskRelationRow) canonicalTaskRelation {
	return canonicalTaskRelation{
		ID:               r.ID.String(),
		WorkspaceID:      r.WorkspaceID.String(),
		SourceTaskID:     r.SourceTaskID.String(),
		TargetTaskID:     r.TargetTaskID.String(),
		RelationType:     r.RelationType,
		CreatedByActorID: formatUUIDPtr(r.CreatedByActorID),
		CreatedAt:        FormatCanonicalTime(r.CreatedAt),
	}
}

func toCanonicalTaskComment(r TaskCommentRow) canonicalTaskComment {
	return canonicalTaskComment{
		ID:            r.ID.String(),
		WorkspaceID:   r.WorkspaceID.String(),
		TaskID:        r.TaskID.String(),
		AuthorActorID: r.AuthorActorID.String(),
		Kind:          r.Kind,
		Body:          r.Body,
		MetadataJSON:  CanonicalizeJSON(r.MetadataJSON),
		CreatedAt:     FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:     FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:     FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func toCanonicalQuestion(r QuestionRow) canonicalQuestion {
	return canonicalQuestion{
		ID:                r.ID.String(),
		WorkspaceID:       r.WorkspaceID.String(),
		ProjectID:         r.ProjectID.String(),
		ObjectiveID:       formatUUIDPtr(r.ObjectiveID),
		TaskID:            formatUUIDPtr(r.TaskID),
		SequenceNumber:    r.SequenceNumber,
		Identifier:        r.Identifier,
		Title:             r.Title,
		Context:           r.Context,
		Status:            r.Status,
		PriorityRank:      r.PriorityRank,
		Answer:                r.Answer,
		AnswerMode:            normalizeSyncAnswerMode(r.AnswerMode),
		OptionsJSON:           canonicalizeSyncJSONArray(r.OptionsJSON),
		AllowCustomAnswer:     normalizeSyncAllowCustom(r.AnswerMode, r.AllowCustomAnswer),
		SelectedOptionIDsJSON: canonicalizeSyncJSONArray(r.SelectedOptionIDsJSON),
		AskedByActorID:        formatUUIDPtr(r.AskedByActorID),
		AnsweredByActorID:     formatUUIDPtr(r.AnsweredByActorID),
		AnsweredAt:            FormatCanonicalTimePtr(r.AnsweredAt),
		SubmittedAt:           FormatCanonicalTimePtr(r.SubmittedAt),
		SubmittedNote:         r.SubmittedNote,
		ExternalProvider:      r.ExternalProvider,
		ExternalTaskID:        r.ExternalTaskID,
		ExternalCommentID:     r.ExternalCommentID,
		ExternalCommentURL:    r.ExternalCommentURL,
		ExternalRepliesJSON:   canonicalizeSyncJSONArray(r.ExternalRepliesJSON),
		ExternalLastSyncedAt:  FormatCanonicalTimePtr(r.ExternalLastSyncedAt),
		GitBranch:             r.GitBranch,
		CreatedAt:             FormatCanonicalTime(r.CreatedAt),
		UpdatedAt:             FormatCanonicalTime(r.UpdatedAt),
		DeletedAt:             FormatCanonicalTimePtr(r.DeletedAt),
	}
}

func normalizeSyncAnswerMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "single_select":
		return "single_select"
	case "multi_select":
		return "multi_select"
	default:
		return "text"
	}
}

func normalizeSyncAllowCustom(mode string, val bool) bool {
	if normalizeSyncAnswerMode(mode) == "text" {
		return true
	}
	return val
}

func canonicalizeSyncJSONArray(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "[]"
	}
	return CanonicalizeJSON(trimmed)
}

func toCanonicalQuestionTask(r QuestionTaskRow) canonicalQuestionTask {
	return canonicalQuestionTask{
		WorkspaceID: r.WorkspaceID.String(),
		QuestionID:  r.QuestionID.String(),
		TaskID:      r.TaskID.String(),
		CreatedAt:   FormatCanonicalTime(r.CreatedAt),
	}
}

func toCanonicalDoc(kind DocKind, d DocRecord) canonicalDoc {
	sha := strings.ToLower(strings.TrimSpace(d.SHA256))
	if sha == "" || d.Content != "" {
		sha = ComputeSHA256Hex(d.Content)
	}
	return canonicalDoc{
		Kind:          string(kind),
		WorkspaceID:   d.WorkspaceID.String(),
		EntityID:      d.EntityID.String(),
		ContentSHA256: sha,
	}
}

// ComputeDiff compares normalized source and target snapshots by primary key
// across all 14 collections, returning exact +created, ~updated, -deleted counts
// and up to MaxDiffSampleKeys sample affected identifiers.
func ComputeDiff(source, target InstanceSnapshot) SyncDiffSummary {
	src := NormalizeSnapshot(source)
	tgt := NormalizeSnapshot(target)

	var out SyncDiffSummary
	samples := make([]string, 0, 16)

	out.Workspaces = diffCollection(
		src.Workspaces, tgt.Workspaces,
		func(r WorkspaceRow) uuid.UUID { return r.ID },
		func(r WorkspaceRow) string { return marshalCanonical(toCanonicalWorkspace(r)) },
		func(r WorkspaceRow) string { return fmt.Sprintf("workspace:%s", r.Slug) },
		&samples,
	)
	out.Actors = diffCollection(
		src.Actors, tgt.Actors,
		func(r ActorRow) uuid.UUID { return r.ID },
		func(r ActorRow) string { return marshalCanonical(toCanonicalActor(r)) },
		func(r ActorRow) string { return fmt.Sprintf("actor:@%s", r.Handle) },
		&samples,
	)
	out.Projects = diffCollection(
		src.Projects, tgt.Projects,
		func(r ProjectRow) uuid.UUID { return r.ID },
		func(r ProjectRow) string { return marshalCanonical(toCanonicalProject(r)) },
		func(r ProjectRow) string { return fmt.Sprintf("project:%s", r.KeyPrefix) },
		&samples,
	)
	out.ProjectBindings = diffCollection(
		src.ProjectBindings, tgt.ProjectBindings,
		func(r ProjectBindingRow) uuid.UUID { return r.ID },
		func(r ProjectBindingRow) string { return marshalCanonical(toCanonicalProjectBinding(r)) },
		func(r ProjectBindingRow) string { return fmt.Sprintf("binding:%s", r.ID.String()[:8]) },
		&samples,
	)
	out.WorkflowStates = diffCollection(
		src.WorkflowStates, tgt.WorkflowStates,
		func(r WorkflowStateRow) uuid.UUID { return r.ID },
		func(r WorkflowStateRow) string { return marshalCanonical(toCanonicalWorkflowState(r)) },
		func(r WorkflowStateRow) string { return fmt.Sprintf("state:%s", r.Name) },
		&samples,
	)
	out.Labels = diffCollection(
		src.Labels, tgt.Labels,
		func(r LabelRow) uuid.UUID { return r.ID },
		func(r LabelRow) string { return marshalCanonical(toCanonicalLabel(r)) },
		func(r LabelRow) string { return fmt.Sprintf("label:%s", r.Name) },
		&samples,
	)
	out.Objectives = diffCollection(
		src.Objectives, tgt.Objectives,
		func(r ObjectiveRow) uuid.UUID { return r.ID },
		func(r ObjectiveRow) string { return marshalCanonical(toCanonicalObjective(r)) },
		func(r ObjectiveRow) string { return fmt.Sprintf("objective:%s", r.Title) },
		&samples,
	)
	out.Tasks = diffCollection(
		src.Tasks, tgt.Tasks,
		func(r TaskRow) uuid.UUID { return r.ID },
		func(r TaskRow) string { return marshalCanonical(toCanonicalTask(r)) },
		func(r TaskRow) string { return fmt.Sprintf("task:%s", r.Identifier) },
		&samples,
	)
	type taskLabelKey struct {
		wsID, taskID, labelID uuid.UUID
	}
	out.TaskLabels = diffCollection(
		src.TaskLabels, tgt.TaskLabels,
		func(r TaskLabelRow) taskLabelKey {
			return taskLabelKey{wsID: r.WorkspaceID, taskID: r.TaskID, labelID: r.LabelID}
		},
		func(r TaskLabelRow) string { return marshalCanonical(toCanonicalTaskLabel(r)) },
		func(r TaskLabelRow) string {
			return fmt.Sprintf("task_label:%s", r.TaskID.String()[:8])
		},
		&samples,
	)
	out.TaskRelations = diffCollection(
		src.TaskRelations, tgt.TaskRelations,
		func(r TaskRelationRow) uuid.UUID { return r.ID },
		func(r TaskRelationRow) string { return marshalCanonical(toCanonicalTaskRelation(r)) },
		func(r TaskRelationRow) string {
			return fmt.Sprintf("relation:%s:%s", r.RelationType, r.ID.String()[:8])
		},
		&samples,
	)
	out.TaskComments = diffCollection(
		src.TaskComments, tgt.TaskComments,
		func(r TaskCommentRow) uuid.UUID { return r.ID },
		func(r TaskCommentRow) string { return marshalCanonical(toCanonicalTaskComment(r)) },
		func(r TaskCommentRow) string { return fmt.Sprintf("comment:%s", r.ID.String()[:8]) },
		&samples,
	)
	out.Questions = diffCollection(
		src.Questions, tgt.Questions,
		func(r QuestionRow) uuid.UUID { return r.ID },
		func(r QuestionRow) string { return marshalCanonical(toCanonicalQuestion(r)) },
		func(r QuestionRow) string { return fmt.Sprintf("question:%s", r.Identifier) },
		&samples,
	)
	type questionTaskKey struct {
		wsID, questionID, taskID uuid.UUID
	}
	out.QuestionTasks = diffCollection(
		src.QuestionTasks, tgt.QuestionTasks,
		func(r QuestionTaskRow) questionTaskKey {
			return questionTaskKey{wsID: r.WorkspaceID, questionID: r.QuestionID, taskID: r.TaskID}
		},
		func(r QuestionTaskRow) string { return marshalCanonical(toCanonicalQuestionTask(r)) },
		func(r QuestionTaskRow) string {
			return fmt.Sprintf("question_task:%s", r.QuestionID.String()[:8])
		},
		&samples,
	)
	type docKey struct {
		wsID, entityID uuid.UUID
	}
	out.ProjectDocs = diffCollection(
		src.ProjectDocs, tgt.ProjectDocs,
		func(d DocRecord) docKey { return docKey{wsID: d.WorkspaceID, entityID: d.EntityID} },
		func(d DocRecord) string { return marshalCanonical(toCanonicalDoc(DocKindProject, d)) },
		func(d DocRecord) string { return fmt.Sprintf("project_doc:%s", d.EntityID.String()[:8]) },
		&samples,
	)
	out.TaskDocs = diffCollection(
		src.TaskDocs, tgt.TaskDocs,
		func(d DocRecord) docKey { return docKey{wsID: d.WorkspaceID, entityID: d.EntityID} },
		func(d DocRecord) string { return marshalCanonical(toCanonicalDoc(DocKindTask, d)) },
		func(d DocRecord) string { return fmt.Sprintf("task_doc:%s", d.EntityID.String()[:8]) },
		&samples,
	)

	for _, c := range []EntityDiffCounts{
		out.Workspaces, out.Actors, out.Projects, out.ProjectBindings,
		out.WorkflowStates, out.Labels, out.Objectives, out.Tasks,
		out.TaskLabels, out.TaskRelations, out.TaskComments, out.Questions, out.QuestionTasks,
		out.ProjectDocs, out.TaskDocs,
	} {
		out.Created += c.Created
		out.Updated += c.Updated
		out.Deleted += c.Deleted
	}
	out.SampleKeys = samples
	return out
}

func diffCollection[K comparable, V any](
	srcItems, tgtItems []V,
	keyFn func(V) K,
	canonicalFn func(V) string,
	labelFn func(V) string,
	samples *[]string,
) EntityDiffCounts {
	type tgtEntry struct {
		canonical string
		label     string
		seen      bool
	}
	tgtMap := make(map[K]*tgtEntry, len(tgtItems))
	for _, item := range tgtItems {
		k := keyFn(item)
		tgtMap[k] = &tgtEntry{
			canonical: canonicalFn(item),
			label:     labelFn(item),
		}
	}

	var counts EntityDiffCounts
	for _, item := range srcItems {
		k := keyFn(item)
		existing, ok := tgtMap[k]
		if !ok {
			counts.Created++
			appendSample(samples, "+"+labelFn(item))
			continue
		}
		existing.seen = true
		if canonicalFn(item) != existing.canonical {
			counts.Updated++
			appendSample(samples, "~"+labelFn(item))
		}
	}
	for _, item := range tgtItems {
		k := keyFn(item)
		if entry := tgtMap[k]; entry != nil && !entry.seen {
			counts.Deleted++
			appendSample(samples, "-"+entry.label)
		}
	}
	return counts
}

func appendSample(samples *[]string, entry string) {
	if len(*samples) < MaxDiffSampleKeys {
		*samples = append(*samples, entry)
	}
}

func marshalCanonical(v any) string {
	raw, err := json.Marshal(v)
	if err != nil {
		return ""
	}
	return string(raw)
}

func cloneSliceWith[T any](in []T, mapFn func(T) T) []T {
	if in == nil {
		return nil
	}
	out := make([]T, len(in))
	for i, item := range in {
		out[i] = mapFn(item)
	}
	return out
}

func cloneUUIDPtr(p *uuid.UUID) *uuid.UUID {
	if p == nil {
		return nil
	}
	v := *p
	return &v
}

func cloneTimePtr(p *time.Time) *time.Time {
	if p == nil {
		return nil
	}
	v := CanonicalizeTime(*p)
	return &v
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

func formatUUIDPtr(p *uuid.UUID) *string {
	if p == nil || *p == uuid.Nil {
		return nil
	}
	s := p.String()
	return &s
}
