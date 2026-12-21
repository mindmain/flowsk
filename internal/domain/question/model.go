// Package question models workspace- and project-scoped clarification questions
// raised by humans or autonomous agents and resolved through explicit answers or
// dismissals.
//
// Architectural & Ownership Invariants:
//   - Zero Transport Dependencies: Pure native Go domain types and contracts only.
//   - Mandatory Workspace Partitioning: Every Question belongs strictly to a
//     (WorkspaceID, ProjectID) pair. Cross-workspace access is rejected with
//     errs.ErrPermissionDenied.
//   - Optional Contextual Links: Questions may target an entire Project or link
//     narrowly to an Objective (phase/milestone/cycle) and/or Task.
package question

import (
	"encoding/json"
	"strings"
	"time"

	"github.com/google/uuid"
)

// Status tracks the resolution lifecycle of a Question inside a project.
type Status string

const (
	// StatusOpen indicates the question is awaiting an answer or decision.
	StatusOpen Status = "open"

	// StatusSubmitted indicates the question was sent externally (for example on ClickUp)
	// and is awaiting a client reply.
	StatusSubmitted Status = "submitted"

	// StatusAnswered indicates the question has received an authoritative answer.
	StatusAnswered Status = "answered"

	// StatusDismissed indicates the question was closed as obsolete or superseded.
	StatusDismissed Status = "dismissed"
)

// Valid reports whether s is a valid Question Status constant.
func (s Status) Valid() bool {
	switch s {
	case StatusOpen, StatusSubmitted, StatusAnswered, StatusDismissed:
		return true
	default:
		return false
	}
}

// IsResolved reports whether s represents a closed state (answered or dismissed).
func (s Status) IsResolved() bool {
	return s == StatusAnswered || s == StatusDismissed
}

// AnswerMode defines how a Question expects to be answered in UI, CLI, and agent flows.
type AnswerMode string

const (
	// AnswerModeText expects a free-form Markdown text answer.
	AnswerModeText AnswerMode = "text"

	// AnswerModeSingleSelect presents mutually exclusive radio option choices.
	AnswerModeSingleSelect AnswerMode = "single_select"

	// AnswerModeMultiSelect presents multi-choice checkbox options.
	AnswerModeMultiSelect AnswerMode = "multi_select"
)

// Valid reports whether m is a supported AnswerMode value.
func (m AnswerMode) Valid() bool {
	switch m {
	case AnswerModeText, AnswerModeSingleSelect, AnswerModeMultiSelect:
		return true
	default:
		return false
	}
}

// Option describes one selectable choice on a single_select or multi_select Question.
type Option struct {
	// ID is the stable option identifier unique within the owning Question.
	ID string `json:"id"`

	// Label is the concise human-facing option title.
	Label string `json:"label"`

	// Description provides an optional one-line trade-off or impact hint.
	Description string `json:"description,omitempty"`

	// Recommended marks this option as the preferred default choice.
	Recommended bool `json:"recommended,omitempty"`
}

// ExternalReply captures a single synchronized reply posted beneath an external
// tracker comment thread (for example, a ClickUp client reply).
type ExternalReply struct {
	// ID is the immutable upstream reply identifier used for idempotent deduplication.
	ID string `json:"id"`

	// AuthorID is the optional upstream user identifier of the reply author.
	AuthorID string `json:"author_id,omitempty"`

	// AuthorName is the display name of the reply author shown in the thread UI.
	AuthorName string `json:"author_name,omitempty"`

	// Body is the plain-text or Markdown reply message returned by the upstream tracker.
	Body string `json:"body"`

	// CreatedAt is the UTC timestamp when the upstream reply was authored.
	CreatedAt time.Time `json:"created_at"`

	// IsSelf marks replies authored by the currently connected tracker account.
	IsSelf bool `json:"is_self,omitempty"`
}

