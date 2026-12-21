// File handler_test.go verifies SyncService ConnectRPC transport mapping, bearer
// token authentication, protovalidate enforcement, dry-run simulation, full-mirror
// peer replication across SQLite and mdstore nodes, workspace-scoped sync, and
// HandlerSet optional Sync validation invariants.
package synchandler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/mindmain/flowsk/gen/go/flowsk/audit/v1/flowsk_audit_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/language/v1/flowsk_language_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/objective/v1/flowsk_objective_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/project/v1/flowsk_project_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/question/v1/flowsk_question_pbconnect"
	flowsk_sync_pb "github.com/mindmain/flowsk/gen/go/flowsk/sync/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/sync/v1/flowsk_sync_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/task/v1/flowsk_task_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/workspace/v1/flowsk_workspace_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/client"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/mdstore"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/synchandler"
)

type testMDBridge struct {
	store *mdstore.FileStore
}

func (b testMDBridge) ListAllWorkspaceDocs(ctx context.Context, workspaceFilter *uuid.UUID) ([]domainsync.DocRecord, []domainsync.DocRecord, error) {
	pDocs, tDocs, err := b.store.ListAllWorkspaceDocs(ctx, workspaceFilter)
	if err != nil {
		return nil, nil, err
	}
	outP := make([]domainsync.DocRecord, len(pDocs))
	for i, d := range pDocs {
		outP[i] = domainsync.DocRecord{
			Kind:        domainsync.DocKindProject,
			WorkspaceID: d.WorkspaceID,
			EntityID:    d.EntityID,
			Content:     d.Content,
			SHA256:      d.SHA256,
		}
	}
	outT := make([]domainsync.DocRecord, len(tDocs))
	for i, d := range tDocs {
		outT[i] = domainsync.DocRecord{
			Kind:        domainsync.DocKindTask,
			WorkspaceID: d.WorkspaceID,
			EntityID:    d.EntityID,
			Content:     d.Content,
			SHA256:      d.SHA256,
		}
	}
	return outP, outT, nil
}

func (b testMDBridge) MirrorWorkspaceDocs(ctx context.Context, fullMirror bool, scopeWorkspaceIDs []uuid.UUID, projectDocs []domainsync.DocRecord, taskDocs []domainsync.DocRecord) error {
	toMD := func(in []domainsync.DocRecord) []mdstore.DocRecord {
		out := make([]mdstore.DocRecord, len(in))
		for i, d := range in {
			out[i] = mdstore.DocRecord{
				WorkspaceID: d.WorkspaceID,
				EntityID:    d.EntityID,
				Content:     d.Content,
				SHA256:      d.SHA256,
			}
		}
		return out
	}
	return b.store.MirrorWorkspaceDocs(ctx, fullMirror, scopeWorkspaceIDs, toMD(projectDocs), toMD(taskDocs))
}

type peerNode struct {
	adapter *sqlite.Adapter
	md      *mdstore.FileStore
	svc     domainsync.Service
	handler *synchandler.Handler
	server  *httptest.Server
	client  flowsk_sync_pbconnect.SyncServiceClient
	bareCli flowsk_sync_pbconnect.SyncServiceClient
}

