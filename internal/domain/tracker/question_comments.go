// File question_comments.go implements neutral zero-branding external question
// comment formatting, manual publishing to ClickUp task threads, and idempotent
// threaded reply synchronization back into Flowsk questions.
package tracker

import (
	"context"
	"fmt"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
)

const maxExternalQuestionCommentRunes = 16000

// PublishQuestionCommentInput carries parameters for manually posting a Flowsk
// Question as a neutral top-level comment on a linked external tracker task.
type PublishQuestionCommentInput struct {
	// WorkspaceID is the mandatory tenant boundary.
	WorkspaceID uuid.UUID
	// QuestionID identifies the Flowsk Question to publish externally.
	QuestionID uuid.UUID
	// ConnectionID optionally selects a specific tracker connection (defaults to the project's binding).
	ConnectionID *uuid.UUID
	// ExternalTaskID optionally overrides the upstream task ID (defaults to the primary linked task).
	ExternalTaskID string
	// CommentBody optionally supplies a user-edited neutral comment body.
	CommentBody string
	// NotifyAll requests upstream participant notifications when true.
	NotifyAll bool
}

// PublishQuestionCommentResult returns the updated Question and upstream comment metadata.
type PublishQuestionCommentResult struct {
	// Question is the persisted Question transitioned to StatusSubmitted with external linkage.
	Question question.Question
	// ExternalCommentID is the provider-native top-level comment identifier.
	ExternalCommentID string
	// ExternalTaskID is the provider-native task identifier hosting the comment.
	ExternalTaskID string
	// ExternalCommentURL is an optional validated HTTP(S) deep link to the task/comment.
	ExternalCommentURL string
}

// SyncQuestionRepliesInput configures pulling threaded replies from external tracker
// comments into submitted Flowsk Questions.
type SyncQuestionRepliesInput struct {
	// WorkspaceID is the mandatory tenant boundary.
	WorkspaceID uuid.UUID
	// ProjectID optionally scopes reply synchronization to one Flowsk project.
	ProjectID *uuid.UUID
	// QuestionID optionally refreshes one specific externally-linked Question.
	QuestionID *uuid.UUID
	// Provider optionally filters by tracker provider (defaults to ProviderClickUp when empty).
	Provider ProviderKind
	// ConnectionID optionally pins the tracker connection used to fetch replies.
	ConnectionID *uuid.UUID
}

// SyncQuestionRepliesResult summarizes a reply synchronization pass.
type SyncQuestionRepliesResult struct {
	// CheckedCount counts submitted externally-linked questions inspected upstream.
	CheckedCount int32
	// UpdatedCount counts questions whose stored reply list changed or received a refresh.
	UpdatedCount int32
	// NewRepliesCount counts newly observed reply IDs appended across checked questions.
	NewRepliesCount int32
	// Questions holds updated Question snapshots returned for UI/CLI refresh.
	Questions []question.Question
}

// FormatNeutralExternalQuestionComment formats a compact, self-contained Markdown
// comment suitable for posting directly on a client-facing tracker task.
//
// Zero-Branding Invariant:
//   - The output NEVER contains "Flowsk", "flowsk", internal question identifiers
//     (such as "PRJ-Q1"), or agent markers (such as "claude:" or "flowsk:").
func FormatNeutralExternalQuestionComment(q question.Question) string {
	var b strings.Builder

	title := strings.TrimSpace(q.Title)
	if title != "" {
		b.WriteString("**")
		b.WriteString(title)
		b.WriteString("**")
	}

	if ctxBody := strings.TrimSpace(q.Context); ctxBody != "" {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString(ctxBody)
	}

	if len(q.Options) > 0 {
		if b.Len() > 0 {
			b.WriteString("\n\n")
		}
		b.WriteString("**Options**\n")
		for i, opt := range q.Options {
			if i > 0 {
				b.WriteByte('\n')
			}
			fmt.Fprintf(&b, "%d. **%s**", i+1, strings.TrimSpace(opt.Label))
			if desc := strings.TrimSpace(opt.Description); desc != "" {
				b.WriteString(": ")
				b.WriteString(desc)
			}
			if opt.Recommended {
				b.WriteString(" (recommended)")
			}
		}
		if q.AllowCustomAnswer {
			b.WriteString("\n\nA different answer is also fine.")
		}
	}

	if b.Len() > 0 {
		b.WriteString("\n\n")
	}
	b.WriteString("Reply to this comment to answer.")
	return b.String()
}

