// File service_test.go provides unit and mocked-ClickUp integration tests for
// tracker models, status maps, BindingLocks, and TrackerService sync semantics.

package tracker_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/clickup"
	"github.com/mindmain/flowsk/internal/adapter/clickup/clickuptest"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/mdstore"
	"github.com/mindmain/flowsk/internal/domain/audit"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

type trackerTestHarness struct {
	ctx        context.Context
	wsID       uuid.UUID
	actorID    uuid.UUID
	otherActor uuid.UUID
	projID     uuid.UUID
	adapter    *sqlite.Adapter
	mdStore    *mdstore.FileStore
	cuServer   *clickuptest.Server
	taskSvc    task.Service
	projSvc    project.Service
	trackerSvc tracker.Service
}

func newTrackerTestHarness(t *testing.T) *trackerTestHarness {
	t.Helper()
	ctx := context.Background()
	tmp := t.TempDir()

	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    filepath.Join(tmp, "flowsk.db"),
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
		Synchronous: sqlite.SynchronousNormal,
	})
	if err != nil {
		t.Fatalf("sqlite.NewAdapter: %v", err)
	}
	t.Cleanup(func() { _ = adapter.Close() })

	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations().Up: %v", err)
	}

	mdStore, err := mdstore.NewFileStore(filepath.Join(tmp, "home"))
	if err != nil {
		t.Fatalf("mdstore.NewFileStore: %v", err)
	}

	txMgr := adapter.TxManager()
	wsRepo := adapter.WorkspaceRepository()
	projRepo := adapter.ProjectRepository()
	taskRepo := adapter.TaskRepository()
	trkRepo := adapter.TrackerRepository()

	keyAlloc := task.KeyAllocatorFunc(func(allocCtx context.Context, scope tx.Scope, wsID, projID uuid.UUID) (string, error) {
		prefix, seq, seqErr := projRepo.WithScope(scope).NextTaskSequence(allocCtx, wsID, projID)
		if seqErr != nil {
			return "", seqErr
		}
		return fmt.Sprintf("%s-%d", prefix, seq), nil
	})
	projSvc := project.NewService(projRepo, txMgr).WithMarkdownStore(mdStore)
	taskSvc := task.NewServiceWithKeyAllocator(taskRepo, txMgr, keyAlloc).WithMarkdownResources(mdStore, nil)

	srv := clickuptest.NewServer()
	t.Cleanup(srv.Close)

	cuClient := clickup.NewClient(clickup.Config{
		Sleep: func(_ context.Context, _ time.Duration) error { return nil },
	})
	reg := tracker.NewRegistry(cuClient)
	trkSvc := tracker.NewService(trkRepo, taskSvc, projSvc, txMgr, reg)

	wsID := uuid.New()
	actorID := uuid.New()
	otherActor := uuid.New()

	if err := txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wTx := wsRepo.WithScope(scope)
		if cErr := wTx.Create(txCtx, workspace.Workspace{
			ID:   wsID,
			Slug: "trk-test",
			Name: "Tracker Test WS",
		}); cErr != nil {
			return cErr
		}
		if mErr := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "operator",
			DisplayName: "Operator",
			Role:        workspace.MemberRoleOwner,
		}); mErr != nil {
			return mErr
		}
		return wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsID,
			ActorID:     otherActor,
			Kind:        authctx.ActorKindAgent,
			Handle:      "peer-agent",
			DisplayName: "Peer Agent",
			Role:        workspace.MemberRoleContributor,
		})
	}); err != nil {
		t.Fatalf("seed workspace/actors: %v", err)
	}

	callerCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "operator",
	})
	proj, err := projSvc.CreateProject(callerCtx, project.CreateProjectInput{
		WorkspaceID: wsID,
		Name:        "Core Backend",
		Slug:        "core-backend",
		KeyPrefix:   "CORE",
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	return &trackerTestHarness{
		ctx:        callerCtx,
		wsID:       wsID,
		actorID:    actorID,
		otherActor: otherActor,
		projID:     proj.ID,
		adapter:    adapter,
		mdStore:    mdStore,
		cuServer:   srv,
		taskSvc:    taskSvc,
		projSvc:    projSvc,
		trackerSvc: trkSvc,
	}
}

func TestTrackerService_SecretRedactionAndAuditHygiene(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// 1. UpsertConnection stores token write-only and returns redacted hint only.
	saved, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		DisplayName: "Work ClickUp",
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  h.cuServer.BaseURL(),
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	if !saved.HasAPIToken || saved.APITokenHint != "pk_...EF99" {
		t.Fatalf("unexpected ConnectionSummary: %+v", saved)
	}

	// 2. Updating poll interval with empty APIToken preserves the existing token cleanly.
	updated, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID:         h.wsID,
		Provider:            tracker.ProviderClickUp,
		DisplayName:         "Updated ClickUp",
		APIBaseURL:          h.cuServer.BaseURL(),
		Enabled:             true,
		PollIntervalSeconds: 120,
	})
	if err != nil {
		t.Fatalf("UpsertConnection preserve token: %v", err)
	}
	if !updated.HasAPIToken || updated.PollIntervalSeconds != 120 {
		t.Fatalf("expected preserved token & 120s poll interval, got %+v", updated)
	}

	// 3. TestConnection & DiscoverHierarchy succeed using preserved token.
	testRes, err := h.trackerSvc.TestConnection(h.ctx, tracker.TestConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
	})
	if err != nil || !testRes.OK || testRes.User.ID != "101" || len(testRes.Teams) != 1 {
		t.Fatalf("TestConnection mismatch: %+v, err=%v", testRes, err)
	}
	hier, err := h.trackerSvc.DiscoverHierarchy(h.ctx, tracker.DiscoverHierarchyInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
	})
	if err != nil || len(hier.Teams) != 1 || len(hier.Teams[0].Spaces) != 1 {
		t.Fatalf("DiscoverHierarchy mismatch: %+v, err=%v", hier, err)
	}

	// 4. Audit logs MUST contain ZERO occurrences of the raw ClickUp API token.
	records, err := h.adapter.AuditRepository().Query(h.ctx, audit.QueryFilter{
		WorkspaceID: h.wsID,
		Limit:       50,
	})
	if err != nil {
		t.Fatalf("AuditRepository.Query: %v", err)
	}
	if len(records) < 2 {
		t.Fatalf("expected audit records for tracker_connection create/update, got %d", len(records))
	}
	for _, rec := range records {
		if strings.Contains(string(rec.OldValues), clickuptest.DefaultToken) ||
			strings.Contains(string(rec.NewValues), clickuptest.DefaultToken) {
			t.Fatalf("raw APIToken leaked into audit_logs! record=%+v", rec)
		}
	}

	// 5. ClearAPIToken wipes stored token.
	cleared, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID:   h.wsID,
		Provider:      tracker.ProviderClickUp,
		ClearAPIToken: true,
		APIBaseURL:    h.cuServer.BaseURL(),
		Enabled:       true,
	})
	if err != nil {
		t.Fatalf("ClearAPIToken: %v", err)
	}
	if cleared.HasAPIToken || cleared.APITokenHint != "" {
		t.Fatalf("expected cleared token summary, got %+v", cleared)
	}
}

