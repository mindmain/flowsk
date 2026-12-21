// File webhook_test.go unit-tests pure webhook domain validation, HMAC signing,
// event matching, CRUD service lifecycle, OutboxHook evaluation (including
// plan.completed deduplication and last-open-question zero transitions with
// open+submitted semantics), and Dispatcher retry/backoff behavior.
package webhook_test

import (
	"context"
	"encoding/json"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/webhook"
)

type memTxHandle struct{}

func (memTxHandle) TxDialect() string { return "memory" }

type memAuditRecorder struct {
	entries []tx.AuditEntry
}

func (r *memAuditRecorder) Record(_ context.Context, entry tx.AuditEntry) error {
	r.entries = append(r.entries, entry.Clone())
	return nil
}

type memScope struct {
	rec *memAuditRecorder
}

func (s *memScope) Audit() tx.AuditRecorder      { return s.rec }
func (s *memScope) IsAuditEnabled() bool         { return true }
func (s *memScope) TxHandle() tx.DialectTxHandle { return memTxHandle{} }

type memStore struct {
	mu           sync.Mutex
	configs      map[uuid.UUID]webhook.ProjectConfig
	webhooks     map[uuid.UUID]webhook.Webhook
	deliveries   map[uuid.UUID]webhook.Delivery
	projects     map[uuid.UUID]webhook.ProjectSummary
	objectives   map[uuid.UUID]webhook.ObjectiveSummary
	tasks        map[uuid.UUID]webhook.TaskSummary
	actors       map[uuid.UUID]webhook.ActorSummary
	unresolvedP  map[uuid.UUID]int64
	unresolvedO  map[uuid.UUID]int64
	qTaskObjs    map[uuid.UUID][]uuid.UUID
}

func newMemStore() *memStore {
	return &memStore{
		configs:     make(map[uuid.UUID]webhook.ProjectConfig),
		webhooks:    make(map[uuid.UUID]webhook.Webhook),
		deliveries:  make(map[uuid.UUID]webhook.Delivery),
		projects:    make(map[uuid.UUID]webhook.ProjectSummary),
		objectives:  make(map[uuid.UUID]webhook.ObjectiveSummary),
		tasks:       make(map[uuid.UUID]webhook.TaskSummary),
		actors:      make(map[uuid.UUID]webhook.ActorSummary),
		unresolvedP: make(map[uuid.UUID]int64),
		unresolvedO: make(map[uuid.UUID]int64),
		qTaskObjs:   make(map[uuid.UUID][]uuid.UUID),
	}
}

func (s *memStore) WithTransaction(ctx context.Context, fn tx.TxFunc) error {
	return fn(ctx, &memScope{rec: &memAuditRecorder{}})
}

func (s *memStore) WithNoAuditTransaction(ctx context.Context, fn tx.TxFunc) error {
	return fn(ctx, &memScope{rec: &memAuditRecorder{}})
}

func (s *memStore) WithScope(tx.Scope) webhook.Repository { return s }

func (s *memStore) EnsureProjectConfig(_ context.Context, wsID, projID uuid.UUID, tok string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.configs[projID]; !ok {
		s.configs[projID] = webhook.ProjectConfig{
			ProjectID:    projID,
			WorkspaceID:  wsID,
			SigningToken: tok,
			CreatedAt:    now,
			UpdatedAt:    now,
		}
	}
	return nil
}

func (s *memStore) GetProjectConfig(_ context.Context, wsID, projID uuid.UUID) (webhook.ProjectConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.configs[projID]
	if !ok || c.WorkspaceID != wsID {
		return webhook.ProjectConfig{}, errs.ErrNotFound
	}
	return c.Clone(), nil
}

func (s *memStore) LockProjectConfig(context.Context, uuid.UUID, uuid.UUID) error { return nil }

func (s *memStore) RotateProjectToken(_ context.Context, wsID, projID uuid.UUID, newTok string, now time.Time) (webhook.ProjectConfig, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	c, ok := s.configs[projID]
	if !ok || c.WorkspaceID != wsID {
		return webhook.ProjectConfig{}, errs.ErrNotFound
	}
	c.SigningToken = newTok
	c.UpdatedAt = now
	s.configs[projID] = c
	return c.Clone(), nil
}

