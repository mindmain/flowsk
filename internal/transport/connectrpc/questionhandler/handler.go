// Package questionhandler implements the Buf ConnectRPC `QuestionServiceHandler`
// transport adapter for workspace- and project-scoped open clarification questions.
//
// Architectural Boundaries (`ocinsh-connectrpc-go-service`):
//   - Transport handlers validate wire payloads explicitly, enforce workspace
//     ownership via `authctx.RequireWorkspaceOwnership`, delegate business logic
//     to `question.Service`, serialize responses strictly via `ToProto()`, and
//     translate errors through `connectrpc.MapDomainError`.
//   - Dependencies are resolved immediately in `New` via segregated
//     `DataDependencies` and `ServicesDependencies` provider interfaces.
package questionhandler

import (
	"context"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_question_pb "github.com/mindmain/flowsk/gen/go/flowsk/question/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/question/v1/flowsk_question_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"google.golang.org/protobuf/types/known/timestamppb"
)

const (
	defaultQuestionPageSize int32 = 50
	maxQuestionPageSize     int32 = 200
	maxQuestionTitleRunes         = 300
	maxSearchQueryRunes           = 256
)

// DataDependencies defines the segregated persistence provider contracts consumed
// by `New` to extract concrete question repository and transaction dependencies.
type DataDependencies interface {
	db.TxManagerProvider
	db.QuestionRepoProvider
}

// ServicesDependencies defines the segregated application service provider contract
// consumed by `New` to extract the question domain service.
type ServicesDependencies interface {
	// QuestionService returns the resolved question domain service.
	QuestionService() question.Service
}

// Handler implements `flowsk_question_pbconnect.QuestionServiceHandler` with
// pre-resolved domain dependencies and zero stored provider wrappers.
type Handler struct {
	txMgr tx.Manager
	repo  question.Repository
	svc   question.Service
}

// Compile-time assertion ensuring *Handler satisfies QuestionServiceHandler.
var _ flowsk_question_pbconnect.QuestionServiceHandler = (*Handler)(nil)

// New resolves `DataDependencies` and `ServicesDependencies` immediately at startup
// and returns an immutable `QuestionService` ConnectRPC handler.
// When `svcDeps` is nil or returns a nil service, a default `question.Service`
// is constructed from the resolved repository and transaction manager.
func New(dataDeps DataDependencies, svcDeps ServicesDependencies) *Handler {
	var (
		txMgr tx.Manager
		repo  question.Repository
		svc   question.Service
	)
	if dataDeps != nil {
		txMgr = dataDeps.TxManager()
		repo = dataDeps.QuestionRepository()
	}
	if svcDeps != nil {
		svc = svcDeps.QuestionService()
	}
	if svc == nil {
		svc = question.NewService(repo, txMgr)
	}
	return &Handler{
		txMgr: txMgr,
		repo:  repo,
		svc:   svc,
	}
}

// Service returns the resolved `question.Service` bound to this handler.
func (h *Handler) Service() question.Service {
	if h == nil {
		return nil
	}
	return h.svc
}

// Repository returns the resolved `question.Repository` bound to this handler.
func (h *Handler) Repository() question.Repository {
	if h == nil {
		return nil
	}
	return h.repo
}

// TxManager returns the resolved `tx.Manager` bound to this handler.
func (h *Handler) TxManager() tx.Manager {
	if h == nil {
		return nil
	}
	return h.txMgr
}

// CreateQuestion mints a sequential project question identifier and opens a new Question.
func (h *Handler) CreateQuestion(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.CreateQuestionRequest],
) (*connect.Response[flowsk_question_pb.CreateQuestionResponse], error) {
	const op = "questionhandler.CreateQuestion"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	projectID, err := connectrpc.ParseRequiredUUID(op, "project_id", req.Msg.GetProjectId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	objectiveID, err := connectrpc.ParseOptionalUUID(op, "objective_id", req.Msg.ObjectiveId)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	taskID, err := connectrpc.ParseOptionalUUID(op, "task_id", req.Msg.TaskId)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	taskIDs, err := parseUUIDSlice(op, "task_ids", req.Msg.GetTaskIds())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	answerMode, err := parseQuestionAnswerMode(op, req.Msg.GetAnswerMode())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	options := parseProtoQuestionOptions(req.Msg.GetOptions())

	title := strings.TrimSpace(req.Msg.GetTitle())
	if title == "" || utf8.RuneCountInString(title) > maxQuestionTitleRunes {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "invalid title", errs.FieldViolation{
			Field:       "title",
			Description: "title must be between 1 and 300 characters",
		}))
	}

	var priorityPtr *int32
	if req.Msg.PriorityRank != nil {
		rank := req.Msg.GetPriorityRank()
		if rank < 0 || rank > 4 {
			return nil, connectrpc.MapDomainError(errs.Validation(op, "invalid priority_rank", errs.FieldViolation{
				Field:       "priority_rank",
				Description: "priority_rank must be between 0 and 4",
			}))
		}
		priorityPtr = &rank
	}

	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	created, err := h.svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID:       workspaceID,
		ProjectID:         projectID,
		ObjectiveID:       objectiveID,
		TaskID:            taskID,
		TaskIDs:           taskIDs,
		Title:             title,
		Context:           req.Msg.GetContext(),
		PriorityRank:      priorityPtr,
		AnswerMode:        answerMode,
		Options:           options,
		AllowCustomAnswer: req.Msg.AllowCustomAnswer,
		Force:             req.Msg.GetForce(),
		GitBranch:         req.Msg.GetGitBranch(),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	return connect.NewResponse(&flowsk_question_pb.CreateQuestionResponse{
		Question: created.ToProto(),
	}), nil
}