func TestTrackerService_PullDriftPreserveLocalAndTwoWayStatusSync(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// Seed a second task assigned to user "101" so OnlyAssignedToMe=true still spans 2 pages with PageSize=1.
	baseTime := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:                  "869abc3",
		ListID:              "list-core",
		Name:                "Paginated assigned task 2",
		MarkdownDescription: "Second task owned by user 101 to verify page=0 and page=1.",
		Status:              "to do",
		StatusType:          "open",
		Priority:            "3",
		AssigneeIDs:         []string{"101"},
		CreatedAt:           baseTime,
		UpdatedAt:           baseTime.Add(6 * time.Minute),
	})
	h.cuServer.SetPageSize(1)

	targetURL, err := url.Parse(strings.TrimSuffix(h.cuServer.BaseURL(), "/api/v2"))
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	rp := httputil.NewSingleHostReverseProxy(targetURL)
	var reqMu sync.Mutex
	var listTaskPages []string
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/task") {
			reqMu.Lock()
			listTaskPages = append(listTaskPages, r.URL.Query().Get("page"))
			reqMu.Unlock()
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(proxySrv.Close)

	_, err = h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  proxySrv.URL + "/api/v2",
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	binding, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:      h.wsID,
		ProjectID:        h.projID,
		Provider:         tracker.ProviderClickUp,
		ExternalTeamID:   "9001",
		ExternalSpaceID:  "2001",
		ExternalFolderID: "3001",
		ExternalListID:   "list-core",
		ExternalListName: "Flowsk Integration Backlog",
		SyncDirection:    tracker.SyncDirectionTwoWayStatus,
		OnlyAssignedToMe: true, // User 101 owns 869abc1 & 869abc3, NOT 869abc2!
		IncludeClosed:    false,
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	// 1. Dry-run preview returns Created=2 without creating Flowsk tasks or cursor.
	dryRes, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
		DryRun:      true,
	})
	if err != nil {
		t.Fatalf("DryRun TriggerSync: %v", err)
	}
	if !dryRes.Summary.DryRun || dryRes.Summary.Created != 2 || dryRes.Summary.Fetched != 2 {
		t.Fatalf("unexpected DryRun summary: %+v", dryRes.Summary)
	}
	if existing, err := h.taskSvc.ListTasksByExternalProvider(h.ctx, h.wsID, h.projID, "clickup"); err != nil || len(existing) != 0 {
		t.Fatalf("expected 0 DB tasks after dry_run, got %d (err=%v)", len(existing), err)
	}

	// 2. Live sync #1 fetches BOTH page=0 and page=1 while OnlyAssignedToMe=true, importing 869abc1 & 869abc3 (NOT 869abc2).
	reqMu.Lock()
	listTaskPages = nil
	reqMu.Unlock()
	res1, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #1: %v", err)
	}
	if res1.Summary.Created != 2 || res1.Summary.Fetched != 2 || res1.Summary.Errors != 0 {
		t.Fatalf("unexpected Sync #1 summary: %+v", res1.Summary)
	}
	reqMu.Lock()
	gotPages := append([]string(nil), listTaskPages...)
	reqMu.Unlock()
	if len(gotPages) < 2 {
		t.Fatalf("expected >= 2 GET .../task paginated requests (page=0,1), got %v", gotPages)
	}
	uiReadCtx := authctx.WithSuppressTaskSignal(h.ctx)
	if _, err := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc2"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected unassigned CU-869abc2 to be excluded by OnlyAssignedToMe, got err=%v", err)
	}
	imported, err := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc1")
	if err != nil {
		t.Fatalf("GetTaskByExternalID: %v", err)
	}
	if imported.LastSignalAt != nil {
		t.Fatalf("expected nil LastSignalAt on ClickUp import (no false glow), got %v", imported.LastSignalAt)
	}
	if imported.Status != task.StatusReady || imported.ExternalStatus != "to do" {
		t.Fatalf("expected Ready / 'to do', got %s / %q", imported.Status, imported.ExternalStatus)
	}
	if imported.LastSyncedAt == nil || imported.UpdatedAt.After(*imported.LastSyncedAt) {
		t.Fatalf("expected DB-clock LastSyncedAt >= UpdatedAt on import, got updated=%v synced=%v", imported.UpdatedAt, imported.LastSyncedAt)
	}

	// 3. Agent revises local description + attaches .md doc; then upstream ClickUp changes title & description!
	agentDesc := "Detailed Flowsk architecture plan (agent-authored)."
	agentMD := "# CORE-1 Spec\nKeep this specification intact."
	if _, err := h.taskSvc.UpdateTask(h.ctx, task.UpdateTaskInput{
		WorkspaceID: h.wsID,
		TaskID:      imported.ID,
		Description: &agentDesc,
	}); err != nil {
		t.Fatalf("agent UpdateTask description: %v", err)
	}
	if _, err := h.taskSvc.PutTaskMarkdown(h.ctx, h.wsID, imported.ID, agentMD); err != nil {
		t.Fatalf("agent PutTaskMarkdown: %v", err)
	}

	upstreamTask, _ := h.cuServer.GetTask("869abc1")
	upstreamTask.Name = "Implement rate-limit retry (UPDATED UPSTREAM)"
	upstreamTask.MarkdownDescription = "Upstream manager edited ClickUp body text."
	upstreamTask.UpdatedAt = time.Now().UTC().Add(1 * time.Second).Truncate(time.Millisecond)
	h.cuServer.UpsertTask(upstreamTask)

	res2, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #2 (upstream drift): %v", err)
	}
	if res2.Summary.Drifted != 1 {
		t.Fatalf("expected Drifted=1, got %+v", res2.Summary)
	}
	afterDrift, err := h.taskSvc.GetTask(uiReadCtx, h.wsID, imported.ID)
	if err != nil {
		t.Fatalf("GetTask after drift: %v", err)
	}
	if !afterDrift.ExternalUpstreamDrifted || afterDrift.Description != agentDesc {
		t.Fatalf("expected ExternalUpstreamDrifted=true and preserved agent description %q, got drifted=%v desc=%q",
			agentDesc, afterDrift.ExternalUpstreamDrifted, afterDrift.Description)
	}
	gotMD, mdExists, err := h.taskSvc.GetTaskMarkdown(h.ctx, h.wsID, imported.ID)
	if err != nil || !mdExists || gotMD != agentMD {
		t.Fatalf("expected preserved task markdown %q, got %q (exists=%v err=%v)", agentMD, gotMD, mdExists, err)
	}
	comments, err := h.taskSvc.ListComments(h.ctx, h.wsID, imported.ID, 10)
	if err != nil || len(comments) != 1 || !strings.Contains(comments[0].Body, "https://app.clickup.com/t/869abc1") {
		t.Fatalf("expected drift note comment containing ClickUp URL, got %+v (err=%v)", comments, err)
	}

	// 4. Transition Flowsk task to Done -> 2-way sync pushes ONLY status="complete" to ClickUp!
	time.Sleep(2 * time.Millisecond)
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       imported.ID,
		TargetStatus: task.StatusDone,
	}); err != nil {
		t.Fatalf("TransitionTask(Done): %v", err)
	}
	res3, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #3 (2-way push): %v", err)
	}
	if res3.Summary.Pushed != 1 {
		t.Fatalf("expected Pushed=1, got %+v", res3.Summary)
	}
	puts := h.cuServer.PutCalls()
	if len(puts) != 1 || puts[0].TaskID != "869abc1" || puts[0].Fields["status"] != "complete" || len(puts[0].Fields) != 1 {
		t.Fatalf("expected single status-only PUT complete call, got %+v", puts)
	}

	// Verify PullOnly mode NEVER sends ClickUp PUT calls even when task transitions.
	_, err = h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:      h.wsID,
		BindingID:        &binding.ID,
		ProjectID:        h.projID,
		Provider:         tracker.ProviderClickUp,
		ExternalTeamID:   "9001",
		ExternalSpaceID:  "2001",
		ExternalFolderID: "3001",
		ExternalListID:   "list-core",
		ExternalListName: "Flowsk Integration Backlog",
		SyncDirection:    tracker.SyncDirectionPullOnly,
		OnlyAssignedToMe: true,
		IncludeClosed:    true,
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("switch binding to pull_only: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       imported.ID,
		TargetStatus: task.StatusInReview,
	}); err != nil {
		t.Fatalf("TransitionTask(InReview): %v", err)
	}
	res4, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #4 (pull_only): %v", err)
	}
	if res4.Summary.Pushed != 0 || len(h.cuServer.PutCalls()) != 1 {
		t.Fatalf("expected pull_only never to PUT upstream, got pushed=%d puts=%+v", res4.Summary.Pushed, h.cuServer.PutCalls())
	}
}

func TestTrackerService_LeasesBlockersAndSingleFlight(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	_, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  h.cuServer.BaseURL(),
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	// Bind both tasks in list-core (OnlyAssignedToMe = false, TwoWayStatus = true).
	binding, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:  true,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	res1, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil || res1.Summary.Created != 2 {
		t.Fatalf("initial sync expected Created=2, got %+v (err=%v)", res1.Summary, err)
	}

	// Peer agent claims 869abc1; meanwhile ClickUp moves both 869abc1 and 869abc2 to "in review".
	uiReadCtx := authctx.WithSuppressTaskSignal(h.ctx)
	t1, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc1")
	t2, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc2")

	peerCtx := authctx.WithIdentity(context.Background(), authctx.Identity{
		WorkspaceID: h.wsID,
		ActorID:     h.otherActor,
		Kind:        authctx.ActorKindAgent,
		Handle:      "peer-agent",
	})
	if _, err := h.taskSvc.ClaimTask(peerCtx, task.ClaimTaskInput{
		WorkspaceID: h.wsID,
		TaskID:      t1.ID,
		TTLSeconds:  600,
	}); err != nil {
		t.Fatalf("ClaimTask t1 by peer-agent: %v", err)
	}

	// Also make t1 block t2 and move ClickUp t2 -> "complete" (blocked in Flowsk!).
	if _, err := h.taskSvc.AddRelation(h.ctx, task.AddRelationInput{
		WorkspaceID:  h.wsID,
		SourceTaskID: t1.ID,
		TargetTaskID: t2.ID,
		Type:         task.RelationBlocks,
	}); err != nil {
		t.Fatalf("AddRelation: %v", err)
	}

	future := time.Now().UTC().Add(5 * time.Second).Truncate(time.Millisecond)
	cu1, _ := h.cuServer.GetTask("869abc1")
	cu1.Status = "in review"
	cu1.StatusType = "custom"
	cu1.UpdatedAt = future
	h.cuServer.UpsertTask(cu1)

	cu2, _ := h.cuServer.GetTask("869abc2")
	cu2.Status = "complete"
	cu2.StatusType = "closed"
	cu2.UpdatedAt = future
	h.cuServer.UpsertTask(cu2)

	res2, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #2 expected graceful skip rather than failure, got err=%v", err)
	}
	if res2.Summary.Errors != 0 || res2.Summary.Skipped < 2 {
		t.Fatalf("expected >=2 safe skips (lease + blocker) and 0 errors, got %+v", res2.Summary)
	}

	// Concurrent single-flight stress check under -race.
	var wg sync.WaitGroup
	for i := 0; i < 4; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
				WorkspaceID: h.wsID,
				BindingID:   &binding.ID,
				DryRun:      true,
			})
		}()
	}
	wg.Wait()
}

