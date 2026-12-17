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
				hay := strings.ToLower(q.Identifier + " " + q.Title + " " + q.Context + " " + q.Answer)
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
		case question.StatusAnswered:
			return 1
		default:
			return 2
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

func (r *memQuestionRepo) Answer(_ context.Context, workspaceID, questionID, actorID uuid.UUID, answer string, answeredAt time.Time) (question.Question, error) {
	const op = "mem.QuestionRepo.Answer"
	var out question.Question
	err := r.writeState(op, func(s *memScope) error {
		cur, ok := s.questions[questionID]
		if !ok || cur.WorkspaceID != workspaceID || cur.DeletedAt != nil {
			return errs.New(errs.ErrNotFound, op, "question not found")
		}
		cur.Status = question.StatusAnswered
		cur.Answer = answer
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