// EncodeExternalRepliesJSON serializes replies as a deterministic JSON array string.
func EncodeExternalRepliesJSON(replies []ExternalReply) string {
	if len(replies) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(replies)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// DecodeExternalRepliesJSON parses a persisted JSON array of ExternalReply records.
func DecodeExternalRepliesJSON(raw string) []ExternalReply {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil
	}
	var out []ExternalReply
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

// SimilarQuestion summarizes an existing open or answered Question flagged by
// duplicate detection before creating a new question.
type SimilarQuestion struct {
	// ID is the UUID of the existing similar Question.
	ID uuid.UUID

	// Identifier is the compact project-prefixed key (for example, "FLW-Q12").
	Identifier string

	// Title is the headline of the existing similar Question.
	Title string

	// Status is the lifecycle status ("open", "submitted", or "answered").
	Status Status

	// Score measures normalized title similarity in [0, 1].
	Score float64
}

// Question models an open ambiguity, specification gap, or decision prompt
// scoped to a Project and optionally linked to an Objective or Task.
type Question struct {
	// ID is the immutable primary UUID of the question.
	ID uuid.UUID

	// WorkspaceID is the mandatory owning tenant workspace UUID.
	WorkspaceID uuid.UUID

	// ProjectID is the owning Project UUID within WorkspaceID.
	ProjectID uuid.UUID

	// ObjectiveID optionally links this question to a strategic Objective (goal/milestone/cycle).
	ObjectiveID *uuid.UUID

	// TaskID optionally links this question to a specific Task (always mirrors TaskIDs[0] when linked).
	TaskID *uuid.UUID

	// TaskIDs holds all unique active Task UUIDs linked to this question in deterministic order.
	TaskIDs []uuid.UUID

	// SequenceNumber is the 1-based monotonic per-project number backing Identifier.
	SequenceNumber int64

	// Identifier is the immutable project-prefixed compact key (for example, "FLW-Q1").
	Identifier string

	// Title is a concise single-line question headline.
	Title string

	// Context provides detailed Markdown background, candidate options, and impact notes.
	Context string

	// Status tracks whether the question is open, submitted, answered, or dismissed.
	Status Status

	// PriorityRank orders urgency within the project (0=none, 1=P1/urgent .. 4=P4/low).
	PriorityRank int32

	// AnswerMode controls whether answers are free-form text, single_select, or multi_select.
	AnswerMode AnswerMode

	// Options lists selectable choices when AnswerMode is single_select or multi_select.
	Options []Option

	// AllowCustomAnswer indicates whether custom notes or free-form answers are permitted.
	AllowCustomAnswer bool

	// SelectedOptionIDs records option IDs selected when answering a structured Question.
	SelectedOptionIDs []string

	// Answer holds the authoritative Markdown answer or dismissal rationale once resolved.
	Answer string

	// AskedByActorID identifies the human or agent actor that raised the question.
	AskedByActorID uuid.UUID

	// AnsweredByActorID optionally identifies the actor that answered or dismissed the question.
	AnsweredByActorID *uuid.UUID

	// AnsweredAt records the UTC timestamp when the question was resolved, or nil while open or submitted.
	AnsweredAt *time.Time

	// SubmittedAt records the UTC timestamp when the question was marked externally submitted, or nil otherwise.
	SubmittedAt *time.Time

	// SubmittedNote holds an optional external tracking reference (for example, a ClickUp comment or ticket ID).
	SubmittedNote string

	// ExternalProvider identifies the linked upstream issue tracker (for example, "clickup").
	ExternalProvider string

	// ExternalTaskID identifies the upstream task hosting the published question comment.
	ExternalTaskID string

	// ExternalCommentID identifies the top-level upstream comment thread root.
	ExternalCommentID string

	// ExternalCommentURL holds an optional validated HTTP(S) link to the upstream task/comment.
	ExternalCommentURL string

	// ExternalReplies holds chronologically ordered replies synchronized from the upstream comment thread.
	ExternalReplies []ExternalReply

	// ExternalLastSyncedAt records the UTC timestamp of the last reply synchronization attempt.
	ExternalLastSyncedAt *time.Time

	// GitBranch holds the optional logical Git branch name associated with this question
	// (empty inherits from linked objective or task).
	GitBranch string

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time

	// UpdatedAt is the UTC timestamp of the latest modification.
	UpdatedAt time.Time

	// DeletedAt is non-nil when the question has been soft-deleted.
	DeletedAt *time.Time
}

// Clone returns a deep copy of Question with independent UUID and time pointers.
func (q Question) Clone() Question {
	out := q
	if q.ObjectiveID != nil {
		v := *q.ObjectiveID
		out.ObjectiveID = &v
	}
	if q.TaskID != nil {
		v := *q.TaskID
		out.TaskID = &v
	}
	if len(q.TaskIDs) > 0 {
		out.TaskIDs = append([]uuid.UUID(nil), q.TaskIDs...)
	}
	if len(q.Options) > 0 {
		out.Options = append([]Option(nil), q.Options...)
	}
	if len(q.SelectedOptionIDs) > 0 {
		out.SelectedOptionIDs = append([]string(nil), q.SelectedOptionIDs...)
	}
	if q.AnsweredByActorID != nil {
		v := *q.AnsweredByActorID
		out.AnsweredByActorID = &v
	}
	if q.AnsweredAt != nil {
		v := *q.AnsweredAt
		out.AnsweredAt = &v
	}
	if q.SubmittedAt != nil {
		v := *q.SubmittedAt
		out.SubmittedAt = &v
	}
	if len(q.ExternalReplies) > 0 {
		out.ExternalReplies = append([]ExternalReply(nil), q.ExternalReplies...)
	}
	if q.ExternalLastSyncedAt != nil {
		v := *q.ExternalLastSyncedAt
		out.ExternalLastSyncedAt = &v
	}
	if q.DeletedAt != nil {
		v := *q.DeletedAt
		out.DeletedAt = &v
	}
	return out
}

// CreateQuestionInput carries command parameters for opening a new Question.
type CreateQuestionInput struct {
	// WorkspaceID is the mandatory tenant scope verified against caller identity.
	WorkspaceID uuid.UUID

	// ProjectID identifies the owning active Project within WorkspaceID.
	ProjectID uuid.UUID

	// ObjectiveID optionally links the question to an Objective.
	ObjectiveID *uuid.UUID

	// TaskID optionally links the question to a Task (merged with TaskIDs).
	TaskID *uuid.UUID

	// TaskIDs optionally links the question to multiple Tasks in order.
	TaskIDs []uuid.UUID

	// Title is the concise question headline (1..300 characters).
	Title string

	// Context provides optional Markdown details, candidate options, and file references.
	Context string

	// PriorityRank optionally sets urgency (0..4; defaults to 2 when nil).
	PriorityRank *int32

	// AnswerMode selects text, single_select, or multi_select (defaults to single_select when Options are provided, else text).
	AnswerMode AnswerMode

	// Options defines 2..12 selectable choices for structured answer modes.
	Options []Option

	// AllowCustomAnswer optionally overrides whether custom notes/answers are permitted (defaults to true).
	AllowCustomAnswer *bool

	// Force bypasses the soft server-side deduplication check when true.
	Force bool

	// GitBranch optionally associates the question with a logical Git branch or worktree.
	GitBranch string
}

// UpdateQuestionInput carries partial metadata and link updates for an existing Question.
type UpdateQuestionInput struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// QuestionID identifies the Question to update.
	QuestionID uuid.UUID

	// Title updates the headline when non-nil.
	Title *string

	// Context updates the Markdown context when non-nil.
	Context *string

	// PriorityRank updates the priority rank (0..4) when non-nil.
	PriorityRank *int32

	// ObjectiveID sets a new Objective link when non-nil.
	ObjectiveID *uuid.UUID

	// ClearObjective detaches the question from its current Objective when true.
	ClearObjective bool

	// TaskID sets a new legacy single Task link when non-nil.
	TaskID *uuid.UUID

	// ClearTask detaches the question from all linked Tasks when true.
	ClearTask bool

	// TaskIDs replaces linked Tasks when ReplaceTaskIDs is true.
	TaskIDs []uuid.UUID

	// ReplaceTaskIDs replaces all linked Tasks with TaskIDs when true.
	ReplaceTaskIDs bool

	// AddTaskIDs appends Task links without removing existing ones.
	AddTaskIDs []uuid.UUID

	// RemoveTaskIDs detaches the specified Task UUIDs from this Question.
	RemoveTaskIDs []uuid.UUID

	// AnswerMode updates the answer interaction mode when non-nil (rejected when already answered).
	AnswerMode *AnswerMode

	// Options replaces structured choices when ReplaceOptions is true.
	Options []Option

	// ReplaceOptions updates structured choices from Options when true.
	ReplaceOptions bool

	// AllowCustomAnswer updates whether custom notes/answers are permitted when non-nil.
	AllowCustomAnswer *bool

	// GitBranch replaces the associated logical Git branch when non-nil (empty string clears it).
	GitBranch *string
}