func TestTrackerModels_SecretRedactionAndSyncDirection(t *testing.T) {
	t.Parallel()

	rawSecret := "pk_secret_123456_XYZ9"
	conn := tracker.Connection{
		ID:          uuid.New(),
		WorkspaceID: uuid.New(),
		Provider:    tracker.ProviderClickUp,
		DisplayName: "Primary ClickUp",
		APIToken:    rawSecret,
		APIBaseURL:  "https://api.clickup.com/api/v2",
		Enabled:     true,
	}
	if strings.Contains(conn.String(), rawSecret) ||
		strings.Contains(conn.GoString(), rawSecret) ||
		strings.Contains(fmt.Sprintf("%+v", conn), rawSecret) ||
		strings.Contains(fmt.Sprintf("%#v", conn), rawSecret) {
		t.Fatalf("Connection formatting disclosed raw APIToken: %s", conn.String())
	}
	if !strings.Contains(conn.String(), "pk_...XYZ9") {
		t.Fatalf("expected masked hint in Connection.String(), got %s", conn.String())
	}
	connJSON, err := json.Marshal(conn)
	if err != nil {
		t.Fatalf("json.Marshal(conn): %v", err)
	}
	if strings.Contains(string(connJSON), rawSecret) {
		t.Fatalf("Connection JSON disclosed raw APIToken: %s", string(connJSON))
	}

	creds := tracker.Credentials{
		APIToken: rawSecret,
		BaseURL:  "https://api.clickup.com/api/v2",
	}
	if strings.Contains(creds.String(), rawSecret) || strings.Contains(fmt.Sprintf("%+v", creds), rawSecret) {
		t.Fatalf("Credentials formatting disclosed raw APIToken: %s", creds.String())
	}
	credsJSON, err := json.Marshal(creds)
	if err != nil {
		t.Fatalf("json.Marshal(creds): %v", err)
	}
	if strings.Contains(string(credsJSON), rawSecret) {
		t.Fatalf("Credentials JSON disclosed raw APIToken: %s", string(credsJSON))
	}

	// FLOWSK-Q6: empty sync direction defaults to two_way_status.
	dir, err := tracker.ParseSyncDirection("")
	if err != nil || dir != tracker.SyncDirectionTwoWayStatus {
		t.Fatalf("ParseSyncDirection(\"\") = (%q, %v), want (%q, nil)", dir, err, tracker.SyncDirectionTwoWayStatus)
	}
	if d, err := tracker.ParseSyncDirection("pull_only"); err != nil || d != tracker.SyncDirectionPullOnly {
		t.Fatalf("ParseSyncDirection(pull_only) = (%q, %v)", d, err)
	}
	if d, err := tracker.ParseSyncDirection("two_way_status"); err != nil || d != tracker.SyncDirectionTwoWayStatus {
		t.Fatalf("ParseSyncDirection(two_way_status) = (%q, %v)", d, err)
	}
	if _, err := tracker.ParseSyncDirection("bidirectional"); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for invalid sync direction, got %v", err)
	}
}

func TestStatusMap_DeterministicPullAndPushResolution(t *testing.T) {
	t.Parallel()

	statuses := []tracker.ExternalStatusOption{
		{Name: "to do", Type: "open"},
		{Name: "in progress", Type: "custom"},
		{Name: "in review", Type: "custom"},
		{Name: "complete", Type: "closed"},
	}

	// Deterministic sorted case-insensitive fallback on PullMap / PushMap when keys collide in case.
	mapping := tracker.StatusMapping{
		PullMap: map[string]string{
			"qa":        "in_review",
			"QA":        "blocked",
			"in review": "in_review",
		},
		PushMap: map[string]string{
			"BACKLOG": "to do",
			"backlog": "to do",
		},
	}
	firstPull := tracker.ResolvePullStatus(mapping, "Qa", "custom")
	for i := 0; i < 20; i++ {
		if got := tracker.ResolvePullStatus(mapping, "Qa", "custom"); got != firstPull {
			t.Fatalf("non-deterministic ResolvePullStatus: %s vs %s", firstPull, got)
		}
	}
	if firstPull != task.StatusBlocked {
		t.Fatalf("expected sorted key 'QA' -> blocked before 'qa', got %s", firstPull)
	}

	// Smart category defaults when label is unmapped and unrecognized.
	if got := tracker.ResolvePullStatus(tracker.StatusMapping{}, "triage", "open"); got != task.StatusReady {
		t.Fatalf("open -> expected ready, got %s", got)
	}
	if got := tracker.ResolvePullStatus(tracker.StatusMapping{}, "qa gate", "custom"); got != task.StatusInProgress {
		t.Fatalf("custom -> expected in_progress, got %s", got)
	}
	if got := tracker.ResolvePullStatus(tracker.StatusMapping{}, "shipped", "closed"); got != task.StatusDone {
		t.Fatalf("closed -> expected done, got %s", got)
	}
	if got := tracker.ResolvePullStatus(tracker.StatusMapping{}, "finished", "done"); got != task.StatusDone {
		t.Fatalf("done -> expected done, got %s", got)
	}

	// Push resolution: explicit, inverse PullMap, heuristic, and unmapped -> "".
	if got := tracker.ResolvePushStatus(mapping, statuses, task.StatusBacklog); got != "to do" {
		t.Fatalf("expected PushMap backlog -> 'to do', got %q", got)
	}
	if got := tracker.ResolvePushStatus(tracker.StatusMapping{}, statuses, task.StatusInReview); got != "in review" {
		t.Fatalf("expected heuristic in_review -> 'in review', got %q", got)
	}
	if got := tracker.ResolvePushStatus(tracker.StatusMapping{}, statuses, task.StatusDone); got != "complete" {
		t.Fatalf("expected heuristic done -> 'complete', got %q", got)
	}
	if got := tracker.ResolvePushStatus(tracker.StatusMapping{}, statuses, task.StatusCancelled); got != "" {
		t.Fatalf("expected unmapped cancelled -> \"\", got %q", got)
	}
}

func TestBindingLocks_ConcurrencyAndContextCancellation(t *testing.T) {
	t.Parallel()

	locks := tracker.NewBindingLocks()
	id := uuid.New()

	unlock, err := locks.Lock(context.Background(), id)
	if err != nil {
		t.Fatalf("Lock: %v", err)
	}

	// TryLock must immediately fail while held.
	if _, ok := locks.TryLock(id); ok {
		t.Fatal("expected TryLock to return false while lock is held")
	}

	// Lock with canceled context must fail promptly without blocking or corrupting lock state.
	cCtx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if _, err := locks.Lock(cCtx, id); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("expected DeadlineExceeded waiting on held lock, got %v", err)
	}

	// Delete while held must not allow concurrent holder entry or race.
	locks.Delete(id)
	if _, ok := locks.TryLock(id); ok {
		t.Fatal("expected TryLock to still fail after Delete while original holder is active")
	}

	// Double unlock is idempotent.
	unlock()
	unlock()

	// After release, TryLock succeeds cleanly.
	unlock2, ok := locks.TryLock(id)
	if !ok {
		t.Fatal("expected TryLock to succeed after unlock")
	}
	unlock2()
	locks.Delete(id)
}

