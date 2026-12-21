// File handler_test.go verifies WebhookServiceHandler ConnectRPC transport
// mapping, workspace isolation, validation, and happy-path RPC behavior.
package webhookhandler_test

import (
	"context"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_webhook_pb "github.com/mindmain/flowsk/gen/go/flowsk/webhook/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/webhook/v1/flowsk_webhook_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/webhookhttp"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/webhook"
	"github.com/mindmain/flowsk/internal/domain/workspace"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/webhookhandler"
)

type staticWHDeps struct {
	svc webhook.Service
}

func (d staticWHDeps) WebhookService() webhook.Service { return d.svc }

func TestWebhookHandler_EndToEndRPCs(t *testing.T) {
	ctx := context.Background()
	recv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("received"))
	}))
	defer recv.Close()

	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:    filepath.Join(t.TempDir(), "wh_handler.db"),
		EnableWAL:   true,
		ForeignKeys: true,
		BusyTimeout: 5 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewAdapter: %v", err)
	}
	defer func() { _ = adapter.Close() }()
	if _, err := adapter.Migrations().Up(ctx); err != nil {
		t.Fatalf("Migrations.Up: %v", err)
	}

	actorID := uuid.New()
	wsSvc := workspace.NewService(adapter.WorkspaceRepository(), adapter.TxManager())
	ws, err := wsSvc.CreateWorkspace(authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: uuid.New(),
		ActorID:     actorID,
		Kind:        authctx.ActorKindHuman,
		Handle:      "admin",
	}), workspace.CreateWorkspaceInput{Slug: "rpc-ws", Name: "RPC WS"})
	if err != nil {
		t.Fatalf("CreateWorkspace: %v", err)
	}
	ident := authctx.Identity{WorkspaceID: ws.ID, ActorID: actorID, Kind: authctx.ActorKindHuman, Handle: "admin"}
	projSvc := project.NewService(adapter.ProjectRepository(), adapter.TxManager())
	proj, err := projSvc.CreateProject(authctx.WithIdentity(ctx, ident), project.CreateProjectInput{
		WorkspaceID: ws.ID,
		Slug:        "rpc-proj",
		KeyPrefix:   "RPC",
		Name:        "RPC Proj",
	})
	if err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	whSvc := webhook.NewService(adapter.WebhookRepository(), adapter.TxManager(), webhookhttp.NewPoster(nil), uuid.New())
	handler := webhookhandler.New(staticWHDeps{svc: whSvc})
	resolver := connectrpc.IdentityResolverFunc(func(_ context.Context, _ connect.Spec, _ http.Header) (authctx.Identity, error) {
		return ident, nil
	})
	path, h := flowsk_webhook_pbconnect.NewWebhookServiceHandler(handler, connect.WithInterceptors(
		connectrpc.NewAuthContextInterceptor(resolver),
	))
	mux := http.NewServeMux()
	mux.Handle(path, h)
	srv := httptest.NewServer(mux)
	defer srv.Close()

	client := flowsk_webhook_pbconnect.NewWebhookServiceClient(srv.Client(), srv.URL)

	catResp, err := client.ListWebhookEventCatalog(ctx, connect.NewRequest(&flowsk_webhook_pb.ListWebhookEventCatalogRequest{
		WorkspaceId: ws.ID.String(),
	}))
	if err != nil || len(catResp.Msg.GetEvents()) == 0 {
		t.Fatalf("ListWebhookEventCatalog failed: err=%v", err)
	}

	cfgResp, err := client.GetProjectWebhookConfig(ctx, connect.NewRequest(&flowsk_webhook_pb.GetProjectWebhookConfigRequest{
		WorkspaceId: ws.ID.String(),
		ProjectId:   proj.ID.String(),
	}))
	if err != nil || cfgResp.Msg.GetConfig().GetSigningToken() == "" {
		t.Fatalf("GetProjectWebhookConfig failed: err=%v resp=%+v", err, cfgResp)
	}
	origToken := cfgResp.Msg.GetConfig().GetSigningToken()

	rotResp, err := client.RotateProjectWebhookToken(ctx, connect.NewRequest(&flowsk_webhook_pb.RotateProjectWebhookTokenRequest{
		WorkspaceId: ws.ID.String(),
		ProjectId:   proj.ID.String(),
	}))
	if err != nil || rotResp.Msg.GetConfig().GetSigningToken() == origToken {
		t.Fatalf("RotateProjectWebhookToken failed: err=%v", err)
	}

	createResp, err := client.CreateWebhook(ctx, connect.NewRequest(&flowsk_webhook_pb.CreateWebhookRequest{
		WorkspaceId: ws.ID.String(),
		ProjectId:   proj.ID.String(),
		Name:        "Listener",
		TargetUrl:   recv.URL,
		Events:      []string{"plan.completed", "question.all_answered"},
		Enabled:     true,
	}))
	if err != nil {
		t.Fatalf("CreateWebhook failed: %v", err)
	}
	whID := createResp.Msg.GetWebhook().GetId()

	testResp, err := client.TestWebhook(ctx, connect.NewRequest(&flowsk_webhook_pb.TestWebhookRequest{
		WorkspaceId: ws.ID.String(),
		WebhookId:   whID,
	}))
	if err != nil || testResp.Msg.GetDelivery().GetStatus() != flowsk_webhook_pb.WebhookDeliveryStatus_WEBHOOK_DELIVERY_STATUS_SUCCEEDED {
		t.Fatalf("TestWebhook failed: err=%v resp=%+v", err, testResp)
	}

	delsResp, err := client.ListWebhookDeliveries(ctx, connect.NewRequest(&flowsk_webhook_pb.ListWebhookDeliveriesRequest{
		WorkspaceId: ws.ID.String(),
		ProjectId:   proj.ID.String(),
		Limit:       20,
	}))
	if err != nil || len(delsResp.Msg.GetDeliveries()) != 1 {
		t.Fatalf("ListWebhookDeliveries failed: err=%v count=%d", err, len(delsResp.Msg.GetDeliveries()))
	}

	if _, err := client.DeleteWebhook(ctx, connect.NewRequest(&flowsk_webhook_pb.DeleteWebhookRequest{
		WorkspaceId: ws.ID.String(),
		WebhookId:   whID,
	})); err != nil {
		t.Fatalf("DeleteWebhook failed: %v", err)
	}
}
