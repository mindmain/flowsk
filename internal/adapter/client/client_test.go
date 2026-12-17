// Package client_test verifies ConnectRPC client provider construction, narrow DI
// provider interfaces, URL validation, outbound authentication/identity header
// injection, and live HTTP roundtrips against httptest.NewServer.
package client_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"

	questionpb "github.com/mindmain/flowsk/gen/go/flowsk/question/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/question/v1/flowsk_question_pbconnect"
	syncpb "github.com/mindmain/flowsk/gen/go/flowsk/sync/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/sync/v1/flowsk_sync_pbconnect"
	workspacepb "github.com/mindmain/flowsk/gen/go/flowsk/workspace/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/workspace/v1/flowsk_workspace_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/client"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
)

type stubWorkspaceHandler struct {
	flowsk_workspace_pbconnect.UnimplementedWorkspaceServiceHandler

	mu          sync.Mutex
	lastHeaders http.Header
}

func (h *stubWorkspaceHandler) GetWorkspace(
	_ context.Context,
	req *connect.Request[workspacepb.GetWorkspaceRequest],
) (*connect.Response[workspacepb.GetWorkspaceResponse], error) {
	h.mu.Lock()
	h.lastHeaders = req.Header().Clone()
	h.mu.Unlock()

	return connect.NewResponse(&workspacepb.GetWorkspaceResponse{
		Workspace: &workspacepb.Workspace{
			Id:   req.Msg.GetWorkspaceId(),
			Slug: "acme-remote",
			Name: "Acme Remote Workspace",
		},
	}), nil
}

func (h *stubWorkspaceHandler) capturedHeaders() http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastHeaders.Clone()
}

type stubQuestionHandler struct {
	flowsk_question_pbconnect.UnimplementedQuestionServiceHandler

	mu          sync.Mutex
	lastHeaders http.Header
}

func (h *stubQuestionHandler) GetQuestion(
	_ context.Context,
	req *connect.Request[questionpb.GetQuestionRequest],
) (*connect.Response[questionpb.GetQuestionResponse], error) {
	h.mu.Lock()
	h.lastHeaders = req.Header().Clone()
	h.mu.Unlock()

	return connect.NewResponse(&questionpb.GetQuestionResponse{
		Question: &questionpb.Question{
			Id:             req.Msg.GetQuestionId(),
			WorkspaceId:    req.Msg.GetWorkspaceId(),
			Identifier:     "FLW-Q1",
			SequenceNumber: 1,
			Title:          "Should QuestionService route through ConnectRPC?",
			Status:         questionpb.QuestionStatus_QUESTION_STATUS_OPEN,
			PriorityRank:   1,
			AskedByActorId: req.Msg.GetActorId(),
		},
	}), nil
}

func (h *stubQuestionHandler) capturedHeaders() http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastHeaders.Clone()
}

type stubSyncHandler struct {
	flowsk_sync_pbconnect.UnimplementedSyncServiceHandler

	mu          sync.Mutex
	instanceID  string
	lastHeaders http.Header
}

func (h *stubSyncHandler) GetInstanceInfo(
	_ context.Context,
	req *connect.Request[syncpb.GetInstanceInfoRequest],
) (*connect.Response[syncpb.GetInstanceInfoResponse], error) {
	h.mu.Lock()
	h.lastHeaders = req.Header().Clone()
	instanceID := h.instanceID
	h.mu.Unlock()

	return connect.NewResponse(&syncpb.GetInstanceInfoResponse{
		InstanceId:    instanceID,
		ServerVersion: "v1.2.0-stub",
		Counts: &syncpb.InstanceEntityCounts{
			Workspaces: 1,
			Projects:   2,
		},
	}), nil
}

func (h *stubSyncHandler) capturedHeaders() http.Header {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.lastHeaders.Clone()
}

