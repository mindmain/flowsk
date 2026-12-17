// File service.go implements the pure domain application service for managing
// open, answered, and dismissed Questions with strict workspace ownership and
// atomic audit recording.
package question

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

const (
	defaultListQuestionsLimit int32 = 50
	maxListQuestionsLimit     int32 = 200
	defaultQuestionPriority   int32 = 2
	maxQuestionTitleRunes           = 300
	maxQuestionContextRunes         = 16000
	maxQuestionAnswerRunes          = 16000
	maxQuestionNoteRunes            = 4000
	maxSearchQueryRunes             = 256
)

// Service defines pure domain operations for managing project Questions.
type Service interface {
	// CreateQuestion mints a sequential identifier (`PREFIX-Q<N>`) and opens a new Question
	// inside an atomic audited transaction.
	CreateQuestion(ctx context.Context, in CreateQuestionInput) (Question, error)

	// GetQuestion retrieves an active Question by UUID within workspaceID.
	GetQuestion(ctx context.Context, workspaceID, questionID uuid.UUID) (Question, error)

	// GetQuestionByIdentifier retrieves an active Question by compact key (e.g., "FLW-Q1")
	// within workspaceID.
	GetQuestionByIdentifier(ctx context.Context, workspaceID uuid.UUID, identifier string) (Question, error)

	// ListQuestions returns defensive copies of Questions matching filter within workspaceID.
	ListQuestions(ctx context.Context, filter ListQuestionsFilter) ([]Question, error)

	// UpdateQuestion modifies mutable Question metadata and optional Objective/Task links
	// inside an atomic audited transaction.
	UpdateQuestion(ctx context.Context, in UpdateQuestionInput) (Question, error)

	// AnswerQuestion records an authoritative answer and transitions Status to StatusAnswered
	// inside an atomic audited transaction.
	AnswerQuestion(ctx context.Context, in AnswerQuestionInput) (Question, error)

	// ReopenQuestion transitions an answered or dismissed Question back to StatusOpen
	// inside an atomic audited transaction.
	ReopenQuestion(ctx context.Context, in ReopenQuestionInput) (Question, error)

	// DismissQuestion closes a Question as StatusDismissed with an optional rationale
	// inside an atomic audited transaction.
	DismissQuestion(ctx context.Context, in DismissQuestionInput) (Question, error)

	// DeleteQuestion soft-deletes a Question inside an atomic audited transaction.
	DeleteQuestion(ctx context.Context, workspaceID, questionID uuid.UUID) error

	// CountOpenByProject returns the count of active StatusOpen questions inside (workspaceID, projectID).
	CountOpenByProject(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error)
}

// ServiceSkeleton implements Service with multi-tenant workspace isolation,
// defensive cloning, input validation, and atomic audit logging.
type ServiceSkeleton struct {
	repo  Repository
	txMgr tx.Manager
}

// Compile-time check ensuring *ServiceSkeleton satisfies Service.
var _ Service = (*ServiceSkeleton)(nil)

// NewService constructs a question ServiceSkeleton with resolved Repository and
// tx.Manager dependencies.
func NewService(repo Repository, txMgr tx.Manager) *ServiceSkeleton {
	return &ServiceSkeleton{
		repo:  repo,
		txMgr: txMgr,
	}
}