func TestTrackerService_ValidationCrossWorkspaceAndDeletion(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// 1. Validation rejections on UpsertConnection.
	if _, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID:   h.wsID,
		Provider:      tracker.ProviderClickUp,
		APIToken:      clickuptest.DefaultToken,
		ClearAPIToken: true,
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation when APIToken and ClearAPIToken both set, got %v", err)
	}
	for _, badInterval := range []int32{-5, 1, 59} {
		if _, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
			WorkspaceID:         h.wsID,
			Provider:            tracker.ProviderClickUp,
			PollIntervalSeconds: badInterval,
		}); !errors.Is(err, errs.ErrValidation) {
			t.Fatalf("expected ErrValidation for PollIntervalSeconds=%d, got %v", badInterval, err)
		}
	}

	// 2. DisplayName preserved on update when empty; defaults to ClickUp on create.
	createdConn, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		DisplayName: "Eng ClickUp",
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  h.cuServer.BaseURL(),
		Enabled:     true,
	})
	if err != nil || createdConn.DisplayName != "Eng ClickUp" {
		t.Fatalf("UpsertConnection create: %+v, err=%v", createdConn, err)
	}
	updatedConn, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID:         h.wsID,
		Provider:            tracker.ProviderClickUp,
		DisplayName:         "   ",
		APIBaseURL:          h.cuServer.BaseURL(),
		Enabled:             true,
		PollIntervalSeconds: 60,
	})
	if err != nil || updatedConn.DisplayName != "Eng ClickUp" {
		t.Fatalf("expected preserved DisplayName 'Eng ClickUp', got %+v (err=%v)", updatedConn, err)
	}

	// 3. UpsertProjectBinding validation & cursor reset rules.
	proj2, err := h.projSvc.CreateProject(h.ctx, project.CreateProjectInput{
		WorkspaceID: h.wsID,
		Name:        "Secondary Project",
		Slug:        "secondary-proj",
		KeyPrefix:   "SEC",
	})
	if err != nil {
		t.Fatalf("CreateProject(proj2): %v", err)
	}

	b, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:      h.wsID,
		ProjectID:        h.projID,
		Provider:         tracker.ProviderClickUp,
		ExternalListID:   "list-core",
		OnlyAssignedToMe: true,
		IncludeClosed:    false,
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}
	if b.SyncDirection != tracker.SyncDirectionTwoWayStatus {
		t.Fatalf("expected empty SyncDirection to default to two_way_status, got %q", b.SyncDirection)
	}

	// Mismatched BindingID project_id -> ErrValidation.
	if _, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		BindingID:      &b.ID,
		ProjectID:      proj2.ID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		Enabled:        true,
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for BindingID/ProjectID mismatch, got %v", err)
	}

	// Sync once so LastCursorMS becomes > 0.
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &b.ID,
	}); err != nil {
		t.Fatalf("TriggerSync: %v", err)
	}
	afterSync, err := h.adapter.TrackerRepository().GetBindingByID(h.ctx, h.wsID, b.ID)
	if err != nil || afterSync.LastCursorMS == 0 {
		t.Fatalf("expected LastCursorMS > 0 after sync, got %d (err=%v)", afterSync.LastCursorMS, err)
	}

	// OnlyAssignedToMe true -> false resets LastCursorMS to 0.
	reset1, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:      h.wsID,
		BindingID:        &b.ID,
		ProjectID:        h.projID,
		Provider:         tracker.ProviderClickUp,
		ExternalListID:   "list-core",
		OnlyAssignedToMe: false,
		IncludeClosed:    false,
		Enabled:          true,
	})
	if err != nil || reset1.LastCursorMS != 0 {
		t.Fatalf("expected LastCursorMS reset to 0 on OnlyAssignedToMe true->false, got %d (err=%v)", reset1.LastCursorMS, err)
	}

	// Re-sync so LastCursorMS > 0, then verify IncludeClosed false -> true resets LastCursorMS.
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &b.ID,
	}); err != nil {
		t.Fatalf("TriggerSync 2: %v", err)
	}
	reset2, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:      h.wsID,
		BindingID:        &b.ID,
		ProjectID:        h.projID,
		Provider:         tracker.ProviderClickUp,
		ExternalListID:   "list-core",
		OnlyAssignedToMe: false,
		IncludeClosed:    true,
		Enabled:          true,
	})
	if err != nil || reset2.LastCursorMS != 0 {
		t.Fatalf("expected LastCursorMS reset to 0 on IncludeClosed false->true, got %d (err=%v)", reset2.LastCursorMS, err)
	}

	// Re-sync so LastCursorMS > 0, then verify ExternalListID change resets LastCursorMS.
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &b.ID,
	}); err != nil {
		t.Fatalf("TriggerSync 3: %v", err)
	}
	reset3, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:      h.wsID,
		BindingID:        &b.ID,
		ProjectID:        h.projID,
		Provider:         tracker.ProviderClickUp,
		ExternalListID:   "list-triage",
		OnlyAssignedToMe: false,
		IncludeClosed:    true,
		Enabled:          true,
	})
	if err != nil || reset3.LastCursorMS != 0 {
		t.Fatalf("expected LastCursorMS reset to 0 on ExternalListID change, got %d (err=%v)", reset3.LastCursorMS, err)
	}

	// 4. TriggerSync validation checks.
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderKind("jira"),
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for invalid provider on TriggerSync, got %v", err)
	}
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &b.ID,
		ProjectID:   &proj2.ID,
	}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for BindingID/ProjectID mismatch on TriggerSync, got %v", err)
	}

	// 5. Cross-workspace denial across all TrackerService operations.
	otherWS := uuid.New()
	if _, err := h.trackerSvc.GetConnection(h.ctx, otherWS, tracker.ProviderClickUp); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("GetConnection cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.ListConnections(h.ctx, otherWS); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("ListConnections cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{WorkspaceID: otherWS, Provider: tracker.ProviderClickUp}); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("UpsertConnection cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.DeleteConnection(h.ctx, otherWS, tracker.ProviderClickUp); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("DeleteConnection cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.TestConnection(h.ctx, tracker.TestConnectionInput{WorkspaceID: otherWS, Provider: tracker.ProviderClickUp}); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("TestConnection cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.DiscoverHierarchy(h.ctx, tracker.DiscoverHierarchyInput{WorkspaceID: otherWS, Provider: tracker.ProviderClickUp}); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("DiscoverHierarchy cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.ListProjectBindings(h.ctx, otherWS, nil); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("ListProjectBindings cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{WorkspaceID: otherWS, ProjectID: h.projID, Provider: tracker.ProviderClickUp, ExternalListID: "list-core"}); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("UpsertProjectBinding cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.DeleteProjectBinding(h.ctx, otherWS, b.ID); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("DeleteProjectBinding cross-ws err=%v", err)
	}
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{WorkspaceID: otherWS, BindingID: &b.ID}); !errors.Is(err, errs.ErrPermissionDenied) {
		t.Fatalf("TriggerSync cross-ws err=%v", err)
	}

	// 6. DeleteProjectBinding & DeleteConnection cleanup.
	if ok, err := h.trackerSvc.DeleteProjectBinding(h.ctx, h.wsID, b.ID); err != nil || !ok {
		t.Fatalf("DeleteProjectBinding: ok=%v err=%v", ok, err)
	}
	// Recreate a binding so DeleteConnection exercises cascading binding deletion + lock cleanup.
	b2, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("recreate binding: %v", err)
	}
	if ok, err := h.trackerSvc.DeleteConnection(h.ctx, h.wsID, tracker.ProviderClickUp); err != nil || !ok {
		t.Fatalf("DeleteConnection: ok=%v err=%v", ok, err)
	}
	if _, err := h.adapter.TrackerRepository().GetBindingByID(h.ctx, h.wsID, b2.ID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected cascaded soft-delete on binding %s, got err=%v", b2.ID, err)
	}
}

func TestTrackerService_DryRunPushDriftBlockerAndNoDoubleCount(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	_, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  h.cuServer.BaseURL(),
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	binding, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:  true,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}
	// Seed 869abc3 before initial sync so all 3 tasks are imported cleanly.
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:         "869abc3",
		ListID:     "list-core",
		Name:       "Pull-only update candidate",
		Status:     "to do",
		StatusType: "open",
		CreatedAt:  time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC),
		UpdatedAt:  time.Date(2026, 12, 16, 10, 1, 0, 0, time.UTC),
	})
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	}); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	uiReadCtx := authctx.WithSuppressTaskSignal(h.ctx)
	t1, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc1")
	t2, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc2")

	// Make t1 block t2, then move t1 locally to InReview (not Done, so t2 remains blocked while t1 is ready to push).
	if _, err := h.taskSvc.AddRelation(h.ctx, task.AddRelationInput{
		WorkspaceID:  h.wsID,
		SourceTaskID: t1.ID,
		TargetTaskID: t2.ID,
		Type:         task.RelationBlocks,
	}); err != nil {
		t.Fatalf("AddRelation: %v", err)
	}
	time.Sleep(2 * time.Millisecond)
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       t1.ID,
		TargetStatus: task.StatusInReview,
	}); err != nil {
		t.Fatalf("TransitionTask t1 -> InReview: %v", err)
	}

	// Upstream edits t2 description (drift) and status -> complete (blocked in Flowsk!), and moves t3 -> "in review" (pull update).
	cu2, _ := h.cuServer.GetTask("869abc2")
	cu2.MarkdownDescription = "Changed upstream description for blocked task."
	cu2.Status = "complete"
	cu2.StatusType = "closed"
	cu2.UpdatedAt = time.Now().UTC().Add(2 * time.Second).Truncate(time.Millisecond)
	h.cuServer.UpsertTask(cu2)

	cu3, _ := h.cuServer.GetTask("869abc3")
	cu3.Status = "in review"
	cu3.StatusType = "custom"
	cu3.UpdatedAt = time.Now().UTC().Add(3 * time.Second).Truncate(time.Millisecond)
	h.cuServer.UpsertTask(cu3)

	putsBefore := len(h.cuServer.PutCalls())
	dryRes, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
		DryRun:      true,
	})
	if err != nil {
		t.Fatalf("DryRun: %v", err)
	}
	// Expect: t1 pushed (1), t2 drifted (1) + blocked transition skipped (1), t3 pull-updated (1) and NOT double-counted in Pushed!
	if dryRes.Summary.Pushed != 1 || dryRes.Summary.Drifted != 1 || dryRes.Summary.Skipped != 1 || dryRes.Summary.Updated != 1 {
		t.Fatalf("unexpected DryRun counts (want Pushed=1 Drifted=1 Skipped=1 Updated=1): %+v", dryRes.Summary)
	}
	if len(h.cuServer.PutCalls()) != putsBefore {
		t.Fatalf("DryRun issued unexpected ClickUp PUT calls: %+v", h.cuServer.PutCalls())
	}
	gotT3, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc3")
	if gotT3.Status != task.StatusReady {
		t.Fatalf("DryRun mutated DB status for t3: got %s", gotT3.Status)
	}
}

