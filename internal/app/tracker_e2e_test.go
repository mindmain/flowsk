// File tracker_e2e_test.go verifies the complete ClickUp API v2 integration
// end-to-end across ConnectRPC, SQLite, mocked ClickUp HTTP endpoints
// (`clickuptest.NewServer()`), dry-run previews, local agent spec preservation
// alongside SHA-256 drift detection & acknowledgement, 2-way status pushes,
// zero-secret `audit_logs` guarantees, and peer `flowsk sync import` exclusion
// of `tracker_connections`.
package app_test

import (
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_audit_pb "github.com/mindmain/flowsk/gen/go/flowsk/audit/v1"
	flowsk_project_pb "github.com/mindmain/flowsk/gen/go/flowsk/project/v1"
	flowsk_task_pb "github.com/mindmain/flowsk/gen/go/flowsk/task/v1"
	flowsk_tracker_pb "github.com/mindmain/flowsk/gen/go/flowsk/tracker/v1"
	flowsk_workspace_pb "github.com/mindmain/flowsk/gen/go/flowsk/workspace/v1"
	"github.com/mindmain/flowsk/internal/adapter/clickup/clickuptest"
	"github.com/mindmain/flowsk/internal/adapter/client"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/mdstore"
	"github.com/mindmain/flowsk/internal/app"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/config"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/task"
)