// GetQuestion retrieves a single active Question by UUID within the caller's workspace.
func (h *Handler) GetQuestion(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.GetQuestionRequest],
) (*connect.Response[flowsk_question_pb.GetQuestionResponse], error) {
	const op = "questionhandler.GetQuestion"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	questionID, err := connectrpc.ParseRequiredUUID(op, "question_id", req.Msg.GetQuestionId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	found, err := h.svc.GetQuestion(ctx, workspaceID, questionID)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	return connect.NewResponse(&flowsk_question_pb.GetQuestionResponse{
		Question: found.ToProto(),
	}), nil
}

// ListQuestions searches and filters Questions within a workspace with pagination.
func (h *Handler) ListQuestions(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.ListQuestionsRequest],
) (*connect.Response[flowsk_question_pb.ListQuestionsResponse], error) {
	const op = "questionhandler.ListQuestions"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	projectIDPtr, err := connectrpc.ParseOptionalUUID(op, "project_id", req.Msg.ProjectId)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	objectiveIDPtr, err := connectrpc.ParseOptionalUUID(op, "objective_id", req.Msg.ObjectiveId)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	taskIDPtr, err := connectrpc.ParseOptionalUUID(op, "task_id", req.Msg.TaskId)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	statusPtr, err := parseQuestionStatus(op, req.Msg.GetStatusFilter(), true)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	searchQuery := strings.TrimSpace(req.Msg.GetSearchQuery())
	if utf8.RuneCountInString(searchQuery) > maxSearchQueryRunes {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "invalid search_query", errs.FieldViolation{
			Field:       "search_query",
			Description: "search_query must not exceed 256 characters",
		}))
	}
	limit, offset, err := connectrpc.ParsePagination(op, req.Msg.GetPageSize(), maxQuestionPageSize, req.Msg.GetPageToken())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	var projectID uuid.UUID
	if projectIDPtr != nil {
		projectID = *projectIDPtr
	}

	effectiveLimit := limit
	if effectiveLimit <= 0 {
		effectiveLimit = defaultQuestionPageSize
	}
	// Request one lookahead row whenever possible so next_page_token is exact
	// without issuing a separate query; domain.Service caps Limit at 200.
	fetchLimit := effectiveLimit + 1
	if fetchLimit > maxQuestionPageSize {
		fetchLimit = maxQuestionPageSize
	}

	branchFilter, unbranchedOnly := parseGitBranchFilter(req.Msg.GetGitBranchFilter())
	filter := question.ListQuestionsFilter{
		WorkspaceID:    workspaceID,
		ProjectID:      projectID,
		ObjectiveID:    objectiveIDPtr,
		TaskID:         taskIDPtr,
		Status:         statusPtr,
		SearchQuery:    searchQuery,
		GitBranch:      branchFilter,
		UnbranchedOnly: unbranchedOnly,
		Limit:          fetchLimit,
		Offset:         offset,
	}
	items, err := h.svc.ListQuestions(ctx, filter)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	var nextPageToken string
	if len(items) > int(effectiveLimit) {
		items = items[:effectiveLimit]
		nextPageToken = strconv.Itoa(int(offset + effectiveLimit))
	} else if effectiveLimit == maxQuestionPageSize && len(items) == int(effectiveLimit) {
		probeFilter := filter
		probeFilter.Limit = 1
		probeFilter.Offset = offset + effectiveLimit
		more, probeErr := h.svc.ListQuestions(ctx, probeFilter)
		if probeErr != nil {
			return nil, connectrpc.MapDomainError(probeErr)
		}
		if len(more) > 0 {
			nextPageToken = strconv.Itoa(int(offset + effectiveLimit))
		}
	}

	out := make([]*flowsk_question_pb.Question, 0, len(items))
	for i := range items {
		out = append(out, items[i].ToProto())
	}
	return connect.NewResponse(&flowsk_question_pb.ListQuestionsResponse{
		Questions:     out,
		NextPageToken: nextPageToken,
	}), nil
}