func startPeerNode(t *testing.T, name, authToken string) peerNode {
	t.Helper()
	ctx := context.Background()
	base := t.TempDir()

	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    filepath.Join(base, name+".db"),
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
		Synchronous: sqlite.SynchronousNormal,
	})
	if err != nil {
		t.Fatalf("sqlite.NewAdapter(%s): %v", name, err)
	}
	t.Cleanup(func() {
		if closeErr := adapter.Close(); closeErr != nil {
			t.Errorf("close %s: %v", name, closeErr)
		}
	})
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations().Up(%s): %v", name, err)
	}

	store, err := mdstore.NewFileStore(filepath.Join(base, "home"))
	if err != nil {
		t.Fatalf("mdstore.NewFileStore(%s): %v", name, err)
	}

	repo := sqlite.NewSyncRepository(adapter)
	svc := domainsync.NewService(repo, adapter.TxManager(), testMDBridge{store: store}, "v1.2.0-test")
	handler := synchandler.New(adapter.TxManager(), svc)

	validator, err := connectrpc.NewProtoValidator()
	if err != nil {
		t.Fatalf("connectrpc.NewProtoValidator: %v", err)
	}
	resolver := connectrpc.IdentityResolverFunc(func(_ context.Context, _ connect.Spec, headers http.Header) (authctx.Identity, error) {
		if authToken == "" {
			return authctx.Identity{}, nil
		}
		tok, ok := connectrpc.ExtractBearerToken(headers.Get(client.HeaderAuthorization))
		if !ok || tok != authToken {
			return authctx.Identity{}, errs.New(errs.ErrUnauthenticated, "testBearerResolver", "missing or invalid bearer token")
		}
		return authctx.Identity{}, nil
	})

	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{Sync: handler},
		connect.WithInterceptors(
			connectrpc.NewAuthContextInterceptor(resolver),
			connectrpc.NewValidationInterceptor(validator),
		),
	)
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)

	prov := client.NewProvider(client.Config{
		BaseURL:    srv.URL,
		Timeout:    5 * time.Second,
		AuthToken:  authToken,
		HTTPClient: srv.Client(),
	})

	return peerNode{
		adapter: adapter,
		md:      store,
		svc:     svc,
		handler: handler,
		server:  srv,
		client:  prov.SyncClient(),
		bareCli: flowsk_sync_pbconnect.NewSyncServiceClient(srv.Client(), srv.URL),
	}
}

func seedSourceWorkspace(t *testing.T, node peerNode, ws workspace.Workspace, actorID uuid.UUID, actorHandle, projSlug, prefix, taskKey, docContent string) (project.Project, task.Task) {
	t.Helper()
	ctx := context.Background()

	proj := project.Project{
		ID:             uuid.New(),
		WorkspaceID:    ws.ID,
		Slug:           projSlug,
		KeyPrefix:      prefix,
		Name:           "Project " + prefix,
		Status:         project.StatusActive,
		HasMarkdownDoc: true,
		CreatedBy:      actorID,
	}
	obj := objective.Objective{
		ID:          uuid.New(),
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Slug:        projSlug + "-goal",
		Title:       "Sync Goal " + prefix,
		Kind:        objective.KindGoal,
		Status:      objective.StatusActive,
		CreatedBy:   actorID,
	}
	tsk := task.Task{
		ID:             uuid.New(),
		WorkspaceID:    ws.ID,
		ProjectID:      proj.ID,
		ObjectiveID:    &obj.ID,
		Key:            taskKey,
		ExternalID:     "EXT-" + taskKey,
		Kind:           task.KindFeature,
		Title:          "Synced Task " + taskKey,
		Description:    "ConnectRPC transport mirror task",
		Status:         task.StatusReady,
		Priority:       task.PriorityHigh,
		HasMarkdownDoc: true,
		CreatedBy:      actorID,
	}
	q := question.Question{
		ID:             uuid.New(),
		WorkspaceID:    ws.ID,
		ProjectID:      proj.ID,
		TaskID:         &tsk.ID,
		Identifier:     prefix + "-Q1",
		SequenceNumber: 1,
		Title:          "Confirm transport parity?",
		Status:         question.StatusOpen,
		PriorityRank:   1,
		AskedByActorID: actorID,
	}

	err := node.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wTx := node.adapter.WorkspaceRepository().WithScope(scope)
		if err := wTx.Create(txCtx, ws); err != nil {
			return err
		}
		if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: ws.ID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindAgent,
			Handle:      actorHandle,
			DisplayName: actorHandle,
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		if err := node.adapter.ProjectRepository().WithScope(scope).Create(txCtx, proj); err != nil {
			return err
		}
		if err := node.adapter.ObjectiveRepository().WithScope(scope).Create(txCtx, obj); err != nil {
			return err
		}
		if err := node.adapter.TaskRepository().WithScope(scope).Create(txCtx, tsk); err != nil {
			return err
		}
		return node.adapter.QuestionRepository().WithScope(scope).Create(txCtx, q)
	})
	if err != nil {
		t.Fatalf("seedSourceWorkspace(%s): %v", ws.Slug, err)
	}

	if err := node.md.WriteProjectMarkdown(ctx, ws.ID, proj.ID, docContent); err != nil {
		t.Fatalf("WriteProjectMarkdown: %v", err)
	}
	if err := node.md.WriteTaskMarkdown(ctx, ws.ID, tsk.ID, "# "+taskKey+"\n\n"+docContent); err != nil {
		t.Fatalf("WriteTaskMarkdown: %v", err)
	}
	return proj, tsk
}