// AnswerQuestionInput carries parameters for recording an answer on a Question.
type AnswerQuestionInput struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// QuestionID identifies the Question being answered.
	QuestionID uuid.UUID

	// Answer holds the optional Markdown answer, decision, or supplemental note.
	Answer string

	// SelectedOptionIDs lists option IDs chosen for single_select or multi_select questions.
	SelectedOptionIDs []string
}

// SubmitQuestionInput carries parameters for marking a Question as externally submitted.
type SubmitQuestionInput struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// QuestionID identifies the Question being marked submitted.
	QuestionID uuid.UUID

	// Note holds an optional external reference (for example, a ClickUp comment or task link).
	Note string
}

// LinkExternalCommentInput attaches an external tracker comment thread to a Question
// and transitions its lifecycle status to StatusSubmitted.
type LinkExternalCommentInput struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// QuestionID identifies the Question linked to the external comment.
	QuestionID uuid.UUID

	// Provider is the normalized tracker provider slug (for example, "clickup").
	Provider string

	// ExternalTaskID is the upstream task identifier hosting the comment thread.
	ExternalTaskID string

	// ExternalCommentID is the upstream top-level comment identifier.
	ExternalCommentID string

	// ExternalCommentURL is an optional validated HTTP(S) deep link to the upstream task or comment.
	ExternalCommentURL string

	// Note holds an optional submitted_note override recorded alongside the link.
	Note string

	// SubmittedAt records when the comment was published externally.
	SubmittedAt time.Time
}

