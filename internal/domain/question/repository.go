// File repository.go defines the consumer-owned persistence port for workspace-
// and project-scoped Questions.
package question

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// Repository defines the persistence contract required exclusively by the
// question bounded context.
//
// Ownership & Transaction Invariants:
//   - Every method requires workspaceID explicitly so cross-tenant isolation is
//     enforced directly in SQL WHERE clauses.
//   - Soft-deleted records (`deleted_at IS NOT NULL`) are excluded from all active
//     lookups and listings.
//   - Mutations MUST execute on a transaction-bound Repository obtained via WithScope(scope).
type Repository interface {
	// WithScope binds this repository to an active ACID transaction Scope.
	WithScope(scope tx.Scope) Repository

	// NextSequence resolves the active project's key prefix and allocates the next
	// 1-based monotonic sequence number for minting `PREFIX-Q<N>` identifiers within scope.
	// Returns errs.ErrNotFound if (workspaceID, projectID) does not exist or is soft-deleted.
	NextSequence(ctx context.Context, workspaceID, projectID uuid.UUID) (projectPrefix string, seq int64, err error)

	// Create inserts a new Question scoped to (q.WorkspaceID, q.ProjectID).
	// Returns errs.ErrConflict on duplicate Identifier or SequenceNumber.
	Create(ctx context.Context, q Question) error

	// GetByID retrieves an active Question by (workspaceID, questionID).
	// Returns errs.ErrNotFound if absent or soft-deleted.
	GetByID(ctx context.Context, workspaceID, questionID uuid.UUID) (Question, error)

	// GetByIdentifier retrieves an active Question by (workspaceID, identifier) (e.g., "FLW-Q1").
	// Returns errs.ErrNotFound if absent or soft-deleted.
	GetByIdentifier(ctx context.Context, workspaceID uuid.UUID, identifier string) (Question, error)

	// List returns active Questions matching filter within filter.WorkspaceID,
	// ordered deterministically by open status first, priority rank ascending,
	// and sequence number ascending.
	List(ctx context.Context, filter ListQuestionsFilter) ([]Question, error)

	// Update persists metadata and optional Objective/Task link modifications
	// on an active Question matching (q.WorkspaceID, q.ID).
	Update(ctx context.Context, q Question) error

	// Answer transitions an active Question to StatusAnswered and persists the
	// authoritative answer, selected option IDs, resolver actor UUID, and resolution timestamp.
	Answer(ctx context.Context, workspaceID, questionID, actorID uuid.UUID, answer string, selectedOptionIDs []string, answeredAt time.Time) (Question, error)

	// Submit transitions an active Question to StatusSubmitted and persists the
	// optional external tracking note and submission timestamp.
	Submit(ctx context.Context, workspaceID, questionID uuid.UUID, note string, submittedAt time.Time) (Question, error)

	// LinkExternalComment attaches an external tracker comment thread to an active Question
	// and transitions it to StatusSubmitted.
	LinkExternalComment(ctx context.Context, in LinkExternalCommentInput) (Question, error)

	// UpdateExternalReplies replaces the persisted external discussion replies and sync timestamp.
	UpdateExternalReplies(ctx context.Context, workspaceID, questionID uuid.UUID, replies []ExternalReply, syncedAt time.Time) (Question, error)

	// ListWithExternalComment returns submitted active Questions linked to external comment threads.
	ListWithExternalComment(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, provider string) ([]Question, error)

	// Reopen transitions an active Question back to StatusOpen, clears resolution
	// and external submission metadata, and optionally replaces Context when non-nil.
	Reopen(ctx context.Context, workspaceID, questionID uuid.UUID, context *string) (Question, error)

	// Dismiss transitions an active Question to StatusDismissed and persists the
	// optional dismissal rationale, actor UUID, and dismissal timestamp.
	Dismiss(ctx context.Context, workspaceID, questionID, actorID uuid.UUID, reason string, dismissedAt time.Time) (Question, error)

	// SoftDelete marks (workspaceID, questionID) as soft-deleted.
	// Returns errs.ErrNotFound if absent or already soft-deleted.
	SoftDelete(ctx context.Context, workspaceID, questionID uuid.UUID) error

	// CountOpenByProject returns the number of active StatusOpen questions inside (workspaceID, projectID).
	CountOpenByProject(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error)
}