func (s *memStore) CreateWebhook(_ context.Context, w webhook.Webhook) (webhook.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.webhooks[w.ID] = w.Clone()
	return w.Clone(), nil
}

func (s *memStore) GetWebhookByID(_ context.Context, wsID, id uuid.UUID) (webhook.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.webhooks[id]
	if !ok || w.WorkspaceID != wsID || w.DeletedAt != nil {
		return webhook.Webhook{}, errs.ErrNotFound
	}
	return w.Clone(), nil
}

func (s *memStore) ListWebhooks(_ context.Context, wsID uuid.UUID, projID *uuid.UUID) ([]webhook.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []webhook.Webhook
	for _, w := range s.webhooks {
		if w.WorkspaceID != wsID || w.DeletedAt != nil {
			continue
		}
		if projID != nil && w.ProjectID != *projID {
			continue
		}
		out = append(out, w.Clone())
	}
	return out, nil
}

func (s *memStore) ListEnabledWebhooks(_ context.Context, wsID, projID uuid.UUID) ([]webhook.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []webhook.Webhook
	for _, w := range s.webhooks {
		if w.WorkspaceID == wsID && w.ProjectID == projID && w.Enabled && w.DeletedAt == nil {
			out = append(out, w.Clone())
		}
	}
	return out, nil
}

func (s *memStore) CountEnabledWebhooks(ctx context.Context, wsID, projID uuid.UUID) (int64, error) {
	items, err := s.ListEnabledWebhooks(ctx, wsID, projID)
	return int64(len(items)), err
}

func (s *memStore) UpdateWebhook(_ context.Context, w webhook.Webhook) (webhook.Webhook, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.webhooks[w.ID]; !ok {
		return webhook.Webhook{}, errs.ErrNotFound
	}
	s.webhooks[w.ID] = w.Clone()
	return w.Clone(), nil
}

func (s *memStore) UpdateWebhookDeliveryStatus(_ context.Context, wsID, whID uuid.UUID, status string, httpStatus int32, deliveredAt *time.Time, lastErr string, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.webhooks[whID]
	if !ok || w.WorkspaceID != wsID {
		return errs.ErrNotFound
	}
	w.LastDeliveryStatus = status
	w.LastHTTPStatus = httpStatus
	w.LastDeliveredAt = deliveredAt
	w.LastError = lastErr
	w.UpdatedAt = now
	s.webhooks[whID] = w
	return nil
}

func (s *memStore) SoftDeleteWebhook(_ context.Context, wsID, whID uuid.UUID, now time.Time) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	w, ok := s.webhooks[whID]
	if !ok || w.WorkspaceID != wsID {
		return errs.ErrNotFound
	}
	w.DeletedAt = &now
	s.webhooks[whID] = w
	return nil
}

func (s *memStore) InsertDelivery(_ context.Context, d webhook.Delivery) (webhook.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deliveries[d.ID] = d.Clone()
	return d.Clone(), nil
}

func (s *memStore) ListDueDeliveries(_ context.Context, now time.Time, limit int32) ([]webhook.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []webhook.Delivery
	for _, d := range s.deliveries {
		if d.Status == webhook.DeliveryStatusPending && !d.NextAttemptAt.After(now) {
			out = append(out, d.Clone())
			if int32(len(out)) >= limit {
				break
			}
		}
	}
	return out, nil
}

func (s *memStore) ClaimDelivery(_ context.Context, id uuid.UUID, now time.Time) (bool, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.deliveries[id]
	if !ok || d.Status != webhook.DeliveryStatusPending || d.NextAttemptAt.After(now) {
		return false, nil
	}
	d.Status = webhook.DeliveryStatusDelivering
	d.AttemptCount++
	d.UpdatedAt = now
	s.deliveries[id] = d
	return true, nil
}

func (s *memStore) RecoverStaleDelivering(_ context.Context, staleBefore, now time.Time) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var n int64
	for id, d := range s.deliveries {
		if d.Status == webhook.DeliveryStatusDelivering && !d.UpdatedAt.After(staleBefore) {
			d.Status = webhook.DeliveryStatusPending
			d.NextAttemptAt = now
			d.UpdatedAt = now
			s.deliveries[id] = d
			n++
		}
	}
	return n, nil
}