// TestClickUpIntegrationEndToEnd exercises the full mocked ClickUp workflow
// across a live ConnectRPC server, SQLite storage, peer sync, and CLI views.
func TestClickUpIntegrationEndToEnd(t *testing.T) {
	tmpRoot := t.TempDir()
	flowskHome := filepath.Join(tmpRoot, "home", ".flowsk")
	t.Setenv("FLOWSK_HOME", flowskHome)
	t.Setenv("HOME", filepath.Join(tmpRoot, "home"))

	primaryDB := filepath.Join(tmpRoot, "primary", "flowsk.db")
	peerDB := filepath.Join(tmpRoot, "peer", "flowsk.db")
	const authToken = "tok-clickup-e2e-secret"

	serverURL := startTrackerE2EServer(t, primaryDB, authToken)

	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	bootstrapProv, err := client.NewValidatedProvider(client.Config{
		BaseURL:     serverURL,
		AuthToken:   authToken,
		WorkspaceID: "default",
		ActorHandle: "clickup-e2e",
		ActorKind:   "human",
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewValidatedProvider(bootstrap): %v", err)
	}

	wsListResp, err := bootstrapProv.WorkspaceClient().ListWorkspaces(ctx, connect.NewRequest(&flowsk_workspace_pb.ListWorkspacesRequest{PageSize: 50}))
	if err != nil || len(wsListResp.Msg.GetWorkspaces()) == 0 {
		t.Fatalf("ListWorkspaces: err=%v count=%d", err, len(wsListResp.Msg.GetWorkspaces()))
	}
	wsID := wsListResp.Msg.GetWorkspaces()[0].GetId()

	regProv, err := client.NewValidatedProvider(client.Config{
		BaseURL:     serverURL,
		AuthToken:   authToken,
		WorkspaceID: wsID,
		ActorHandle: "clickup-e2e",
		ActorKind:   "human",
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewValidatedProvider(reg): %v", err)
	}
	regResp, err := regProv.WorkspaceClient().RegisterActor(ctx, connect.NewRequest(&flowsk_workspace_pb.RegisterActorRequest{
		WorkspaceId: wsID,
		Kind:        flowsk_workspace_pb.ActorKind_ACTOR_KIND_HUMAN,
		Handle:      "clickup-e2e",
		DisplayName: "ClickUp E2E Operator",
		RoleTitle:   "member",
	}))
	if err != nil {
		t.Fatalf("RegisterActor: %v", err)
	}
	actorID := regResp.Msg.GetActor().GetId()

	prov, err := client.NewValidatedProvider(client.Config{
		BaseURL:     serverURL,
		AuthToken:   authToken,
		WorkspaceID: wsID,
		ActorID:     actorID,
		ActorHandle: "clickup-e2e",
		ActorKind:   "human",
		Timeout:     10 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewValidatedProvider(op): %v", err)
	}

	projResp, err := prov.ProjectClient().CreateProject(ctx, connect.NewRequest(&flowsk_project_pb.CreateProjectRequest{
		WorkspaceId:                wsID,
		ActorId:                    actorID,
		KeyPrefix:                  "CORE",
		Slug:                       "core",
		Name:                       "Core Platform",
		SeedDefaultWorkflowStates: true,
	}))
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}
	projID := projResp.Msg.GetProject().GetId()

	// Execute full ClickUp ConnectRPC lifecycle (steps 1-6 + zero-secret audit verification).
	runClickUpConnectRPCRoundTrip(t, ctx, prov, wsID, actorID, projID, clickuptest.DefaultToken)

	// 7. Peer `flowsk sync import` to a fresh secondary SQLite peer:
	// Verify external task metadata & .md docs mirror cleanly while tracker_connections (API token) stays excluded.
	rt := app.NewRuntime()
	t.Cleanup(func() { _ = rt.Close() })

	// Initialize peer database cleanly.
	runCLI(t, rt, "--db-path", peerDB, "--actor", "peer-op", "project", "create", "SEED", "--name", "Seed Peer")

	cfgPath := filepath.Join(flowskHome, "config.yaml")
	if err := os.MkdirAll(filepath.Dir(cfgPath), 0o700); err != nil {
		t.Fatalf("mkdir config dir: %v", err)
	}
	if err := config.SaveProfileStore(cfgPath, config.ProfileStore{
		ActiveProfile: "peer",
		Profiles: map[string]config.ProfileConfig{
			"primary": {
				Kind:      config.ProfileKindRemote,
				ServerURL: serverURL,
				AuthToken: authToken,
				Workspace: "default",
				Actor:     "clickup-e2e",
			},
			"peer": {
				Kind:      config.ProfileKindLocal,
				DBPath:    peerDB,
				Workspace: "default",
				Actor:     "peer-op",
			},
		},
	}); err != nil {
		t.Fatalf("SaveProfileStore: %v", err)
	}

	syncOut := runCLI(t, rt, "--config", cfgPath, "--format", "json", "sync", "import", "--from", "primary", "--to", "peer", "--yes")
	var syncView cli.SyncImportView
	if err := json.Unmarshal([]byte(syncOut), &syncView); err != nil {
		t.Fatalf("unmarshal sync import view: %v\n%s", err, syncOut)
	}
	if !syncView.Applied || syncView.Diff.Created == 0 {
		t.Fatalf("expected peer sync import to apply changes, got %+v", syncView)
	}

	// Verify via CLI in remote mode on primary server: connection & binding surfaced without leaking raw token.
	remoteStatusOut := runCLI(t, rt, "--server-url", serverURL, "--auth-token", authToken, "--format", "json", "integration", "clickup", "status")
	if strings.Contains(remoteStatusOut, clickuptest.DefaultToken) {
		t.Fatalf("remote CLI status unexpectedly leaked raw token: %s", remoteStatusOut)
	}
	var remoteStatus cli.IntegrationStatusView
	if err := json.Unmarshal([]byte(remoteStatusOut), &remoteStatus); err != nil {
		t.Fatalf("unmarshal remote integration status: %v\n%s", err, remoteStatusOut)
	}
	if remoteStatus.Connection == nil || !remoteStatus.Connection.HasAPIToken || remoteStatus.Connection.APITokenHint == "" || len(remoteStatus.Bindings) != 1 {
		t.Fatalf("unexpected remote CLI integration status: %+v", remoteStatus)
	}

	// Verify via CLI on peer: external metadata preserved AND zero ClickUp connection replicated!
	peerStatusOut := runCLI(t, rt, "--db-path", peerDB, "--format", "json", "integration", "clickup", "status")
	if strings.Contains(peerStatusOut, clickuptest.DefaultToken) || strings.Contains(peerStatusOut, "pk_...") {
		t.Fatalf("peer unexpectedly contains ClickUp connection/token metadata: %s", peerStatusOut)
	}
	var peerStatus cli.IntegrationStatusView
	if err := json.Unmarshal([]byte(peerStatusOut), &peerStatus); err != nil {
		t.Fatalf("unmarshal peer integration status: %v", err)
	}
	if peerStatus.Connection != nil || len(peerStatus.Bindings) != 0 {
		t.Fatalf("expected peer to have nil connection and zero bindings after sync, got %+v", peerStatus)
	}

	// Also verify peer SQLite DB rows directly for task external links + .md spec + zero tracker rows.
	peerAdapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    peerDB,
		EnableWAL:   true,
		ForeignKeys: true,
	})
	if err != nil {
		t.Fatalf("open peer sqlite adapter: %v", err)
	}
	defer func() { _ = peerAdapter.Close() }()

	wsUUID, _ := uuid.Parse(wsID)
	wsLookup, err := peerAdapter.WorkspaceRepository().GetBySlug(ctx, "default")
	if err == nil {
		wsUUID = wsLookup.ID
	}
	peerConns, err := peerAdapter.TrackerRepository().ListConnectionsByWorkspace(ctx, wsUUID)
	if err != nil {
		t.Fatalf("peer ListConnectionsByWorkspace: %v", err)
	}
	if len(peerConns) != 0 {
		t.Fatalf("expected 0 tracker connections on peer DB after sync, got %d", len(peerConns))
	}
	peerAuthCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: wsUUID,
		ActorID:     uuid.New(),
		Kind:        authctx.ActorKindHuman,
		Handle:      "peer-verify",
	})
	peerProjSvc := project.NewService(peerAdapter.ProjectRepository(), peerAdapter.TxManager())
	peerProj, err := peerProjSvc.GetProjectBySlug(peerAuthCtx, wsUUID, "core")
	if err != nil {
		t.Fatalf("peer GetProjectBySlug(core): %v", err)
	}
	projUUID := peerProj.ID
	peerMDStore, err := mdstore.NewFileStore(filepath.Dir(peerDB))
	if err != nil {
		t.Fatalf("peer mdstore.NewFileStore: %v", err)
	}
	peerTaskSvc := task.NewService(peerAdapter.TaskRepository(), peerAdapter.TxManager()).WithMarkdownResources(peerMDStore, nil)
	syncedTask, err := peerTaskSvc.GetTaskByExternalID(peerAuthCtx, wsUUID, projUUID, "CU-869abc1")
	if err != nil {
		t.Fatalf("peer GetTaskByExternalID(CU-869abc1): %v", err)
	}
	if syncedTask.ExternalProvider != "clickup" ||
		syncedTask.ExternalURL != "https://app.clickup.com/t/869abc1" ||
		syncedTask.ExternalStatus != "complete" {
		t.Fatalf("unexpected external metadata on synced peer task: %+v", syncedTask)
	}
	if md, hasDoc, mdErr := peerTaskSvc.GetTaskMarkdown(peerAuthCtx, wsUUID, syncedTask.ID); mdErr != nil || !hasDoc || !strings.Contains(md, "Agent-owned implementation specification.") {
		t.Fatalf("expected agent .md spec mirrored cleanly to peer, got hasDoc=%t md=%q err=%v", hasDoc, md, mdErr)
	}

	// Verify HTTP SPA index is embedded and serves Web UI cleanly alongside ConnectRPC.
	uiResp, err := http.Get(serverURL + "/")
	if err != nil {
		t.Fatalf("GET / on serverURL: %v", err)
	}
	_ = uiResp.Body.Close()
	if uiResp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 on Web UI SPA root, got %d", uiResp.StatusCode)
	}
}

