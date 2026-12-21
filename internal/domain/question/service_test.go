// File service_test.go verifies question.Service authentication, cross-tenant
// isolation, sequence allocation, answer/reopen/dismiss/update/delete lifecycle,
// validation constraints, and atomic audit rollback semantics.
package question_test

import (
	"context"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

type memTxHandle struct{}

func (memTxHandle) TxDialect() string { return "memory" }

type memAuditRecorder struct {
	entries *[]tx.AuditEntry
	failErr error
}

func (r *memAuditRecorder) Record(_ context.Context, entry tx.AuditEntry) error {
	if r.failErr != nil {
		return r.failErr
	}
	*r.entries = append(*r.entries, entry.Clone())
	return nil
}

type memScope struct {
	recorder  *memAuditRecorder
	questions map[uuid.UUID]question.Question
	seqByProj map[uuid.UUID]int64
}

func (s *memScope) Audit() tx.AuditRecorder      { return s.recorder }
func (s *memScope) IsAuditEnabled() bool         { return true }
func (s *memScope) TxHandle() tx.DialectTxHandle { return memTxHandle{} }

type memQuestionEnv struct {
	mu        sync.Mutex
	questions map[uuid.UUID]question.Question
	prefixes  map[uuid.UUID]string
	seqByProj map[uuid.UUID]int64
	audits    []tx.AuditEntry
	auditFn   func() error
}

func newMemQuestionEnv() *memQuestionEnv {
	return &memQuestionEnv{
		questions: make(map[uuid.UUID]question.Question),
		prefixes:  make(map[uuid.UUID]string),
		seqByProj: make(map[uuid.UUID]int64),
	}
}

func (e *memQuestionEnv) WithTransaction(ctx context.Context, fn tx.TxFunc) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	e.mu.Lock()
	defer e.mu.Unlock()

	stagedQ := make(map[uuid.UUID]question.Question, len(e.questions))
	for id, q := range e.questions {
		stagedQ[id] = q.Clone()
	}
	stagedSeq := make(map[uuid.UUID]int64, len(e.seqByProj))
	for pid, seq := range e.seqByProj {
		stagedSeq[pid] = seq
	}

	var stagedAudits []tx.AuditEntry
	var failErr error
	if e.auditFn != nil {
		failErr = e.auditFn()
	}
	scope := &memScope{
		recorder:  &memAuditRecorder{entries: &stagedAudits, failErr: failErr},
		questions: stagedQ,
		seqByProj: stagedSeq,
	}
	if err := fn(ctx, scope); err != nil {
		return err
	}
	e.questions = stagedQ
	e.seqByProj = stagedSeq
	e.audits = append(e.audits, stagedAudits...)
	return nil
}

func (e *memQuestionEnv) WithNoAuditTransaction(ctx context.Context, fn tx.TxFunc) error {
	return e.WithTransaction(ctx, fn)
}

type memQuestionRepo struct {
	env   *memQuestionEnv
	scope *memScope
}

func newMemQuestionRepo(env *memQuestionEnv) *memQuestionRepo {
	return &memQuestionRepo{env: env}
}

func (r *memQuestionRepo) WithScope(scope tx.Scope) question.Repository {
	ms, _ := scope.(*memScope)
	return &memQuestionRepo{env: r.env, scope: ms}
}

func (r *memQuestionRepo) readState(fn func(m map[uuid.UUID]question.Question) error) error {
	if r.scope != nil {
		return fn(r.scope.questions)
	}
	r.env.mu.Lock()
	defer r.env.mu.Unlock()
	return fn(r.env.questions)
}

func (r *memQuestionRepo) writeState(op string, fn func(s *memScope) error) error {
	if r.scope == nil {
		return errs.New(errs.ErrPreconditionFailed, op, "mutation outside transaction scope")
	}
	return fn(r.scope)
}

func (r *memQuestionRepo) NextSequence(_ context.Context, _ uuid.UUID, projectID uuid.UUID) (string, int64, error) {
	const op = "mem.QuestionRepo.NextSequence"
	var prefix string
	var next int64
	err := r.writeState(op, func(s *memScope) error {
		pfx, ok := r.env.prefixes[projectID]
		if !ok {
			return errs.New(errs.ErrNotFound, op, "project not found")
		}
		prefix = pfx
		next = s.seqByProj[projectID] + 1
		s.seqByProj[projectID] = next
		return nil
	})
	return prefix, next, err
}

func (r *memQuestionRepo) Create(_ context.Context, q question.Question) error {
	const op = "mem.QuestionRepo.Create"
	return r.writeState(op, func(s *memScope) error {
		for _, existing := range s.questions {
			if existing.DeletedAt != nil {
				continue
			}
			if existing.WorkspaceID == q.WorkspaceID && strings.EqualFold(existing.Identifier, q.Identifier) {
				return errs.New(errs.ErrConflict, op, fmt.Sprintf("duplicate identifier %q", q.Identifier))
			}
		}
		s.questions[q.ID] = q.Clone()
		return nil
	})
}