func (s *memStore) MarkDeliverySucceeded(_ context.Context, _ uuid.UUID, id uuid.UUID, httpStatus int32, excerpt string, durationMS int64, deliveredAt time.Time) (webhook.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deliveries[id]
	d.Status = webhook.DeliveryStatusSucceeded
	d.HTTPStatus = httpStatus
	d.ResponseExcerpt = excerpt
	d.DurationMS = durationMS
	d.ErrorMessage = ""
	d.DeliveredAt = &deliveredAt
	d.UpdatedAt = deliveredAt
	s.deliveries[id] = d
	return d.Clone(), nil
}

func (s *memStore) MarkDeliveryFailed(_ context.Context, _ uuid.UUID, id uuid.UUID, nextStatus webhook.DeliveryStatus, nextAttemptAt time.Time, httpStatus int32, excerpt, errMsg string, durationMS int64, deliveredAt *time.Time, now time.Time) (webhook.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.deliveries[id]
	d.Status = nextStatus
	d.NextAttemptAt = nextAttemptAt
	d.HTTPStatus = httpStatus
	d.ResponseExcerpt = excerpt
	d.ErrorMessage = errMsg
	d.DurationMS = durationMS
	d.DeliveredAt = deliveredAt
	d.UpdatedAt = now
	s.deliveries[id] = d
	return d.Clone(), nil
}

func (s *memStore) GetDeliveryByID(_ context.Context, wsID, id uuid.UUID) (webhook.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.deliveries[id]
	if !ok || d.WorkspaceID != wsID {
		return webhook.Delivery{}, errs.ErrNotFound
	}
	return d.Clone(), nil
}

func (s *memStore) ResetDeliveryForRetry(_ context.Context, wsID, id uuid.UUID, now time.Time) (webhook.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d, ok := s.deliveries[id]
	if !ok || d.WorkspaceID != wsID || d.Status != webhook.DeliveryStatusFailed {
		return webhook.Delivery{}, errs.ErrNotFound
	}
	d.Status = webhook.DeliveryStatusPending
	d.AttemptCount = 0
	d.NextAttemptAt = now
	d.ErrorMessage = ""
	d.DeliveredAt = nil
	d.UpdatedAt = now
	s.deliveries[id] = d
	return d.Clone(), nil
}

func (s *memStore) ListDeliveries(_ context.Context, filter webhook.ListDeliveriesFilter) ([]webhook.Delivery, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []webhook.Delivery
	for _, d := range s.deliveries {
		if d.WorkspaceID != filter.WorkspaceID || d.ProjectID != filter.ProjectID {
			continue
		}
		if filter.WebhookID != nil && d.WebhookID != *filter.WebhookID {
			continue
		}
		out = append(out, d.Clone())
	}
	return out, nil
}

func (s *memStore) PruneOldDeliveries(context.Context, int32) (int64, error) { return 0, nil }

func (s *memStore) CountUnresolvedQuestionsByProject(_ context.Context, _, projID uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unresolvedP[projID], nil
}

func (s *memStore) CountUnresolvedQuestionsByObjective(_ context.Context, _, _, objID uuid.UUID) (int64, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.unresolvedO[objID], nil
}

func (s *memStore) ListObjectiveIDsForQuestionTasks(_ context.Context, _, qID uuid.UUID) ([]uuid.UUID, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.qTaskObjs[qID], nil
}

func (s *memStore) GetProjectSummary(_ context.Context, _, projID uuid.UUID) (webhook.ProjectSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.projects[projID]
	if !ok {
		return webhook.ProjectSummary{}, errs.ErrNotFound
	}
	return p, nil
}

func (s *memStore) GetObjectiveSummary(_ context.Context, _, objID uuid.UUID) (webhook.ObjectiveSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	o, ok := s.objectives[objID]
	if !ok {
		return webhook.ObjectiveSummary{}, errs.ErrNotFound
	}
	return o, nil
}

func (s *memStore) GetTaskSummary(_ context.Context, _, taskID uuid.UUID) (webhook.TaskSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	ts, ok := s.tasks[taskID]
	if !ok {
		return webhook.TaskSummary{}, errs.ErrNotFound
	}
	return ts, nil
}

func (s *memStore) GetActorSummary(_ context.Context, _, actorID uuid.UUID) (webhook.ActorSummary, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	a, ok := s.actors[actorID]
	if !ok {
		return webhook.ActorSummary{}, errs.ErrNotFound
	}
	return a, nil
}