// UpdateQuestion modifies mutable question metadata or Objective/Task links.
func (h *Handler) UpdateQuestion(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.UpdateQuestionRequest],
) (*connect.Response[flowsk_question_pb.UpdateQuestionResponse], error) {
	const op = "questionhandler.UpdateQuestion"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	questionID, err := connectrpc.ParseRequiredUUID(op, "question_id", req.Msg.GetQuestionId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	objectiveID, err := connectrpc.ParseOptionalUUID(op, "objective_id", req.Msg.ObjectiveId)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	taskID, err := connectrpc.ParseOptionalUUID(op, "task_id", req.Msg.TaskId)
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	taskIDs, err := parseUUIDSlice(op, "task_ids", req.Msg.GetTaskIds())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	addTaskIDs, err := parseUUIDSlice(op, "add_task_ids", req.Msg.GetAddTaskIds())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	removeTaskIDs, err := parseUUIDSlice(op, "remove_task_ids", req.Msg.GetRemoveTaskIds())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	var answerModePtr *question.AnswerMode
	if req.Msg.GetAnswerMode() != flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_UNSPECIFIED {
		m, mErr := parseQuestionAnswerMode(op, req.Msg.GetAnswerMode())
		if mErr != nil {
			return nil, connectrpc.MapDomainError(mErr)
		}
		answerModePtr = &m
	}
	options := parseProtoQuestionOptions(req.Msg.GetOptions())

	var titlePtr *string
	if req.Msg.Title != nil {
		trimmed := strings.TrimSpace(*req.Msg.Title)
		if trimmed == "" || utf8.RuneCountInString(trimmed) > maxQuestionTitleRunes {
			return nil, connectrpc.MapDomainError(errs.Validation(op, "invalid title", errs.FieldViolation{
				Field:       "title",
				Description: "title must be between 1 and 300 characters",
			}))
		}
		titlePtr = &trimmed
	}
	var contextPtr *string
	if req.Msg.Context != nil {
		val := *req.Msg.Context
		contextPtr = &val
	}
	var priorityPtr *int32
	if req.Msg.PriorityRank != nil {
		rank := *req.Msg.PriorityRank
		if rank < 0 || rank > 4 {
			return nil, connectrpc.MapDomainError(errs.Validation(op, "invalid priority_rank", errs.FieldViolation{
				Field:       "priority_rank",
				Description: "priority_rank must be between 0 and 4",
			}))
		}
		priorityPtr = &rank
	}

	clearObjective := req.Msg.GetClearObjective()
	if clearObjective && objectiveID != nil {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "conflicting objective_id update", errs.FieldViolation{
			Field:       "objective_id",
			Description: "cannot both set objective_id and clear_objective",
		}))
	}
	clearTask := req.Msg.GetClearTask()
	if clearTask && (taskID != nil || (req.Msg.GetReplaceTaskIds() && len(taskIDs) > 0) || len(addTaskIDs) > 0) {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "conflicting task_id update", errs.FieldViolation{
			Field:       "task_id",
			Description: "cannot combine clear_task with task_id, task_ids, or add_task_ids",
		}))
	}

	gitBranchPtr, err := parseUpdateGitBranch(op, req.Msg.GitBranch, req.Msg.GetClearGitBranch())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	updated, err := h.svc.UpdateQuestion(ctx, question.UpdateQuestionInput{
		WorkspaceID:       workspaceID,
		QuestionID:        questionID,
		Title:             titlePtr,
		Context:           contextPtr,
		PriorityRank:      priorityPtr,
		ObjectiveID:       objectiveID,
		ClearObjective:    clearObjective,
		TaskID:            taskID,
		ClearTask:         clearTask,
		TaskIDs:           taskIDs,
		ReplaceTaskIDs:    req.Msg.GetReplaceTaskIds(),
		AddTaskIDs:        addTaskIDs,
		RemoveTaskIDs:     removeTaskIDs,
		AnswerMode:        answerModePtr,
		Options:           options,
		ReplaceOptions:    req.Msg.GetReplaceOptions(),
		AllowCustomAnswer: req.Msg.AllowCustomAnswer,
		GitBranch:         gitBranchPtr,
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	return connect.NewResponse(&flowsk_question_pb.UpdateQuestionResponse{
		Question: updated.ToProto(),
	}), nil
}

// AnswerQuestion records an authoritative answer on a Question and transitions it
// to QUESTION_STATUS_ANSWERED.
func (h *Handler) AnswerQuestion(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.AnswerQuestionRequest],
) (*connect.Response[flowsk_question_pb.AnswerQuestionResponse], error) {
	const op = "questionhandler.AnswerQuestion"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	questionID, err := connectrpc.ParseRequiredUUID(op, "question_id", req.Msg.GetQuestionId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	answer := strings.TrimSpace(req.Msg.GetAnswer())
	selectedIDs := req.Msg.GetSelectedOptionIds()
	if answer == "" && len(selectedIDs) == 0 {
		return nil, connectrpc.MapDomainError(errs.Validation(op, "answer or selected_option_ids is required", errs.FieldViolation{
			Field:       "answer",
			Description: "answer or at least one selected option is required",
		}))
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	answered, err := h.svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID:       workspaceID,
		QuestionID:        questionID,
		Answer:            answer,
		SelectedOptionIDs: selectedIDs,
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	return connect.NewResponse(&flowsk_question_pb.AnswerQuestionResponse{
		Question: answered.ToProto(),
	}), nil
}

// SubmitQuestion marks an open or submitted Question as QUESTION_STATUS_SUBMITTED.
func (h *Handler) SubmitQuestion(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.SubmitQuestionRequest],
) (*connect.Response[flowsk_question_pb.SubmitQuestionResponse], error) {
	const op = "questionhandler.SubmitQuestion"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	questionID, err := connectrpc.ParseRequiredUUID(op, "question_id", req.Msg.GetQuestionId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	submitted, err := h.svc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: workspaceID,
		QuestionID:  questionID,
		Note:        strings.TrimSpace(req.Msg.GetNote()),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	return connect.NewResponse(&flowsk_question_pb.SubmitQuestionResponse{
		Question: submitted.ToProto(),
	}), nil
}

// ReopenQuestion transitions a submitted, answered, or dismissed Question back to QUESTION_STATUS_OPEN.
func (h *Handler) ReopenQuestion(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.ReopenQuestionRequest],
) (*connect.Response[flowsk_question_pb.ReopenQuestionResponse], error) {
	const op = "questionhandler.ReopenQuestion"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	questionID, err := connectrpc.ParseRequiredUUID(op, "question_id", req.Msg.GetQuestionId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	reopened, err := h.svc.ReopenQuestion(ctx, question.ReopenQuestionInput{
		WorkspaceID: workspaceID,
		QuestionID:  questionID,
		Note:        strings.TrimSpace(req.Msg.GetNote()),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	return connect.NewResponse(&flowsk_question_pb.ReopenQuestionResponse{
		Question: reopened.ToProto(),
	}), nil
}

// DismissQuestion closes a Question as QUESTION_STATUS_DISMISSED with an optional rationale.
func (h *Handler) DismissQuestion(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.DismissQuestionRequest],
) (*connect.Response[flowsk_question_pb.DismissQuestionResponse], error) {
	const op = "questionhandler.DismissQuestion"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	questionID, err := connectrpc.ParseRequiredUUID(op, "question_id", req.Msg.GetQuestionId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	dismissed, err := h.svc.DismissQuestion(ctx, question.DismissQuestionInput{
		WorkspaceID: workspaceID,
		QuestionID:  questionID,
		Reason:      strings.TrimSpace(req.Msg.GetReason()),
	})
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	return connect.NewResponse(&flowsk_question_pb.DismissQuestionResponse{
		Question: dismissed.ToProto(),
	}), nil
}

// DeleteQuestion soft-deletes a Question within the caller's authorized workspace.
func (h *Handler) DeleteQuestion(
	ctx context.Context,
	req *connect.Request[flowsk_question_pb.DeleteQuestionRequest],
) (*connect.Response[flowsk_question_pb.DeleteQuestionResponse], error) {
	const op = "questionhandler.DeleteQuestion"
	if err := checkRequestReady(ctx, op, h, req == nil || req.Msg == nil); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	workspaceID, err := connectrpc.ParseRequiredUUID(op, "workspace_id", req.Msg.GetWorkspaceId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := connectrpc.ParseRequiredUUID(op, "actor_id", req.Msg.GetActorId()); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	questionID, err := connectrpc.ParseRequiredUUID(op, "question_id", req.Msg.GetQuestionId())
	if err != nil {
		return nil, connectrpc.MapDomainError(err)
	}
	if _, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	if err := h.svc.DeleteQuestion(ctx, workspaceID, questionID); err != nil {
		return nil, connectrpc.MapDomainError(err)
	}

	return connect.NewResponse(&flowsk_question_pb.DeleteQuestionResponse{
		DeletedQuestionId: questionID.String(),
		DeletedAt:         timestamppb.New(time.Now().UTC()),
	}), nil
}

func checkRequestReady(ctx context.Context, op string, h *Handler, missingMsg bool) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if missingMsg {
		return errs.Validation(op, "request message is required")
	}
	if h == nil || h.svc == nil {
		return errs.New(errs.ErrPreconditionFailed, op, "question service is not initialized")
	}
	return nil
}

func parseQuestionStatus(op string, s flowsk_question_pb.QuestionStatus, allowUnspecified bool) (*question.Status, error) {
	switch s {
	case flowsk_question_pb.QuestionStatus_QUESTION_STATUS_UNSPECIFIED:
		if allowUnspecified {
			return nil, nil
		}
		return nil, errs.Validation(op, "question status is required", errs.FieldViolation{
			Field:       "status",
			Description: "status must be OPEN, SUBMITTED, ANSWERED, or DISMISSED",
		})
	case flowsk_question_pb.QuestionStatus_QUESTION_STATUS_OPEN:
		st := question.StatusOpen
		return &st, nil
	case flowsk_question_pb.QuestionStatus_QUESTION_STATUS_SUBMITTED:
		st := question.StatusSubmitted
		return &st, nil
	case flowsk_question_pb.QuestionStatus_QUESTION_STATUS_ANSWERED:
		st := question.StatusAnswered
		return &st, nil
	case flowsk_question_pb.QuestionStatus_QUESTION_STATUS_DISMISSED:
		st := question.StatusDismissed
		return &st, nil
	default:
		return nil, errs.Validation(op, "invalid question status", errs.FieldViolation{
			Field:       "status_filter",
			Description: "unsupported QuestionStatus enum value",
		})
	}
}

func parseQuestionAnswerMode(op string, m flowsk_question_pb.QuestionAnswerMode) (question.AnswerMode, error) {
	switch m {
	case flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_UNSPECIFIED:
		return "", nil
	case flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_TEXT:
		return question.AnswerModeText, nil
	case flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_SINGLE_SELECT:
		return question.AnswerModeSingleSelect, nil
	case flowsk_question_pb.QuestionAnswerMode_QUESTION_ANSWER_MODE_MULTI_SELECT:
		return question.AnswerModeMultiSelect, nil
	default:
		return "", errs.Validation(op, "invalid answer_mode", errs.FieldViolation{
			Field:       "answer_mode",
			Description: "unsupported QuestionAnswerMode enum value",
		})
	}
}

func parseProtoQuestionOptions(in []*flowsk_question_pb.QuestionOption) []question.Option {
	if len(in) == 0 {
		return nil
	}
	out := make([]question.Option, 0, len(in))
	for _, opt := range in {
		if opt == nil {
			continue
		}
		out = append(out, question.Option{
			ID:          opt.GetId(),
			Label:       opt.GetLabel(),
			Description: opt.GetDescription(),
			Recommended: opt.GetRecommended(),
		})
	}
	return out
}

func parseUUIDSlice(op, field string, raw []string) ([]uuid.UUID, error) {
	if len(raw) == 0 {
		return nil, nil
	}
	out := make([]uuid.UUID, 0, len(raw))
	for _, s := range raw {
		id, err := connectrpc.ParseRequiredUUID(op, field, s)
		if err != nil {
			return nil, err
		}
		out = append(out, id)
	}
	return out, nil
}

func parseGitBranchFilter(raw string) (branch string, unbranchedOnly bool) {
	trimmed := strings.TrimSpace(raw)
	switch strings.ToLower(trimmed) {
	case "", "all", "*":
		return "", false
	case "none", "unassigned", "empty", "unbranched":
		return "", true
	default:
		return trimmed, false
	}
}

func parseUpdateGitBranch(op string, raw *string, clear bool) (*string, error) {
	if clear {
		if raw != nil && strings.TrimSpace(*raw) != "" {
			return nil, errs.Validation(op, "conflicting git_branch update", errs.FieldViolation{
				Field:       "git_branch",
				Description: "cannot both set git_branch and clear_git_branch",
			})
		}
		empty := ""
		return &empty, nil
	}
	if raw != nil {
		trimmed := strings.TrimSpace(*raw)
		return &trimmed, nil
	}
	return nil, nil
}