func (r *memQuestionRepo) GetByID(_ context.Context, workspaceID, questionID uuid.UUID) (question.Question, error) {
	const op = "mem.QuestionRepo.GetByID"
	var out question.Question
	err := r.readState(func(m map[uuid.UUID]question.Question) error {
		q, ok := m[questionID]
		if !ok || q.WorkspaceID != workspaceID || q.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		out = q.Clone()
		return nil
	})
	return out, err
}

func (r *memQuestionRepo) GetByIdentifier(_ context.Context, workspaceID uuid.UUID, identifier string) (question.Question, error) {
	const op = "mem.QuestionRepo.GetByIdentifier"
	var out question.Question
	err := r.readState(func(m map[uuid.UUID]question.Question) error {
		for _, q := range m {
			if q.WorkspaceID == workspaceID && q.DeletedAt == nil && strings.EqualFold(q.Identifier, identifier) {
				out = q.Clone()
				return nil
			}
		}
		return errs.New(errs.ErrNotFound, op, "question not found")
	})
	return out, err
}

func (r *memQuestionRepo) List(_ context.Context, filter question.ListQuestionsFilter) ([]question.Question, error) {
	var out []question.Question
	err := r.readState(func(m map[uuid.UUID]question.Question) error {
		for _, q := range m {
			if q.WorkspaceID != filter.WorkspaceID || q.DeletedAt != nil {
				continue
			}
			if filter.ProjectID != uuid.Nil && q.ProjectID != filter.ProjectID {
				continue
			}
			if filter.ObjectiveID != nil && (q.ObjectiveID == nil || *q.ObjectiveID != *filter.ObjectiveID) {
				continue
			}
			if filter.TaskID != nil && (q.TaskID == nil || *q.TaskID != *filter.TaskID) {
				continue
			}
			if filter.Status != nil && q.Status != *filter.Status {
				continue
			}
			if sq := strings.ToLower(strings.TrimSpace(filter.SearchQuery)); sq != "" {
				hay := strings.ToLower(q.Identifier + " " + q.Title + " " + q.Context + " " + q.SubmittedNote + " " + q.Answer)
				if !strings.Contains(hay, sq) {
					continue
				}
			}
			out = append(out, q.Clone())
		}
		return nil
	})
	if err != nil {
		return nil, err
	}
	statusRank := func(s question.Status) int {
		switch s {
		case question.StatusOpen:
			return 0
		case question.StatusSubmitted:
			return 1
		case question.StatusAnswered:
			return 2
		default:
			return 3
		}
	}
	prioRank := func(p int32) int32 {
		if p == 0 {
			return 5
		}
		return p
	}
	sort.Slice(out, func(i, j int) bool {
		if statusRank(out[i].Status) != statusRank(out[j].Status) {
			return statusRank(out[i].Status) < statusRank(out[j].Status)
		}
		if prioRank(out[i].PriorityRank) != prioRank(out[j].PriorityRank) {
			return prioRank(out[i].PriorityRank) < prioRank(out[j].PriorityRank)
		}
		return out[i].SequenceNumber < out[j].SequenceNumber
	})
	start := int(filter.Offset)
	if start >= len(out) {
		return nil, nil
	}
	end := start + int(filter.Limit)
	if filter.Limit <= 0 || end > len(out) {
		end = len(out)
	}
	return out[start:end], nil
}

func (r *memQuestionRepo) Update(_ context.Context, q question.Question) error {
	const op = "mem.QuestionRepo.Update"
	return r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[q.ID]
		if !ok || cur.WorkspaceID != q.WorkspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		s.questions[q.ID] = q.Clone()
		return nil
	})
}

func (r *memQuestionRepo) Answer(_ context.Context, workspaceID, questionID, actorID uuid.UUID, answer string, selectedOptionIDs []string, answeredAt time.Time) (question.Question, error) {
	const op = "mem.QuestionRepo.Answer"
	var out question.Question
	err := r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[questionID]
		if !ok || cur.WorkspaceID != workspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		cur.Status = question.StatusAnswered
		cur.Answer = answer
		cur.SelectedOptionIDs = append([]string(nil), selectedOptionIDs...)
		a := actorID
		cur.AnsweredByActorID = &a
		ts := answeredAt.UTC()
		cur.AnsweredAt = &ts
		cur.UpdatedAt = ts
		s.questions[questionID] = cur
		out = cur.Clone()
		return nil
	})
	return out, err
}