func startTrackerE2EServer(t *testing.T, dbPath, authToken string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srvRT := app.NewRuntime()
	t.Cleanup(func() { _ = srvRT.Close() })

	srvCtx, stopSrv := context.WithCancel(context.Background())
	srvErrCh := make(chan error, 1)
	go func() {
		cmd := cli.NewRootCommand(srvRT.CLIDependencies())
		cmd.SetArgs([]string{
			"--auth-token", authToken,
			"serve",
			"--ui",
			"--listen", addr,
			"--db-driver", "sqlite",
			"--db-dsn", dbPath,
			"--volume-dir", filepath.Dir(dbPath),
			"--auto-migrate=true",
		})
		srvErrCh <- cmd.ExecuteContext(srvCtx)
	}()

	t.Cleanup(func() {
		stopSrv()
		select {
		case <-srvErrCh:
		case <-time.After(5 * time.Second):
		}
	})

	serverURL := "http://" + addr
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, reqErr := http.Get(serverURL + "/healthz")
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return serverURL
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("server at %s did not become healthy in time", serverURL)
	return ""
}

func runClickUpConnectRPCRoundTrip(
	t *testing.T,
	ctx context.Context,
	prov *client.Provider,
	wsID, actorID, projID, rawToken string,
) {
	t.Helper()

	cuSrv := clickuptest.NewServer()
	cuSrv.SetToken(rawToken)
	t.Cleanup(cuSrv.Close)

	// 1. Configure ClickUp connection -> verify write-only token redaction on GetConnection.
	upResp, err := prov.TrackerClient().UpsertConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.UpsertConnectionRequest{
		WorkspaceId:         wsID,
		Provider:            flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		DisplayName:         "Mock ClickUp E2E",
		ApiToken:            rawToken,
		ApiBaseUrl:          cuSrv.BaseURL(),
		Enabled:             true,
		PollIntervalSeconds: 0,
	}))
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	upJSON, _ := json.Marshal(upResp.Msg)
	if strings.Contains(string(upJSON), rawToken) {
		t.Fatalf("raw API token leaked in UpsertConnection response: %s", string(upJSON))
	}

	getConnResp, err := prov.TrackerClient().GetConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.GetConnectionRequest{
		WorkspaceId: wsID,
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil {
		t.Fatalf("GetConnection: %v", err)
	}
	conn := getConnResp.Msg.GetConnection()
	if !conn.GetHasApiToken() || conn.GetApiTokenHint() == "" || strings.Contains(conn.GetApiTokenHint(), rawToken) {
		t.Fatalf("unexpected GetConnection secret hygiene: has=%t hint=%q", conn.GetHasApiToken(), conn.GetApiTokenHint())
	}
	getJSON, _ := json.Marshal(getConnResp.Msg)
	if strings.Contains(string(getJSON), rawToken) {
		t.Fatalf("raw API token leaked in GetConnection JSON: %s", string(getJSON))
	}

	// 2. TestConnection & DiscoverHierarchy, then bind project -> mock list-core with TWO_WAY_STATUS.
	testResp, err := prov.TrackerClient().TestConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.TestConnectionRequest{
		WorkspaceId: wsID,
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil {
		t.Fatalf("TestConnection: %v", err)
	}
	if !testResp.Msg.GetOk() || testResp.Msg.GetUser().GetUsername() != "mock-member" || len(testResp.Msg.GetTeams()) != 1 {
		t.Fatalf("unexpected TestConnection response: %+v", testResp.Msg)
	}

	discResp, err := prov.TrackerClient().DiscoverHierarchy(ctx, connect.NewRequest(&flowsk_tracker_pb.DiscoverHierarchyRequest{
		WorkspaceId: wsID,
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil {
		t.Fatalf("DiscoverHierarchy: %v", err)
	}
	teams := discResp.Msg.GetHierarchy().GetTeams()
	if len(teams) != 1 || len(teams[0].GetSpaces()) == 0 || len(teams[0].GetSpaces()[0].GetFolders()) == 0 {
		t.Fatalf("unexpected DiscoverHierarchy tree: %+v", discResp.Msg.GetHierarchy())
	}
	discoveredLists := teams[0].GetSpaces()[0].GetFolders()[0].GetLists()
	if len(discoveredLists) == 0 || discoveredLists[0].GetId() != "list-core" || len(discoveredLists[0].GetStatuses()) < 4 {
		t.Fatalf("unexpected discovered lists: %+v", discoveredLists)
	}

	bindResp, err := prov.TrackerClient().UpsertProjectBinding(ctx, connect.NewRequest(&flowsk_tracker_pb.UpsertProjectBindingRequest{
		WorkspaceId:      wsID,
		ProjectId:        projID,
		Provider:         flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		ExternalTeamId:   "9001",
		ExternalSpaceId:  "2001",
		ExternalFolderId: "3001",
		ExternalListId:   "list-core",
		ExternalListName: "Flowsk Integration Backlog",
		SyncDirection:    flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS,
		Enabled:          true,
	}))
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}
	bindingID := bindResp.Msg.GetBinding().GetId()

	// 3. Dry-Run Sync -> preview counts with zero DB writes.
	drySyncResp, err := prov.TrackerClient().TriggerSync(ctx, connect.NewRequest(&flowsk_tracker_pb.TriggerSyncRequest{
		WorkspaceId: wsID,
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		BindingId:   &bindingID,
		DryRun:      true,
	}))
	if err != nil {
		t.Fatalf("TriggerSync(dry_run=true): %v", err)
	}
	if drySyncResp.Msg.GetSummary().GetCreated() != 2 || drySyncResp.Msg.GetSummary().GetFetched() != 2 || !drySyncResp.Msg.GetSummary().GetDryRun() {
		t.Fatalf("unexpected dry-run summary: %+v", drySyncResp.Msg.GetSummary())
	}
	beforeTasks, err := prov.TaskClient().ListTasks(ctx, connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   &projID,
	}))
	if err != nil || len(beforeTasks.Msg.GetTasks()) != 0 {
		t.Fatalf("expected 0 persisted tasks after dry-run, got count=%d err=%v", len(beforeTasks.Msg.GetTasks()), err)
	}

	// 4. Live Sync -> import tasks with full external metadata & hash.
	liveSyncResp, err := prov.TrackerClient().TriggerSync(ctx, connect.NewRequest(&flowsk_tracker_pb.TriggerSyncRequest{
		WorkspaceId: wsID,
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		BindingId:   &bindingID,
		DryRun:      false,
	}))
	if err != nil {
		t.Fatalf("TriggerSync(dry_run=false): %v", err)
	}
	if liveSyncResp.Msg.GetSummary().GetCreated() != 2 {
		t.Fatalf("expected created=2 on live sync, got %+v", liveSyncResp.Msg.GetSummary())
	}

	afterTasks, err := prov.TaskClient().ListTasks(ctx, connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   &projID,
	}))
	if err != nil || len(afterTasks.Msg.GetTasks()) != 2 {
		t.Fatalf("expected 2 persisted tasks after live sync, got count=%d err=%v", len(afterTasks.Msg.GetTasks()), err)
	}

	var t1 *flowsk_task_pb.Task
	for _, tk := range afterTasks.Msg.GetTasks() {
		if tk.GetExternalId() == "CU-869abc1" {
			t1 = tk
			break
		}
	}
	if t1 == nil {
		t.Fatalf("CU-869abc1 missing in synced tasks: %+v", afterTasks.Msg.GetTasks())
	}
	if t1.GetExternalProvider() != "clickup" ||
		t1.GetExternalUrl() != "https://app.clickup.com/t/869abc1" ||
		t1.GetExternalStatus() != "to do" ||
		t1.GetExternalContentHash() == "" ||
		t1.GetLastSyncedAt() == nil ||
		t1.GetExternalUpdatedAt() == nil ||
		t1.GetExternalUpstreamDrifted() {
		t.Fatalf("unexpected imported external metadata: %+v", t1)
	}

	// 5. Simulate AI agent revising Flowsk description & attaching .md doc, then mutate upstream title/desc.
	const agentDesc = "Agent architectural plan with strict workspace isolation constraints."
	const agentMD = "# Local Spec\n\nAgent-owned implementation specification.\n"
	if _, err := prov.TaskClient().UpdateTask(ctx, connect.NewRequest(&flowsk_task_pb.UpdateTaskRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		TaskId:      t1.GetId(),
		Description: stringPtr(agentDesc),
	})); err != nil {
		t.Fatalf("UpdateTask(local description): %v", err)
	}
	if _, err := prov.TaskClient().PutTaskMarkdown(ctx, connect.NewRequest(&flowsk_task_pb.PutTaskMarkdownRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		TaskId:      t1.GetId(),
		Markdown:    agentMD,
	})); err != nil {
		t.Fatalf("PutTaskMarkdown: %v", err)
	}

	existingMock, ok := cuSrv.GetTask("869abc1")
	if !ok {
		t.Fatal("missing mock task 869abc1")
	}
	existingMock.Name = "Implement rate-limit retry (Upstream Edited)"
	existingMock.MarkdownDescription = "Upstream manager edited description in ClickUp UI."
	existingMock.UpdatedAt = existingMock.UpdatedAt.Add(15 * time.Minute)
	cuSrv.UpsertTask(existingMock)

	driftSyncResp, err := prov.TrackerClient().TriggerSync(ctx, connect.NewRequest(&flowsk_tracker_pb.TriggerSyncRequest{
		WorkspaceId: wsID,
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		BindingId:   &bindingID,
		DryRun:      false,
	}))
	if err != nil {
		t.Fatalf("TriggerSync(drift): %v", err)
	}
	if driftSyncResp.Msg.GetSummary().GetDrifted() != 1 {
		t.Fatalf("expected drifted=1 after upstream prose edit, got %+v", driftSyncResp.Msg.GetSummary())
	}

	afterDriftTaskResp, err := prov.TaskClient().GetTask(ctx, connect.NewRequest(&flowsk_task_pb.GetTaskRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		TaskId:      t1.GetId(),
	}))
	if err != nil {
		t.Fatalf("GetTask(after drift): %v", err)
	}
	afterDrift := afterDriftTaskResp.Msg.GetTask()
	if afterDrift.GetDescription() != agentDesc || !afterDrift.GetExternalUpstreamDrifted() || !afterDrift.GetHasMarkdownDoc() {
		t.Fatalf("local spec clobbered or drift flag missing: desc=%q drifted=%t hasMD=%t",
			afterDrift.GetDescription(), afterDrift.GetExternalUpstreamDrifted(), afterDrift.GetHasMarkdownDoc())
	}

	ackResp, err := prov.TaskClient().UpdateTask(ctx, connect.NewRequest(&flowsk_task_pb.UpdateTaskRequest{
		WorkspaceId:              wsID,
		ActorId:                  actorID,
		TaskId:                   t1.GetId(),
		AcknowledgeExternalDrift: true,
	}))
	if err != nil || ackResp.Msg.GetTask().GetExternalUpstreamDrifted() {
		t.Fatalf("AcknowledgeExternalDrift failed: drifted=%t err=%v", ackResp.Msg.GetTask().GetExternalUpstreamDrifted(), err)
	}

	// 6. Transition task to Done -> re-sync -> assert mock ClickUp received PUT status ONLY (description untouched).
	statesResp, err := prov.ProjectClient().ListWorkflowStates(ctx, connect.NewRequest(&flowsk_project_pb.ListWorkflowStatesRequest{
		WorkspaceId:    wsID,
		ActorId:        actorID,
		ProjectId:      projID,
		CategoryFilter: flowsk_project_pb.WorkflowStateCategory_WORKFLOW_STATE_CATEGORY_COMPLETED,
	}))
	if err != nil || len(statesResp.Msg.GetWorkflowStates()) == 0 {
		t.Fatalf("ListWorkflowStates(COMPLETED): count=%d err=%v", len(statesResp.Msg.GetWorkflowStates()), err)
	}
	doneStateID := statesResp.Msg.GetWorkflowStates()[0].GetId()
	if _, err := prov.TaskClient().TransitionTaskState(ctx, connect.NewRequest(&flowsk_task_pb.TransitionTaskStateRequest{
		WorkspaceId:     wsID,
		ActorId:         actorID,
		TaskId:          t1.GetId(),
		WorkflowStateId: doneStateID,
		ResolutionNote:  "Completed in E2E verification",
	})); err != nil {
		t.Fatalf("TransitionTaskState(done): %v", err)
	}

	pushSyncResp, err := prov.TrackerClient().TriggerSync(ctx, connect.NewRequest(&flowsk_tracker_pb.TriggerSyncRequest{
		WorkspaceId: wsID,
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		BindingId:   &bindingID,
		DryRun:      false,
	}))
	if err != nil {
		t.Fatalf("TriggerSync(push): %v", err)
	}
	if pushSyncResp.Msg.GetSummary().GetPushed() != 1 {
		t.Fatalf("expected pushed=1 after Done transition, got %+v", pushSyncResp.Msg.GetSummary())
	}

	puts := cuSrv.PutCalls()
	if len(puts) == 0 {
		t.Fatal("expected at least one PUT /api/v2/task/ call on mock ClickUp server")
	}
	foundStatusPut := false
	for _, call := range puts {
		if call.TaskID == "869abc1" {
			if st, ok := call.Fields["status"]; ok && st == "complete" {
				foundStatusPut = true
			}
			if _, hasDesc := call.Fields["description"]; hasDesc {
				t.Fatalf("2-way status push unexpectedly transmitted description key: %+v", call.Fields)
			}
			if _, hasMD := call.Fields["markdown_description"]; hasMD {
				t.Fatalf("2-way status push unexpectedly transmitted markdown_description key: %+v", call.Fields)
			}
		}
	}
	if !foundStatusPut {
		t.Fatalf("expected PUT status=complete for 869abc1, got %+v", puts)
	}
	mockAfterPush, ok := cuSrv.GetTask("869abc1")
	if !ok || mockAfterPush.Status != "complete" {
		t.Fatalf("expected mock ClickUp task 869abc1 status=complete, got %+v", mockAfterPush)
	}

	// Verify ZERO raw ClickUp API token leakage across all recorded audit_logs events.
	auditResp, err := prov.AuditClient().ListAuditEvents(ctx, connect.NewRequest(&flowsk_audit_pb.ListAuditEventsRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		PageSize:    200,
	}))
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(auditResp.Msg.GetEvents()) == 0 {
		t.Fatal("expected non-empty audit events")
	}
	auditJSON, _ := json.Marshal(auditResp.Msg.GetEvents())
	if strings.Contains(string(auditJSON), rawToken) {
		t.Fatalf("raw ClickUp API token leaked into audit_logs! %s", string(auditJSON))
	}
}