func TestTrackerService_ConflictH2StatusTypeAndDescriptionEditPreservesFlowskStatus(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// Proxy /list/list-core to include custom "triage" (type="open") status so H-2 is directly exercised.
	targetURL, err := url.Parse(strings.TrimSuffix(h.cuServer.BaseURL(), "/api/v2"))
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	rp := httputil.NewSingleHostReverseProxy(targetURL)
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v2/list/list-core" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "list-core",
				"name": "Flowsk Integration Backlog",
				"statuses": []map[string]any{
					{"status": "triage", "type": "open", "orderindex": 0},
					{"status": "to do", "type": "open", "orderindex": 1},
					{"status": "in progress", "type": "custom", "orderindex": 2},
					{"status": "in review", "type": "custom", "orderindex": 3},
					{"status": "complete", "type": "closed", "orderindex": 4},
				},
			})
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(proxySrv.Close)

	baseTime := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:                  "869h2",
		ListID:              "list-core",
		Name:                "H2 triage status task",
		MarkdownDescription: "Initial body",
		Status:              "triage",
		StatusType:          "open",
		CreatedAt:           baseTime,
		UpdatedAt:           baseTime,
	})

	if _, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  proxySrv.URL + "/api/v2",
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	binding, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:  true,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	}); err != nil {
		t.Fatalf("Sync #1: %v", err)
	}

	uiReadCtx := authctx.WithSuppressTaskSignal(h.ctx)
	h2Task, err := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869h2")
	if err != nil || h2Task.Status != task.StatusReady || h2Task.ExternalStatus != "triage" {
		t.Fatalf("expected StatusReady / 'triage', got %+v (err=%v)", h2Task, err)
	}

	// H-2: ClickUp moves "triage" ("open") -> "complete" ("closed").
	// Old code passed cuTask.StatusType ("closed") for existing.ExternalStatus ("triage"), misclassifying Flowsk StatusReady as local divergence!
	cuH2, _ := h.cuServer.GetTask("869h2")
	cuH2.Status = "complete"
	cuH2.StatusType = "closed"
	cuH2.UpdatedAt = time.Now().UTC().Add(2 * time.Second).Truncate(time.Millisecond)
	h.cuServer.UpsertTask(cuH2)

	resH2, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #2 (H2): %v", err)
	}
	h2After, _ := h.taskSvc.GetTask(uiReadCtx, h.wsID, h2Task.ID)
	if h2After.Status != task.StatusDone {
		t.Fatalf("H-2 failed: expected StatusDone pulled from ClickUp, got %s (summary=%+v)", h2After.Status, resH2.Summary)
	}

	// M: Unchanged upstream status + newer upstream description edit MUST NEVER revert Flowsk local status!
	// Part A: two_way_status mode.
	t1, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc1")
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       t1.ID,
		TargetStatus: task.StatusInProgress,
	}); err != nil {
		t.Fatalf("TransitionTask t1 -> InProgress: %v", err)
	}
	cu1, _ := h.cuServer.GetTask("869abc1")
	cu1.MarkdownDescription = "Upstream edited ONLY description; status stays 'to do'."
	cu1.UpdatedAt = time.Now().UTC().Add(5 * time.Second).Truncate(time.Millisecond)
	h.cuServer.UpsertTask(cu1)

	resM1, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #3 (M two_way_status): %v", err)
	}
	t1After, _ := h.taskSvc.GetTask(uiReadCtx, h.wsID, t1.ID)
	if t1After.Status != task.StatusInProgress || resM1.Summary.Pushed != 1 || resM1.Summary.Drifted != 1 {
		t.Fatalf("M (two_way_status) failed: status=%s summary=%+v", t1After.Status, resM1.Summary)
	}

	// Part B: pull_only mode.
	if _, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		BindingID:      &binding.ID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionPullOnly,
		IncludeClosed:  true,
		Enabled:        true,
	}); err != nil {
		t.Fatalf("switch to pull_only: %v", err)
	}
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       t1.ID,
		TargetStatus: task.StatusInReview,
	}); err != nil {
		t.Fatalf("TransitionTask t1 -> InReview: %v", err)
	}
	cu1, _ = h.cuServer.GetTask("869abc1")
	cu1.MarkdownDescription = "Another upstream description edit with status still 'in progress'."
	cu1.UpdatedAt = time.Now().UTC().Add(8 * time.Second).Truncate(time.Millisecond)
	h.cuServer.UpsertTask(cu1)
	putsBefore := len(h.cuServer.PutCalls())

	resM2, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #4 (M pull_only): %v", err)
	}
	t1AfterPullOnly, _ := h.taskSvc.GetTask(uiReadCtx, h.wsID, t1.ID)
	if t1AfterPullOnly.Status != task.StatusInReview || len(h.cuServer.PutCalls()) != putsBefore || resM2.Summary.Drifted != 1 {
		t.Fatalf("M (pull_only) failed: reverted or pushed! status=%s puts=%d summary=%+v",
			t1AfterPullOnly.Status, len(h.cuServer.PutCalls())-putsBefore, resM2.Summary)
	}
}

func TestTrackerService_PushRecencyNonBijectiveUnmappedSkipAndDBClock(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// Proxy list-core with ONLY 3 statuses ("to do", "in progress", "complete") so StatusInReview is unmapped when PushMap is empty,
	// and also test N:1 PullMap ("qa" -> "in_review", "in review" -> "in_review") in a second binding or phase.
	targetURL, err := url.Parse(strings.TrimSuffix(h.cuServer.BaseURL(), "/api/v2"))
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	rp := httputil.NewSingleHostReverseProxy(targetURL)
	var listModeMu sync.Mutex
	threeStatusOnly := false
	proxySrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		listModeMu.Lock()
		limitThree := threeStatusOnly
		listModeMu.Unlock()
		if limitThree && r.Method == http.MethodGet && r.URL.Path == "/api/v2/list/list-core" {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"id":   "list-core",
				"name": "Flowsk Integration Backlog",
				"statuses": []map[string]any{
					{"status": "to do", "type": "open", "orderindex": 0},
					{"status": "in progress", "type": "custom", "orderindex": 1},
					{"status": "complete", "type": "closed", "orderindex": 2},
				},
			})
			return
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(proxySrv.Close)

	baseTime := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:         "869qa",
		ListID:     "list-core",
		Name:       "N:1 mapped QA task",
		Status:     "qa",
		StatusType: "custom",
		CreatedAt:  baseTime,
		UpdatedAt:  baseTime,
	})

	if _, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  proxySrv.URL + "/api/v2",
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	binding, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:  true,
		StatusMapping: tracker.StatusMapping{
			PullMap: map[string]string{
				"qa":        "in_review",
				"in review": "in_review",
			},
			PushMap: map[string]string{
				"in_review": "in review",
			},
		},
		Enabled: true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	}); err != nil {
		t.Fatalf("initial sync: %v", err)
	}

	// H-4: Verify DB-clock LastSyncedAt >= UpdatedAt and subsequent idle sync does NOT push.
	uiReadCtx := authctx.WithSuppressTaskSignal(h.ctx)
	qaTask, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869qa")
	if qaTask.Status != task.StatusInReview || qaTask.LastSyncedAt == nil || qaTask.UpdatedAt.After(*qaTask.LastSyncedAt) {
		t.Fatalf("expected StatusInReview and LastSyncedAt >= UpdatedAt, got %+v", qaTask)
	}

	// H-3 (N:1 mapping): Edit Flowsk description (bumping UpdatedAt > LastSyncedAt) WITHOUT changing status -> MUST NOT push "in review" over "qa"!
	time.Sleep(2 * time.Millisecond)
	newDesc := "Agent updated description only on N:1 mapped task."
	if _, err := h.taskSvc.UpdateTask(h.ctx, task.UpdateTaskInput{
		WorkspaceID: h.wsID,
		TaskID:      qaTask.ID,
		Description: &newDesc,
	}); err != nil {
		t.Fatalf("UpdateTask description: %v", err)
	}
	resN1, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync N:1 description edit: %v", err)
	}
	if resN1.Summary.Pushed != 0 || len(h.cuServer.PutCalls()) != 0 {
		t.Fatalf("expected zero spurious PUT calls for N:1 mapped description edit, got pushed=%d puts=%+v", resN1.Summary.Pushed, h.cuServer.PutCalls())
	}

	// H-3 (Recency): If upstreamUpdatedAt is in the future relative to local task's UpdatedAt, stale local edit must not push.
	t1, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc1")
	futureExt := time.Now().UTC().Add(1 * time.Hour)
	if _, err := h.taskSvc.UpdateTask(h.ctx, task.UpdateTaskInput{
		WorkspaceID:       h.wsID,
		TaskID:            t1.ID,
		ExternalUpdatedAt: &futureExt,
	}); err != nil {
		t.Fatalf("set future ExternalUpdatedAt: %v", err)
	}
	// Transition t1 -> Done (UpdatedAt is now, which is < futureExt!).
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       t1.ID,
		TargetStatus: task.StatusDone,
	}); err != nil {
		t.Fatalf("TransitionTask t1 -> Done: %v", err)
	}
	resStale, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync stale local: %v", err)
	}
	if resStale.Summary.Pushed != 0 || len(h.cuServer.PutCalls()) != 0 {
		t.Fatalf("expected stale local task (UpdatedAt < upstreamUpdatedAt) not to push, got pushed=%d puts=%+v",
			resStale.Summary.Pushed, h.cuServer.PutCalls())
	}

	// M (Unmapped push skipped): Remove StatusMapping and restrict list statuses to 3 items (no "in review").
	listModeMu.Lock()
	threeStatusOnly = true
	listModeMu.Unlock()
	if _, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		BindingID:      &binding.ID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:  true,
		StatusMapping:  tracker.StatusMapping{},
		Enabled:        true,
	}); err != nil {
		t.Fatalf("clear StatusMapping: %v", err)
	}
	t2, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc2")
	time.Sleep(2 * time.Millisecond)
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       t2.ID,
		TargetStatus: task.StatusInReview,
	}); err != nil {
		t.Fatalf("TransitionTask t2 -> InReview: %v", err)
	}
	resUnmapped, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync unmapped status: %v", err)
	}
	if resUnmapped.Summary.Skipped < 1 || resUnmapped.Summary.Errors != 0 {
		t.Fatalf("expected Skipped>=1 and Errors=0 for unmapped push status, got %+v", resUnmapped.Summary)
	}
	foundUnmappedSkip := false
	for _, it := range resUnmapped.Summary.Items {
		if it.ExternalID == "CU-869abc2" && it.Action == "skipped" && strings.Contains(it.Reason, "no upstream status mapping") {
			foundUnmappedSkip = true
		}
	}
	if !foundUnmappedSkip {
		t.Fatalf("expected skipped outcome with unmapped reason for CU-869abc2, got %+v", resUnmapped.Summary.Items)
	}
}