// CreateQuestion mints a sequential project question identifier and opens a new Question.
func (s *ServiceSkeleton) CreateQuestion(ctx context.Context, in CreateQuestionInput) (Question, error) {
	const op = "question.Service.CreateQuestion"
	if err := checkContext(ctx, op); err != nil {
		return Question{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return Question{}, err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Question{}, err
	}

	title := strings.TrimSpace(in.Title)
	ctxBody := strings.TrimSpace(in.Context)
	priority := defaultQuestionPriority
	if in.PriorityRank != nil {
		priority = *in.PriorityRank
	}

	var violations []errs.FieldViolation
	if in.ProjectID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be a non-nil UUID",
		})
	}
	if in.ObjectiveID != nil && *in.ObjectiveID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "objective_id",
			Description: "objective_id must be a valid non-nil UUID when specified",
		})
	}
	if in.TaskID != nil && *in.TaskID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "task_id",
			Description: "task_id must be a valid non-nil UUID when specified",
		})
	}
	if title == "" || utf8.RuneCountInString(title) > maxQuestionTitleRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "title",
			Description: "title must be between 1 and 300 characters",
		})
	}
	if utf8.RuneCountInString(ctxBody) > maxQuestionContextRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "context",
			Description: "context must not exceed 16000 characters",
		})
	}
	if priority < 0 || priority > 4 {
		violations = append(violations, errs.FieldViolation{
			Field:       "priority_rank",
			Description: "priority_rank must be between 0 and 4",
		})
	}
	if len(violations) > 0 {
		return Question{}, errs.Validation(op, "invalid question creation parameters", violations...)
	}

	now := time.Now().UTC()
	var created Question
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		prefix, seq, err := scopedRepo.NextSequence(ctx, in.WorkspaceID, in.ProjectID)
		if err != nil {
			return err
		}
		if seq < 1 {
			seq = 1
		}
		cleanPrefix := strings.ToUpper(strings.TrimSpace(prefix))
		if cleanPrefix == "" {
			cleanPrefix = "PRJ"
		}
		identifier := fmt.Sprintf("%s-Q%d", cleanPrefix, seq)

		q := Question{
			ID:             newUUID(),
			WorkspaceID:    in.WorkspaceID,
			ProjectID:      in.ProjectID,
			ObjectiveID:    copyUUIDPtr(in.ObjectiveID),
			TaskID:         copyUUIDPtr(in.TaskID),
			SequenceNumber: seq,
			Identifier:     identifier,
			Title:          title,
			Context:        ctxBody,
			Status:         StatusOpen,
			PriorityRank:   priority,
			AskedByActorID: caller.ActorID,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if err := scopedRepo.Create(ctx, q.Clone()); err != nil {
			return err
		}
		persisted, err := scopedRepo.GetByID(ctx, in.WorkspaceID, q.ID)
		if err != nil {
			persisted = q
		}
		newSnapshot, err := marshalSnapshot(op, persisted)
		if err != nil {
			return err
		}
		if err := scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  in.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionCreate,
			ResourceType: "question",
			ResourceID:   persisted.ID.String(),
			NewValues:    newSnapshot,
			OccurredAt:   now,
		}); err != nil {
			return err
		}
		created = persisted
		return nil
	}); err != nil {
		return Question{}, err
	}

	return created.Clone(), nil
}

// GetQuestion retrieves an active Question by UUID within workspaceID.
func (s *ServiceSkeleton) GetQuestion(ctx context.Context, workspaceID, questionID uuid.UUID) (Question, error) {
	const op = "question.Service.GetQuestion"
	if err := checkContext(ctx, op); err != nil {
		return Question{}, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return Question{}, err
	}
	if questionID == uuid.Nil {
		return Question{}, errs.Validation(op, "question_id is required", errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if err := s.ensureReadReady(op); err != nil {
		return Question{}, err
	}

	q, err := s.repo.GetByID(ctx, workspaceID, questionID)
	if err != nil {
		return Question{}, err
	}
	return q.Clone(), nil
}

// GetQuestionByIdentifier retrieves an active Question by compact key within workspaceID.
func (s *ServiceSkeleton) GetQuestionByIdentifier(ctx context.Context, workspaceID uuid.UUID, identifier string) (Question, error) {
	const op = "question.Service.GetQuestionByIdentifier"
	if err := checkContext(ctx, op); err != nil {
		return Question{}, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return Question{}, err
	}
	normKey := strings.ToUpper(strings.TrimSpace(identifier))
	if normKey == "" {
		return Question{}, errs.Validation(op, "identifier is required", errs.FieldViolation{
			Field:       "identifier",
			Description: "identifier must not be empty",
		})
	}
	if err := s.ensureReadReady(op); err != nil {
		return Question{}, err
	}

	q, err := s.repo.GetByIdentifier(ctx, workspaceID, normKey)
	if err != nil {
		return Question{}, err
	}
	return q.Clone(), nil
}

// ListQuestions returns defensive copies of Questions matching filter within workspaceID.
func (s *ServiceSkeleton) ListQuestions(ctx context.Context, filter ListQuestionsFilter) ([]Question, error) {
	const op = "question.Service.ListQuestions"
	if err := checkContext(ctx, op); err != nil {
		return nil, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, filter.WorkspaceID); err != nil {
		return nil, err
	}
	if err := s.ensureReadReady(op); err != nil {
		return nil, err
	}

	var violations []errs.FieldViolation
	if filter.Status != nil && !filter.Status.Valid() {
		violations = append(violations, errs.FieldViolation{
			Field:       "status",
			Description: "status filter must be open, answered, or dismissed",
		})
	}
	if utf8.RuneCountInString(strings.TrimSpace(filter.SearchQuery)) > maxSearchQueryRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "search_query",
			Description: "search_query must not exceed 256 characters",
		})
	}
	if filter.Offset < 0 {
		violations = append(violations, errs.FieldViolation{
			Field:       "offset",
			Description: "offset must be >= 0",
		})
	}
	if len(violations) > 0 {
		return nil, errs.Validation(op, "invalid question list filter", violations...)
	}

	normalized := filter
	normalized.ObjectiveID = copyUUIDPtr(filter.ObjectiveID)
	normalized.TaskID = copyUUIDPtr(filter.TaskID)
	normalized.SearchQuery = strings.TrimSpace(filter.SearchQuery)
	if normalized.Limit <= 0 {
		normalized.Limit = defaultListQuestionsLimit
	} else if normalized.Limit > maxListQuestionsLimit {
		normalized.Limit = maxListQuestionsLimit
	}
	if filter.Status != nil {
		st := *filter.Status
		normalized.Status = &st
	}

	items, err := s.repo.List(ctx, normalized)
	if err != nil {
		return nil, err
	}
	out := make([]Question, len(items))
	for i := range items {
		out[i] = items[i].Clone()
	}
	return out, nil
}