// TestSyncHandler_EndToEndPeerMirrorLifecycle verifies bearer authentication,
// GetInstanceInfo, GetSyncFingerprint, ExportSnapshot, DryRun ImportSnapshot,
// full-instance ImportSnapshot with mdstore sync, and single-workspace scoped sync.
func TestSyncHandler_EndToEndPeerMirrorLifecycle(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	const token = "peer-sync-secret-123"
	src := startPeerNode(t, "source", token)
	dst := startPeerNode(t, "target", token)

	// 1. Unauthenticated caller MUST be rejected with CodeUnauthenticated.
	if _, err := src.bareCli.GetInstanceInfo(ctx, connect.NewRequest(&flowsk_sync_pb.GetInstanceInfoRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated without bearer token, got %v (err=%v)", connect.CodeOf(err), err)
	}
	wrongTokenProv := client.NewProvider(client.Config{
		BaseURL:    src.server.URL,
		AuthToken:  "wrong-token",
		HTTPClient: src.server.Client(),
	})
	if _, err := wrongTokenProv.SyncClient().GetSyncFingerprint(ctx, connect.NewRequest(&flowsk_sync_pb.GetSyncFingerprintRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated with wrong bearer token, got %v (err=%v)", connect.CodeOf(err), err)
	}

	// 2. Seed two workspaces on source.
	wsAlpha := workspace.Workspace{ID: uuid.New(), Slug: "ws-alpha", Name: "Workspace Alpha"}
	wsBeta := workspace.Workspace{ID: uuid.New(), Slug: "ws-beta", Name: "Workspace Beta"}
	projAlpha, taskAlpha := seedSourceWorkspace(t, src, wsAlpha, uuid.New(), "alpha-bot", "core", "CORE", "CORE-1", "Alpha spec v1")
	_, _ = seedSourceWorkspace(t, src, wsBeta, uuid.New(), "beta-bot", "edge", "EDGE", "EDGE-1", "Beta spec v1")

	srcInfoResp, err := src.client.GetInstanceInfo(ctx, connect.NewRequest(&flowsk_sync_pb.GetInstanceInfoRequest{}))
	if err != nil {
		t.Fatalf("src GetInstanceInfo: %v", err)
	}
	dstInfoInitResp, err := dst.client.GetInstanceInfo(ctx, connect.NewRequest(&flowsk_sync_pb.GetInstanceInfoRequest{}))
	if err != nil {
		t.Fatalf("dst GetInstanceInfo: %v", err)
	}
	if srcInfoResp.Msg.GetInstanceId() == dstInfoInitResp.Msg.GetInstanceId() {
		t.Fatal("expected source and target to own distinct permanent instance_id values")
	}
	if srcInfoResp.Msg.GetServerVersion() != "v1.2.0-test" || srcInfoResp.Msg.GetCounts().GetWorkspaces() != 2 || srcInfoResp.Msg.GetCounts().GetTasks() != 2 {
		t.Fatalf("unexpected source GetInstanceInfo response: %+v", srcInfoResp.Msg)
	}
	if dstInfoInitResp.Msg.LastSyncedFromInstanceId != nil {
		t.Fatalf("expected target initial last_synced_from_instance_id nil, got %v", *dstInfoInitResp.Msg.LastSyncedFromInstanceId)
	}

	srcFPResp, err := src.client.GetSyncFingerprint(ctx, connect.NewRequest(&flowsk_sync_pb.GetSyncFingerprintRequest{}))
	if err != nil {
		t.Fatalf("src GetSyncFingerprint: %v", err)
	}
	dstFPInitResp, err := dst.client.GetSyncFingerprint(ctx, connect.NewRequest(&flowsk_sync_pb.GetSyncFingerprintRequest{}))
	if err != nil {
		t.Fatalf("dst GetSyncFingerprint: %v", err)
	}
	if srcFPResp.Msg.GetFingerprintSha256() == dstFPInitResp.Msg.GetFingerprintSha256() {
		t.Fatal("expected non-empty source and empty target fingerprints to differ")
	}

	// 3. Export full snapshot from source.
	exportResp, err := src.client.ExportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ExportSnapshotRequest{}))
	if err != nil {
		t.Fatalf("src ExportSnapshot: %v", err)
	}
	snap := exportResp.Msg.GetSnapshot()
	if snap.GetFingerprintSha256() != srcFPResp.Msg.GetFingerprintSha256() {
		t.Fatalf("exported fingerprint %q != GetSyncFingerprint %q", snap.GetFingerprintSha256(), srcFPResp.Msg.GetFingerprintSha256())
	}
	if len(snap.GetWorkspaces()) != 2 || len(snap.GetProjectDocs()) != 2 || len(snap.GetTaskDocs()) != 2 {
		t.Fatalf("unexpected exported counts: ws=%d pDocs=%d tDocs=%d", len(snap.GetWorkspaces()), len(snap.GetProjectDocs()), len(snap.GetTaskDocs()))
	}

	// 4. Dry-run import MUST compute diff & projected fingerprint without modifying target DB or mdstore.
	dryResp, err := dst.client.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{
		Snapshot: snap,
		DryRun:   true,
	}))
	if err != nil {
		t.Fatalf("dst ImportSnapshot(dry_run=true): %v", err)
	}
	if !dryResp.Msg.GetDryRun() || dryResp.Msg.GetApplied() {
		t.Fatalf("expected dry_run=true, applied=false, got dry_run=%v applied=%v", dryResp.Msg.GetDryRun(), dryResp.Msg.GetApplied())
	}
	if dryResp.Msg.GetTargetFingerprintAfterSha256() != srcFPResp.Msg.GetFingerprintSha256() {
		t.Fatalf("dry-run projected fingerprint = %q, want %q", dryResp.Msg.GetTargetFingerprintAfterSha256(), srcFPResp.Msg.GetFingerprintSha256())
	}
	if dryResp.Msg.GetDiff().GetCreated() == 0 {
		t.Fatal("expected positive created diff count in dry-run response")
	}

	dstFPAfterDry, err := dst.client.GetSyncFingerprint(ctx, connect.NewRequest(&flowsk_sync_pb.GetSyncFingerprintRequest{}))
	if err != nil {
		t.Fatalf("dst GetSyncFingerprint after dry_run: %v", err)
	}
	if dstFPAfterDry.Msg.GetFingerprintSha256() != dstFPInitResp.Msg.GetFingerprintSha256() {
		t.Fatal("dry-run unexpectedly modified target state")
	}

	// 5. Commit full-mirror import onto target and verify parity + mdstore + provenance.
	applyResp, err := dst.client.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{
		Snapshot: snap,
		DryRun:   false,
	}))
	if err != nil {
		t.Fatalf("dst ImportSnapshot(dry_run=false): %v", err)
	}
	if applyResp.Msg.GetDryRun() || !applyResp.Msg.GetApplied() {
		t.Fatalf("expected dry_run=false, applied=true, got dry_run=%v applied=%v", applyResp.Msg.GetDryRun(), applyResp.Msg.GetApplied())
	}
	if applyResp.Msg.GetTargetInstanceId() != dstInfoInitResp.Msg.GetInstanceId() {
		t.Fatalf("target instance_id changed from %q to %q", dstInfoInitResp.Msg.GetInstanceId(), applyResp.Msg.GetTargetInstanceId())
	}
	if applyResp.Msg.GetSourceInstanceId() != srcInfoResp.Msg.GetInstanceId() {
		t.Fatalf("source_instance_id = %q, want %q", applyResp.Msg.GetSourceInstanceId(), srcInfoResp.Msg.GetInstanceId())
	}
	if applyResp.Msg.GetTargetFingerprintAfterSha256() != srcFPResp.Msg.GetFingerprintSha256() {
		t.Fatalf("post-import fingerprint = %q, want %q", applyResp.Msg.GetTargetFingerprintAfterSha256(), srcFPResp.Msg.GetFingerprintSha256())
	}

	dstInfoAfterResp, err := dst.client.GetInstanceInfo(ctx, connect.NewRequest(&flowsk_sync_pb.GetInstanceInfoRequest{}))
	if err != nil {
		t.Fatalf("dst GetInstanceInfo after import: %v", err)
	}
	if dstInfoAfterResp.Msg.GetLastSyncedFromInstanceId() != srcInfoResp.Msg.GetInstanceId() {
		t.Fatalf("last_synced_from_instance_id = %q, want %q", dstInfoAfterResp.Msg.GetLastSyncedFromInstanceId(), srcInfoResp.Msg.GetInstanceId())
	}
	if gotDoc, err := dst.md.ReadProjectMarkdown(ctx, wsAlpha.ID, projAlpha.ID); err != nil || gotDoc != "Alpha spec v1" {
		t.Fatalf("target project doc = (%q, %v), want %q", gotDoc, err, "Alpha spec v1")
	}
	if gotTaskDoc, err := dst.md.ReadTaskMarkdown(ctx, wsAlpha.ID, taskAlpha.ID); err != nil || gotTaskDoc != "# CORE-1\n\nAlpha spec v1" {
		t.Fatalf("target task doc = (%q, %v), want %q", gotTaskDoc, err, "# CORE-1\n\nAlpha spec v1")
	}

	// 6. Workspace-scoped sync: update ws-alpha on source + add extra local doc on ws-beta on target,
	// then sync strictly workspace_slug="ws-alpha" and verify ws-beta on target stays intact.
	if err := src.md.WriteProjectMarkdown(ctx, wsAlpha.ID, projAlpha.ID, "Alpha spec v2"); err != nil {
		t.Fatalf("update src ws-alpha project doc: %v", err)
	}
	localBetaDocID := uuid.New()
	if err := dst.md.WriteProjectMarkdown(ctx, wsBeta.ID, localBetaDocID, "Target-only ws-beta doc"); err != nil {
		t.Fatalf("write target ws-beta local doc: %v", err)
	}

	scopedExportResp, err := src.client.ExportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ExportSnapshotRequest{
		WorkspaceSlug: "ws-alpha",
	}))
	if err != nil {
		t.Fatalf("src ExportSnapshot(ws-alpha): %v", err)
	}
	if len(scopedExportResp.Msg.GetSnapshot().GetWorkspaces()) != 1 {
		t.Fatalf("expected 1 workspace in scoped export, got %d", len(scopedExportResp.Msg.GetSnapshot().GetWorkspaces()))
	}

	if _, err := dst.client.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{
		Snapshot:      scopedExportResp.Msg.GetSnapshot(),
		WorkspaceSlug: "ws-alpha",
	})); err != nil {
		t.Fatalf("dst scoped ImportSnapshot(ws-alpha): %v", err)
	}

	if gotAlphaDoc, err := dst.md.ReadProjectMarkdown(ctx, wsAlpha.ID, projAlpha.ID); err != nil || gotAlphaDoc != "Alpha spec v2" {
		t.Fatalf("target ws-alpha doc after scoped sync = (%q, %v), want %q", gotAlphaDoc, err, "Alpha spec v2")
	}
	if gotBetaDoc, err := dst.md.ReadProjectMarkdown(ctx, wsBeta.ID, localBetaDocID); err != nil || gotBetaDoc != "Target-only ws-beta doc" {
		t.Fatalf("target ws-beta doc MUST remain untouched during ws-alpha sync: (%q, %v)", gotBetaDoc, err)
	}
}