// PublishQuestionComment posts a neutral comment to the linked ClickUp task and
// atomically links the returned comment ID onto the Question (transitioning it to StatusSubmitted).
func (s *ServiceImpl) PublishQuestionComment(ctx context.Context, in PublishQuestionCommentInput) (PublishQuestionCommentResult, error) {
	const op = "tracker.Service.PublishQuestionComment"
	if err := checkContext(ctx, op); err != nil {
		return PublishQuestionCommentResult{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return PublishQuestionCommentResult{}, err
	}
	if s.repo == nil || s.questionSvc == nil || s.registry == nil {
		return PublishQuestionCommentResult{}, errs.New(errs.ErrNotImplemented, op, "tracker question dependencies are not configured")
	}
	if in.QuestionID == uuid.Nil {
		return PublishQuestionCommentResult{}, errs.Validation(op, "question_id is required", errs.FieldViolation{
			Field:       "question_id",
			Description: "question_id must be a non-nil UUID",
		})
	}

	q, err := s.questionSvc.GetQuestion(ctx, caller.WorkspaceID, in.QuestionID)
	if err != nil {
		return PublishQuestionCommentResult{}, err
	}
	if q.Status == question.StatusAnswered || q.Status == question.StatusDismissed {
		return PublishQuestionCommentResult{}, errs.New(errs.ErrPreconditionFailed, op, "answered or dismissed question must be reopened before publishing externally")
	}
	if strings.TrimSpace(q.ExternalCommentID) != "" {
		return PublishQuestionCommentResult{}, errs.New(errs.ErrConflict, op, "question is already linked to an external comment thread")
	}

	rawTaskID, commentURL, resolveErr := s.resolveQuestionExternalTask(ctx, op, caller.WorkspaceID, q, in.ExternalTaskID)
	if resolveErr != nil {
		return PublishQuestionCommentResult{}, resolveErr
	}

	conn, err := s.resolveQuestionConnection(ctx, caller.WorkspaceID, q.ProjectID, ProviderClickUp, in.ConnectionID)
	if err != nil {
		return PublishQuestionCommentResult{}, err
	}
	if !conn.Enabled {
		return PublishQuestionCommentResult{}, errs.New(errs.ErrPreconditionFailed, op, fmt.Sprintf("tracker connection %q is disabled", conn.DisplayName))
	}
	if strings.TrimSpace(conn.APIToken) == "" {
		return PublishQuestionCommentResult{}, errs.New(errs.ErrPreconditionFailed, op, "tracker Personal API Token is not configured")
	}

	client, err := s.registry.Get(conn.Provider)
	if err != nil {
		return PublishQuestionCommentResult{}, err
	}

	body := strings.TrimSpace(in.CommentBody)
	if body == "" {
		body = FormatNeutralExternalQuestionComment(q)
	}
	if utf8.RuneCountInString(body) > maxExternalQuestionCommentRunes {
		return PublishQuestionCommentResult{}, errs.Validation(op, "comment_body exceeds maximum length", errs.FieldViolation{
			Field:       "comment_body",
			Description: "comment_body must not exceed 16000 characters",
		})
	}

	// Execute remote ClickUp comment creation outside any database transaction.
	extComment, err := client.CreateTaskComment(ctx, Credentials{
		APIToken: conn.APIToken,
		BaseURL:  conn.APIBaseURL,
	}, rawTaskID, body, in.NotifyAll)
	if err != nil {
		return PublishQuestionCommentResult{}, err
	}
	if strings.TrimSpace(extComment.ID) == "" {
		return PublishQuestionCommentResult{}, errs.New(errs.ErrUnavailable, op, "upstream tracker did not return a comment identifier")
	}

	submittedAt := extComment.CreatedAt.UTC()
	if submittedAt.IsZero() {
		submittedAt = time.Now().UTC()
	}
	updated, err := s.questionSvc.LinkExternalComment(ctx, question.LinkExternalCommentInput{
		WorkspaceID:        caller.WorkspaceID,
		QuestionID:         q.ID,
		Provider:           string(conn.Provider),
		ExternalTaskID:     rawTaskID,
		ExternalCommentID:  strings.TrimSpace(extComment.ID),
		ExternalCommentURL: commentURL,
		SubmittedAt:        submittedAt,
	})
	if err != nil {
		return PublishQuestionCommentResult{}, err
	}
	return PublishQuestionCommentResult{
		Question:           updated,
		ExternalCommentID:  updated.ExternalCommentID,
		ExternalTaskID:     updated.ExternalTaskID,
		ExternalCommentURL: updated.ExternalCommentURL,
	}, nil
}

// SyncQuestionReplies fetches threaded replies for submitted externally-linked questions
// and stores them read-only inside Flowsk without modifying upstream comments.
func (s *ServiceImpl) SyncQuestionReplies(ctx context.Context, in SyncQuestionRepliesInput) (SyncQuestionRepliesResult, error) {
	const op = "tracker.Service.SyncQuestionReplies"
	if err := checkContext(ctx, op); err != nil {
		return SyncQuestionRepliesResult{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return SyncQuestionRepliesResult{}, err
	}
	if s.repo == nil || s.questionSvc == nil || s.registry == nil {
		return SyncQuestionRepliesResult{}, errs.New(errs.ErrNotImplemented, op, "tracker question dependencies are not configured")
	}

	prov := ProviderClickUp
	if strings.TrimSpace(string(in.Provider)) != "" {
		parsed, pErr := ParseProviderKind(string(in.Provider))
		if pErr != nil {
			return SyncQuestionRepliesResult{}, pErr
		}
		prov = parsed
	}

	singleMode := in.QuestionID != nil && *in.QuestionID != uuid.Nil
	var targets []question.Question
	if singleMode {
		q, qErr := s.questionSvc.GetQuestion(ctx, caller.WorkspaceID, *in.QuestionID)
		if qErr != nil {
			return SyncQuestionRepliesResult{}, qErr
		}
		if q.Status != question.StatusSubmitted || strings.TrimSpace(q.ExternalCommentID) == "" {
			return SyncQuestionRepliesResult{}, errs.New(errs.ErrPreconditionFailed, op, "question is not a submitted externally-linked thread")
		}
		targets = []question.Question{q}
	} else {
		list, lErr := s.questionSvc.ListQuestionsWithExternalComment(ctx, caller.WorkspaceID, in.ProjectID, string(prov))
		if lErr != nil {
			return SyncQuestionRepliesResult{}, lErr
		}
		targets = list
	}

	if len(targets) == 0 {
		return SyncQuestionRepliesResult{}, nil
	}

	connCache := make(map[uuid.UUID]Connection)
	selfUserCache := make(map[uuid.UUID]string)
	var out SyncQuestionRepliesResult

	for _, q := range targets {
		if err := ctx.Err(); err != nil {
			return out, fmt.Errorf("%s: %w", op, err)
		}
		qProv := prov
		if p := strings.TrimSpace(q.ExternalProvider); p != "" {
			if parsed, pErr := ParseProviderKind(p); pErr == nil {
				qProv = parsed
			}
		}

		conn, cErr := s.resolveQuestionConnection(ctx, caller.WorkspaceID, q.ProjectID, qProv, in.ConnectionID)
		if cErr != nil {
			if singleMode {
				return out, cErr
			}
			continue
		}
		if !conn.Enabled || strings.TrimSpace(conn.APIToken) == "" {
			if singleMode {
				return out, errs.New(errs.ErrPreconditionFailed, op, "tracker connection is disabled or missing API token")
			}
			continue
		}
		connCache[conn.ID] = conn

		client, clErr := s.registry.Get(conn.Provider)
		if clErr != nil {
			if singleMode {
				return out, clErr
			}
			continue
		}
		creds := Credentials{APIToken: conn.APIToken, BaseURL: conn.APIBaseURL}
		selfID := s.resolveSelfUserID(ctx, conn.ID, client, creds, selfUserCache)

		updated, newCount, changed, rErr := s.syncSingleQuestionReplies(ctx, caller.WorkspaceID, q, client, creds, selfID)
		if rErr != nil {
			if singleMode {
				return out, rErr
			}
			continue
		}
		out.CheckedCount++
		if changed || newCount > 0 {
			out.UpdatedCount++
			out.NewRepliesCount += int32(newCount)
			out.Questions = append(out.Questions, updated)
		} else if singleMode {
			out.Questions = append(out.Questions, updated)
		}
	}
	return out, nil
}

func (s *ServiceImpl) syncBindingQuestionReplies(
	ctx context.Context,
	workspaceID uuid.UUID,
	binding ProjectBinding,
	conn Connection,
	client Client,
	creds Credentials,
) int32 {
	if s.questionSvc == nil {
		return 0
	}
	projID := binding.ProjectID
	targets, err := s.questionSvc.ListQuestionsWithExternalComment(ctx, workspaceID, &projID, string(binding.Provider))
	if err != nil || len(targets) == 0 {
		return 0
	}
	selfUserCache := make(map[uuid.UUID]string)
	selfID := s.resolveSelfUserID(ctx, conn.ID, client, creds, selfUserCache)

	var totalNew int32
	for _, q := range targets {
		if ctx.Err() != nil {
			break
		}
		_, newCount, _, sErr := s.syncSingleQuestionReplies(ctx, workspaceID, q, client, creds, selfID)
		if sErr != nil {
			continue
		}
		totalNew += int32(newCount)
	}
	return totalNew
}

func (s *ServiceImpl) syncSingleQuestionReplies(
	ctx context.Context,
	workspaceID uuid.UUID,
	q question.Question,
	client Client,
	creds Credentials,
	selfUserID string,
) (question.Question, int, bool, error) {
	replies, err := client.ListCommentReplies(ctx, creds, strings.TrimSpace(q.ExternalCommentID))
	if err != nil {
		return question.Question{}, 0, false, err
	}
	mapped := make([]question.ExternalReply, 0, len(replies))
	for _, r := range replies {
		mapped = append(mapped, question.ExternalReply{
			ID:         r.ID,
			AuthorID:   r.AuthorID,
			AuthorName: r.AuthorName,
			Body:       r.Body,
			CreatedAt:  r.CreatedAt,
			IsSelf:     selfUserID != "" && r.AuthorID != "" && r.AuthorID == selfUserID,
		})
	}
	syncedAt := time.Now().UTC()
	prevCount := len(q.ExternalReplies)
	updated, newCount, sErr := s.questionSvc.SyncExternalReplies(ctx, question.SyncExternalRepliesInput{
		WorkspaceID: workspaceID,
		QuestionID:  q.ID,
		Replies:     mapped,
		SyncedAt:    syncedAt,
	})
	if sErr != nil {
		return question.Question{}, 0, false, sErr
	}
	changed := newCount > 0 || len(updated.ExternalReplies) != prevCount
	return updated, newCount, changed, nil
}

func (s *ServiceImpl) resolveSelfUserID(
	ctx context.Context,
	connID uuid.UUID,
	client Client,
	creds Credentials,
	cache map[uuid.UUID]string,
) string {
	if cached, ok := cache[connID]; ok {
		return cached
	}
	user, _, err := client.VerifyCredentials(ctx, creds)
	if err != nil {
		cache[connID] = ""
		return ""
	}
	id := strings.TrimSpace(user.ID)
	cache[connID] = id
	return id
}

func (s *ServiceImpl) resolveQuestionExternalTask(
	ctx context.Context,
	op string,
	workspaceID uuid.UUID,
	q question.Question,
	overrideTaskID string,
) (rawTaskID string, externalURL string, err error) {
	if trimmed := strings.TrimSpace(overrideTaskID); trimmed != "" {
		raw := strings.TrimPrefix(trimmed, "CU-")
		if raw == "" {
			return "", "", errs.Validation(op, "external_task_id is invalid")
		}
		// Opportunistically attach URL from primary task if it matches override ID.
		if s.taskSvc != nil && q.TaskID != nil && *q.TaskID != uuid.Nil {
			if t, tErr := s.taskSvc.GetTask(ctx, workspaceID, *q.TaskID); tErr == nil && strings.TrimPrefix(t.ExternalID, "CU-") == raw {
				if normURL, v := task.NormalizeExternalURL(t.ExternalURL); v == nil {
					externalURL = normURL
				}
			}
		}
		return raw, externalURL, nil
	}

	var primaryTaskID uuid.UUID
	if q.TaskID != nil && *q.TaskID != uuid.Nil {
		primaryTaskID = *q.TaskID
	} else if len(q.TaskIDs) > 0 && q.TaskIDs[0] != uuid.Nil {
		primaryTaskID = q.TaskIDs[0]
	}
	if primaryTaskID == uuid.Nil || s.taskSvc == nil {
		return "", "", errs.New(errs.ErrPreconditionFailed, op, "question must be linked to a ClickUp task or specify external_task_id")
	}

	t, tErr := s.taskSvc.GetTask(ctx, workspaceID, primaryTaskID)
	if tErr != nil {
		return "", "", tErr
	}
	if strings.ToLower(strings.TrimSpace(t.ExternalProvider)) != string(ProviderClickUp) || strings.TrimSpace(t.ExternalID) == "" {
		return "", "", errs.New(errs.ErrPreconditionFailed, op, "primary linked task is not linked to ClickUp")
	}
	raw, ok := extractRawUpstreamID(ProviderClickUp, t.ExternalID)
	if !ok {
		raw = strings.TrimSpace(t.ExternalID)
	}
	if normURL, v := task.NormalizeExternalURL(t.ExternalURL); v == nil {
		externalURL = normURL
	}
	return raw, externalURL, nil
}

func (s *ServiceImpl) resolveQuestionConnection(
	ctx context.Context,
	workspaceID, projectID uuid.UUID,
	provider ProviderKind,
	explicitConnID *uuid.UUID,
) (Connection, error) {
	if explicitConnID != nil && *explicitConnID != uuid.Nil {
		return s.repo.GetConnectionByID(ctx, workspaceID, *explicitConnID)
	}
	if projectID != uuid.Nil {
		bindings, err := s.repo.ListBindings(ctx, workspaceID, &projectID)
		if err == nil {
			for _, b := range bindings {
				if b.Enabled && b.Provider == provider && b.ConnectionID != uuid.Nil {
					if conn, cErr := s.repo.GetConnectionByID(ctx, workspaceID, b.ConnectionID); cErr == nil {
						return conn, nil
					}
				}
			}
		}
	}
	return s.repo.GetConnectionByProvider(ctx, workspaceID, provider)
}