// UpdateQuestion updates mutable Question metadata and optional Objective/Task links.
func (s *ServiceSkeleton) UpdateQuestion(ctx context.Context, in UpdateQuestionInput) (Question, error) {
	const op = "question.Service.UpdateQuestion"
	if err := checkContext(ctx, op); err != nil {
		return Question{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return Question{}, err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Question{}, err
	}

	var violations []errs.FieldViolation
	if in.QuestionID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if in.Title != nil {
		trimmed := strings.TrimSpace(*in.Title)
		if trimmed == "" || utf8.RuneCountInString(trimmed) > maxQuestionTitleRunes {
			violations = append(violations, errs.FieldViolation{
				Field:       "title",
				Description: "title must be between 1 and 300 characters",
			})
		}
	}
	if in.Context != nil && utf8.RuneCountInString(strings.TrimSpace(*in.Context)) > maxQuestionContextRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "context",
			Description: "context must not exceed 16000 characters",
		})
	}
	if in.PriorityRank != nil && (*in.PriorityRank < 0 || *in.PriorityRank > 4) {
		violations = append(violations, errs.FieldViolation{
			Field:       "priority_rank",
			Description: "priority_rank must be between 0 and 4",
		})
	}
	if in.ClearObjective && in.ObjectiveID != nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "objective_id",
			Description: "cannot both set objective_id and clear_objective",
		})
	}
	if in.ObjectiveID != nil && *in.ObjectiveID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "objective_id",
			Description: "objective_id must be a valid non-nil UUID",
		})
	}
	if in.ClearTask && in.TaskID != nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "task_id",
			Description: "cannot both set task_id and clear_task",
		})
	}
	if in.TaskID != nil && *in.TaskID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "task_id",
			Description: "task_id must be a valid non-nil UUID",
		})
	}
	if len(violations) > 0 {
		return Question{}, errs.Validation(op, "invalid question update parameters", violations...)
	}

	var updated Question
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		current, err := scopedRepo.GetByID(ctx, in.WorkspaceID, in.QuestionID)
		if err != nil {
			return err
		}
		if current.Status == StatusDismissed {
			return errs.New(errs.ErrPreconditionFailed, op, "dismissed question must be reopened before updating")
		}
		oldSnapshot, err := marshalSnapshot(op, current)
		if err != nil {
			return err
		}

		now := time.Now().UTC()
		next := current.Clone()
		if in.Title != nil {
			next.Title = strings.TrimSpace(*in.Title)
		}
		if in.Context != nil {
			next.Context = strings.TrimSpace(*in.Context)
		}
		if in.PriorityRank != nil {
			next.PriorityRank = *in.PriorityRank
		}
		if in.ClearObjective {
			next.ObjectiveID = nil
		} else if in.ObjectiveID != nil {
			next.ObjectiveID = copyUUIDPtr(in.ObjectiveID)
		}
		if in.ClearTask {
			next.TaskID = nil
		} else if in.TaskID != nil {
			next.TaskID = copyUUIDPtr(in.TaskID)
		}
		next.UpdatedAt = now

		if err := scopedRepo.Update(ctx, next.Clone()); err != nil {
			return err
		}
		persisted, err := scopedRepo.GetByID(ctx, in.WorkspaceID, in.QuestionID)
		if err != nil {
			persisted = next
		}
		newSnapshot, err := marshalSnapshot(op, persisted)
		if err != nil {
			return err
		}
		if err := scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  in.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionUpdate,
			ResourceType: "question",
			ResourceID:   in.QuestionID.String(),
			OldValues:    oldSnapshot,
			NewValues:    newSnapshot,
			OccurredAt:   now,
		}); err != nil {
			return err
		}
		updated = persisted
		return nil
	}); err != nil {
		return Question{}, err
	}

	return updated.Clone(), nil
}