type noopAuditHandler struct {
	flowsk_audit_pbconnect.UnimplementedAuditServiceHandler
}
type noopLangHandler struct {
	flowsk_language_pbconnect.UnimplementedLanguageServiceHandler
}
type noopObjHandler struct {
	flowsk_objective_pbconnect.UnimplementedObjectiveServiceHandler
}
type noopProjHandler struct {
	flowsk_project_pbconnect.UnimplementedProjectServiceHandler
}
type noopQuestHandler struct {
	flowsk_question_pbconnect.UnimplementedQuestionServiceHandler
}
type noopTaskHandler struct {
	flowsk_task_pbconnect.UnimplementedTaskServiceHandler
}
type noopWsHandler struct {
	flowsk_workspace_pbconnect.UnimplementedWorkspaceServiceHandler
}

// TestSyncHandler_ValidationAndErrorMapping verifies self-sync rejection,
// unknown workspace_slug CodeNotFound, host path rejection, protovalidate checks,
// nil/uninitialized guards, and optional HandlerSet.Sync validation parity.
func TestSyncHandler_ValidationAndErrorMapping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	node := startPeerNode(t, "validation", "")
	ws := workspace.Workspace{ID: uuid.New(), Slug: "ws-valid", Name: "Valid Workspace"}
	_, _ = seedSourceWorkspace(t, node, ws, uuid.New(), "agent-v", "core", "CORE", "CORE-1", "Valid doc")

	// 1. Self-sync MUST fail with CodeInvalidArgument.
	selfExport, err := node.client.ExportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ExportSnapshotRequest{}))
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	_, err = node.client.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{
		Snapshot: selfExport.Msg.GetSnapshot(),
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("self-sync code = %v, want %v (err=%v)", connect.CodeOf(err), connect.CodeInvalidArgument, err)
	}

	// 2. Unknown workspace_slug MUST return CodeNotFound across all 4 RPCs.
	if _, err := node.client.GetInstanceInfo(ctx, connect.NewRequest(&flowsk_sync_pb.GetInstanceInfoRequest{WorkspaceSlug: "missing-ws"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetInstanceInfo unknown slug code = %v, want %v", connect.CodeOf(err), connect.CodeNotFound)
	}
	if _, err := node.client.GetSyncFingerprint(ctx, connect.NewRequest(&flowsk_sync_pb.GetSyncFingerprintRequest{WorkspaceSlug: "missing-ws"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetSyncFingerprint unknown slug code = %v, want %v", connect.CodeOf(err), connect.CodeNotFound)
	}
	if _, err := node.client.ExportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ExportSnapshotRequest{WorkspaceSlug: "missing-ws"})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("ExportSnapshot unknown slug code = %v, want %v", connect.CodeOf(err), connect.CodeNotFound)
	}
	if _, err := node.client.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{
		Snapshot: &flowsk_sync_pb.InstanceSnapshot{
			InstanceId: uuid.New().String(),
		},
		WorkspaceSlug: "missing-ws",
	})); connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("ImportSnapshot unknown slug code = %v, want %v (err=%v)", connect.CodeOf(err), connect.CodeNotFound, err)
	}

	// 3. Host filesystem path in workspace_slug MUST be rejected with CodeInvalidArgument.
	for _, hostPath := range []string{"/Users/mind/repo", `C:\repo\flowsk`, "../escape"} {
		_, err := node.client.ExportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ExportSnapshotRequest{WorkspaceSlug: hostPath}))
		if connect.CodeOf(err) != connect.CodeInvalidArgument {
			t.Fatalf("host path %q code = %v, want %v", hostPath, connect.CodeOf(err), connect.CodeInvalidArgument)
		}
	}

	// 4. Nil snapshot and invalid UUID payloads MUST be rejected by protovalidate interceptor.
	if _, err := node.client.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("nil snapshot code = %v, want %v", connect.CodeOf(err), connect.CodeInvalidArgument)
	}
	if _, err := node.client.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{
		Snapshot: &flowsk_sync_pb.InstanceSnapshot{
			InstanceId: "not-a-uuid",
		},
	})); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("invalid instance_id UUID code = %v, want %v", connect.CodeOf(err), connect.CodeInvalidArgument)
	}

	// 5. Direct uninitialized handler and nil request checks.
	uninit := synchandler.New(nil, nil)
	if uninit.Service() != nil || uninit.TxManager() != nil {
		t.Fatal("expected uninitialized handler accessors to return nil")
	}
	if _, err := uninit.GetInstanceInfo(ctx, connect.NewRequest(&flowsk_sync_pb.GetInstanceInfoRequest{})); connect.CodeOf(err) != connect.CodeFailedPrecondition {
		t.Fatalf("uninitialized handler code = %v, want %v", connect.CodeOf(err), connect.CodeFailedPrecondition)
	}
	if _, err := node.handler.GetInstanceInfo(ctx, nil); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("nil request code = %v, want %v", connect.CodeOf(err), connect.CodeInvalidArgument)
	}

	// 6. HandlerSet.Validate() keeps Sync optional so existing servers without Sync continue passing.
	baseSet := connectrpc.HandlerSet{
		Workspace: &noopWsHandler{},
		Project:   &noopProjHandler{},
		Objective: &noopObjHandler{},
		Task:      &noopTaskHandler{},
		Question:  &noopQuestHandler{},
		Language:  &noopLangHandler{},
		Audit:     &noopAuditHandler{},
	}
	if err := baseSet.Validate(); err != nil {
		t.Fatalf("HandlerSet.Validate() with Sync==nil failed: %v", err)
	}
	baseSet.Sync = node.handler
	if err := baseSet.Validate(); err != nil {
		t.Fatalf("HandlerSet.Validate() with Sync!=nil failed: %v", err)
	}
}