type faultTaskService struct {
	task.Service
	mu              sync.Mutex
	failCreateExtID string
	createErr       error
}

func (f *faultTaskService) CreateTask(ctx context.Context, in task.CreateTaskInput) (task.Task, error) {
	f.mu.Lock()
	target := f.failCreateExtID
	err := f.createErr
	f.mu.Unlock()
	if target != "" && in.ExternalID == target && err != nil {
		return task.Task{}, err
	}
	return f.Service.CreateTask(ctx, in)
}

func TestTrackerService_CursorHoldOnPullErrorAndNoPushAdvance(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	faultSvc := &faultTaskService{
		Service:         h.taskSvc,
		failCreateExtID: "CU-869abc1",
		createErr:       errors.New("simulated transient sqlite failure"),
	}
	cuClient := clickup.NewClient(clickup.Config{
		Sleep: func(_ context.Context, _ time.Duration) error { return nil },
	})
	trkSvc := tracker.NewService(
		h.adapter.TrackerRepository(),
		faultSvc,
		h.projSvc,
		h.adapter.TxManager(),
		tracker.NewRegistry(cuClient),
	)

	if _, err := trkSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  h.cuServer.BaseURL(),
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	binding, err := trkSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:  true,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	// Sync #1: CU-869abc1 fails while CU-869abc2 (newer UpdatedAt) succeeds.
	// H-5: LastCursorMS MUST remain 0 and LastSyncStatus MUST be SyncStatusError!
	res1, err := trkSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #1: %v", err)
	}
	if res1.Summary.Errors != 1 || res1.Summary.Created != 1 {
		t.Fatalf("expected Errors=1 Created=1, got %+v", res1.Summary)
	}
	bAfterErr, err := h.adapter.TrackerRepository().GetBindingByID(h.ctx, h.wsID, binding.ID)
	if err != nil {
		t.Fatalf("GetBindingByID: %v", err)
	}
	if bAfterErr.LastSyncStatus != tracker.SyncStatusError || bAfterErr.LastCursorMS != 0 {
		t.Fatalf("expected LastSyncStatus=error and LastCursorMS=0 on pull error, got status=%s cursor=%d",
			bAfterErr.LastSyncStatus, bAfterErr.LastCursorMS)
	}

	// Clear transient error and retry: CU-869abc1 MUST now be imported and status flips back to ok!
	faultSvc.mu.Lock()
	faultSvc.failCreateExtID = ""
	faultSvc.mu.Unlock()

	res2, err := trkSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("Sync #2 recovery: %v", err)
	}
	if res2.Summary.Errors != 0 || res2.Summary.Created != 1 {
		t.Fatalf("expected recovery Created=1 Errors=0, got %+v", res2.Summary)
	}
	bAfterOK, _ := h.adapter.TrackerRepository().GetBindingByID(h.ctx, h.wsID, binding.ID)
	if bAfterOK.LastSyncStatus != tracker.SyncStatusOK || bAfterOK.LastCursorMS == 0 {
		t.Fatalf("expected LastSyncStatus=ok and LastCursorMS > 0, got status=%s cursor=%d",
			bAfterOK.LastSyncStatus, bAfterOK.LastCursorMS)
	}

	// H-5: Pushing a Flowsk status transition MUST NOT advance LastCursorMS to local pushAt!
	cursorBeforePush := bAfterOK.LastCursorMS
	uiReadCtx := authctx.WithSuppressTaskSignal(h.ctx)
	t1, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc1")
	time.Sleep(2 * time.Millisecond)
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       t1.ID,
		TargetStatus: task.StatusDone,
	}); err != nil {
		t.Fatalf("TransitionTask t1 -> Done: %v", err)
	}
	resPush, err := trkSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil || resPush.Summary.Pushed != 1 {
		t.Fatalf("expected Pushed=1, got %+v (err=%v)", resPush.Summary, err)
	}
	bAfterPush, _ := h.adapter.TrackerRepository().GetBindingByID(h.ctx, h.wsID, binding.ID)
	if bAfterPush.LastCursorMS != cursorBeforePush {
		t.Fatalf("Push Phase polluted LastCursorMS! before=%d after=%d", cursorBeforePush, bAfterPush.LastCursorMS)
	}
}

func TestTrackerService_MultiListProjectIsolation(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	baseTime := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:         "999tri1",
		ListID:     "list-triage",
		Name:       "Triage list task",
		Status:     "to do",
		StatusType: "open",
		CreatedAt:  baseTime,
		UpdatedAt:  baseTime.Add(2 * time.Minute),
	})

	if _, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  h.cuServer.BaseURL(),
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	bCore, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:  false, // exercises lazy full ListTasks isolation path after initial sync!
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding list-core: %v", err)
	}
	bTriage, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-triage",
		SyncDirection:  tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:  true,
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding list-triage: %v", err)
	}

	// Sync both bindings initially.
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &bCore.ID,
	}); err != nil {
		t.Fatalf("sync core: %v", err)
	}
	if _, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &bTriage.ID,
	}); err != nil {
		t.Fatalf("sync triage: %v", err)
	}

	uiReadCtx := authctx.WithSuppressTaskSignal(h.ctx)
	coreTask, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-869abc1")
	triageTask, _ := h.taskSvc.GetTaskByExternalID(uiReadCtx, h.wsID, h.projID, "CU-999tri1")

	// Transition BOTH tasks locally; trigger sync ONLY on bCore -> MUST push ONLY 869abc1, NOT 999tri1!
	time.Sleep(2 * time.Millisecond)
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       coreTask.ID,
		TargetStatus: task.StatusInReview,
	}); err != nil {
		t.Fatalf("transition coreTask: %v", err)
	}
	if _, err := h.taskSvc.TransitionTask(h.ctx, task.TransitionTaskInput{
		WorkspaceID:  h.wsID,
		TaskID:       triageTask.ID,
		TargetStatus: task.StatusDone,
	}); err != nil {
		t.Fatalf("transition triageTask: %v", err)
	}

	resCore, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &bCore.ID,
	})
	if err != nil {
		t.Fatalf("sync bCore isolated: %v", err)
	}
	if resCore.Summary.Pushed != 1 || resCore.Summary.Errors != 0 {
		t.Fatalf("expected bCore to push ONLY 1 task, got %+v", resCore.Summary)
	}
	puts := h.cuServer.PutCalls()
	if len(puts) != 1 || puts[0].TaskID != "869abc1" {
		t.Fatalf("expected PUT solely for 869abc1 (never 999tri1), got %+v", puts)
	}
}