// AnswerQuestion records an authoritative answer on an open or answered Question.
func (s *ServiceSkeleton) AnswerQuestion(ctx context.Context, in AnswerQuestionInput) (Question, error) {
	const op = "question.Service.AnswerQuestion"
	if err := checkContext(ctx, op); err != nil {
		return Question{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return Question{}, err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Question{}, err
	}

	answer := strings.TrimSpace(in.Answer)
	var violations []errs.FieldViolation
	if in.QuestionID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if answer == "" || utf8.RuneCountInString(answer) > maxQuestionAnswerRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "answer",
			Description: "answer must be between 1 and 16000 characters",
		})
	}
	if len(violations) > 0 {
		return Question{}, errs.Validation(op, "invalid question answer parameters", violations...)
	}

	now := time.Now().UTC()
	var updated Question
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		current, err := scopedRepo.GetByID(ctx, in.WorkspaceID, in.QuestionID)
		if err != nil {
			return err
		}
		if current.Status == StatusDismissed {
			return errs.New(errs.ErrPreconditionFailed, op, "dismissed question must be reopened before answering")
		}
		oldSnapshot, err := marshalSnapshot(op, current)
		if err != nil {
			return err
		}

		persisted, err := scopedRepo.Answer(ctx, in.WorkspaceID, in.QuestionID, caller.ActorID, answer, now)
		if err != nil {
			return err
		}
		newSnapshot, err := marshalSnapshot(op, persisted)
		if err != nil {
			return err
		}
		if err := scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  in.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionTransition,
			ResourceType: "question",
			ResourceID:   in.QuestionID.String(),
			OldValues:    oldSnapshot,
			NewValues:    newSnapshot,
			OccurredAt:   now,
		}); err != nil {
			return err
		}
		updated = persisted
		return nil
	}); err != nil {
		return Question{}, err
	}

	return updated.Clone(), nil
}

// ReopenQuestion transitions an answered or dismissed Question back to StatusOpen.
func (s *ServiceSkeleton) ReopenQuestion(ctx context.Context, in ReopenQuestionInput) (Question, error) {
	const op = "question.Service.ReopenQuestion"
	if err := checkContext(ctx, op); err != nil {
		return Question{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return Question{}, err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Question{}, err
	}

	note := strings.TrimSpace(in.Note)
	var violations []errs.FieldViolation
	if in.QuestionID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if utf8.RuneCountInString(note) > maxQuestionNoteRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "note",
			Description: "note must not exceed 4000 characters",
		})
	}
	if len(violations) > 0 {
		return Question{}, errs.Validation(op, "invalid question reopen parameters", violations...)
	}

	now := time.Now().UTC()
	var updated Question
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		current, err := scopedRepo.GetByID(ctx, in.WorkspaceID, in.QuestionID)
		if err != nil {
			return err
		}
		if current.Status == StatusOpen {
			return errs.New(errs.ErrPreconditionFailed, op, "question is already open")
		}
		oldSnapshot, err := marshalSnapshot(op, current)
		if err != nil {
			return err
		}

		var nextCtx *string
		if note != "" {
			combined := "Reopened note: " + note
			if strings.TrimSpace(current.Context) != "" {
				combined = strings.TrimSpace(current.Context) + "\n\n" + combined
			}
			if utf8.RuneCountInString(combined) > maxQuestionContextRunes {
				runes := []rune(combined)
				combined = string(runes[:maxQuestionContextRunes])
			}
			nextCtx = &combined
		}

		persisted, err := scopedRepo.Reopen(ctx, in.WorkspaceID, in.QuestionID, nextCtx)
		if err != nil {
			return err
		}
		newSnapshot, err := marshalSnapshot(op, persisted)
		if err != nil {
			return err
		}
		if err := scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  in.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionTransition,
			ResourceType: "question",
			ResourceID:   in.QuestionID.String(),
			OldValues:    oldSnapshot,
			NewValues:    newSnapshot,
			OccurredAt:   now,
		}); err != nil {
			return err
		}
		updated = persisted
		return nil
	}); err != nil {
		return Question{}, err
	}

	return updated.Clone(), nil
}

