// File service.go implements the pure domain application service for managing
// open, answered, and dismissed Questions with strict workspace ownership and
// atomic audit recording.
package question

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/gitref"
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
	maxQuestionSubmittedNoteRunes   = 1000
	maxExternalReplies              = 200
	maxSearchQueryRunes             = 256
	minQuestionOptions              = 2
	maxQuestionOptions              = 12
	maxOptionIDRunes                = 64
	maxOptionLabelRunes             = 160
	maxOptionDescRunes              = 400
	defaultSimilarLimit             = 5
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

	// SubmitQuestion marks an open or already-submitted Question as StatusSubmitted
	// (posted externally, awaiting client reply) inside an atomic audited transaction.
	SubmitQuestion(ctx context.Context, in SubmitQuestionInput) (Question, error)

	// LinkExternalComment attaches an external tracker comment thread to an open or
	// submitted Question and transitions it to StatusSubmitted inside an audited transaction.
	LinkExternalComment(ctx context.Context, in LinkExternalCommentInput) (Question, error)

	// SyncExternalReplies reconciles synchronized upstream replies on a comment-linked Question
	// and returns the updated Question alongside the count of newly discovered replies.
	SyncExternalReplies(ctx context.Context, in SyncExternalRepliesInput) (Question, int, error)

	// ListQuestionsWithExternalComment returns submitted active Questions linked to an external
	// comment thread within workspaceID (optionally restricted to projectID and provider).
	ListQuestionsWithExternalComment(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, provider string) ([]Question, error)

	// ReopenQuestion transitions a submitted, answered, or dismissed Question back to StatusOpen
	// inside an atomic audited transaction.
	ReopenQuestion(ctx context.Context, in ReopenQuestionInput) (Question, error)

	// DismissQuestion closes a Question as StatusDismissed with an optional rationale
	// inside an atomic audited transaction.
	DismissQuestion(ctx context.Context, in DismissQuestionInput) (Question, error)

	// DeleteQuestion soft-deletes a Question inside an atomic audited transaction.
	DeleteQuestion(ctx context.Context, workspaceID, questionID uuid.UUID) error

	// CountOpenByProject returns the count of active StatusOpen questions inside (workspaceID, projectID).
	CountOpenByProject(ctx context.Context, workspaceID, projectID uuid.UUID) (int64, error)

	// FindSimilarQuestions searches active open and answered questions in (workspaceID, projectID)
	// for near-duplicates matching title (and optional objectiveID affinity).
	FindSimilarQuestions(ctx context.Context, workspaceID, projectID uuid.UUID, title, ctxBody string, objectiveID *uuid.UUID, limit int) ([]SimilarQuestion, error)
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
	for _, tid := range in.TaskIDs {
		if tid == uuid.Nil {
			violations = append(violations, errs.FieldViolation{
				Field:       "task_ids",
				Description: "task_ids must contain only non-nil UUIDs",
			})
			break
		}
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
	mode, normOptions, allowCustom, optViolations := normalizeAndValidateOptions(in.AnswerMode, in.Options, in.AllowCustomAnswer)
	violations = append(violations, optViolations...)
	gitBranch, branchViolation := gitref.NormalizeBranch(in.GitBranch)
	if branchViolation != nil {
		violations = append(violations, *branchViolation)
	}
	if len(violations) > 0 {
		return Question{}, errs.Validation(op, "invalid question creation parameters", violations...)
	}

	taskIDs := mergeUniqueTaskIDs(in.TaskID, in.TaskIDs)
	var primaryTaskID *uuid.UUID
	if len(taskIDs) > 0 {
		first := taskIDs[0]
		primaryTaskID = &first
	}

	now := time.Now().UTC()
	var created Question
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		if !in.Force {
			similar, sErr := findSimilarInRepo(ctx, scopedRepo, in.WorkspaceID, in.ProjectID, title, ctxBody, in.ObjectiveID, defaultSimilarLimit)
			if sErr != nil {
				return sErr
			}
			if len(similar) > 0 {
				return newSimilarQuestionsConflictError(op, similar)
			}
		}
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
			ID:                newUUID(),
			WorkspaceID:       in.WorkspaceID,
			ProjectID:         in.ProjectID,
			ObjectiveID:       copyUUIDPtr(in.ObjectiveID),
			TaskID:            primaryTaskID,
			TaskIDs:           taskIDs,
			SequenceNumber:    seq,
			Identifier:        identifier,
			Title:             title,
			Context:           ctxBody,
			Status:            StatusOpen,
			PriorityRank:      priority,
			AnswerMode:        mode,
			Options:           normOptions,
			AllowCustomAnswer: allowCustom,
			GitBranch:         gitBranch,
			AskedByActorID:    caller.ActorID,
			CreatedAt:         now,
			UpdatedAt:         now,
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
	normBranch, branchViolation := gitref.NormalizeBranch(filter.GitBranch)
	if branchViolation != nil {
		violations = append(violations, *branchViolation)
	}
	if len(violations) > 0 {
		return nil, errs.Validation(op, "invalid question list filter", violations...)
	}

	normalized := filter
	normalized.GitBranch = gitref.EffectiveFilter(normBranch)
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
	if in.ClearTask && (in.TaskID != nil || (in.ReplaceTaskIDs && len(in.TaskIDs) > 0) || len(in.AddTaskIDs) > 0) {
		violations = append(violations, errs.FieldViolation{
			Field:       "task_id",
			Description: "cannot combine clear_task with task_id, task_ids, or add_task_ids",
		})
	}
	if in.TaskID != nil && *in.TaskID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "task_id",
			Description: "task_id must be a valid non-nil UUID",
		})
	}
	for _, tid := range in.TaskIDs {
		if tid == uuid.Nil {
			violations = append(violations, errs.FieldViolation{
				Field:       "task_ids",
				Description: "task_ids must contain only non-nil UUIDs",
			})
			break
		}
	}
	for _, tid := range in.AddTaskIDs {
		if tid == uuid.Nil {
			violations = append(violations, errs.FieldViolation{
				Field:       "add_task_ids",
				Description: "add_task_ids must contain only non-nil UUIDs",
			})
			break
		}
	}
	for _, tid := range in.RemoveTaskIDs {
		if tid == uuid.Nil {
			violations = append(violations, errs.FieldViolation{
				Field:       "remove_task_ids",
				Description: "remove_task_ids must contain only non-nil UUIDs",
			})
			break
		}
	}
	if in.AnswerMode != nil && *in.AnswerMode != "" && !in.AnswerMode.Valid() {
		violations = append(violations, errs.FieldViolation{
			Field:       "answer_mode",
			Description: "answer_mode must be text, single_select, or multi_select",
		})
	}
	var nextBranch string
	if in.GitBranch != nil {
		var branchViolation *errs.FieldViolation
		nextBranch, branchViolation = gitref.NormalizeBranch(*in.GitBranch)
		if branchViolation != nil {
			violations = append(violations, *branchViolation)
		}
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
		changingModeOrOpts := in.AnswerMode != nil || in.ReplaceOptions || in.AllowCustomAnswer != nil
		if current.Status == StatusAnswered && changingModeOrOpts {
			return errs.New(errs.ErrPreconditionFailed, op, "answered question must be reopened before changing answer mode or options")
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
		next.TaskIDs = applyTaskLinkUpdate(current.TaskID, current.TaskIDs, in)
		if len(next.TaskIDs) > 0 {
			first := next.TaskIDs[0]
			next.TaskID = &first
		} else {
			next.TaskID = nil
		}

		if changingModeOrOpts {
			targetMode := current.AnswerMode
			if targetMode == "" {
				targetMode = AnswerModeText
			}
			if in.AnswerMode != nil && *in.AnswerMode != "" {
				targetMode = *in.AnswerMode
			}
			targetOpts := current.Options
			if in.ReplaceOptions {
				targetOpts = in.Options
			}
			customFlag := current.AllowCustomAnswer
			if in.AllowCustomAnswer != nil {
				customFlag = *in.AllowCustomAnswer
			}
			normMode, normOpts, normCustom, optViolations := normalizeAndValidateOptions(targetMode, targetOpts, &customFlag)
			if len(optViolations) > 0 {
				return errs.Validation(op, "invalid question answer mode or options", optViolations...)
			}
			next.AnswerMode = normMode
			next.Options = normOpts
			next.AllowCustomAnswer = normCustom
		}
		if in.GitBranch != nil {
			next.GitBranch = nextBranch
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

	rawAnswer := strings.TrimSpace(in.Answer)
	selectedInput := dedupeTrimmedStrings(in.SelectedOptionIDs)
	var violations []errs.FieldViolation
	if in.QuestionID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if utf8.RuneCountInString(rawAnswer) > maxQuestionAnswerRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "answer",
			Description: "answer must not exceed 16000 characters",
		})
	}
	if len(selectedInput) > maxQuestionOptions {
		violations = append(violations, errs.FieldViolation{
			Field:       "selected_option_ids",
			Description: "selected_option_ids must not exceed 12 items",
		})
	}
	if rawAnswer == "" && len(selectedInput) == 0 {
		violations = append(violations, errs.FieldViolation{
			Field:       "answer",
			Description: "answer or at least one selected option is required",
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
		composedAnswer, validSelected, aErr := validateAndComposeAnswer(op, current, selectedInput, rawAnswer)
		if aErr != nil {
			return aErr
		}
		oldSnapshot, err := marshalSnapshot(op, current)
		if err != nil {
			return err
		}

		persisted, err := scopedRepo.Answer(ctx, in.WorkspaceID, in.QuestionID, caller.ActorID, composedAnswer, validSelected, now)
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

// SubmitQuestion marks an open or submitted Question as externally submitted
// (for example, posted on ClickUp) and awaiting a client reply.
func (s *ServiceSkeleton) SubmitQuestion(ctx context.Context, in SubmitQuestionInput) (Question, error) {
	const op = "question.Service.SubmitQuestion"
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
	if utf8.RuneCountInString(note) > maxQuestionSubmittedNoteRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "note",
			Description: "note must not exceed 1000 characters",
		})
	}
	if len(violations) > 0 {
		return Question{}, errs.Validation(op, "invalid question submit parameters", violations...)
	}

	now := time.Now().UTC()
	var updated Question
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		current, err := scopedRepo.GetByID(ctx, in.WorkspaceID, in.QuestionID)
		if err != nil {
			return err
		}
		if current.Status == StatusAnswered || current.Status == StatusDismissed {
			return errs.New(errs.ErrPreconditionFailed, op, "answered or dismissed question must be reopened before marking submitted")
		}
		oldSnapshot, err := marshalSnapshot(op, current)
		if err != nil {
			return err
		}
		submittedAt := now
		if current.Status == StatusSubmitted && current.SubmittedAt != nil && !current.SubmittedAt.IsZero() {
			submittedAt = current.SubmittedAt.UTC()
		}

		persisted, err := scopedRepo.Submit(ctx, in.WorkspaceID, in.QuestionID, note, submittedAt)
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

// LinkExternalComment attaches a newly published external tracker comment thread
// to an open or submitted Question and marks it StatusSubmitted.
func (s *ServiceSkeleton) LinkExternalComment(ctx context.Context, in LinkExternalCommentInput) (Question, error) {
	const op = "question.Service.LinkExternalComment"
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

	provider := strings.ToLower(strings.TrimSpace(in.Provider))
	extTaskID := strings.TrimSpace(in.ExternalTaskID)
	extCommentID := strings.TrimSpace(in.ExternalCommentID)
	extCommentURL := strings.TrimSpace(in.ExternalCommentURL)
	note := strings.TrimSpace(in.Note)

	var violations []errs.FieldViolation
	if in.QuestionID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if provider == "" {
		violations = append(violations, errs.FieldViolation{
			Field:       "provider",
			Description: "provider must not be empty",
		})
	}
	if extTaskID == "" {
		violations = append(violations, errs.FieldViolation{
			Field:       "external_task_id",
			Description: "external_task_id must not be empty",
		})
	}
	if extCommentID == "" {
		violations = append(violations, errs.FieldViolation{
			Field:       "external_comment_id",
			Description: "external_comment_id must not be empty",
		})
	}
	if extCommentURL != "" && !strings.HasPrefix(extCommentURL, "https://") && !strings.HasPrefix(extCommentURL, "http://") {
		violations = append(violations, errs.FieldViolation{
			Field:       "external_comment_url",
			Description: "external_comment_url must use http:// or https://",
		})
	}
	if utf8.RuneCountInString(note) > maxQuestionSubmittedNoteRunes {
		violations = append(violations, errs.FieldViolation{
			Field:       "note",
			Description: "note must not exceed 1000 characters",
		})
	}
	if len(violations) > 0 {
		return Question{}, errs.Validation(op, "invalid external comment link parameters", violations...)
	}

	now := time.Now().UTC()
	submittedAt := in.SubmittedAt.UTC()
	if submittedAt.IsZero() {
		submittedAt = now
	}

	var updated Question
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		current, err := scopedRepo.GetByID(ctx, in.WorkspaceID, in.QuestionID)
		if err != nil {
			return err
		}
		if current.Status == StatusAnswered || current.Status == StatusDismissed {
			return errs.New(errs.ErrPreconditionFailed, op, "answered or dismissed question must be reopened before linking an external comment")
		}
		if strings.TrimSpace(current.ExternalCommentID) != "" {
			return errs.New(errs.ErrConflict, op, "question is already linked to an external comment thread")
		}
		oldSnapshot, err := marshalSnapshot(op, current)
		if err != nil {
			return err
		}

		persisted, err := scopedRepo.LinkExternalComment(ctx, LinkExternalCommentInput{
			WorkspaceID:        in.WorkspaceID,
			QuestionID:         in.QuestionID,
			Provider:           provider,
			ExternalTaskID:     extTaskID,
			ExternalCommentID:  extCommentID,
			ExternalCommentURL: extCommentURL,
			Note:               note,
			SubmittedAt:        submittedAt,
		})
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

// SyncExternalReplies reconciles synchronized upstream replies for a comment-linked
// Question, caps stored replies at 200 most recent entries, and emits an audit log
// entry strictly when new or modified replies are observed.
func (s *ServiceSkeleton) SyncExternalReplies(ctx context.Context, in SyncExternalRepliesInput) (Question, int, error) {
	const op = "question.Service.SyncExternalReplies"
	if err := checkContext(ctx, op); err != nil {
		return Question{}, 0, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return Question{}, 0, err
	}
	if in.QuestionID == uuid.Nil {
		return Question{}, 0, errs.Validation(op, "question_id is required", errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}
	if err := s.ensureWriteReady(op); err != nil {
		return Question{}, 0, err
	}

	normalized := normalizeExternalReplies(in.Replies)
	syncedAt := in.SyncedAt.UTC()
	if syncedAt.IsZero() {
		syncedAt = time.Now().UTC()
	}

	var (
		updated  Question
		newCount int
	)
	if err := s.txMgr.WithTransaction(ctx, func(ctx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		current, err := scopedRepo.GetByID(ctx, in.WorkspaceID, in.QuestionID)
		if err != nil {
			return err
		}
		if strings.TrimSpace(current.ExternalCommentID) == "" {
			return errs.New(errs.ErrPreconditionFailed, op, "question is not linked to an external comment thread")
		}

		existingByID := make(map[string]ExternalReply, len(current.ExternalReplies))
		for _, er := range current.ExternalReplies {
			existingByID[er.ID] = er
		}
		changed := len(normalized) != len(current.ExternalReplies)
		for _, nr := range normalized {
			prev, exists := existingByID[nr.ID]
			if !exists {
				newCount++
				changed = true
				continue
			}
			if prev.Body != nr.Body || prev.AuthorName != nr.AuthorName || prev.AuthorID != nr.AuthorID || prev.IsSelf != nr.IsSelf || !prev.CreatedAt.UTC().Equal(nr.CreatedAt.UTC()) {
				changed = true
			}
		}

		var oldSnapshot []byte
		if changed {
			oldSnapshot, err = marshalSnapshot(op, current)
			if err != nil {
				return err
			}
		}

		persisted, err := scopedRepo.UpdateExternalReplies(ctx, in.WorkspaceID, in.QuestionID, normalized, syncedAt)
		if err != nil {
			return err
		}
		if changed {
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
				OccurredAt:   syncedAt,
			}); err != nil {
				return err
			}
		}
		updated = persisted
		return nil
	}); err != nil {
		return Question{}, 0, err
	}

	return updated.Clone(), newCount, nil
}

// ListQuestionsWithExternalComment returns active submitted Questions linked to an
// external comment thread inside workspaceID (optionally filtered by projectID and provider).
func (s *ServiceSkeleton) ListQuestionsWithExternalComment(
	ctx context.Context,
	workspaceID uuid.UUID,
	projectID *uuid.UUID,
	provider string,
) ([]Question, error) {
	const op = "question.Service.ListQuestionsWithExternalComment"
	if err := checkContext(ctx, op); err != nil {
		return nil, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	if err := s.ensureReadReady(op); err != nil {
		return nil, err
	}
	items, err := s.repo.ListWithExternalComment(ctx, workspaceID, copyUUIDPtr(projectID), strings.ToLower(strings.TrimSpace(provider)))
	if err != nil {
		return nil, err
	}
	out := make([]Question, len(items))
	for i := range items {
		out[i] = items[i].Clone()
	}
	return out, nil
}

func normalizeExternalReplies(in []ExternalReply) []ExternalReply {
	if len(in) == 0 {
		return nil
	}
	byID := make(map[string]ExternalReply, len(in))
	for _, r := range in {
		id := strings.TrimSpace(r.ID)
		if id == "" {
			continue
		}
		byID[id] = ExternalReply{
			ID:         id,
			AuthorID:   strings.TrimSpace(r.AuthorID),
			AuthorName: strings.TrimSpace(r.AuthorName),
			Body:       strings.TrimSpace(r.Body),
			CreatedAt:  r.CreatedAt.UTC(),
			IsSelf:     r.IsSelf,
		}
	}
	out := make([]ExternalReply, 0, len(byID))
	for _, r := range byID {
		out = append(out, r)
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	if len(out) > maxExternalReplies {
		out = out[len(out)-maxExternalReplies:]
	}
	return out
}

// ReopenQuestion transitions a submitted, answered, or dismissed Question back to StatusOpen.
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

// FindSimilarQuestions searches active open and answered questions inside
// (workspaceID, projectID) for near-duplicates matching title and optional objective affinity.
func (s *ServiceSkeleton) FindSimilarQuestions(
	ctx context.Context,
	workspaceID, projectID uuid.UUID,
	title, ctxBody string,
	objectiveID *uuid.UUID,
	limit int,
) ([]SimilarQuestion, error) {
	const op = "question.Service.FindSimilarQuestions"
	if err := checkContext(ctx, op); err != nil {
		return nil, err
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, err
	}
	if projectID == uuid.Nil {
		return nil, errs.Validation(op, "project_id is required", errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be a non-nil UUID",
		})
	}
	if err := s.ensureReadReady(op); err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = defaultSimilarLimit
	}
	return findSimilarInRepo(ctx, s.repo, workspaceID, projectID, strings.TrimSpace(title), strings.TrimSpace(ctxBody), objectiveID, limit)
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

func mergeUniqueTaskIDs(single *uuid.UUID, many []uuid.UUID) []uuid.UUID {
	var out []uuid.UUID
	seen := make(map[uuid.UUID]struct{}, len(many)+1)
	add := func(id uuid.UUID) {
		if id == uuid.Nil {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if single != nil {
		add(*single)
	}
	for _, id := range many {
		add(id)
	}
	return out
}

func applyTaskLinkUpdate(curSingle *uuid.UUID, curMany []uuid.UUID, in UpdateQuestionInput) []uuid.UUID {
	if in.ClearTask {
		return nil
	}
	var current []uuid.UUID
	if in.ReplaceTaskIDs {
		current = mergeUniqueTaskIDs(nil, in.TaskIDs)
	} else if in.TaskID != nil {
		current = mergeUniqueTaskIDs(in.TaskID, nil)
	} else {
		current = mergeUniqueTaskIDs(curSingle, curMany)
	}
	if len(in.AddTaskIDs) > 0 {
		current = mergeUniqueTaskIDs(nil, append(current, in.AddTaskIDs...))
	}
	if len(in.RemoveTaskIDs) > 0 {
		rm := make(map[uuid.UUID]struct{}, len(in.RemoveTaskIDs))
		for _, id := range in.RemoveTaskIDs {
			rm[id] = struct{}{}
		}
		filtered := make([]uuid.UUID, 0, len(current))
		for _, id := range current {
			if _, drop := rm[id]; !drop {
				filtered = append(filtered, id)
			}
		}
		current = filtered
	}
	return current
}

func normalizeAndValidateOptions(mode AnswerMode, rawOpts []Option, allowCustomIn *bool) (AnswerMode, []Option, bool, []errs.FieldViolation) {
	var violations []errs.FieldViolation
	effMode := AnswerMode(strings.ToLower(strings.TrimSpace(string(mode))))
	if effMode == "" {
		if len(rawOpts) > 0 {
			effMode = AnswerModeSingleSelect
		} else {
			effMode = AnswerModeText
		}
	}
	if !effMode.Valid() {
		violations = append(violations, errs.FieldViolation{
			Field:       "answer_mode",
			Description: "answer_mode must be text, single_select, or multi_select",
		})
		return effMode, nil, true, violations
	}

	if effMode == AnswerModeText {
		if len(rawOpts) > 0 {
			violations = append(violations, errs.FieldViolation{
				Field:       "options",
				Description: "options must be empty when answer_mode is text",
			})
		}
		return AnswerModeText, nil, true, violations
	}

	allowCustom := true
	if allowCustomIn != nil {
		allowCustom = *allowCustomIn
	}
	if len(rawOpts) < minQuestionOptions || len(rawOpts) > maxQuestionOptions {
		violations = append(violations, errs.FieldViolation{
			Field:       "options",
			Description: fmt.Sprintf("structured answer_mode %q requires between %d and %d options", effMode, minQuestionOptions, maxQuestionOptions),
		})
		return effMode, nil, allowCustom, violations
	}

	norm := make([]Option, 0, len(rawOpts))
	seenIDs := make(map[string]struct{}, len(rawOpts))
	recommendedCount := 0
	for i, opt := range rawOpts {
		id := strings.TrimSpace(opt.ID)
		if id == "" {
			id = fmt.Sprintf("opt-%d", i+1)
		}
		if utf8.RuneCountInString(id) > maxOptionIDRunes || !isValidOptionID(id) {
			violations = append(violations, errs.FieldViolation{
				Field:       fmt.Sprintf("options[%d].id", i),
				Description: "option id must be 1..64 characters matching [a-zA-Z0-9._-]",
			})
		}
		idKey := strings.ToLower(id)
		if _, dup := seenIDs[idKey]; dup {
			violations = append(violations, errs.FieldViolation{
				Field:       fmt.Sprintf("options[%d].id", i),
				Description: fmt.Sprintf("duplicate option id %q", id),
			})
		}
		seenIDs[idKey] = struct{}{}

		label := strings.TrimSpace(opt.Label)
		if label == "" || utf8.RuneCountInString(label) > maxOptionLabelRunes {
			violations = append(violations, errs.FieldViolation{
				Field:       fmt.Sprintf("options[%d].label", i),
				Description: "option label must be between 1 and 160 characters",
			})
		}
		desc := strings.TrimSpace(opt.Description)
		if utf8.RuneCountInString(desc) > maxOptionDescRunes {
			violations = append(violations, errs.FieldViolation{
				Field:       fmt.Sprintf("options[%d].description", i),
				Description: "option description must not exceed 400 characters",
			})
		}
		if opt.Recommended {
			recommendedCount++
		}
		norm = append(norm, Option{
			ID:          id,
			Label:       label,
			Description: desc,
			Recommended: opt.Recommended,
		})
	}
	if effMode == AnswerModeSingleSelect && recommendedCount > 1 {
		violations = append(violations, errs.FieldViolation{
			Field:       "options",
			Description: "single_select allows at most one recommended option",
		})
	}
	return effMode, norm, allowCustom, violations
}

func isValidOptionID(id string) bool {
	if id == "" {
		return false
	}
	for _, r := range id {
		isASCII := (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9')
		if !isASCII && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func dedupeTrimmedStrings(in []string) []string {
	var out []string
	seen := make(map[string]struct{}, len(in))
	for _, raw := range in {
		t := strings.TrimSpace(raw)
		if t == "" {
			continue
		}
		k := strings.ToLower(t)
		if _, ok := seen[k]; ok {
			continue
		}
		seen[k] = struct{}{}
		out = append(out, t)
	}
	return out
}

func validateAndComposeAnswer(op string, current Question, selectedInput []string, rawAnswer string) (string, []string, error) {
	mode := current.AnswerMode
	if mode == "" {
		mode = AnswerModeText
	}
	if mode == AnswerModeText {
		if len(selectedInput) > 0 {
			return "", nil, errs.Validation(op, "selected_option_ids cannot be provided for text questions", errs.FieldViolation{
				Field:       "selected_option_ids",
				Description: "must be empty when answer_mode is text",
			})
		}
		if rawAnswer == "" {
			return "", nil, errs.Validation(op, "answer is required", errs.FieldViolation{
				Field:       "answer",
				Description: "answer must not be empty",
			})
		}
		return rawAnswer, nil, nil
	}

	optByLowerID := make(map[string]Option, len(current.Options))
	for _, o := range current.Options {
		optByLowerID[strings.ToLower(o.ID)] = o
	}

	validSelected := make([]string, 0, len(selectedInput))
	selectedLabels := make([]string, 0, len(selectedInput))
	for _, selID := range selectedInput {
		opt, ok := optByLowerID[strings.ToLower(selID)]
		if !ok {
			return "", nil, errs.Validation(op, "unknown selected option", errs.FieldViolation{
				Field:       "selected_option_ids",
				Description: fmt.Sprintf("option %q does not exist on %s", selID, current.Identifier),
			})
		}
		validSelected = append(validSelected, opt.ID)
		selectedLabels = append(selectedLabels, opt.Label)
	}

	if mode == AnswerModeSingleSelect && len(validSelected) > 1 {
		return "", nil, errs.Validation(op, "too many selected options", errs.FieldViolation{
			Field:       "selected_option_ids",
			Description: "single_select accepts at most one option",
		})
	}

	if len(validSelected) == 0 {
		if !current.AllowCustomAnswer {
			return "", nil, errs.Validation(op, "custom answers are disabled on this question", errs.FieldViolation{
				Field:       "selected_option_ids",
				Description: "select at least one valid option",
			})
		}
		return rawAnswer, nil, nil
	}

	base := formatSelectedOptionsAnswer(mode, selectedLabels)
	if rawAnswer == "" || strings.EqualFold(rawAnswer, strings.TrimSpace(base)) {
		return base, validSelected, nil
	}
	if !current.AllowCustomAnswer {
		return "", nil, errs.Validation(op, "custom notes are disabled on this question", errs.FieldViolation{
			Field:       "answer",
			Description: "remove custom answer text when allow_custom_answer is false",
		})
	}
	composed := base + "\n\nNote: " + rawAnswer
	if utf8.RuneCountInString(composed) > maxQuestionAnswerRunes {
		runes := []rune(composed)
		composed = string(runes[:maxQuestionAnswerRunes])
	}
	return composed, validSelected, nil
}

func formatSelectedOptionsAnswer(mode AnswerMode, labels []string) string {
	if mode == AnswerModeSingleSelect && len(labels) == 1 {
		return labels[0]
	}
	var b strings.Builder
	for i, lbl := range labels {
		if i > 0 {
			b.WriteByte('\n')
		}
		b.WriteString("- ")
		b.WriteString(lbl)
	}
	return b.String()
}

var questionStopWords = map[string]struct{}{
	// English stop-words.
	"a": {}, "an": {}, "the": {}, "and": {}, "or": {}, "for": {}, "of": {}, "to": {}, "in": {}, "on": {}, "at": {},
	"by": {}, "with": {}, "from": {}, "into": {}, "about": {}, "is": {}, "are": {}, "be": {}, "was": {}, "were": {},
	"should": {}, "would": {}, "could": {}, "shall": {}, "must": {}, "can": {}, "may": {}, "will": {}, "do": {},
	"does": {}, "did": {}, "how": {}, "what": {}, "which": {}, "when": {}, "where": {}, "why": {}, "who": {},
	"this": {}, "that": {}, "these": {}, "those": {}, "we": {}, "our": {}, "it": {}, "its": {}, "as": {}, "if": {},
	"then": {}, "than": {}, "not": {}, "no": {}, "vs": {},
	// Italian stop-words.
	"il": {}, "lo": {}, "la": {}, "gli": {}, "le": {}, "un": {}, "uno": {}, "una": {}, "di": {}, "del": {},
	"dello": {}, "della": {}, "dei": {}, "degli": {}, "delle": {}, "da": {}, "nel": {}, "nella": {}, "sul": {},
	"sulla": {}, "per": {}, "con": {}, "tra": {}, "fra": {}, "che": {}, "chi": {}, "cui": {}, "come": {},
	"quale": {}, "quali": {}, "quando": {}, "dove": {}, "sono": {}, "sia": {}, "essere": {}, "fare": {},
	"non": {}, "piu": {}, "oppure": {}, "questo": {}, "questa": {}, "questi": {}, "queste": {},
}

func normalizeQuestionTitle(raw string) string {
	var b strings.Builder
	prevSpace := false
	for _, r := range strings.ToLower(strings.TrimSpace(raw)) {
		if unicode.IsLetter(r) || unicode.IsDigit(r) {
			b.WriteRune(r)
			prevSpace = false
		} else if b.Len() > 0 && !prevSpace {
			b.WriteByte(' ')
			prevSpace = true
		}
	}
	return strings.TrimSpace(b.String())
}

func questionTitleTokenSet(raw string) map[string]struct{} {
	norm := normalizeQuestionTitle(raw)
	if norm == "" {
		return nil
	}
	tokens := strings.Fields(norm)
	out := make(map[string]struct{}, len(tokens))
	for _, tok := range tokens {
		if _, isStop := questionStopWords[tok]; isStop {
			continue
		}
		if utf8.RuneCountInString(tok) <= 1 {
			continue
		}
		out[tok] = struct{}{}
	}
	return out
}

func computeTitleSimilarity(titleA, titleB string, sameObjective bool) float64 {
	normA := normalizeQuestionTitle(titleA)
	normB := normalizeQuestionTitle(titleB)
	if normA == "" || normB == "" {
		return 0
	}
	if normA == normB {
		return 1.0
	}
	setA := questionTitleTokenSet(titleA)
	setB := questionTitleTokenSet(titleB)
	if len(setA) == 0 || len(setB) == 0 {
		return 0
	}
	if len(setA) >= 3 && len(setB) >= 3 && (strings.Contains(normA, normB) || strings.Contains(normB, normA)) {
		return 0.90
	}
	inter := 0
	for tok := range setA {
		if _, ok := setB[tok]; ok {
			inter++
		}
	}
	if inter == 0 {
		return 0
	}
	union := len(setA) + len(setB) - inter
	jaccard := float64(inter) / float64(union)
	minLen := min(len(setA), len(setB))
	overlap := float64(inter) / float64(minLen)

	if inter >= 3 && (jaccard >= 0.50 || (overlap >= 0.75 && jaccard >= 0.35)) {
		return max(jaccard, 0.75*overlap)
	}
	if inter == 2 && len(setA) <= 3 && len(setB) <= 3 && jaccard >= 0.65 {
		return jaccard
	}
	if sameObjective && inter >= 3 && jaccard >= 0.42 {
		return jaccard
	}
	return 0
}

func findSimilarInRepo(
	ctx context.Context,
	repo Repository,
	workspaceID, projectID uuid.UUID,
	title, _ string,
	objectiveID *uuid.UUID,
	limit int,
) ([]SimilarQuestion, error) {
	if strings.TrimSpace(title) == "" {
		return nil, nil
	}
	var matches []SimilarQuestion
	for _, st := range []Status{StatusOpen, StatusSubmitted, StatusAnswered} {
		status := st
		offset := int32(0)
		for {
			page, err := repo.List(ctx, ListQuestionsFilter{
				WorkspaceID: workspaceID,
				ProjectID:   projectID,
				Status:      &status,
				Limit:       maxListQuestionsLimit,
				Offset:      offset,
			})
			if err != nil {
				return nil, err
			}
			for _, cand := range page {
				sameObj := objectiveID != nil && *objectiveID != uuid.Nil && cand.ObjectiveID != nil && *cand.ObjectiveID == *objectiveID
				score := computeTitleSimilarity(title, cand.Title, sameObj)
				if score > 0 {
					matches = append(matches, SimilarQuestion{
						ID:         cand.ID,
						Identifier: cand.Identifier,
						Title:      cand.Title,
						Status:     cand.Status,
						Score:      score,
					})
				}
			}
			if int32(len(page)) < maxListQuestionsLimit {
				break
			}
			offset += int32(len(page))
		}
	}
	sort.SliceStable(matches, func(i, j int) bool {
		if matches[i].Score != matches[j].Score {
			return matches[i].Score > matches[j].Score
		}
		if matches[i].Status != matches[j].Status {
			return matches[i].Status == StatusOpen
		}
		return matches[i].Identifier < matches[j].Identifier
	})
	if limit > 0 && len(matches) > limit {
		matches = matches[:limit]
	}
	return matches, nil
}

func newSimilarQuestionsConflictError(op string, matches []SimilarQuestion) error {
	summaries := make([]string, 0, len(matches))
	violations := make([]errs.FieldViolation, 0, len(matches))
	for _, m := range matches {
		summaries = append(summaries, fmt.Sprintf("%s [%s] %q", m.Identifier, m.Status, m.Title))
		violations = append(violations, errs.FieldViolation{
			Field:       m.Identifier,
			Description: fmt.Sprintf("[%s] %s", m.Status, m.Title),
		})
	}
	msg := fmt.Sprintf("similar question(s) already exist in project (pass force=true to create anyway, or reuse/linkTask instead): %s", strings.Join(summaries, ", "))
	return &errs.DomainError{
		Sentinel:     errs.ErrConflict,
		Op:           op,
		ResourceType: "question",
		Message:      msg,
		Violations:   violations,
	}
}