func TestTrackerService_LiveConcurrentSingleFlightAndWithTryLockOnly(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// Gate ClickUp GET /list/list-core so the first sync stays in-flight deterministically.
	targetURL, err := url.Parse(strings.TrimSuffix(h.cuServer.BaseURL(), "/api/v2"))
	if err != nil {
		t.Fatalf("url.Parse: %v", err)
	}
	rp := httputil.NewSingleHostReverseProxy(targetURL)
	entered := make(chan struct{})
	release := make(chan struct{})
	var enteredOnce sync.Once
	gateSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/api/v2/list/list-core" {
			enteredOnce.Do(func() { close(entered) })
			<-release
		}
		rp.ServeHTTP(w, r)
	}))
	t.Cleanup(gateSrv.Close)

	sharedLocks := tracker.NewBindingLocks()
	cuClient := clickup.NewClient(clickup.Config{
		Sleep: func(_ context.Context, _ time.Duration) error { return nil },
	})
	reg := tracker.NewRegistry(cuClient)
	svcWait := tracker.NewService(h.adapter.TrackerRepository(), h.taskSvc, h.projSvc, h.adapter.TxManager(), reg).
		WithBindingLocks(sharedLocks)
	svcTry := tracker.NewService(h.adapter.TrackerRepository(), h.taskSvc, h.projSvc, h.adapter.TxManager(), reg).
		WithBindingLocks(sharedLocks).
		WithTryLockOnly()

	if _, err := svcWait.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  gateSrv.URL + "/api/v2",
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	binding, err := svcWait.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	firstDone := make(chan error, 1)
	go func() {
		_, sErr := svcWait.TriggerSync(h.ctx, tracker.TriggerSyncInput{
			WorkspaceID: h.wsID,
			BindingID:   &binding.ID,
		})
		firstDone <- sErr
	}()

	<-entered

	// WithTryLockOnly must immediately reject with ErrConflict while first sync holds the binding lock.
	if _, err := svcTry.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	}); !errors.Is(err, errs.ErrConflict) {
		close(release)
		t.Fatalf("expected ErrConflict from WithTryLockOnly during active sync, got %v", err)
	}

	// Default Lock caller waiting with a bounded timeout returns DeadlineExceeded instead of blocking forever.
	shortCtx, cancel := context.WithTimeout(h.ctx, 25*time.Millisecond)
	defer cancel()
	if _, err := svcWait.TriggerSync(shortCtx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	}); !errors.Is(err, context.DeadlineExceeded) {
		close(release)
		t.Fatalf("expected DeadlineExceeded waiting on active binding lock, got %v", err)
	}

	// Release first sync and verify WithTryLockOnly succeeds once lock is free.
	close(release)
	if err := <-firstDone; err != nil {
		t.Fatalf("first sync failed: %v", err)
	}
	if res, err := svcTry.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
		DryRun:      true,
	}); err != nil || !res.Summary.DryRun {
		t.Fatalf("expected WithTryLockOnly to succeed once lock released, got %+v (err=%v)", res, err)
	}
}

func TestMultiConnectionAndNeutralQuestionComments(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// Add a second project and a second ClickUp mock server with a distinct token.
	proj2, err := h.projSvc.CreateProject(h.ctx, project.CreateProjectInput{
		WorkspaceID: h.wsID,
		KeyPrefix:   "CL2",
		Slug:        "client-two",
		Name:        "Client Two",
	})
	if err != nil {
		t.Fatalf("CreateProject proj2: %v", err)
	}

	srv2 := clickuptest.NewServer()
	t.Cleanup(srv2.Close)
	token2 := "pk_222222_SECONDCLIENT99"
	srv2.SetToken(token2)

	qSvc := question.NewService(h.adapter.QuestionRepository(), h.adapter.TxManager())
	trkSvc := h.trackerSvc.(*tracker.ServiceImpl).WithQuestionService(qSvc)

	// Create two distinct ClickUp connections in the SAME workspace.
	conn1, err := trkSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		CreateNew:   true,
		Provider:    tracker.ProviderClickUp,
		DisplayName: "Client One ClickUp",
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  h.cuServer.BaseURL(),
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertConnection conn1: %v", err)
	}
	conn2, err := trkSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		CreateNew:   true,
		Provider:    tracker.ProviderClickUp,
		DisplayName: "Client Two ClickUp",
		APIToken:    token2,
		APIBaseURL:  srv2.BaseURL(),
		Enabled:     true,
	})
	if err != nil {
		t.Fatalf("UpsertConnection conn2: %v", err)
	}
	if conn1.ID == conn2.ID {
		t.Fatalf("expected two distinct connection IDs, both were %s", conn1.ID)
	}
	conns, err := trkSvc.ListConnections(h.ctx, h.wsID)
	if err != nil || len(conns) != 2 {
		t.Fatalf("expected 2 connections in workspace, got %+v (err=%v)", conns, err)
	}

	// Bind proj1 -> conn1 and proj2 -> conn2.
	b1, err := trkSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ConnectionID:   &conn1.ID,
		ProjectID:      h.projID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding b1: %v", err)
	}
	b2, err := trkSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:    h.wsID,
		ConnectionID:   &conn2.ID,
		ProjectID:      proj2.ID,
		Provider:       tracker.ProviderClickUp,
		ExternalListID: "list-core",
		Enabled:        true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding b2: %v", err)
	}
	if b1.ConnectionID != conn1.ID || b2.ConnectionID != conn2.ID {
		t.Fatalf("bindings wired wrong connections: b1=%s b2=%s", b1.ConnectionID, b2.ConnectionID)
	}

	// Create a ClickUp-linked task on proj2 and sync tasks via conn2.
	if _, err := trkSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		ProjectID:   &proj2.ID,
	}); err != nil {
		t.Fatalf("TriggerSync proj2 initial: %v", err)
	}
	linkedTask, err := h.taskSvc.GetTaskByExternalID(h.ctx, h.wsID, proj2.ID, "CU-869abc1")
	if err != nil {
		t.Fatalf("GetTaskByExternalID proj2: %v", err)
	}

	// Create a structured question linked to the ClickUp task on proj2.
	q, err := qSvc.CreateQuestion(h.ctx, question.CreateQuestionInput{
		WorkspaceID: h.wsID,
		ProjectID:   proj2.ID,
		TaskID:      &linkedTask.ID,
		Title:       "Which export format do you prefer?",
		Context:     "Needed for monthly accounting export.",
		AnswerMode:  question.AnswerModeSingleSelect,
		Options: []question.Option{
			{ID: "csv", Label: "CSV", Description: "Lightweight spreadsheet import", Recommended: true},
			{ID: "pdf", Label: "PDF/A", Description: "Archival printable document"},
		},
	})
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}

	// Publish to ClickUp: must route to conn2 (srv2) and emit ZERO Flowsk branding, markers, or internal key!
	pub, err := trkSvc.PublishQuestionComment(h.ctx, tracker.PublishQuestionCommentInput{
		WorkspaceID: h.wsID,
		QuestionID:  q.ID,
		NotifyAll:   false,
	})
	if err != nil {
		t.Fatalf("PublishQuestionComment: %v", err)
	}
	if len(h.cuServer.CommentCalls()) != 0 {
		t.Fatalf("expected conn1 mock server to receive 0 comments, got %d", len(h.cuServer.CommentCalls()))
	}
	calls2 := srv2.CommentCalls()
	if len(calls2) != 1 {
		t.Fatalf("expected conn2 mock server to receive 1 comment, got %d", len(calls2))
	}
	lowerBody := strings.ToLower(calls2[0].Text)
	for _, forbidden := range []string{"flowsk", "claude:", "flowsk:", strings.ToLower(q.Identifier)} {
		if strings.Contains(lowerBody, forbidden) {
			t.Fatalf("published comment leaked forbidden branding/marker %q in body:\n%s", forbidden, calls2[0].Text)
		}
	}
	if pub.Question.Status != question.StatusSubmitted || pub.ExternalCommentID == "" || pub.ExternalTaskID != "869abc1" {
		t.Fatalf("unexpected PublishQuestionComment result: %+v", pub)
	}

	// Duplicate publish must fail with ErrConflict.
	if _, err := trkSvc.PublishQuestionComment(h.ctx, tracker.PublishQuestionCommentInput{
		WorkspaceID: h.wsID,
		QuestionID:  q.ID,
	}); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("expected ErrConflict on duplicate publish, got %v", err)
	}

	// Add 1 self reply (user 101) and 1 client reply (user 202) on srv2, then trigger sync!
	t1 := time.Date(2026, 12, 21, 16, 0, 0, 0, time.UTC)
	srv2.AddCommentReply(pub.ExternalCommentID, clickuptest.MockCommentReply{
		ID:       "r-self",
		UserID:   "101",
		Username: "mock-member",
		Text:     "Following up on this!",
		Date:     t1,
	})
	srv2.AddCommentReply(pub.ExternalCommentID, clickuptest.MockCommentReply{
		ID:       "r-client",
		UserID:   "202",
		Username: "Client CFO",
		Text:     "Let's go with CSV.",
		Date:     t1.Add(2 * time.Minute),
	})

	syncRes, err := trkSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		ProjectID:   &proj2.ID,
	})
	if err != nil {
		t.Fatalf("TriggerSync proj2 reply pull: %v", err)
	}
	if syncRes.Summary.QuestionRepliesSynced != 2 {
		t.Fatalf("expected QuestionRepliesSynced=2, got %+v", syncRes.Summary)
	}

	reloaded, err := qSvc.GetQuestion(h.ctx, h.wsID, q.ID)
	if err != nil {
		t.Fatalf("GetQuestion after reply sync: %v", err)
	}
	if len(reloaded.ExternalReplies) != 2 {
		t.Fatalf("expected 2 synced replies, got %+v", reloaded.ExternalReplies)
	}
	if !reloaded.ExternalReplies[0].IsSelf || reloaded.ExternalReplies[1].IsSelf {
		t.Fatalf("unexpected IsSelf flags: %+v", reloaded.ExternalReplies)
	}
	if reloaded.ExternalReplies[1].Body != "Let's go with CSV." {
		t.Fatalf("unexpected client reply body: %+v", reloaded.ExternalReplies[1])
	}
}