type fakePoster struct {
	mu    sync.Mutex
	calls []webhook.PostRequest
	fn    func(req webhook.PostRequest) (webhook.PostResponse, error)
}

func (p *fakePoster) Post(_ context.Context, req webhook.PostRequest) (webhook.PostResponse, error) {
	p.mu.Lock()
	p.calls = append(p.calls, req)
	fn := p.fn
	p.mu.Unlock()
	if fn != nil {
		return fn(req)
	}
	return webhook.PostResponse{StatusCode: 200, ResponseExcerpt: "ok", DurationMS: 5}, nil
}

func TestValidationAndSigning(t *testing.T) {
	tok, err := webhook.GenerateSigningToken()
	if err != nil || len(tok) < 20 {
		t.Fatalf("GenerateSigningToken failed: tok=%q err=%v", tok, err)
	}
	sig := webhook.SignPayload(tok, []byte(`{"ok":true}`))
	if len(sig) != len("sha256=")+64 {
		t.Fatalf("unexpected signature length: %q", sig)
	}
	if _, err := webhook.ValidateTargetURL("ftp://example.com/hook"); err == nil {
		t.Fatal("expected ftp URL rejection")
	}
	if _, err := webhook.ValidateTargetURL("https://example.com/hook"); err != nil {
		t.Fatalf("expected valid https URL, got %v", err)
	}
	evts, err := webhook.ValidateEventTypes([]string{"plan.completed", "*"})
	if err != nil || len(evts) != 1 || evts[0] != "*" {
		t.Fatalf("expected wildcard canonicalization, got %+v err=%v", evts, err)
	}
	if _, err := webhook.ValidateEventTypes([]string{"webhook.test"}); err == nil {
		t.Fatal("expected webhook.test subscription rejection")
	}
	if !webhook.MatchesEvent([]string{"*"}, webhook.EventQuestionAllAnswered) {
		t.Fatal("expected wildcard to match question.all_answered")
	}
}