func (r *memQuestionRepo) Submit(_ context.Context, workspaceID, questionID uuid.UUID, note string, submittedAt time.Time) (question.Question, error) {
	const op = "mem.QuestionRepo.Submit"
	var out question.Question
	err := r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[questionID]
		if !ok || cur.WorkspaceID != workspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		cur.Status = question.StatusSubmitted
		cur.SubmittedNote = note
		ts := submittedAt.UTC()
		cur.SubmittedAt = &ts
		cur.UpdatedAt = time.Now().UTC()
		s.questions[questionID] = cur
		out = cur.Clone()
		return nil
	})
	return out, err
}

func (r *memQuestionRepo) LinkExternalComment(_ context.Context, in question.LinkExternalCommentInput) (question.Question, error) {
	const op = "mem.QuestionRepo.LinkExternalComment"
	var out question.Question
	err := r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[in.QuestionID]
		if !ok || cur.WorkspaceID != in.WorkspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		ts := in.SubmittedAt.UTC()
		cur.Status = question.StatusSubmitted
		cur.SubmittedAt = &ts
		if in.Note != "" {
			cur.SubmittedNote = in.Note
		}
		cur.ExternalProvider = in.Provider
		cur.ExternalTaskID = in.ExternalTaskID
		cur.ExternalCommentID = in.ExternalCommentID
		cur.ExternalCommentURL = in.ExternalCommentURL
		cur.ExternalLastSyncedAt = &ts
		cur.UpdatedAt = ts
		s.questions[in.QuestionID] = cur
		out = cur.Clone()
		return nil
	})
	return out, err
}

func (r *memQuestionRepo) UpdateExternalReplies(_ context.Context, workspaceID, questionID uuid.UUID, replies []question.ExternalReply, syncedAt time.Time) (question.Question, error) {
	const op = "mem.QuestionRepo.UpdateExternalReplies"
	var out question.Question
	err := r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[questionID]
		if !ok || cur.WorkspaceID != workspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		ts := syncedAt.UTC()
		cur.ExternalReplies = append([]question.ExternalReply(nil), replies...)
		cur.ExternalLastSyncedAt = &ts
		cur.UpdatedAt = ts
		s.questions[questionID] = cur
		out = cur.Clone()
		return nil
	})
	return out, err
}

func (r *memQuestionRepo) ListWithExternalComment(_ context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, provider string) ([]question.Question, error) {
	var out []question.Question
	err := r.readState(func(m map[uuid.UUID]question.Question) error {
		for _, q := range m {
			if q.WorkspaceID != workspaceID || q.DeletedAt != nil || q.Status != question.StatusSubmitted || q.ExternalCommentID == "" {
				continue
			}
			if projectID != nil && *projectID != uuid.Nil && q.ProjectID != *projectID {
				continue
			}
			if provider != "" && q.ExternalProvider != provider {
				continue
			}
			out = append(out, q.Clone())
		}
		return nil
	})
	return out, err
}

func (r *memQuestionRepo) Reopen(_ context.Context, workspaceID, questionID uuid.UUID, ctxBody *string) (question.Question, error) {
	const op = "mem.QuestionRepo.Reopen"
	var out question.Question
	err := r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[questionID]
		if !ok || cur.WorkspaceID != workspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		cur.Status = question.StatusOpen
		cur.Answer = ""
		cur.SelectedOptionIDs = nil
		cur.SubmittedAt = nil
		cur.SubmittedNote = ""
		if ctxBody != nil {
			cur.Context = *ctxBody
		}
		cur.AnsweredByActorID = nil
		cur.AnsweredAt = nil
		cur.UpdatedAt = time.Now().UTC()
		s.questions[questionID] = cur
		out = cur.Clone()
		return nil
	})
	return out, err
}

func (r *memQuestionRepo) Dismiss(_ context.Context, workspaceID, questionID, actorID uuid.UUID, reason string, dismissedAt time.Time) (question.Question, error) {
	const op = "mem.QuestionRepo.Dismiss"
	var out question.Question
	err := r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[questionID]
		if !ok || cur.WorkspaceID != workspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		cur.Status = question.StatusDismissed
		cur.Answer = reason
		a := actorID
		cur.AnsweredByActorID = &a
		ts := dismissedAt.UTC()
		cur.AnsweredAt = &ts
		cur.UpdatedAt = ts
		s.questions[questionID] = cur
		out = cur.Clone()
		return nil
	})
	return out, err
}

func (r *memQuestionRepo) SoftDelete(_ context.Context, workspaceID, questionID uuid.UUID) error {
	const op = "mem.QuestionRepo.SoftDelete"
	return r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[questionID]
		if !ok || cur.WorkspaceID != workspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		now := time.Now().UTC()
		cur.DeletedAt = &now
		cur.UpdatedAt = now
		s.questions[questionID] = cur
		return nil
	})
}