func TestTrackerService_FolderBinding_AutoDiscoversSprintsAndAutoArchives(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// Configure a Guest shared Sprint Folder containing Product Backlog + Sprint 1.
	h.cuServer.SetGuestSharedHierarchy(true, false, []clickuptest.MockSharedFolder{
		{
			ID:              "folder-sprints",
			Name:            "MaaS Sprints",
			OmitInlineLists: true,
			Lists: []clickuptest.MockSharedList{
				{ID: "list-backlog", Name: "Product Backlog"},
				{ID: "list-sprint-1", Name: "Sprint 1"},
			},
		},
	}, nil, nil)

	t0 := time.Date(2026, 12, 1, 10, 0, 0, 0, time.UTC)
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:        "bl-1",
		ListID:    "list-backlog",
		Name:      "Backlog task to archive individually",
		Status:    "to do",
		CreatedAt: t0,
		UpdatedAt: t0,
	})
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:        "sp1-done",
		ListID:    "list-sprint-1",
		Name:      "Sprint 1 finished task",
		Status:    "to do",
		CreatedAt: t0,
		UpdatedAt: t0.Add(time.Minute),
	})
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:        "sp1-roll",
		ListID:    "list-sprint-1",
		Name:      "Sprint 1 rollover task",
		Status:    "in progress",
		CreatedAt: t0,
		UpdatedAt: t0.Add(2 * time.Minute),
	})
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:        "sp1-leased",
		ListID:    "list-sprint-1",
		Name:      "Sprint 1 leased task",
		Status:    "in progress",
		CreatedAt: t0,
		UpdatedAt: t0.Add(3 * time.Minute),
	})

	// Create a local Flowsk-only task (must NEVER be auto-archived).
	localOnly, err := h.taskSvc.CreateTask(h.ctx, task.CreateTaskInput{
		WorkspaceID: h.wsID,
		ProjectID:   h.projID,
		Title:       "Local Flowsk only task",
		Status:      task.StatusReady,
	})
	if err != nil {
		t.Fatalf("CreateTask local-only: %v", err)
	}

	if _, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID: h.wsID,
		Provider:    tracker.ProviderClickUp,
		DisplayName: "CU Sprints",
		APIToken:    clickuptest.DefaultToken,
		APIBaseURL:  h.cuServer.BaseURL(),
		Enabled:     true,
	}); err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}

	binding, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:        h.wsID,
		ProjectID:          h.projID,
		Provider:           tracker.ProviderClickUp,
		ScopeKind:          tracker.BindingScopeFolder,
		ExternalFolderID:   "folder-sprints",
		ExternalFolderName: "MaaS Sprints",
		SyncDirection:      tracker.SyncDirectionTwoWayStatus,
		IncludeClosed:      true,
		Enabled:            true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding folder: %v", err)
	}
	if binding.ScopeKind != tracker.BindingScopeFolder || !binding.AutoArchiveUpstream || binding.ExternalListID != "" {
		t.Fatalf("unexpected folder binding defaults: %+v", binding)
	}

	// Sync 1: imports tasks from Product Backlog + Sprint 1 automatically.
	res1, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("TriggerSync #1: %v", err)
	}
	if res1.Summary.Created != 4 || res1.Summary.Archived != 0 {
		t.Fatalf("unexpected Sync #1 summary: %+v", res1.Summary)
	}

	// Hold a ClaimLease by otherActor on sp1-leased.
	leasedTask, err := h.taskSvc.GetTaskByExternalID(h.ctx, h.wsID, h.projID, "CU-sp1-leased")
	if err != nil {
		t.Fatalf("GetTaskByExternalID CU-sp1-leased: %v", err)
	}
	otherCtx := authctx.WithIdentity(context.Background(), authctx.Identity{
		WorkspaceID: h.wsID,
		ActorID:     h.otherActor,
		Kind:        authctx.ActorKindAgent,
		Handle:      "peer-agent",
	})
	if _, err := h.taskSvc.ClaimTask(otherCtx, task.ClaimTaskInput{
		WorkspaceID: h.wsID,
		TaskID:      leasedTask.ID,
		TTLSeconds:  600,
	}); err != nil {
		t.Fatalf("ClaimTask peer-agent: %v", err)
	}

	// Dynamically add Sprint 2, move sp1-roll into Sprint 2 with an older-than-now timestamp
	// (still > 0 for the brand-new Sprint 2 list cursor!), add a brand-new task sp2-new,
	// archive Sprint 1 on ClickUp, and individually archive bl-1 in Product Backlog.
	h.cuServer.UpsertFolderList("folder-sprints", clickuptest.MockSharedList{ID: "list-sprint-2", Name: "Sprint 2"})
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:        "sp1-roll",
		ListID:    "list-sprint-2",
		Name:      "Sprint 1 rollover task",
		Status:    "in progress",
		CreatedAt: t0,
		UpdatedAt: t0.Add(2 * time.Minute),
	})
	h.cuServer.UpsertTask(clickuptest.MockTask{
		ID:        "sp2-new",
		ListID:    "list-sprint-2",
		Name:      "Sprint 2 brand new task",
		Status:    "to do",
		CreatedAt: t0.Add(-24 * time.Hour),
		UpdatedAt: t0.Add(-24 * time.Hour), // Older than Sprint 1 cursor — must still be imported!
	})
	h.cuServer.SetListArchived("list-sprint-1", true)
	h.cuServer.SetTaskArchived("bl-1", true)

	// DryRun must report 1 created (sp2-new), 2 archived (bl-1, sp1-done), 1 skipped (sp1-leased) without mutating DB.
	dryRes, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
		DryRun:      true,
	})
	if err != nil {
		t.Fatalf("TriggerSync DryRun: %v", err)
	}
	if dryRes.Summary.Created != 1 || dryRes.Summary.Archived != 2 || dryRes.Summary.Skipped != 1 {
		t.Fatalf("unexpected DryRun summary: %+v", dryRes.Summary)
	}
	if tAfterDry, _ := h.taskSvc.GetTaskByExternalID(h.ctx, h.wsID, h.projID, "CU-sp1-done"); tAfterDry.Status == task.StatusArchived {
		t.Fatal("DryRun must not archive tasks")
	}

	// Sync #2 live: Sprint 2 imported, bl-1 & sp1-done archived, sp1-roll & localOnly active, sp1-leased skipped.
	res2, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("TriggerSync #2: %v", err)
	}
	if res2.Summary.Created != 1 || res2.Summary.Archived != 2 || res2.Summary.Skipped != 1 {
		t.Fatalf("unexpected Sync #2 summary: %+v", res2.Summary)
	}
	checkStatus := func(extID string, want task.Status) {
		t.Helper()
		tk, gErr := h.taskSvc.GetTaskByExternalID(h.ctx, h.wsID, h.projID, extID)
		if gErr != nil {
			t.Fatalf("GetTaskByExternalID(%s): %v", extID, gErr)
		}
		if tk.Status != want {
			t.Fatalf("task %s status = %s, want %s", extID, tk.Status, want)
		}
	}
	checkStatus("CU-sp2-new", task.StatusReady)
	checkStatus("CU-sp1-roll", task.StatusInProgress)
	checkStatus("CU-sp1-done", task.StatusArchived)
	checkStatus("CU-bl-1", task.StatusArchived)
	checkStatus("CU-sp1-leased", task.StatusInProgress)
	if localReloaded, _ := h.taskSvc.GetTask(h.ctx, h.wsID, localOnly.ID); localReloaded.Status != task.StatusReady {
		t.Fatalf("local-only task must stay ready, got %s", localReloaded.Status)
	}

	// Release lease on sp1-leased and un-archive bl-1; Sync #3 must archive sp1-leased and restore bl-1!
	if err := h.taskSvc.ReleaseTask(otherCtx, task.ReleaseTaskInput{
		WorkspaceID: h.wsID,
		TaskID:      leasedTask.ID,
	}); err != nil {
		t.Fatalf("ReleaseTask: %v", err)
	}
	h.cuServer.SetTaskArchived("bl-1", false)

	res3, err := h.trackerSvc.TriggerSync(h.ctx, tracker.TriggerSyncInput{
		WorkspaceID: h.wsID,
		BindingID:   &binding.ID,
	})
	if err != nil {
		t.Fatalf("TriggerSync #3: %v", err)
	}
	if res3.Summary.Archived != 1 || res3.Summary.Updated != 1 {
		t.Fatalf("unexpected Sync #3 summary: %+v", res3.Summary)
	}
	checkStatus("CU-sp1-leased", task.StatusArchived)
	checkStatus("CU-bl-1", task.StatusReady)
}