// DismissQuestion closes a Question as StatusDismissed with an optional rationale.
func (s *ServiceSkeleton) DismissQuestion(ctx context.Context, in DismissQuestionInput) (Question, error) {
	const op = "question.Service.DismissQuestion"
	if err := checkContext(ctx, op); err != nil {
		return Question{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return Question{}, err
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Question{}, err
	}

	reason := strings.TrimSpace(in.Reason)
	var violations []errs.FieldViolation
	if in.QuestionID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if utf8.RuneCountInString(reason) > maxQuestionNoteRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "reason",
			Description: "reason must not exceed 4000 characters",
		})
	}
	if len(violations) > 0 {
		return Question{}, errs.Validation(op, "invalid question dismiss parameters", violations...)
	}

	now := time.Now().UTC()
	var updated Question
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		current, err := scopedRepo.GetByID(ctx, in.WorkspaceID, in.QuestionID)
		if err != nil {
			return err
		}
		if current.Status == StatusDismissed {
			return errs.New(errs.ErrPreconditionFailed, op, "question is already dismissed")
		}
		oldSnapshot, err := marshalSnapshot(op, current)
		if err != nil {
			return err
		}

		persisted, err := scopedRepo.Dismiss(ctx, in.WorkspaceID, in.QuestionID, caller.ActorID, reason, now)
		if err != nil {
			return err
		}
		newSnapshot, err := marshalSnapshot(op, persisted)
		if err != nil {
			return err
		}
		if err := scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  in.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionTransition,
			ResourceType: "question",
			ResourceID:   in.QuestionID.String(),
			OldValues:    oldSnapshot,
			NewValues:    newSnapshot,
			OccurredAt:   now,
		}); err != nil {
			return err
		}
		updated = persisted
		return nil
	}); err != nil {
		return Question{}, err
	}

	return updated.Clone(), nil
}

// DeleteQuestion soft-deletes a Question inside an atomic audited transaction.
func (s *ServiceSkeleton) DeleteQuestion(ctx context.Context, workspaceID, questionID uuid.UUID) error {
	const op = "question.Service.DeleteQuestion"
	if err := checkContext(ctx, op); err != nil {
		return err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return err
	}
	if questionID == uuid.Nil {
		return errs.Validation(op, "question_id is required", errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if err := s.ensureWriteReady(op); err != nil {
		return err
	}

	return s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		current, err := scopedRepo.GetByID(ctx, workspaceID, questionID)
		if err != nil {
			return err
		}
		oldSnapshot, err := marshalSnapshot(op, current)
		if err != nil {
			return err
		}
		now := time.Now().UTC()
		if err := scopedRepo.SoftDelete(ctx, workspaceID, questionID); err != nil {
			return err
		}
		deleted := current.Clone()
		deleted.UpdatedAt = now
		deleted.DeletedAt = &now
		newSnapshot, err := marshalSnapshot(op, deleted)
		if err != nil {
			return err
		}
		return scope.Audit().Record(ctx, tx.AuditEntry{
			ID:           newUUID(),
			WorkspaceID:  workspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionDelete,
			ResourceType: "question",
			ResourceID:   questionID.String(),
			OldValues:    oldSnapshot,
			NewValues:    newSnapshot,
			OccurredAt:   now,
		})
	})
}

// CountOpenByProject returns the count of active StatusOpen questions inside (workspaceID, projectID).
func (s *ServiceSkeleton) CountOpenByProject(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error) {
	const op = "question.Service.CountOpenByProject"
	if err := checkContext(ctx, op); err != nil {
		return 0, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return 0, err
	}
	if projectID == uuid.Nil {
		return 0, errs.Validation(op, "project_id is required", errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be a non-nil UUID",
		})
	}
	if err := s.ensureReadReady(op); err != nil {
		return 0, err
	}

	return s.repo.CountOpenByProject(ctx, workspaceID, projectID)
}

func (s *ServiceSkeleton) ensureReadReady(op string) error {
	if s == nil || s.repo == nil {
		return errs.New(errs.ErrPreconditionFailed, op, "question repository is not initialized")
	}
	return nil
}

func (s *ServiceSkeleton) ensureWriteReady(op string) error {
	if err := s.ensureReadReady(op); err != nil {
		return err
	}
	if s.txMgr == nil {
		return errs.New(errs.ErrPreconditionFailed, op, "transaction manager is not initialized")
	}
	return nil
}

func checkContext(ctx context.Context, op string) error {
	if ctx == nil {
		return errs.New(errs.ErrUnauthenticated, op, "missing request context")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

func copyUUIDPtr(in *uuid.UUID) *uuid.UUID {
	if in == nil {
		return nil
	}
	v := *in
	return &v
}

func marshalSnapshot(op string, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, errs.Wrap(errs.ErrValidation, op, "failed to encode audit snapshot", err)
	}
	return b, nil
}

func newUUID() uuid.UUID {
	if id, err := uuid.NewV7(); err == nil {
		return id
	}
	return uuid.New()
}