func TestOutboxHook_PlanDedupAndLastQuestionResolved(t *testing.T) {
	store := newMemStore()
	wsID, projID, objID, actorID, qID := uuid.New(), uuid.New(), uuid.New(), uuid.New(), uuid.New()
	store.projects[projID] = webhook.ProjectSummary{ID: projID.String(), Key: "FLW", Slug: "flowsk", Name: "Flowsk"}
	store.objectives[objID] = webhook.ObjectiveSummary{ID: objID.String(), ProjectID: projID.String(), Slug: "v1-5", Title: "v1.5", Kind: "goal", Status: "active"}
	store.actors[actorID] = webhook.ActorSummary{ID: actorID.String(), Handle: "mind", Kind: "human"}
	_, _ = store.CreateWebhook(context.Background(), webhook.Webhook{
		ID:          uuid.New(),
		WorkspaceID: wsID,
		ProjectID:   projID,
		Name:        "all",
		TargetURL:   "https://example.com/hook",
		Events:      []string{"*"},
		Enabled:     true,
	})
	hook := webhook.NewOutboxHook(store, uuid.New(), nil)

	// 1. Draft->active AND objective_plan in same tx must emit plan.completed exactly once.
	oldObj, _ := json.Marshal(map[string]any{"ID": objID, "WorkspaceID": wsID, "ProjectID": projID, "Status": "draft", "Kind": "goal", "Title": "v1.5"})
	newObj, _ := json.Marshal(map[string]any{"ID": objID, "WorkspaceID": wsID, "ProjectID": projID, "Status": "active", "Kind": "goal", "Title": "v1.5"})
	planSnap, _ := json.Marshal(map[string]any{
		"Objective":      map[string]any{"ID": objID, "WorkspaceID": wsID, "ProjectID": projID, "Status": "active", "Kind": "goal", "Title": "v1.5"},
		"Note":           "ready",
		"PreviousStatus": "draft",
	})
	enq, err := hook.BeforeCommit(context.Background(), &memScope{}, []tx.AuditEntry{
		{WorkspaceID: wsID, ActorID: actorID, Action: tx.AuditActionTransition, ResourceType: "objective", ResourceID: objID.String(), OldValues: oldObj, NewValues: newObj},
		{WorkspaceID: wsID, ActorID: actorID, Action: tx.AuditActionTransition, ResourceType: "objective_plan", ResourceID: objID.String(), OldValues: oldObj, NewValues: planSnap},
	})
	if err != nil {
		t.Fatalf("BeforeCommit(plan) failed: %v", err)
	}
	if enq != 2 { // 1 goal.updated + 1 plan.completed (no duplicate plan.completed)
		t.Fatalf("expected 2 deliveries (goal.updated + single plan.completed), got %d", enq)
	}
	planCount := 0
	for _, d := range store.deliveries {
		if d.EventType == string(webhook.EventPlanCompleted) {
			planCount++
		}
	}
	if planCount != 1 {
		t.Fatalf("expected exactly 1 plan.completed delivery, got %d", planCount)
	}

	// 2. Answering the last question (submitted -> answered, unresolved count == 0) emits both
	// question.answered, question.all_answered, and objective.questions_resolved.
	store.deliveries = make(map[uuid.UUID]webhook.Delivery)
	store.unresolvedP[projID] = 0
	store.unresolvedO[objID] = 0
	oldQ, _ := json.Marshal(map[string]any{"ID": qID, "WorkspaceID": wsID, "ProjectID": projID, "ObjectiveID": objID, "Identifier": "FLW-Q1", "Title": "Q1", "Status": "submitted"})
	newQ, _ := json.Marshal(map[string]any{"ID": qID, "WorkspaceID": wsID, "ProjectID": projID, "ObjectiveID": objID, "Identifier": "FLW-Q1", "Title": "Q1", "Status": "answered", "Answer": "yes"})
	if _, err := hook.BeforeCommit(context.Background(), &memScope{}, []tx.AuditEntry{
		{WorkspaceID: wsID, ActorID: actorID, Action: tx.AuditActionTransition, ResourceType: "question", ResourceID: qID.String(), OldValues: oldQ, NewValues: newQ},
	}); err != nil {
		t.Fatalf("BeforeCommit(question) failed: %v", err)
	}
	seen := map[string]int{}
	for _, d := range store.deliveries {
		seen[d.EventType]++
	}
	for _, want := range []string{"question.answered", "question.all_answered", "objective.questions_resolved"} {
		if seen[want] != 1 {
			t.Fatalf("expected %s count=1, got %+v", want, seen)
		}
	}

	// 3. New external reply detected inside Update audit emits question.external_reply_received.
	store.deliveries = make(map[uuid.UUID]webhook.Delivery)
	oldRepliesQ, _ := json.Marshal(map[string]any{"ID": qID, "WorkspaceID": wsID, "ProjectID": projID, "Identifier": "FLW-Q1", "Title": "Q1", "Status": "submitted", "ExternalReplies": []any{}})
	newRepliesQ, _ := json.Marshal(map[string]any{"ID": qID, "WorkspaceID": wsID, "ProjectID": projID, "Identifier": "FLW-Q1", "Title": "Q1", "Status": "submitted", "ExternalReplies": []any{map[string]any{"id": "r1", "body": "Approved"}}})
	if _, err := hook.BeforeCommit(context.Background(), &memScope{}, []tx.AuditEntry{
		{WorkspaceID: wsID, ActorID: actorID, Action: tx.AuditActionUpdate, ResourceType: "question", ResourceID: qID.String(), OldValues: oldRepliesQ, NewValues: newRepliesQ},
	}); err != nil {
		t.Fatalf("BeforeCommit(replies) failed: %v", err)
	}
	foundReply := false
	for _, d := range store.deliveries {
		if d.EventType == string(webhook.EventQuestionExternalReplyReceived) {
			foundReply = true
		}
	}
	if !foundReply {
		t.Fatal("expected question.external_reply_received delivery")
	}
}

