// File webhook_e2e_test.go exercises outbound project webhooks end-to-end across
// localEngine, OutboxHook, live HTTP POST delivery via webhook.Dispatcher,
// ObjectiveService.CompletePlan, last-open-question resolution, retry on 500 -> 200,
// and Code Mode dry_run rollback leaving zero webhook_deliveries rows.
package app

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/codemode"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/webhook"
)

type capturedWebhookCall struct {
	Event     string
	Token     string
	Signature string
	Delivery  string
	Project   string
	Body      []byte
}

func TestAppWebhook_EndToEndLiveDeliveryRetryAndDryRun(t *testing.T) {
	ctx := context.Background()
	var (
		mu          sync.Mutex
		calls       []capturedWebhookCall
		failOnceEvt = "task.status_changed"
		failedOnce  bool
	)
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		evt := r.Header.Get("X-Flowsk-Event")
		mu.Lock()
		calls = append(calls, capturedWebhookCall{
			Event:     evt,
			Token:     r.Header.Get("X-Flowsk-Token"),
			Signature: r.Header.Get("X-Flowsk-Signature-256"),
			Delivery:  r.Header.Get("X-Flowsk-Delivery"),
			Project:   r.Header.Get("X-Flowsk-Project"),
			Body:      body,
		})
		shouldFail := evt == failOnceEvt && !failedOnce
		if shouldFail {
			failedOnce = true
		}
		mu.Unlock()
		if shouldFail {
			w.WriteHeader(http.StatusInternalServerError)
			_, _ = w.Write([]byte("transient"))
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer recv.Close()

	dbPath := filepath.Join(t.TempDir(), "wh_e2e.db")
	eng, err := newSQLiteEngine(ctx, dbPath, true)
	if err != nil {
		t.Fatalf("newSQLiteEngine failed: %v", err)
	}
	defer func() { _ = eng.adapter.Close() }()

	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, "default", "e2e-agent", "agent")
	proj, err := eng.projectSvc.CreateProject(authCtx, project.CreateProjectInput{
		WorkspaceID: ws.ID,
		Slug:        "wh-e2e",
		KeyPrefix:   "WHE",
		Name:        "Webhook E2E",
	})
	if err != nil {
		t.Fatalf("CreateProject failed: %v", err)
	}

	wh, cfg, err := eng.webhookSvc.CreateWebhook(authCtx, webhook.CreateWebhookInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Name:        "E2E Hook",
		TargetURL:   recv.URL,
		Events:      []string{"*"},
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("CreateWebhook failed: %v", err)
	}

	// 1. TestWebhook sends synthetic webhook.test with verified token and HMAC signature.
	testDel, testWH, err := eng.webhookSvc.TestWebhook(authCtx, ws.ID, wh.ID)
	if err != nil || testDel.Status != webhook.DeliveryStatusSucceeded || testWH.LastDeliveryStatus != "ok" {
		t.Fatalf("TestWebhook failed: del=%+v wh=%+v err=%v", testDel, testWH, err)
	}

	// 2. Code Mode dry_run: true MUST leave zero extra deliveries!
	beforeDryRun, _ := eng.webhookSvc.ListDeliveries(authCtx, webhook.ListDeliveriesFilter{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Limit:       100,
	})
	if _, err := eng.codeMode.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		DryRun:           true,
		Script:           `const g = flowsk.goals.create({ title: "Dry", slug: "dry-goal" }); return flowsk.goals.markPlanCompleted(g.slug, "dry");`,
	}); err != nil {
		t.Fatalf("codemode dry_run failed: %v", err)
	}
	afterDryRun, _ := eng.webhookSvc.ListDeliveries(authCtx, webhook.ListDeliveriesFilter{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Limit:       100,
	})
	if len(afterDryRun) != len(beforeDryRun) {
		t.Fatalf("expected dry_run to enqueue 0 deliveries, got before=%d after=%d", len(beforeDryRun), len(afterDryRun))
	}

	// 3. Create draft goal -> CompletePlan via Code Mode -> question lifecycle -> task status change.
	obj, err := eng.objectiveSvc.CreateObjective(authCtx, objective.CreateObjectiveInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Kind:        objective.KindGoal,
		Slug:        "live-goal",
		Title:       "Live Goal",
		Status:      objective.StatusDraft,
	})
	if err != nil {
		t.Fatalf("CreateObjective failed: %v", err)
	}
	if _, err := eng.codeMode.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           `return flowsk.goals.markPlanCompleted("live-goal", "Ready for dev");`,
	}); err != nil {
		t.Fatalf("markPlanCompleted failed: %v", err)
	}
	q, err := eng.questionSvc.CreateQuestion(authCtx, question.CreateQuestionInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		ObjectiveID: &obj.ID,
		Title:       "Ship webhook flow?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion failed: %v", err)
	}
	if _, err := eng.questionSvc.AnswerQuestion(authCtx, question.AnswerQuestionInput{
		WorkspaceID: ws.ID,
		QuestionID:  q.ID,
		Answer:      "Ship it",
	}); err != nil {
		t.Fatalf("AnswerQuestion failed: %v", err)
	}
	tk, err := eng.taskSvc.CreateTask(authCtx, task.CreateTaskInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		ObjectiveID: &obj.ID,
		Title:       "Implement receiver",
		Status:      task.StatusReady,
	})
	if err != nil {
		t.Fatalf("CreateTask failed: %v", err)
	}
	if _, err := eng.taskSvc.TransitionTask(authCtx, task.TransitionTaskInput{
		WorkspaceID:  ws.ID,
		TaskID:       tk.ID,
		TargetStatus: task.StatusDone,
	}); err != nil {
		t.Fatalf("TransitionTask failed: %v", err)
	}

	// Verify Code Mode flowsk.webhooks.{config,create,get,list,update,delete,deliveries}:
	// config() and create() expose the project's visible signingToken, while list()/deliveries() omit it.
	cmRes, err := eng.codeMode.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           `return { cfgToken: flowsk.webhooks.config().signingToken, events: flowsk.webhooks.events().length, hooks: flowsk.webhooks.list(), dels: flowsk.webhooks.deliveries({ limit: 5 }) };`,
	})
	if err != nil {
		t.Fatalf("codemode webhooks read failed: %v", err)
	}
	cmMap := cmRes.Value.(map[string]any)
	if cmMap["cfgToken"] != cfg.SigningToken {
		t.Fatalf("codemode webhooks.config() token mismatch: got %v want %s", cmMap["cfgToken"], cfg.SigningToken)
	}
	listJSON, _ := json.Marshal(map[string]any{"hooks": cmMap["hooks"], "dels": cmMap["dels"]})
	if bytesContainsString(listJSON, cfg.SigningToken) {
		t.Fatalf("codemode webhooks.list/deliveries should not repeat signingToken; got %s", string(listJSON))
	}

	// Verify a webhook created by an agent via Code Mode receives live signed HTTP POST events!
	agentRecvCalls := 0
	agentRecv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("X-Flowsk-Token") == cfg.SigningToken && r.Header.Get("X-Flowsk-Event") == "task.created" {
			mu.Lock()
			agentRecvCalls++
			mu.Unlock()
		}
		w.WriteHeader(http.StatusOK)
	}))
	defer agentRecv.Close()
	if _, err := eng.codeMode.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: &proj.ID,
		Script:           `return flowsk.webhooks.create({ name: "Agent Live", targetUrl: ` + mustQuoteJSON(agentRecv.URL) + `, events: ["task.created"] });`,
	}); err != nil {
		t.Fatalf("codemode webhooks.create live failed: %v", err)
	}
	if _, err := eng.taskSvc.CreateTask(authCtx, task.CreateTaskInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		ObjectiveID: &obj.ID,
		Title:       "Trigger agent-created webhook",
		Status:      task.StatusReady,
	}); err != nil {
		t.Fatalf("CreateTask for agent webhook failed: %v", err)
	}
	mu.Lock()
	gotAgentCalls := agentRecvCalls
	mu.Unlock()
	if gotAgentCalls != 1 {
		t.Fatalf("expected agent-created webhook to receive 1 task.created POST, got %d", gotAgentCalls)
	}

	// Wait briefly and force retry dispatch for the 500 -> 200 task.status_changed delivery.
	deliveries, _ := eng.webhookSvc.ListDeliveries(authCtx, webhook.ListDeliveriesFilter{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Limit:       100,
	})
	for _, d := range deliveries {
		if d.EventType == "task.status_changed" && d.Status == webhook.DeliveryStatusPending {
			// Force next_attempt_at to past and run DispatchOnce.
			_, _ = eng.adapter.WebhookRepository().MarkDeliveryFailed(ctx, ws.ID, d.ID, webhook.DeliveryStatusPending, time.Now().UTC().Add(-time.Second), 500, "transient", "retry", 1, nil, time.Now().UTC())
			_, _ = eng.webhookDispatcher.DispatchOnce(ctx)
		}
	}

	mu.Lock()
	defer mu.Unlock()
	seenEvents := map[string]int{}
	for _, c := range calls {
		if c.Token != cfg.SigningToken {
			t.Fatalf("event %q had wrong X-Flowsk-Token: got %q want %q", c.Event, c.Token, cfg.SigningToken)
		}
		if wantSig := webhook.SignPayload(cfg.SigningToken, c.Body); c.Signature != wantSig {
			t.Fatalf("event %q had invalid HMAC signature: got %q want %q", c.Event, c.Signature, wantSig)
		}
		if c.Project != "WHE" || c.Delivery == "" {
			t.Fatalf("event %q missing project/delivery headers: project=%q delivery=%q", c.Event, c.Project, c.Delivery)
		}
		seenEvents[c.Event]++
	}
	for _, want := range []string{
		"webhook.test",
		"plan.completed",
		"question.created",
		"question.answered",
		"question.all_answered",
		"objective.questions_resolved",
		"task.created",
		"task.status_changed",
	} {
		if seenEvents[want] == 0 {
			t.Fatalf("missing live HTTP POST for event %q; saw %+v", want, seenEvents)
		}
	}
	if seenEvents["task.status_changed"] < 2 {
		t.Fatalf("expected retry on initial 500 for task.status_changed, saw %d calls", seenEvents["task.status_changed"])
	}
	// Suppress unused import warning on uuid if needed.
	_ = uuid.Nil
}

func mustQuoteJSON(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}

func bytesContainsString(b []byte, needle string) bool {
	return len(needle) > 0 && len(b) >= len(needle) && stringContains(string(b), needle)
}

func stringContains(haystack, needle string) bool {
	for i := 0; i+len(needle) <= len(haystack); i++ {
		if haystack[i:i+len(needle)] == needle {
			return true
		}
	}
	return false
}