// TestProvider_ClientsAndHeaderInjectionLiveRoundtrip verifies that NewProvider
// initializes all 8 ConnectRPC service clients, injects configured X-Flowsk-* and
// Authorization Bearer headers, and executes live RPC roundtrips against httptest.NewServer.
func TestProvider_ClientsAndHeaderInjectionLiveRoundtrip(t *testing.T) {
	t.Parallel()

	handler := &stubWorkspaceHandler{}
	qHandler := &stubQuestionHandler{}
	syncInstanceID := uuid.New().String()
	syncHandler := &stubSyncHandler{instanceID: syncInstanceID}
	mux := http.NewServeMux()
	path, h := flowsk_workspace_pbconnect.NewWorkspaceServiceHandler(handler)
	mux.Handle(path, h)
	qPath, qH := flowsk_question_pbconnect.NewQuestionServiceHandler(qHandler)
	mux.Handle(qPath, qH)
	sPath, sH := flowsk_sync_pbconnect.NewSyncServiceHandler(syncHandler)
	mux.Handle(sPath, sH)

	srv := httptest.NewServer(mux)
	defer srv.Close()

	wsID := uuid.New().String()
	actorID := uuid.New().String()
	questionID := uuid.New().String()

	provider := client.NewProvider(client.Config{
		BaseURL:     srv.URL + "/",
		Timeout:     5 * time.Second,
		WorkspaceID: wsID,
		ActorID:     actorID,
		ActorKind:   "agent",
		ActorHandle: "agent-alpha",
		AuthToken:   "secret-rpc-token-123",
		HTTPClient:  srv.Client(),
	})

	if provider.BaseURL() != srv.URL {
		t.Fatalf("expected trailing slash trimmed in BaseURL %q, got %q", srv.URL, provider.BaseURL())
	}
	if provider.WorkspaceClient() == nil ||
		provider.ProjectClient() == nil ||
		provider.ObjectiveClient() == nil ||
		provider.TaskClient() == nil ||
		provider.QuestionClient() == nil ||
		provider.LanguageClient() == nil ||
		provider.AuditClient() == nil ||
		provider.SyncClient() == nil {
		t.Fatal("expected all 8 ConnectRPC service clients initialized non-nil")
	}

	var qp client.QuestionClientProvider = provider
	var sp client.SyncClientProvider = provider
	var cp client.ClientProvider = provider
	if qp.QuestionClient() == nil || cp.QuestionClient() == nil {
		t.Fatal("expected QuestionClientProvider and ClientProvider to return non-nil QuestionClient")
	}
	if sp.SyncClient() == nil || cp.SyncClient() == nil {
		t.Fatal("expected SyncClientProvider and ClientProvider to return non-nil SyncClient")
	}

	resp, err := provider.WorkspaceClient().GetWorkspace(
		context.Background(),
		connect.NewRequest(&workspacepb.GetWorkspaceRequest{WorkspaceId: wsID}),
	)
	if err != nil {
		t.Fatalf("live GetWorkspace roundtrip failed: %v", err)
	}
	if resp.Msg.GetWorkspace().GetSlug() != "acme-remote" {
		t.Fatalf("unexpected workspace slug: %q", resp.Msg.GetWorkspace().GetSlug())
	}

	qResp, err := provider.QuestionClient().GetQuestion(
		context.Background(),
		connect.NewRequest(&questionpb.GetQuestionRequest{
			WorkspaceId: wsID,
			ActorId:     actorID,
			QuestionId:  questionID,
		}),
	)
	if err != nil {
		t.Fatalf("live GetQuestion roundtrip failed: %v", err)
	}
	if qResp.Msg.GetQuestion().GetIdentifier() != "FLW-Q1" {
		t.Fatalf("unexpected question identifier: %q", qResp.Msg.GetQuestion().GetIdentifier())
	}

	sResp, err := provider.SyncClient().GetInstanceInfo(
		context.Background(),
		connect.NewRequest(&syncpb.GetInstanceInfoRequest{}),
	)
	if err != nil {
		t.Fatalf("live GetInstanceInfo roundtrip failed: %v", err)
	}
	if sResp.Msg.GetInstanceId() != syncInstanceID || sResp.Msg.GetCounts().GetProjects() != 2 {
		t.Fatalf("unexpected SyncClient GetInstanceInfo response: %+v", sResp.Msg)
	}

	for svc, gotHeaders := range map[string]http.Header{
		"WorkspaceService": handler.capturedHeaders(),
		"QuestionService":  qHandler.capturedHeaders(),
		"SyncService":      syncHandler.capturedHeaders(),
	} {
		if got := gotHeaders.Get(client.HeaderWorkspaceID); got != wsID {
			t.Fatalf("%s: expected %s=%q, got %q", svc, client.HeaderWorkspaceID, wsID, got)
		}
		if got := gotHeaders.Get(client.HeaderActorID); got != actorID {
			t.Fatalf("%s: expected %s=%q, got %q", svc, client.HeaderActorID, actorID, got)
		}
		if got := gotHeaders.Get(client.HeaderActorKind); got != "agent" {
			t.Fatalf("%s: expected %s=%q, got %q", svc, client.HeaderActorKind, "agent", got)
		}
		if got := gotHeaders.Get(client.HeaderActorHandle); got != "agent-alpha" {
			t.Fatalf("%s: expected %s=%q, got %q", svc, client.HeaderActorHandle, "agent-alpha", got)
		}
		if got := gotHeaders.Get(client.HeaderAuthorization); got != "Bearer secret-rpc-token-123" {
			t.Fatalf("%s: expected %s=%q, got %q", svc, client.HeaderAuthorization, "Bearer secret-rpc-token-123", got)
		}
	}
}