func (r *memQuestionRepo) CountOpenByProject(_ context.Context, workspaceID, projectID uuid.UUID) (int64, error) {
	var cnt int64
	err := r.readState(func(m map[uuid.UUID]question.Question) error {
		for _, q := range m {
			if q.WorkspaceID == workspaceID && q.ProjectID == projectID && q.DeletedAt == nil && q.Status == question.StatusOpen {
				cnt++
			}
		}
		return nil
	})
	return cnt, err
}

func authCtx(wsID, actorID uuid.UUID) context.Context {
	return authctx.WithIdentity(context.Background(), authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "planner-agent",
	})
}

func TestQuestionLifecycleAndCrossTenantIsolation(t *testing.T) {
	env := newMemQuestionEnv()
	wsID := uuid.New()
	otherWS := uuid.New()
	projID := uuid.New()
	objID := uuid.New()
	taskID := uuid.New()
	actorID := uuid.New()
	env.prefixes[projID] = "FLW"

	svc := question.NewService(newMemQuestionRepo(env), env)
	ctx := authCtx(wsID, actorID)

	prio1 := int32(1)
	created, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID:  wsID,
		ProjectID:    projID,
		ObjectiveID:  &objID,
		TaskID:       &taskID,
		Title:        "Should archived objectives remain selectable on closed tasks?",
		Context:      "Need decision before freezing Web UI filter behavior.",
		PriorityRank: &prio1,
	})
	if err != nil {
		t.Fatalf("CreateQuestion failed: %v", err)
	}
	if created.Identifier != "FLW-Q1" || created.SequenceNumber != 1 {
		t.Fatalf("unexpected identifier/seq: %+v", created)
	}
	if created.Status != question.StatusOpen || created.PriorityRank != 1 {
		t.Fatalf("unexpected status/priority: %+v", created)
	}

	// Cross-workspace access must return ErrPermissionDenied.
	if _, err := svc.GetQuestion(authCtx(otherWS, actorID), wsID, created.ID); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied, got %v", err)
	}

	// Reopening an already-open question fails precondition.
	if _, err := svc.ReopenQuestion(ctx, question.ReopenQuestionInput{WorkspaceID: wsID, QuestionID: created.ID}); !errors.Is(err, errs.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed reopening open question, got %v", err)
	}

	// Answer question.
	answered, err := svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Answer:      "Keep already-assigned closed objective visible in TaskDrawer with (achieved) suffix.",
	})
	if err != nil {
		t.Fatalf("AnswerQuestion failed: %v", err)
	}
	if answered.Status != question.StatusAnswered || answered.AnsweredAt == nil || answered.AnsweredByActorID == nil || *answered.AnsweredByActorID != actorID {
		t.Fatalf("unexpected answered state: %+v", answered)
	}

	// Update clears task link cleanly.
	newTitle := "Should closed phases stay visible in TaskDrawer?"
	updated, err := svc.UpdateQuestion(ctx, question.UpdateQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Title:       &newTitle,
		ClearTask:   true,
	})
	if err != nil {
		t.Fatalf("UpdateQuestion failed: %v", err)
	}
	if updated.Title != newTitle || updated.TaskID != nil {
		t.Fatalf("expected updated title and cleared task_id, got %+v", updated)
	}

	// Dismiss question.
	dismissed, err := svc.DismissQuestion(ctx, question.DismissQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Reason:      "Resolved in design review.",
	})
	if err != nil {
		t.Fatalf("DismissQuestion failed: %v", err)
	}
	if dismissed.Status != question.StatusDismissed {
		t.Fatalf("expected dismissed status, got %s", dismissed.Status)
	}

	// Answering a dismissed question fails precondition.
	if _, err := svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Answer:      "too late",
	}); !errors.Is(err, errs.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed answering dismissed question, got %v", err)
	}

	// Reopen with explanatory note restores StatusOpen.
	reopened, err := svc.ReopenQuestion(ctx, question.ReopenQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Note:        "Edge case spotted during review.",
	})
	if err != nil {
		t.Fatalf("ReopenQuestion failed: %v", err)
	}
	if reopened.Status != question.StatusOpen || reopened.Answer != "" || !strings.Contains(reopened.Context, "Reopened note: Edge case spotted during review.") {
		t.Fatalf("unexpected reopened state: %+v", reopened)
	}

	openCnt, err := svc.CountOpenByProject(ctx, wsID, projID)
	if err != nil || openCnt != 1 {
		t.Fatalf("CountOpenByProject = %d (err=%v), want 1", openCnt, err)
	}

	// Delete question & check monotonic next sequence.
	if err := svc.DeleteQuestion(ctx, wsID, created.ID); err != nil {
		t.Fatalf("DeleteQuestion failed: %v", err)
	}
	if _, err := svc.GetQuestion(ctx, wsID, created.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound after delete, got %v", err)
	}
	second, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Title:       "Second question after deletion",
	})
	if err != nil {
		t.Fatalf("second CreateQuestion failed: %v", err)
	}
	if second.Identifier != "FLW-Q2" || second.SequenceNumber != 2 {
		t.Fatalf("expected FLW-Q2 / seq 2, got %s / %d", second.Identifier, second.SequenceNumber)
	}
	if pb := second.ToProto(); pb == nil || pb.GetIdentifier() != "FLW-Q2" {
		t.Fatalf("unexpected ToProto output: %+v", pb)
	}
}