// TestSyncHandler_GitBranchRoundTrip verifies that SyncService preserves logical
// git_branch metadata on objectives, tasks, and questions across ConnectRPC
// snapshot export and import.
func TestSyncHandler_GitBranchRoundTrip(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	src := startPeerNode(t, "branch-src", "")
	dst := startPeerNode(t, "branch-dst", "")

	wsID := uuid.New()
	actorID := uuid.New()
	projID := uuid.New()
	objID := uuid.New()
	taskID := uuid.New()
	qID := uuid.New()

	err := src.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wTx := src.adapter.WorkspaceRepository().WithScope(scope)
		if err := wTx.Create(txCtx, workspace.Workspace{ID: wsID, Slug: "ws-br", Name: "Branch WS"}); err != nil {
			return err
		}
		if err := wTx.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindAgent,
			Handle:      "sync-bot",
			DisplayName: "Sync Bot",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		if err := src.adapter.ProjectRepository().WithScope(scope).Create(txCtx, project.Project{
			ID:          projID,
			WorkspaceID: wsID,
			Slug:        "br",
			KeyPrefix:   "BR",
			Name:        "Branch Project",
			Status:      project.StatusActive,
			CreatedBy:   actorID,
		}); err != nil {
			return err
		}
		if err := src.adapter.ObjectiveRepository().WithScope(scope).Create(txCtx, objective.Objective{
			ID:          objID,
			WorkspaceID: wsID,
			ProjectID:   projID,
			Slug:        "alpha-goal",
			Title:       "Alpha Goal",
			Kind:        objective.KindGoal,
			Status:      objective.StatusActive,
			GitBranch:   "feat/obj-branch",
			CreatedBy:   actorID,
		}); err != nil {
			return err
		}
		if err := src.adapter.TaskRepository().WithScope(scope).Create(txCtx, task.Task{
			ID:          taskID,
			WorkspaceID: wsID,
			ProjectID:   projID,
			ObjectiveID: &objID,
			Key:         "BR-1",
			Kind:        task.KindFeature,
			Title:       "Branch Task",
			Status:      task.StatusReady,
			Priority:    task.PriorityHigh,
			GitBranch:   "feat/task-branch",
			CreatedBy:   actorID,
		}); err != nil {
			return err
		}
		return src.adapter.QuestionRepository().WithScope(scope).Create(txCtx, question.Question{
			ID:             qID,
			WorkspaceID:    wsID,
			ProjectID:      projID,
			ObjectiveID:    &objID,
			TaskID:         &taskID,
			Identifier:     "BR-Q1",
			SequenceNumber: 1,
			Title:          "Branch question?",
			Status:         question.StatusOpen,
			PriorityRank:   2,
			GitBranch:      "feat/q-branch",
			AskedByActorID: actorID,
		})
	})
	if err != nil {
		t.Fatalf("seed branch source: %v", err)
	}

	expResp, err := src.client.ExportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ExportSnapshotRequest{}))
	if err != nil {
		t.Fatalf("ExportSnapshot: %v", err)
	}
	if _, err := dst.client.ImportSnapshot(ctx, connect.NewRequest(&flowsk_sync_pb.ImportSnapshotRequest{
		Snapshot: expResp.Msg.GetSnapshot(),
	})); err != nil {
		t.Fatalf("ImportSnapshot: %v", err)
	}

	gotObj, err := dst.adapter.ObjectiveRepository().GetByID(ctx, wsID, objID)
	if err != nil || gotObj.GitBranch != "feat/obj-branch" {
		t.Fatalf("imported objective GitBranch=%q err=%v, want feat/obj-branch", gotObj.GitBranch, err)
	}
	gotTask, err := dst.adapter.TaskRepository().GetByID(ctx, wsID, taskID)
	if err != nil || gotTask.GitBranch != "feat/task-branch" {
		t.Fatalf("imported task GitBranch=%q err=%v, want feat/task-branch", gotTask.GitBranch, err)
	}
	gotQ, err := dst.adapter.QuestionRepository().GetByID(ctx, wsID, qID)
	if err != nil || gotQ.GitBranch != "feat/q-branch" {
		t.Fatalf("imported question GitBranch=%q err=%v, want feat/q-branch", gotQ.GitBranch, err)
	}
}