// TestProvider_AuthCtxIdentityPropagation verifies that an authctx.Identity
// bound on context.Context propagates X-Flowsk-* headers on outbound calls
// across both WorkspaceClient and QuestionClient.
func TestProvider_AuthCtxIdentityPropagation(t *testing.T) {
	t.Parallel()

	handler := &stubWorkspaceHandler{}
	qHandler := &stubQuestionHandler{}
	mux := http.NewServeMux()
	path, h := flowsk_workspace_pbconnect.NewWorkspaceServiceHandler(handler)
	mux.Handle(path, h)
	qPath, qH := flowsk_question_pbconnect.NewQuestionServiceHandler(qHandler)
	mux.Handle(qPath, qH)

	srv := httptest.NewServer(mux)
	defer srv.Close()

	provider := client.NewProvider(client.Config{
		BaseURL:    srv.URL,
		AuthToken:  "Bearer ctx-token-abc",
		HTTPClient: srv.Client(),
	})

	id := authctx.Identity{
		WorkspaceID: uuid.New(),
		ActorID:     uuid.New(),
		Kind:        authctx.ActorKindHuman,
		Handle:      "mario",
	}
	ctx := authctx.WithIdentity(context.Background(), id)

	_, err := provider.WorkspaceClient().GetWorkspace(
		ctx,
		connect.NewRequest(&workspacepb.GetWorkspaceRequest{WorkspaceId: id.WorkspaceID.String()}),
	)
	if err != nil {
		t.Fatalf("GetWorkspace with authctx.Identity failed: %v", err)
	}

	_, err = provider.QuestionClient().GetQuestion(
		ctx,
		connect.NewRequest(&questionpb.GetQuestionRequest{
			WorkspaceId: id.WorkspaceID.String(),
			ActorId:     id.ActorID.String(),
			QuestionId:  uuid.New().String(),
		}),
	)
	if err != nil {
		t.Fatalf("GetQuestion with authctx.Identity failed: %v", err)
	}

	for svc, gotHeaders := range map[string]http.Header{
		"WorkspaceService": handler.capturedHeaders(),
		"QuestionService":  qHandler.capturedHeaders(),
	} {
		if got := gotHeaders.Get(client.HeaderWorkspaceID); got != id.WorkspaceID.String() {
			t.Fatalf("%s: expected context WorkspaceID %q, got %q", svc, id.WorkspaceID, got)
		}
		if got := gotHeaders.Get(client.HeaderActorID); got != id.ActorID.String() {
			t.Fatalf("%s: expected context ActorID %q, got %q", svc, id.ActorID, got)
		}
		if got := gotHeaders.Get(client.HeaderActorKind); got != "human" {
			t.Fatalf("%s: expected context ActorKind %q, got %q", svc, "human", got)
		}
		if got := gotHeaders.Get(client.HeaderActorHandle); got != "mario" {
			t.Fatalf("%s: expected context ActorHandle %q, got %q", svc, "mario", got)
		}
		if got := gotHeaders.Get(client.HeaderAuthorization); got != "Bearer ctx-token-abc" {
			t.Fatalf("%s: expected Authorization %q, got %q", svc, "Bearer ctx-token-abc", got)
		}
	}
}