func TestQuestionValidationAndAuditRollback(t *testing.T) {
	env := newMemQuestionEnv()
	wsID := uuid.New()
	projID := uuid.New()
	actorID := uuid.New()
	env.prefixes[projID] = "FLW"
	ctx := authCtx(wsID, actorID)

	svc := question.NewService(newMemQuestionRepo(env), env)

	invalidPrio := int32(9)
	if _, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID:  wsID,
		ProjectID:    projID,
		Title:        "",
		PriorityRank: &invalidPrio,
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation, got %v", err)
	}

	// Atomic rollback when AuditRecorder fails.
	env.auditFn = func() error {
		return errors.New("audit storage unavailable")
	}
	if _, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Title:       "Should rollback cleanly",
	}); err == nil {
		t.Fatalf("expected audit failure error")
	}
	env.auditFn = nil
	items, err := svc.ListQuestions(ctx, question.ListQuestionsFilter{WorkspaceID: wsID, ProjectID: projID})
	if err != nil {
		t.Fatalf("ListQuestions failed: %v", err)
	}
	if len(items) != 0 {
		t.Fatalf("expected 0 questions after audit rollback, got %d", len(items))
	}
}

func TestQuestionModesMultiTaskAndDeduplication(t *testing.T) {
	env := newMemQuestionEnv()
	wsID := uuid.New()
	projID := uuid.New()
	objID := uuid.New()
	t1 := uuid.New()
	t2 := uuid.New()
	t3 := uuid.New()
	actorID := uuid.New()
	env.prefixes[projID] = "FLW"
	ctx := authCtx(wsID, actorID)

	svc := question.NewService(newMemQuestionRepo(env), env)

	// 1. Single-select auto-inferred when options are supplied.
	allowFalse := false
	qSingle, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID:       wsID,
		ProjectID:         projID,
		ObjectiveID:       &objID,
		TaskIDs:           []uuid.UUID{t1, t2, t1},
		Title:             "Choose equity star rating source",
		Options: []question.Option{
			{ID: "quant", Label: "Quantitative rating", Recommended: true},
			{ID: "analyst", Label: "Analyst rating"},
		},
		AllowCustomAnswer: &allowFalse,
	})
	if err != nil {
		t.Fatalf("CreateQuestion single_select failed: %v", err)
	}
	if qSingle.AnswerMode != question.AnswerModeSingleSelect || len(qSingle.TaskIDs) != 2 || qSingle.TaskID == nil || *qSingle.TaskID != t1 {
		t.Fatalf("unexpected single_select state: %+v", qSingle)
	}
	if qSingle.AllowCustomAnswer {
		t.Fatal("expected AllowCustomAnswer=false")
	}

	// Custom-only answer must be rejected when AllowCustomAnswer=false.
	if _, err := svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  qSingle.ID,
		Answer:      "Custom freeform text",
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for disallowed custom answer, got %v", err)
	}

	// Selecting multiple options on single_select must be rejected.
	if _, err := svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID:       wsID,
		QuestionID:        qSingle.ID,
		SelectedOptionIDs: []string{"quant", "analyst"},
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for >1 option on single_select, got %v", err)
	}

	// Answer single_select with option ID only; readable Answer must be synthesized.
	answeredSingle, err := svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID:       wsID,
		QuestionID:        qSingle.ID,
		SelectedOptionIDs: []string{"quant"},
	})
	if err != nil {
		t.Fatalf("AnswerQuestion single_select failed: %v", err)
	}
	if answeredSingle.Answer != "Quantitative rating" || len(answeredSingle.SelectedOptionIDs) != 1 || answeredSingle.SelectedOptionIDs[0] != "quant" {
		t.Fatalf("unexpected answered single_select: %+v", answeredSingle)
	}

	// Updating mode/options on an answered question must fail until reopened.
	newMode := question.AnswerModeText
	if _, err := svc.UpdateQuestion(ctx, question.UpdateQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  qSingle.ID,
		AnswerMode:  &newMode,
	}); !errors.Is(err, errs.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed updating mode on answered question, got %v", err)
	}

	// Multi-task add/remove must work even while answered.
	updatedLinks, err := svc.UpdateQuestion(ctx, question.UpdateQuestionInput{
		WorkspaceID:   wsID,
		QuestionID:    qSingle.ID,
		AddTaskIDs:    []uuid.UUID{t3},
		RemoveTaskIDs: []uuid.UUID{t1},
	})
	if err != nil {
		t.Fatalf("UpdateQuestion links failed: %v", err)
	}
	if len(updatedLinks.TaskIDs) != 2 || updatedLinks.TaskIDs[0] != t2 || updatedLinks.TaskIDs[1] != t3 || *updatedLinks.TaskID != t2 {
		t.Fatalf("unexpected task links after add/remove: %+v", updatedLinks.TaskIDs)
	}

	// 2. Soft deduplication must block near-duplicate against answered/open questions unless Force=true.
	_, dupErr := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		ObjectiveID: &objID,
		Title:       "Choose equity star rating source for stocks",
	})
	if !errors.Is(dupErr, errs.ErrConflict) {
		t.Fatalf("expected ErrConflict for near-duplicate question, got %v", dupErr)
	}
	if !strings.Contains(dupErr.Error(), qSingle.Identifier) {
		t.Fatalf("expected conflict error to mention %s, got %q", qSingle.Identifier, dupErr.Error())
	}

	// Force=true bypasses deduplication cleanly.
	forced, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		ObjectiveID: &objID,
		Title:       "Choose equity star rating source for stocks",
		AnswerMode:  question.AnswerModeMultiSelect,
		Options: []question.Option{
			{Label: "Morningstar Quant"},
			{Label: "Analyst Medalist"},
		},
		Force: true,
	})
	if err != nil {
		t.Fatalf("CreateQuestion with Force=true failed: %v", err)
	}
	if len(forced.Options) != 2 || forced.Options[0].ID != "opt-1" || forced.Options[1].ID != "opt-2" {
		t.Fatalf("expected auto-assigned option IDs, got %+v", forced.Options)
	}

	// Multi-select answer with supplemental note.
	ansMulti, err := svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID:       wsID,
		QuestionID:        forced.ID,
		SelectedOptionIDs: []string{"opt-1", "opt-2"},
		Answer:            "Use Quant as fallback",
	})
	if err != nil {
		t.Fatalf("AnswerQuestion multi_select failed: %v", err)
	}
	if !strings.Contains(ansMulti.Answer, "- Morningstar Quant") || !strings.Contains(ansMulti.Answer, "Note: Use Quant as fallback") {
		t.Fatalf("unexpected multi_select composed answer: %q", ansMulti.Answer)
	}

	// Dismissed questions are ignored by deduplication.
	qDismissed, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Title:       "Should we migrate legacy archive cache format",
	})
	if err != nil {
		t.Fatalf("CreateQuestion qDismissed failed: %v", err)
	}
	if _, err := svc.DismissQuestion(ctx, question.DismissQuestionInput{WorkspaceID: wsID, QuestionID: qDismissed.ID}); err != nil {
		t.Fatalf("DismissQuestion failed: %v", err)
	}
	if _, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Title:       "Should we migrate legacy archive cache format",
	}); err != nil {
		t.Fatalf("expected dismissed question not to block re-asking, got %v", err)
	}
}

