// File handler_test.go tests TrackerServiceHandler over ConnectRPC across all 10 RPCs,
// secret redaction, SyncNotificationHook dispatching, and workspace ownership enforcement.
package trackerhandler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_tracker_pb "github.com/mindmain/flowsk/gen/go/flowsk/tracker/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/tracker/v1/flowsk_tracker_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/clickup"
	"github.com/mindmain/flowsk/internal/adapter/clickup/clickuptest"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/workspace"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/trackerhandler"
)

type fakeTrackerSvcDeps struct {
	svc tracker.Service
}

func (f fakeTrackerSvcDeps) TrackerService() tracker.Service {
	return f.svc
}

func TestTrackerHandler_EndToEndConnectRPCRoundTripAndSecretRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    filepath.Join(t.TempDir(), "flowsk.db"),
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
		Synchronous: sqlite.SynchronousNormal,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations().Up: %v", err)
	}

	wsID := uuid.New()
	actorID := uuid.New()
	projID := uuid.New()
	if err := adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		wRepo := adapter.WorkspaceRepository().WithScope(scope)
		if err := wRepo.Create(txCtx, workspace.Workspace{ID: wsID, Slug: "trk-rpc", Name: "Tracker RPC"}); err != nil {
			return err
		}
		if err := wRepo.UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: wsID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "rpc-op",
			DisplayName: "RPC Op",
			Role:        workspace.MemberRoleOwner,
		}); err != nil {
			return err
		}
		return adapter.ProjectRepository().WithScope(scope).Create(txCtx, project.Project{
			ID:          projID,
			WorkspaceID: wsID,
			Slug:        "core",
			KeyPrefix:   "CORE",
			Name:        "Core",
			Status:      project.StatusActive,
			CreatedBy:   actorID,
		})
	}); err != nil {
		t.Fatalf("seed db: %v", err)
	}

	projSvc := project.NewService(adapter.ProjectRepository(), adapter.TxManager())
	keyAlloc := task.KeyAllocatorFunc(func(allocCtx context.Context, scope tx.Scope, wID, pID uuid.UUID) (string, error) {
		prefix, seq, seqErr := adapter.ProjectRepository().WithScope(scope).NextTaskSequence(allocCtx, wID, pID)
		if seqErr != nil {
			return "", seqErr
		}
		return prefix + "-" + time.Now().Format("150405") + string(rune('0'+seq)), nil
	})
	taskSvc := task.NewServiceWithKeyAllocator(adapter.TaskRepository(), adapter.TxManager(), keyAlloc)

	cuSrv := clickuptest.NewServer()
	defer cuSrv.Close()
	cuClient := clickup.NewClient(clickup.Config{})
	trkSvc := tracker.NewService(adapter.TrackerRepository(), taskSvc, projSvc, adapter.TxManager(), tracker.NewRegistry(cuClient))

	var hook1Calls, hook2Calls atomic.Int32
	handler := trackerhandler.New(
		fakeTrackerSvcDeps{svc: trkSvc},
		nil,
		func(wID uuid.UUID, sum tracker.SyncRunSummary) {
			if wID == wsID && !sum.DryRun && sum.Created > 0 {
				hook1Calls.Add(1)
			}
		},
		func(wID uuid.UUID, sum tracker.SyncRunSummary) {
			if wID == wsID && !sum.DryRun && sum.Created > 0 {
				hook2Calls.Add(1)
			}
		},
	)
	validator, err := connectrpc.NewProtoValidator()
	if err != nil {
		t.Fatalf("NewProtoValidator: %v", err)
	}
	resolver := connectrpc.IdentityResolverFunc(func(_ context.Context, _ connect.Spec, _ http.Header) (authctx.Identity, error) {
		return authctx.Identity{
			WorkspaceID: wsID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindHuman,
			Handle:      "rpc-op",
		}, nil
	})
	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{Tracker: handler},
		connect.WithInterceptors(
			connectrpc.NewAuthContextInterceptor(resolver),
			connectrpc.NewValidationInterceptor(validator),
		),
	)
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	client := flowsk_tracker_pbconnect.NewTrackerServiceClient(httpSrv.Client(), httpSrv.URL)

	// 1. protovalidate rejects invalid poll_interval_seconds = 30.
	_, err = client.UpsertConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.UpsertConnectionRequest{
		WorkspaceId:         wsID.String(),
		Provider:            flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		ApiToken:            clickuptest.DefaultToken,
		ApiBaseUrl:          cuSrv.BaseURL(),
		Enabled:             true,
		PollIntervalSeconds: 30,
	}))
	if connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("expected CodeInvalidArgument for poll_interval_seconds=30, got %v", err)
	}

	// 2. Valid UpsertConnection returns redacted hint only; GetConnection and ListConnections preserve redaction.
	upResp, err := client.UpsertConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.UpsertConnectionRequest{
		WorkspaceId:         wsID.String(),
		Provider:            flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		DisplayName:         "ClickUp",
		ApiToken:            clickuptest.DefaultToken,
		ApiBaseUrl:          cuSrv.BaseURL(),
		Enabled:             true,
		PollIntervalSeconds: 60,
	}))
	if err != nil {
		t.Fatalf("UpsertConnection: %v", err)
	}
	if !upResp.Msg.GetConnection().GetHasApiToken() || upResp.Msg.GetConnection().GetApiTokenHint() != "pk_...EF99" {
		t.Fatalf("unexpected redacted connection: %+v", upResp.Msg.GetConnection())
	}

	getResp, err := client.GetConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.GetConnectionRequest{
		WorkspaceId: wsID.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil || getResp.Msg.GetConnection().GetDisplayName() != "ClickUp" || getResp.Msg.GetConnection().GetApiTokenHint() != "pk_...EF99" {
		t.Fatalf("GetConnection: %+v (err=%v)", getResp, err)
	}
	if strings.Contains(getResp.Msg.GetConnection().String(), clickuptest.DefaultToken) {
		t.Fatal("GetConnection leaked raw API token")
	}

	listConnResp, err := client.ListConnections(ctx, connect.NewRequest(&flowsk_tracker_pb.ListConnectionsRequest{
		WorkspaceId: wsID.String(),
	}))
	if err != nil || len(listConnResp.Msg.GetConnections()) != 1 || listConnResp.Msg.GetConnections()[0].GetApiTokenHint() != "pk_...EF99" {
		t.Fatalf("ListConnections: %+v (err=%v)", listConnResp, err)
	}

	// 3. TestConnection + DiscoverHierarchy + UpsertProjectBinding (create & update) + ListProjectBindings.
	testResp, err := client.TestConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.TestConnectionRequest{
		WorkspaceId: wsID.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil || !testResp.Msg.GetOk() || len(testResp.Msg.GetTeams()) != 1 {
		t.Fatalf("TestConnection: %+v (err=%v)", testResp, err)
	}
	hierResp, err := client.DiscoverHierarchy(ctx, connect.NewRequest(&flowsk_tracker_pb.DiscoverHierarchyRequest{
		WorkspaceId: wsID.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil || len(hierResp.Msg.GetHierarchy().GetTeams()) != 1 {
		t.Fatalf("DiscoverHierarchy: %+v (err=%v)", hierResp, err)
	}
	bindResp, err := client.UpsertProjectBinding(ctx, connect.NewRequest(&flowsk_tracker_pb.UpsertProjectBindingRequest{
		WorkspaceId:    wsID.String(),
		ProjectId:      projID.String(),
		Provider:       flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		ExternalListId: "list-core",
		SyncDirection:  flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS,
		StatusMapping: &flowsk_tracker_pb.TrackerStatusMapping{
			PullMap: map[string]string{"to do": "ready"},
			PushMap: map[string]string{"done": "complete"},
		},
		Enabled: true,
	}))
	if err != nil || bindResp.Msg.GetBinding().GetExternalListId() != "list-core" {
		t.Fatalf("UpsertProjectBinding: %+v (err=%v)", bindResp, err)
	}
	if bindResp.Msg.GetBinding().GetStatusMapping().GetPullMap()["to do"] != "ready" ||
		bindResp.Msg.GetBinding().GetStatusMapping().GetPushMap()["done"] != "complete" {
		t.Fatalf("unexpected status mapping round-trip: %+v", bindResp.Msg.GetBinding().GetStatusMapping())
	}

	// Folder-scoped binding (empty external_list_id, non-empty external_folder_id) must pass validation and round-trip.
	autoArch := true
	folderBindResp, err := client.UpsertProjectBinding(ctx, connect.NewRequest(&flowsk_tracker_pb.UpsertProjectBindingRequest{
		WorkspaceId:         wsID.String(),
		ProjectId:           projID.String(),
		Provider:            flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		ScopeKind:           flowsk_tracker_pb.TrackerBindingScope_TRACKER_BINDING_SCOPE_FOLDER,
		ExternalFolderId:    "folder-sprints",
		ExternalFolderName:  "Sprints",
		SyncDirection:       flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS,
		AutoArchiveUpstream: &autoArch,
		Enabled:             true,
	}))
	if err != nil || folderBindResp.Msg.GetBinding().GetScopeKind() != flowsk_tracker_pb.TrackerBindingScope_TRACKER_BINDING_SCOPE_FOLDER ||
		!folderBindResp.Msg.GetBinding().GetAutoArchiveUpstream() ||
		folderBindResp.Msg.GetBinding().GetExternalFolderId() != "folder-sprints" {
		t.Fatalf("UpsertProjectBinding(folder): %+v (err=%v)", folderBindResp, err)
	}
	if _, err := client.DeleteProjectBinding(ctx, connect.NewRequest(&flowsk_tracker_pb.DeleteProjectBindingRequest{
		WorkspaceId: wsID.String(),
		BindingId:   folderBindResp.Msg.GetBinding().GetId(),
	})); err != nil {
		t.Fatalf("DeleteProjectBinding(folder): %v", err)
	}

	bindingIDStr := bindResp.Msg.GetBinding().GetId()
	projIDStr := projID.String()
	listBindResp, err := client.ListProjectBindings(ctx, connect.NewRequest(&flowsk_tracker_pb.ListProjectBindingsRequest{
		WorkspaceId: wsID.String(),
		ProjectId:   &projIDStr,
	}))
	if err != nil || len(listBindResp.Msg.GetBindings()) != 1 || listBindResp.Msg.GetBindings()[0].GetId() != bindingIDStr {
		t.Fatalf("ListProjectBindings: %+v (err=%v)", listBindResp, err)
	}
	otherProjID := uuid.NewString()
	emptyBindResp, err := client.ListProjectBindings(ctx, connect.NewRequest(&flowsk_tracker_pb.ListProjectBindingsRequest{
		WorkspaceId: wsID.String(),
		ProjectId:   &otherProjID,
	}))
	if err != nil || len(emptyBindResp.Msg.GetBindings()) != 0 {
		t.Fatalf("ListProjectBindings(other project): %+v (err=%v)", emptyBindResp, err)
	}

	// 4. Dry-run TriggerSync must preview Created=2 without firing any SyncNotificationHook or persisting tasks.
	drySyncResp, err := client.TriggerSync(ctx, connect.NewRequest(&flowsk_tracker_pb.TriggerSyncRequest{
		WorkspaceId: wsID.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
		ProjectId:   &projIDStr,
		BindingId:   &bindingIDStr,
		DryRun:      true,
	}))
	if err != nil || !drySyncResp.Msg.GetSummary().GetDryRun() || drySyncResp.Msg.GetSummary().GetCreated() != 2 {
		t.Fatalf("TriggerSync(dry_run=true): %+v (err=%v)", drySyncResp, err)
	}
	if hook1Calls.Load() != 0 || hook2Calls.Load() != 0 {
		t.Fatalf("expected 0 hook invocations during dry_run sync, got hook1=%d hook2=%d", hook1Calls.Load(), hook2Calls.Load())
	}

	// 5. Live TriggerSync persists tasks and fires ALL registered non-nil hooks.
	syncResp, err := client.TriggerSync(ctx, connect.NewRequest(&flowsk_tracker_pb.TriggerSyncRequest{
		WorkspaceId: wsID.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil || syncResp.Msg.GetSummary().GetDryRun() || syncResp.Msg.GetSummary().GetCreated() != 2 {
		t.Fatalf("TriggerSync(dry_run=false): %+v (err=%v)", syncResp, err)
	}
	if hook1Calls.Load() != 1 || hook2Calls.Load() != 1 {
		t.Fatalf("expected all hooks to fire once on live sync, got hook1=%d hook2=%d", hook1Calls.Load(), hook2Calls.Load())
	}

	// 6. Second live TriggerSync with zero mutations must not re-fire hooks.
	noOpSyncResp, err := client.TriggerSync(ctx, connect.NewRequest(&flowsk_tracker_pb.TriggerSyncRequest{
		WorkspaceId: wsID.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil || noOpSyncResp.Msg.GetSummary().GetCreated() != 0 || noOpSyncResp.Msg.GetSummary().GetUpdated() != 0 {
		t.Fatalf("TriggerSync(no-op): %+v (err=%v)", noOpSyncResp, err)
	}
	if hook1Calls.Load() != 1 || hook2Calls.Load() != 1 {
		t.Fatalf("expected no additional hook calls on zero-mutation sync, got hook1=%d hook2=%d", hook1Calls.Load(), hook2Calls.Load())
	}

	// 7. DeleteProjectBinding and DeleteConnection complete clean teardown.
	delBindResp, err := client.DeleteProjectBinding(ctx, connect.NewRequest(&flowsk_tracker_pb.DeleteProjectBindingRequest{
		WorkspaceId: wsID.String(),
		BindingId:   bindingIDStr,
	}))
	if err != nil || !delBindResp.Msg.GetDeleted() {
		t.Fatalf("DeleteProjectBinding: %+v (err=%v)", delBindResp, err)
	}
	afterDelBindList, err := client.ListProjectBindings(ctx, connect.NewRequest(&flowsk_tracker_pb.ListProjectBindingsRequest{
		WorkspaceId: wsID.String(),
	}))
	if err != nil || len(afterDelBindList.Msg.GetBindings()) != 0 {
		t.Fatalf("ListProjectBindings after delete: %+v (err=%v)", afterDelBindList, err)
	}

	delConnResp, err := client.DeleteConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.DeleteConnectionRequest{
		WorkspaceId: wsID.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if err != nil || !delConnResp.Msg.GetDeleted() {
		t.Fatalf("DeleteConnection: %+v (err=%v)", delConnResp, err)
	}
	_, err = client.GetConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.GetConnectionRequest{
		WorkspaceId: wsID.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	}))
	if connect.CodeOf(err) != connect.CodeNotFound {
		t.Fatalf("GetConnection after delete code = %v, want CodeNotFound (err=%v)", connect.CodeOf(err), err)
	}
}

type spyTrackerService struct {
	calls atomic.Int32
}

func (s *spyTrackerService) GetConnection(context.Context, uuid.UUID, tracker.ProviderKind) (tracker.ConnectionSummary, error) {
	s.calls.Add(1)
	return tracker.ConnectionSummary{}, nil
}

func (s *spyTrackerService) GetConnectionByID(context.Context, uuid.UUID, uuid.UUID) (tracker.ConnectionSummary, error) {
	s.calls.Add(1)
	return tracker.ConnectionSummary{}, nil
}

func (s *spyTrackerService) ListConnections(context.Context, uuid.UUID) ([]tracker.ConnectionSummary, error) {
	s.calls.Add(1)
	return nil, nil
}

func (s *spyTrackerService) UpsertConnection(context.Context, tracker.UpsertConnectionInput) (tracker.ConnectionSummary, error) {
	s.calls.Add(1)
	return tracker.ConnectionSummary{}, nil
}

func (s *spyTrackerService) DeleteConnection(context.Context, uuid.UUID, tracker.ProviderKind) (bool, error) {
	s.calls.Add(1)
	return false, nil
}

func (s *spyTrackerService) DeleteConnectionByID(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	s.calls.Add(1)
	return false, nil
}

func (s *spyTrackerService) TestConnection(context.Context, tracker.TestConnectionInput) (tracker.TestConnectionResult, error) {
	s.calls.Add(1)
	return tracker.TestConnectionResult{}, nil
}

func (s *spyTrackerService) DiscoverHierarchy(context.Context, tracker.DiscoverHierarchyInput) (tracker.ExternalHierarchy, error) {
	s.calls.Add(1)
	return tracker.ExternalHierarchy{}, nil
}

func (s *spyTrackerService) ListProjectBindings(context.Context, uuid.UUID, *uuid.UUID) ([]tracker.ProjectBinding, error) {
	s.calls.Add(1)
	return nil, nil
}

func (s *spyTrackerService) UpsertProjectBinding(context.Context, tracker.UpsertProjectBindingInput) (tracker.ProjectBinding, error) {
	s.calls.Add(1)
	return tracker.ProjectBinding{}, nil
}

func (s *spyTrackerService) DeleteProjectBinding(context.Context, uuid.UUID, uuid.UUID) (bool, error) {
	s.calls.Add(1)
	return false, nil
}

func (s *spyTrackerService) TriggerSync(context.Context, tracker.TriggerSyncInput) (tracker.TriggerSyncResult, error) {
	s.calls.Add(1)
	return tracker.TriggerSyncResult{}, nil
}

func (s *spyTrackerService) PublishQuestionComment(context.Context, tracker.PublishQuestionCommentInput) (tracker.PublishQuestionCommentResult, error) {
	s.calls.Add(1)
	return tracker.PublishQuestionCommentResult{}, nil
}

func (s *spyTrackerService) SyncQuestionReplies(context.Context, tracker.SyncQuestionRepliesInput) (tracker.SyncQuestionRepliesResult, error) {
	s.calls.Add(1)
	return tracker.SyncQuestionRepliesResult{}, nil
}

func TestTrackerHandler_WorkspaceOwnershipAndEdgeGuards(t *testing.T) {
	t.Parallel()

	callerWS := uuid.New()
	foreignWS := uuid.New()
	actorID := uuid.New()
	projID := uuid.New()
	bindingID := uuid.New()

	spy := &spyTrackerService{}
	handler := trackerhandler.New(fakeTrackerSvcDeps{svc: spy})
	validator, err := connectrpc.NewProtoValidator()
	if err != nil {
		t.Fatalf("NewProtoValidator: %v", err)
	}
	resolver := connectrpc.IdentityResolverFunc(func(_ context.Context, _ connect.Spec, _ http.Header) (authctx.Identity, error) {
		return authctx.Identity{
			WorkspaceID: callerWS,
			ActorID:     actorID,
			Kind:        authctx.ActorKindAgent,
			Handle:      "cross-tenant-tester",
		}, nil
	})
	mux := connectrpc.NewMux(
		connectrpc.HandlerSet{Tracker: handler},
		connect.WithInterceptors(
			connectrpc.NewAuthContextInterceptor(resolver),
			connectrpc.NewValidationInterceptor(validator),
		),
	)
	httpSrv := httptest.NewServer(mux)
	defer httpSrv.Close()

	client := flowsk_tracker_pbconnect.NewTrackerServiceClient(httpSrv.Client(), httpSrv.URL)
	ctx := context.Background()

	crossTenantCases := []struct {
		name string
		call func() error
	}{
		{
			name: "GetConnection",
			call: func() error {
				_, cErr := client.GetConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.GetConnectionRequest{
					WorkspaceId: foreignWS.String(),
					Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
				}))
				return cErr
			},
		},
		{
			name: "ListConnections",
			call: func() error {
				_, cErr := client.ListConnections(ctx, connect.NewRequest(&flowsk_tracker_pb.ListConnectionsRequest{
					WorkspaceId: foreignWS.String(),
				}))
				return cErr
			},
		},
		{
			name: "UpsertConnection",
			call: func() error {
				_, cErr := client.UpsertConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.UpsertConnectionRequest{
					WorkspaceId: foreignWS.String(),
					Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
				}))
				return cErr
			},
		},
		{
			name: "DeleteConnection",
			call: func() error {
				_, cErr := client.DeleteConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.DeleteConnectionRequest{
					WorkspaceId: foreignWS.String(),
					Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
				}))
				return cErr
			},
		},
		{
			name: "TestConnection",
			call: func() error {
				_, cErr := client.TestConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.TestConnectionRequest{
					WorkspaceId: foreignWS.String(),
					Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
				}))
				return cErr
			},
		},
		{
			name: "DiscoverHierarchy",
			call: func() error {
				_, cErr := client.DiscoverHierarchy(ctx, connect.NewRequest(&flowsk_tracker_pb.DiscoverHierarchyRequest{
					WorkspaceId: foreignWS.String(),
					Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
				}))
				return cErr
			},
		},
		{
			name: "ListProjectBindings",
			call: func() error {
				_, cErr := client.ListProjectBindings(ctx, connect.NewRequest(&flowsk_tracker_pb.ListProjectBindingsRequest{
					WorkspaceId: foreignWS.String(),
				}))
				return cErr
			},
		},
		{
			name: "UpsertProjectBinding",
			call: func() error {
				_, cErr := client.UpsertProjectBinding(ctx, connect.NewRequest(&flowsk_tracker_pb.UpsertProjectBindingRequest{
					WorkspaceId:    foreignWS.String(),
					ProjectId:      projID.String(),
					Provider:       flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
					ExternalListId: "list-core",
					SyncDirection:  flowsk_tracker_pb.TrackerSyncDirection_TRACKER_SYNC_DIRECTION_PULL_ONLY,
				}))
				return cErr
			},
		},
		{
			name: "DeleteProjectBinding",
			call: func() error {
				_, cErr := client.DeleteProjectBinding(ctx, connect.NewRequest(&flowsk_tracker_pb.DeleteProjectBindingRequest{
					WorkspaceId: foreignWS.String(),
					BindingId:   bindingID.String(),
				}))
				return cErr
			},
		},
		{
			name: "TriggerSync",
			call: func() error {
				_, cErr := client.TriggerSync(ctx, connect.NewRequest(&flowsk_tracker_pb.TriggerSyncRequest{
					WorkspaceId: foreignWS.String(),
					Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
				}))
				return cErr
			},
		},
		{
			name: "PublishQuestionComment",
			call: func() error {
				_, cErr := client.PublishQuestionComment(ctx, connect.NewRequest(&flowsk_tracker_pb.PublishQuestionCommentRequest{
					WorkspaceId: foreignWS.String(),
					QuestionId:  bindingID.String(),
				}))
				return cErr
			},
		},
		{
			name: "SyncQuestionReplies",
			call: func() error {
				_, cErr := client.SyncQuestionReplies(ctx, connect.NewRequest(&flowsk_tracker_pb.SyncQuestionRepliesRequest{
					WorkspaceId: foreignWS.String(),
				}))
				return cErr
			},
		},
	}

	for _, tc := range crossTenantCases {
		if got := tc.call(); connect.CodeOf(got) != connect.CodePermissionDenied {
			t.Fatalf("%s cross-workspace call code = %v, want CodePermissionDenied (err=%v)", tc.name, connect.CodeOf(got), got)
		}
	}
	if spy.calls.Load() != 0 {
		t.Fatalf("expected transport ownership guard to reject all 12 RPCs before calling tracker.Service, got %d calls", spy.calls.Load())
	}

	// Uninitialized handler, nil request, and canceled context edge checks.
	uninit := trackerhandler.New(nil)
	if uninit.Service() != nil {
		t.Fatal("expected uninitialized handler.Service() == nil")
	}
	if _, err := uninit.GetConnection(ctx, connect.NewRequest(&flowsk_tracker_pb.GetConnectionRequest{
		WorkspaceId: callerWS.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	})); connect.CodeOf(err) != connect.CodeUnimplemented {
		t.Fatalf("uninitialized handler code = %v, want CodeUnimplemented", connect.CodeOf(err))
	}
	if _, err := handler.GetConnection(ctx, nil); connect.CodeOf(err) != connect.CodeInvalidArgument {
		t.Fatalf("nil request code = %v, want CodeInvalidArgument", connect.CodeOf(err))
	}
	canceledCtx, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := handler.GetConnection(canceledCtx, connect.NewRequest(&flowsk_tracker_pb.GetConnectionRequest{
		WorkspaceId: callerWS.String(),
		Provider:    flowsk_tracker_pb.TrackerProvider_TRACKER_PROVIDER_CLICKUP,
	})); connect.CodeOf(err) != connect.CodeCanceled {
		t.Fatalf("canceled context code = %v, want CodeCanceled", connect.CodeOf(err))
	}
}