// SyncExternalRepliesInput carries synchronized threaded replies for a linked Question.
type SyncExternalRepliesInput struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// QuestionID identifies the Question whose external replies are being synchronized.
	QuestionID uuid.UUID

	// Replies lists upstream replies fetched for the linked comment thread.
	Replies []ExternalReply

	// SyncedAt records the UTC timestamp when replies were checked upstream.
	SyncedAt time.Time
}

// ReopenQuestionInput carries parameters for returning a submitted, resolved, or dismissed Question to StatusOpen.
type ReopenQuestionInput struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// QuestionID identifies the Question to reopen.
	QuestionID uuid.UUID

	// Note optionally explains why the question is being reopened.
	Note string
}

// DismissQuestionInput carries parameters for closing a Question as StatusDismissed.
type DismissQuestionInput struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// QuestionID identifies the Question to dismiss.
	QuestionID uuid.UUID

	// Reason optionally records why the question was dismissed.
	Reason string
}

// ListQuestionsFilter constrains workspace- and project-scoped Question queries.
type ListQuestionsFilter struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// ProjectID optionally restricts results to a single project when non-nil/non-zero.
	ProjectID uuid.UUID

	// ObjectiveID optionally restricts results to questions linked to one Objective.
	ObjectiveID *uuid.UUID

	// TaskID optionally restricts results to questions linked to one Task.
	TaskID *uuid.UUID

	// Status optionally filters questions by Status.
	Status *Status

	// SearchQuery optionally performs a case-insensitive substring match across
	// identifier, title, context, and answer.
	SearchQuery string

	// GitBranch optionally restricts results to questions matching a logical feature branch
	// directly or through a linked objective/task (base branches main/master/dev/develop show all).
	GitBranch string

	// UnbranchedOnly restricts results to questions with no direct or inherited branch when true.
	UnbranchedOnly bool

	// Limit caps returned row count.
	Limit int32

	// Offset specifies pagination offset.
	Offset int32
}