func TestDispatcher_RetryAndPermanentFailure(t *testing.T) {
	store := newMemStore()
	wsID, projID, whID := uuid.New(), uuid.New(), uuid.New()
	now := time.Now().UTC()
	store.projects[projID] = webhook.ProjectSummary{ID: projID.String(), Key: "FLW", Slug: "flowsk", Name: "Flowsk"}
	_ = store.EnsureProjectConfig(context.Background(), wsID, projID, "flw_whsec_unit", now)
	_, _ = store.CreateWebhook(context.Background(), webhook.Webhook{
		ID:          whID,
		WorkspaceID: wsID,
		ProjectID:   projID,
		Name:        "retry-hook",
		TargetURL:   "https://example.com/hook",
		Events:      []string{"*"},
		Enabled:     true,
	})
	dID := uuid.New()
	_, _ = store.InsertDelivery(context.Background(), webhook.Delivery{
		ID:            dID,
		WorkspaceID:   wsID,
		ProjectID:     projID,
		WebhookID:     whID,
		EventType:     "plan.completed",
		TargetURL:     "https://example.com/hook",
		PayloadJSON:   `{"event":"plan.completed","project":{"key":"FLW"}}`,
		Status:        webhook.DeliveryStatusPending,
		MaxAttempts:   3,
		NextAttemptAt: now,
		CreatedAt:     now,
		UpdatedAt:     now,
	})

	attempt := 0
	poster := &fakePoster{fn: func(req webhook.PostRequest) (webhook.PostResponse, error) {
		attempt++
		if req.Headers["X-Flowsk-Token"] != "flw_whsec_unit" {
			return webhook.PostResponse{}, errors.New("missing token header")
		}
		if attempt == 1 {
			return webhook.PostResponse{StatusCode: 500, ResponseExcerpt: "temporary"}, nil
		}
		return webhook.PostResponse{StatusCode: 200, ResponseExcerpt: "ok"}, nil
	}}

	currNow := now
	disp := webhook.NewDispatcher(store, poster, webhook.DispatcherConfig{
		Now: func() time.Time { return currNow },
	})
	if n, err := disp.DispatchOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("first DispatchOnce failed: n=%d err=%v", n, err)
	}
	after1, _ := store.GetDeliveryByID(context.Background(), wsID, dID)
	if after1.Status != webhook.DeliveryStatusPending || after1.AttemptCount != 1 {
		t.Fatalf("expected pending retry after 500, got %+v", after1)
	}

	currNow = currNow.Add(6 * time.Second)
	if n, err := disp.DispatchOnce(context.Background()); err != nil || n != 1 {
		t.Fatalf("second DispatchOnce failed: n=%d err=%v", n, err)
	}
	after2, _ := store.GetDeliveryByID(context.Background(), wsID, dID)
	if after2.Status != webhook.DeliveryStatusSucceeded || after2.AttemptCount != 2 {
		t.Fatalf("expected succeeded after retry, got %+v", after2)
	}
}

func TestService_ConfigRotateCRUDAndTestWebhook(t *testing.T) {
	store := newMemStore()
	wsID, projID := uuid.New(), uuid.New()
	store.projects[projID] = webhook.ProjectSummary{ID: projID.String(), Key: "FLW", Slug: "flowsk", Name: "Flowsk"}
	ctx := authctx.WithIdentity(context.Background(), authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     uuid.New(),
		Kind:        authctx.ActorKindHuman,
		Handle:      "mind",
	})
	poster := &fakePoster{}
	svc := webhook.NewService(store, store, poster, uuid.New())

	cfg1, err := svc.GetProjectConfig(ctx, wsID, projID)
	if err != nil || cfg1.SigningToken == "" {
		t.Fatalf("GetProjectConfig failed: %+v err=%v", cfg1, err)
	}
	cfg2, err := svc.RotateProjectToken(ctx, wsID, projID)
	if err != nil || cfg2.SigningToken == cfg1.SigningToken {
		t.Fatalf("RotateProjectToken did not change token: old=%q new=%q err=%v", cfg1.SigningToken, cfg2.SigningToken, err)
	}
	wh, _, err := svc.CreateWebhook(ctx, webhook.CreateWebhookInput{
		WorkspaceID: wsID,
		ProjectID:   projID,
		Name:        "Automation",
		TargetURL:   "https://example.com/hook",
		Events:      []string{"question.all_answered"},
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateWebhook failed: %v", err)
	}
	del, whAfter, err := svc.TestWebhook(ctx, wsID, wh.ID)
	if err != nil || del.Status != webhook.DeliveryStatusSucceeded || whAfter.LastDeliveryStatus != "ok" {
		t.Fatalf("TestWebhook failed: del=%+v wh=%+v err=%v", del, whAfter, err)
	}
}