// TestValidateBaseURLAndNewValidatedProvider verifies URL scheme/host validation
// and rejection of local filesystem paths or unsupported schemes.
func TestValidateBaseURLAndNewValidatedProvider(t *testing.T) {
	t.Parallel()

	validCases := map[string]string{
		"http://127.0.0.1:8080/":                 "http://127.0.0.1:8080",
		"https://flowsk.example.com:8443/api///": "https://flowsk.example.com:8443/api",
	}
	for raw, want := range validCases {
		got, err := client.ValidateBaseURL(raw)
		if err != nil {
			t.Fatalf("ValidateBaseURL(%q) unexpected error: %v", raw, err)
		}
		if got != want {
			t.Fatalf("ValidateBaseURL(%q) = %q, want %q", raw, got, want)
		}
	}

	invalidCases := []string{
		"",
		"   ",
		"ftp://example.com:21",
		"file:///Users/mario/Desktop/repo",
		"/Users/mario/Desktop/repo",
		"http://",
		"https:///missing-host",
	}
	for _, bad := range invalidCases {
		if _, err := client.ValidateBaseURL(bad); !errors.Is(err, errs.ErrValidation) {
			t.Fatalf("ValidateBaseURL(%q) expected ErrValidation, got %v", bad, err)
		}
	}

	if _, err := client.NewValidatedProvider(client.Config{BaseURL: "file:///tmp/flowsk.sock"}); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("NewValidatedProvider expected ErrValidation for file:// URL, got %v", err)
	}

	defaultProv, err := client.NewValidatedProvider(client.Config{})
	if err != nil {
		t.Fatalf("NewValidatedProvider with empty BaseURL should default to DefaultBaseURL, got error: %v", err)
	}
	if defaultProv.BaseURL() != client.DefaultBaseURL {
		t.Fatalf("expected BaseURL %q, got %q", client.DefaultBaseURL, defaultProv.BaseURL())
	}
}

// TestNewProvider_HonorsConfigTimeoutWithoutMutatingCallerHTTPClient verifies that
// passing a custom *http.Client with Timeout==0 applies cfg.Timeout to a shallow copy
// without mutating the caller's *http.Client struct.
func TestNewProvider_HonorsConfigTimeoutWithoutMutatingCallerHTTPClient(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(250 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	callerClient := &http.Client{
		Transport: srv.Client().Transport,
		Timeout:   0,
	}
	prov := client.NewProvider(client.Config{
		BaseURL:    srv.URL,
		Timeout:    40 * time.Millisecond,
		HTTPClient: callerClient,
	})
	if callerClient.Timeout != 0 {
		t.Fatalf("caller http.Client.Timeout was mutated to %s; want 0", callerClient.Timeout)
	}

	_, err := prov.WorkspaceClient().GetWorkspace(
		context.Background(),
		connect.NewRequest(&workspacepb.GetWorkspaceRequest{WorkspaceId: uuid.New().String()}),
	)
	if err == nil {
		t.Fatal("expected request to time out via cfg.Timeout on cloned http.Client")
	}
}