func TestQuestionSubmittedStatusLifecycleAndDedup(t *testing.T) {
	env := newMemQuestionEnv()
	wsID := uuid.New()
	otherWS := uuid.New()
	projID := uuid.New()
	objID := uuid.New()
	actorID := uuid.New()
	env.prefixes[projID] = "FLW"
	ctx := authCtx(wsID, actorID)

	svc := question.NewService(newMemQuestionRepo(env), env)

	created, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		ObjectiveID: &objID,
		Title:       "Confirm invoice VAT rounding mode",
		Context:     "Needs client sign-off on ClickUp.",
	})
	if err != nil {
		t.Fatalf("CreateQuestion failed: %v", err)
	}

	// Cross-tenant submit must be denied.
	if _, err := svc.SubmitQuestion(authCtx(otherWS, actorID), question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Note:        "foreign",
	}); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("expected ErrPermissionDenied, got %v", err)
	}

	// open -> submitted records timestamp and note.
	sub1, err := svc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Note:        "Posted on ClickUp #CU-881",
	})
	if err != nil {
		t.Fatalf("SubmitQuestion failed: %v", err)
	}
	if sub1.Status != question.StatusSubmitted || sub1.SubmittedAt == nil || sub1.SubmittedNote != "Posted on ClickUp #CU-881" {
		t.Fatalf("unexpected submitted question: %+v", sub1)
	}
	origSubmittedAt := *sub1.SubmittedAt

	// Updating note while already submitted preserves original SubmittedAt.
	time.Sleep(5 * time.Millisecond)
	sub2, err := svc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Note:        "Escalated on ClickUp #CU-881 comment #2",
	})
	if err != nil {
		t.Fatalf("second SubmitQuestion failed: %v", err)
	}
	if sub2.SubmittedAt == nil || !sub2.SubmittedAt.Equal(origSubmittedAt) || sub2.SubmittedNote != "Escalated on ClickUp #CU-881 comment #2" {
		t.Fatalf("expected original SubmittedAt %v preserved with updated note, got %+v", origSubmittedAt, sub2)
	}
	if pb := sub2.ToProto(); pb == nil || pb.GetSubmittedNote() != sub2.SubmittedNote || pb.GetSubmittedAt() == nil || pb.GetStatus().String() != "QUESTION_STATUS_SUBMITTED" {
		t.Fatalf("unexpected ToProto for submitted question: %+v", pb)
	}

	// Submitted questions must count in FindSimilarQuestions and block duplicates unless Force=true.
	similar, err := svc.FindSimilarQuestions(ctx, wsID, projID, "Confirm invoice VAT rounding mode", "", &objID, 5)
	if err != nil || len(similar) != 1 || similar[0].Status != question.StatusSubmitted {
		t.Fatalf("expected submitted question in FindSimilarQuestions, got %+v (err=%v)", similar, err)
	}
	if _, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		ObjectiveID: &objID,
		Title:       "Confirm invoice VAT rounding mode",
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("expected ErrConflict against submitted question, got %v", err)
	}

	// CountOpenByProject excludes submitted questions.
	if cnt, err := svc.CountOpenByProject(ctx, wsID, projID); err != nil || cnt != 0 {
		t.Fatalf("expected 0 open questions while submitted, got %d (err=%v)", cnt, err)
	}

	// submitted -> reopen -> open clears SubmittedAt and SubmittedNote.
	reopened, err := svc.ReopenQuestion(ctx, question.ReopenQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Note:        "Client asked to clarify.",
	})
	if err != nil {
		t.Fatalf("ReopenQuestion from submitted failed: %v", err)
	}
	if reopened.Status != question.StatusOpen || reopened.SubmittedAt != nil || reopened.SubmittedNote != "" {
		t.Fatalf("expected reopened question to clear submitted fields, got %+v", reopened)
	}

	// open -> submitted -> answered succeeds; submitting answered fails precondition.
	if _, err := svc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Note:        "Re-posted to ClickUp #CU-881",
	}); err != nil {
		t.Fatalf("SubmitQuestion before answer failed: %v", err)
	}
	answered, err := svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Answer:      "Round half-up per line item.",
	})
	if err != nil {
		t.Fatalf("AnswerQuestion from submitted failed: %v", err)
	}
	if answered.Status != question.StatusAnswered {
		t.Fatalf("expected answered status, got %s", answered.Status)
	}
	if _, err := svc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Note:        "too late",
	}); !errors.Is(err, errs.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed submitting answered question, got %v", err)
	}

	// Submitting a dismissed question also fails precondition.
	d, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Title:       "Obsolete tax question",
	})
	if err != nil {
		t.Fatalf("CreateQuestion obsolete failed: %v", err)
	}
	if _, err := svc.DismissQuestion(ctx, question.DismissQuestionInput{WorkspaceID: wsID, QuestionID: d.ID, Reason: "n/a"}); err != nil {
		t.Fatalf("DismissQuestion failed: %v", err)
	}
	if _, err := svc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  d.ID,
		Note:        "should fail",
	}); !errors.Is(err, errs.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed submitting dismissed question, got %v", err)
	}

	// Note length validation (>1000 runes).
	if _, err := svc.SubmitQuestion(ctx, question.SubmitQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  created.ID,
		Note:        strings.Repeat("x", 1001),
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for oversized note, got %v", err)
	}
}

