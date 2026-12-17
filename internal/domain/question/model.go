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
	"time"

	"github.com/google/uuid"
)

// Status tracks the resolution lifecycle of a Question inside a project.
type Status string

const (
	// StatusOpen indicates the question is awaiting an answer or decision.
	StatusOpen Status = "open"

	// StatusAnswered indicates the question has received an authoritative answer.
	StatusAnswered Status = "answered"

	// StatusDismissed indicates the question was closed as obsolete or superseded.
	StatusDismissed Status = "dismissed"
)

// Valid reports whether s is a valid Question Status constant.
func (s Status) Valid() bool {
	switch s {
	case StatusOpen, StatusAnswered, StatusDismissed:
		return true
	default:
		return false
	}
}

// IsResolved reports whether s represents a closed state (answered or dismissed).
func (s Status) IsResolved() bool {
	return s == StatusAnswered || s == StatusDismissed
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

	// TaskID optionally links this question to a specific Task.
	TaskID *uuid.UUID

	// SequenceNumber is the 1-based monotonic per-project number backing Identifier.
	SequenceNumber int64

	// Identifier is the immutable project-prefixed compact key (for example, "FLW-Q1").
	Identifier string

	// Title is a concise single-line question headline.
	Title string

	// Context provides detailed Markdown background, candidate options, and impact notes.
	Context string

	// Status tracks whether the question is open, answered, or dismissed.
	Status Status

	// PriorityRank orders urgency within the project (0=none, 1=P1/urgent .. 4=P4/low).
	PriorityRank int32

	// Answer holds the authoritative Markdown answer or dismissal rationale once resolved.
	Answer string

	// AskedByActorID identifies the human or agent actor that raised the question.
	AskedByActorID uuid.UUID

	// AnsweredByActorID optionally identifies the actor that answered or dismissed the question.
	AnsweredByActorID *uuid.UUID

	// AnsweredAt records the UTC timestamp when the question was resolved, or nil while open.
	AnsweredAt *time.Time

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
	if q.AnsweredByActorID != nil {
		v := *q.AnsweredByActorID
		out.AnsweredByActorID = &v
	}
	if q.AnsweredAt != nil {
		v := *q.AnsweredAt
		out.AnsweredAt = &v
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

	// TaskID optionally links the question to a Task.
	TaskID *uuid.UUID

	// Title is the concise question headline (1..300 characters).
	Title string

	// Context provides optional Markdown details, candidate options, and file references.
	Context string

	// PriorityRank optionally sets urgency (0..4; defaults to 2 when nil).
	PriorityRank *int32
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

	// TaskID sets a new Task link when non-nil.
	TaskID *uuid.UUID

	// ClearTask detaches the question from its current Task when true.
	ClearTask bool
}

// AnswerQuestionInput carries parameters for recording an answer on a Question.
type AnswerQuestionInput struct {
	// WorkspaceID is the mandatory tenant scope.
	WorkspaceID uuid.UUID

	// QuestionID identifies the Question being answered.
	QuestionID uuid.UUID

	// Answer holds the non-empty Markdown answer or decision.
	Answer string
}

// ReopenQuestionInput carries parameters for returning a resolved Question to StatusOpen.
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

	// Limit caps returned row count.
	Limit int32

	// Offset specifies pagination offset.
	Offset int32
}