func TestLinkExternalCommentAndSyncExternalReplies(t *testing.T) {
	env := newMemQuestionEnv()
	wsID := uuid.New()
	projID := uuid.New()
	actorID := uuid.New()
	env.prefixes[projID] = "CU"
	svc := question.NewService(newMemQuestionRepo(env), env)
	ctx := authctx.WithIdentity(context.Background(), authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "owner",
	})

	q, err := svc.CreateQuestion(ctx, question.CreateQuestionInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Title:       "Which export format should invoices use?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	auditBefore := len(env.audits)

	// Linking transitions open -> submitted and stores external comment details.
	linkedAt := time.Date(2026, 12, 21, 15, 0, 0, 0, time.UTC)
	linked, err := svc.LinkExternalComment(ctx, question.LinkExternalCommentInput{
		WorkspaceID:        wsID,
		QuestionID:         q.ID,
		Provider:           "ClickUp",
		ExternalTaskID:     "869abc1",
		ExternalCommentID:  "cu-comment-1",
		ExternalCommentURL: "https://app.clickup.com/t/869abc1",
		SubmittedAt:        linkedAt,
	})
	if err != nil {
		t.Fatalf("LinkExternalComment: %v", err)
	}
	if linked.Status != question.StatusSubmitted || linked.ExternalProvider != "clickup" || linked.ExternalCommentID != "cu-comment-1" {
		t.Fatalf("unexpected linked question: %+v", linked)
	}

	// Duplicate link must fail with ErrConflict.
	if _, err := svc.LinkExternalComment(ctx, question.LinkExternalCommentInput{
		WorkspaceID:       wsID,
		QuestionID:        q.ID,
		Provider:          "clickup",
		ExternalTaskID:    "869abc1",
		ExternalCommentID: "cu-comment-2",
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate link, got %v", err)
	}

	// ListQuestionsWithExternalComment returns only linked submitted questions.
	listed, err := svc.ListQuestionsWithExternalComment(ctx, wsID, &projID, "clickup")
	if err != nil || len(listed) != 1 || listed[0].ID != q.ID {
		t.Fatalf("ListQuestionsWithExternalComment = %+v (err=%v)", listed, err)
	}

	// First reply sync records 2 sorted replies and writes 1 audit entry.
	r1Time := time.Date(2026, 12, 21, 15, 10, 0, 0, time.UTC)
	r2Time := time.Date(2026, 12, 21, 15, 5, 0, 0, time.UTC)
	auditsAfterLink := len(env.audits)
	synced, newCnt, err := svc.SyncExternalReplies(ctx, question.SyncExternalRepliesInput{
		WorkspaceID: wsID,
		QuestionID:  q.ID,
		Replies: []question.ExternalReply{
			{ID: "r1", AuthorID: "202", AuthorName: "Client", Body: "PDF/A please", CreatedAt: r1Time},
			{ID: "r2", AuthorID: "101", AuthorName: "Team", Body: "Got it, checking!", CreatedAt: r2Time, IsSelf: true},
			{ID: "r1", AuthorID: "202", AuthorName: "Client", Body: "PDF/A please", CreatedAt: r1Time},
		},
		SyncedAt: r1Time.Add(time.Minute),
	})
	if err != nil {
		t.Fatalf("SyncExternalReplies first: %v", err)
	}
	if newCnt != 2 || len(synced.ExternalReplies) != 2 || synced.ExternalReplies[0].ID != "r2" || synced.ExternalReplies[1].ID != "r1" {
		t.Fatalf("unexpected first sync result newCnt=%d replies=%+v", newCnt, synced.ExternalReplies)
	}
	if len(env.audits) != auditsAfterLink+1 {
		t.Fatalf("expected 1 new audit entry on reply change, before=%d after=%d", auditsAfterLink, len(env.audits))
	}

	// Re-syncing identical replies reports newCnt=0 and skips audit entry.
	auditsAfterFirstSync := len(env.audits)
	_, newCnt2, err := svc.SyncExternalReplies(ctx, question.SyncExternalRepliesInput{
		WorkspaceID: wsID,
		QuestionID:  q.ID,
		Replies:     synced.ExternalReplies,
		SyncedAt:    r1Time.Add(2 * time.Minute),
	})
	if err != nil || newCnt2 != 0 {
		t.Fatalf("expected idempotent second sync (newCnt=0), got newCnt=%d err=%v", newCnt2, err)
	}
	if len(env.audits) != auditsAfterFirstSync {
		t.Fatalf("expected no audit entry when replies unchanged, before=%d after=%d", auditsAfterFirstSync, len(env.audits))
	}
	if auditsAfterLink <= auditBefore {
		t.Fatalf("expected LinkExternalComment to emit an audit entry")
	}

	// Linking an answered or dismissed question must fail precondition.
	if _, err := svc.AnswerQuestion(ctx, question.AnswerQuestionInput{
		WorkspaceID: wsID,
		QuestionID:  q.ID,
		Answer:      "PDF/A",
	}); err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	if _, err := svc.LinkExternalComment(ctx, question.LinkExternalCommentInput{
		WorkspaceID:       wsID,
		QuestionID:        q.ID,
		Provider:          "clickup",
		ExternalTaskID:    "869abc1",
		ExternalCommentID: "cu-comment-3",
	}); !errors.Is(err, errs.ErrPreconditionFailed) {
		t.Fatalf("expected ErrPreconditionFailed linking answered question, got %v", err)
	}
}
