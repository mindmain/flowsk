// File server_mcp.go implements `cli.ServerRunner` (`flowsk serve`) and
// `cli.MCPRunner` (`flowsk mcp serve`), mounting all 9 ConnectRPC bounded
// contexts, volume layout locks, bearer/header identity resolution, and MCP
// stdio/HTTP tools (`flowsk_search`, `flowsk_execute`, `flowsk_language_guide`, `flowsk_digest`).
package app

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"reflect"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	"github.com/mindmain/flowsk/gen/go/flowsk/sync/v1/flowsk_sync_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/formatter"
	"github.com/mindmain/flowsk/internal/adapter/localpath"
	"github.com/mindmain/flowsk/internal/adapter/updatecheck"
	"github.com/mindmain/flowsk/internal/adapter/volume"
	"github.com/mindmain/flowsk/internal/adapter/webui"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/gitref"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/language"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/audithandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/languagehandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/objectivehandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/projecthandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/questionhandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/synchandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/taskhandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/trackerhandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/webhookhandler"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/workspacehandler"
	"github.com/mindmain/flowsk/internal/transport/mcp"
	"github.com/mindmain/flowsk/internal/version"
)

const (
	uiSessionCookieName        = "flowsk_ui_session"
	maxUIAuthRequestBodyKB     = 4096
	defaultShutdownGracePeriod = 15 * time.Second
)

// waitGroupWithTimeout waits for wg up to timeout, returning true when all
// tracked goroutines finish or false if the grace period expires first.
func waitGroupWithTimeout(wg *sync.WaitGroup, timeout time.Duration) bool {
	if wg == nil {
		return true
	}
	return waitFuncWithTimeout(wg.Wait, timeout)
}

// waitFuncWithTimeout runs waitFn in a goroutine and waits at most timeout
// using a cleanly stopped timer.
func waitFuncWithTimeout(waitFn func(), timeout time.Duration) bool {
	if waitFn == nil {
		return true
	}
	if timeout <= 0 {
		timeout = defaultShutdownGracePeriod
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		waitFn()
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

func generateSessionSecret() ([]byte, error) {
	secret := make([]byte, 32)
	if _, err := rand.Read(secret); err != nil {
		return nil, fmt.Errorf("generate UI session secret: %w", err)
	}
	return secret, nil
}

func hmacSHA256Hex(secret []byte, message string) string {
	mac := hmac.New(sha256.New, secret)
	_, _ = mac.Write([]byte(message))
	return hex.EncodeToString(mac.Sum(nil))
}

func verifyRequestToken(rHeaders http.Header, cookies []*http.Cookie, expectedToken string, sessionSecret []byte) bool {
	if expectedToken == "" {
		return true
	}
	for _, h := range rHeaders.Values("Authorization") {
		scheme, creds, ok := strings.Cut(strings.TrimSpace(h), " ")
		if !ok || !strings.EqualFold(scheme, "Bearer") {
			continue
		}
		if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(creds)), []byte(expectedToken)) == 1 {
			return true
		}
	}
	if len(cookies) == 0 && len(rHeaders.Values("Cookie")) > 0 {
		cookies = (&http.Request{Header: rHeaders}).Cookies()
	}
	if len(sessionSecret) > 0 && len(cookies) > 0 {
		expectedCookieVal := hmacSHA256Hex(sessionSecret, expectedToken)
		for _, c := range cookies {
			if c == nil || c.Name != uiSessionCookieName {
				continue
			}
			if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(c.Value)), []byte(expectedCookieVal)) == 1 {
				return true
			}
		}
	}
	return false
}

type appServerRunner struct {
	rt *Runtime
}

// RunServer starts the Flowsk HTTP/1.1 + H2C ConnectRPC server (`flowsk serve` and `flowsk ui`).
func (s *appServerRunner) RunServer(ctx context.Context, cfg cli.ServeConfig) error {
	opts := s.rt.optionsFromCtx(ctx)
	expectedToken := firstNonEmpty(opts.AuthToken, os.Getenv("FLOWSK_AUTH_TOKEN"))

	sessionSecret, err := generateSessionSecret()
	if err != nil {
		return err
	}

	if cfg.EnableUI && cfg.EnableProfileSwitcher && isLoopbackListenAddr(firstNonEmpty(cfg.ListenAddr, cli.DefaultUIListenAddr)) {
		return s.runUIProfileServer(ctx, cfg, opts, sessionSecret)
	}

	if cfg.EnableUI && opts.IsRemoteMode() {
		return s.runRemoteUIProxy(ctx, cfg, opts, expectedToken, sessionSecret)
	}

	driver := strings.ToLower(strings.TrimSpace(cfg.DBDriver))
	if driver == "" {
		driver = "sqlite"
	}

	if driver == "sqlite" && strings.TrimSpace(cfg.VolumeDir) != "" {
		if vol, vErr := volume.NewSharedVolumeAdapterWithDB(cfg.VolumeDir, cfg.DBDSN); vErr == nil {
			_, _ = vol.EnsureLayout(ctx)
		}
	}

	var eng *localEngine
	switch driver {
	case "sqlite":
		dsn := strings.TrimSpace(cfg.DBDSN)
		if dsn == "" {
			dsn, err = cli.DefaultLocalDBFile()
			if err != nil {
				return err
			}
		}
		eng, err = newSQLiteEngine(ctx, dsn, cfg.AutoMigrate)
	case "postgres":
		eng, err = newPostgresEngine(ctx, cfg.DBDSN, cfg.AutoMigrate)
	default:
		return errs.Validation("app.RunServer", fmt.Sprintf("unsupported --db-driver %q", driver))
	}
	if err != nil {
		return err
	}
	defer func() { _ = eng.adapter.Close() }()

	handlers, interceptorOpts, broker, err := newLocalEngineConnectHandlers(eng, expectedToken, sessionSecret)
	if err != nil {
		return err
	}

	srv, err := connectrpc.NewServer(
		connectrpc.Config{
			ListenAddr: cfg.ListenAddr,
			EnableH2C:  true,
			OnListen:   cfg.OnListen,
		},
		handlers,
		interceptorOpts...,
	)
	if err != nil {
		return err
	}

	stopRelay, relayWG := startEngineAuditRelay(ctx, eng, broker)
	defer func() {
		stopRelay()
		_ = waitGroupWithTimeout(relayWG, defaultShutdownGracePeriod)
	}()

	mountSSEOnMux(srv.Mux(), eng, broker, expectedToken, sessionSecret)

	if cfg.EnableUI {
		bootCfg := buildEngineUIBootstrap(ctx, eng, cfg, opts)
		uiCtx, stopUI := context.WithCancel(ctx)
		checker := updatecheck.NewChecker(updatecheck.ConfigFromEnv())
		checker.Start(uiCtx)
		defer func() {
			stopUI()
			_ = waitFuncWithTimeout(checker.Wait, defaultShutdownGracePeriod)
		}()
		if err := mountWebUIRoutes(srv.Mux(), bootCfg, checker, expectedToken, sessionSecret); err != nil {
			return err
		}
	}

	return srv.Serve(ctx)
}

func newLocalEngineConnectHandlers(
	eng *localEngine,
	expectedToken string,
	sessionSecret []byte,
) (connectrpc.HandlerSet, []connect.HandlerOption, *connectrpc.EventBroker, error) {
	resolver := connectrpc.IdentityResolverFunc(func(rCtx context.Context, spec connect.Spec, headers http.Header) (authctx.Identity, error) {
		cookies := (&http.Request{Header: headers}).Cookies()
		if !verifyRequestToken(headers, cookies, expectedToken, sessionSecret) {
			return authctx.Identity{}, errs.New(errs.ErrUnauthenticated, "app.ServerAuth", "invalid or missing bearer token")
		}

		rawWS := strings.TrimSpace(headers.Get(connectrpc.HeaderWorkspaceID))
		rawHandle := strings.TrimSpace(headers.Get(connectrpc.HeaderActorHandle))
		rawKind := strings.TrimSpace(headers.Get(connectrpc.HeaderActorKind))

		if strings.HasPrefix(spec.Procedure, "/"+flowsk_sync_pbconnect.SyncServiceName+"/") {
			if rawWS == "" {
				return authctx.Identity{}, nil
			}
			if _, ident, rErr := eng.resolveReadOnlyStreamIdentity(rCtx, rawWS, rawHandle, rawKind); rErr == nil {
				return ident, nil
			}
			return authctx.Identity{}, nil
		}

		if rawWS == "" && rawHandle == "" {
			switch spec.Procedure {
			case "/flowsk.language.v1.LanguageService/GetLanguageGuide",
				"/flowsk.language.v1.LanguageService/ListLanguageExamples",
				"/flowsk.workspace.v1.WorkspaceService/CreateWorkspace":
				return authctx.Identity{}, nil
			}
			rawWS = firstNonEmpty(os.Getenv("FLOWSK_DEFAULT_WORKSPACE"), "default")
			rawHandle = "remote-peer"
		}

		_, _, ident := eng.ensureWorkspaceAndActor(rCtx, rawWS, rawHandle, rawKind)
		if ident.WorkspaceID == ([16]byte{}) {
			return authctx.Identity{}, errs.New(errs.ErrUnauthenticated, "app.ServerAuth", "workspace could not be resolved")
		}
		return ident, nil
	})

	broker := connectrpc.NewEventBroker(connectrpc.DefaultSubscriberBuffer)
	handlers := connectrpc.HandlerSet{
		Workspace: workspacehandler.New(eng.adapter, eng),
		Project:   projecthandler.New(eng.adapter, eng),
		Objective: objectivehandler.New(eng.adapter, eng),
		Task:      taskhandler.New(eng.adapter, eng),
		Question:  questionhandler.New(eng.adapter, eng),
		Language:  languagehandler.New(eng.adapter, eng),
		Audit:     audithandler.New(eng.adapter, eng),
		Sync:      synchandler.New(eng.adapter.TxManager(), newSyncServiceFromEngine(eng)),
		Tracker:   trackerhandler.New(eng, trackerSyncNotificationHook(broker)),
		Webhook:   webhookhandler.New(eng),
	}

	validator, err := connectrpc.NewProtoValidator()
	if err != nil {
		return connectrpc.HandlerSet{}, nil, nil, err
	}

	interceptorOpts := []connect.HandlerOption{
		connect.WithInterceptors(
			connectrpc.NewAuthContextInterceptor(resolver),
			connectrpc.NewValidationInterceptor(validator),
			connectrpc.NewEventBroadcastInterceptor(broker),
		),
	}
	return handlers, interceptorOpts, broker, nil
}

func trackerSyncNotificationHook(broker *connectrpc.EventBroker) trackerhandler.SyncNotificationHook {
	if broker == nil {
		return nil
	}
	return func(wsID uuid.UUID, sum tracker.SyncRunSummary) {
		if wsID == uuid.Nil || sum.DryRun {
			return
		}
		taskChanged := sum.Created+sum.Updated+sum.Pushed+sum.Drifted > 0
		questionChanged := sum.QuestionRepliesSynced > 0 || (sum.BindingID == uuid.Nil && sum.ProjectID != uuid.Nil)
		if !taskChanged && !questionChanged {
			return
		}
		resType := "task"
		resID := ""
		if !taskChanged && questionChanged {
			resType = "question"
			if sum.ProjectID != uuid.Nil {
				resID = sum.ProjectID.String()
			}
		} else if sum.BindingID != uuid.Nil {
			resID = sum.BindingID.String()
		}
		broker.Publish(wsID, connectrpc.StreamEvent{
			ID:           uuid.NewString(),
			WorkspaceID:  wsID.String(),
			ActorID:      deterministicUUID("system", wsID.String(), "tracker-sync").String(),
			ActorHandle:  "tracker-sync",
			ActorKind:    string(authctx.ActorKindAgent),
			Action:       "Sync",
			ResourceType: resType,
			ResourceID:   resID,
			OccurredAt:   time.Now().UTC().Format(time.RFC3339Nano),
		})
		broker.NotifyWorkspace(wsID)
	}
}

func startEngineAuditRelay(
	ctx context.Context,
	eng *localEngine,
	broker *connectrpc.EventBroker,
) (context.CancelFunc, *sync.WaitGroup) {
	relayCtx, stopRelay := context.WithCancel(ctx)
	var relayWG sync.WaitGroup
	relayWG.Add(1)
	go func() {
		defer relayWG.Done()
		broker.RunAuditRelay(
			relayCtx,
			eng.AuditService(),
			func(_ context.Context, wsID uuid.UUID) (authctx.Identity, bool) {
				if wsID == uuid.Nil {
					return authctx.Identity{}, false
				}
				return authctx.Identity{
					WorkspaceID: wsID,
					ActorID:     deterministicUUID("system", wsID.String(), "stream-relay"),
					Kind:        authctx.ActorKindAgent,
					Handle:      "stream-relay",
				}, true
			},
			connectrpc.DefaultAuditPollInterval,
		)
	}()
	if eng != nil && eng.trackerRepo != nil && eng.trackerSvc != nil {
		poller := tracker.NewPoller(eng.trackerRepo, eng.trackerSvc, tracker.PollerConfig{
			ResolveActor: eng.resolveTrackerPollerActor,
			OnSynced: func(wsID uuid.UUID, sum tracker.SyncRunSummary) {
				if hook := trackerSyncNotificationHook(broker); hook != nil {
					hook(wsID, sum)
				}
			},
		})
		relayWG.Add(1)
		go func() {
			defer relayWG.Done()
			poller.Start(relayCtx)
		}()
	}
	if eng != nil && eng.webhookDispatcher != nil {
		if eng.webhookOutboxHook != nil {
			eng.webhookOutboxHook.SetAfterCommit(func(_ int) {
				eng.webhookDispatcher.Wake()
			})
		}
		if setter, ok := eng.webhookSvc.(interface{ SetWakeCallback(func()) }); ok {
			setter.SetWakeCallback(eng.webhookDispatcher.Wake)
		}
		relayWG.Add(1)
		go func() {
			defer relayWG.Done()
			eng.webhookDispatcher.Start(relayCtx)
		}()
	}
	return stopRelay, &relayWG
}

func mountSSEOnMux(
	mux *http.ServeMux,
	eng *localEngine,
	broker *connectrpc.EventBroker,
	expectedToken string,
	sessionSecret []byte,
) {
	streamAuth := func(rCtx context.Context, r *http.Request) (authctx.Identity, uuid.UUID, error) {
		if !verifyRequestToken(r.Header, r.Cookies(), expectedToken, sessionSecret) {
			return authctx.Identity{}, uuid.Nil, errs.New(errs.ErrUnauthenticated, "app.StreamAuth", "invalid or missing bearer token")
		}

		headerWS := strings.TrimSpace(r.Header.Get(connectrpc.HeaderWorkspaceID))
		queryWS := strings.TrimSpace(r.URL.Query().Get("workspaceId"))
		if headerWS != "" && queryWS != "" && !strings.EqualFold(headerWS, queryWS) {
			return authctx.Identity{}, uuid.Nil, errs.New(errs.ErrPermissionDenied, "app.StreamAuth", "workspace header does not match requested stream workspace")
		}

		targetRef := firstNonEmpty(queryWS, headerWS, os.Getenv("FLOWSK_DEFAULT_WORKSPACE"), "default")
		handle := firstNonEmpty(
			strings.TrimSpace(r.Header.Get(connectrpc.HeaderActorHandle)),
			strings.TrimSpace(r.URL.Query().Get("actorHandle")),
			"web-operator",
		)
		kind := firstNonEmpty(strings.TrimSpace(r.Header.Get(connectrpc.HeaderActorKind)), "human")

		ws, ident, resolveErr := eng.resolveReadOnlyStreamIdentity(rCtx, targetRef, handle, kind)
		if resolveErr != nil || ws.ID == uuid.Nil || ident.WorkspaceID == uuid.Nil {
			return authctx.Identity{}, uuid.Nil, errs.New(errs.ErrUnauthenticated, "app.StreamAuth", "workspace could not be resolved")
		}
		return ident, ws.ID, nil
	}
	mux.Handle(connectrpc.EventsPath, connectrpc.NewSSEHandler(broker, streamAuth, connectrpc.DefaultStreamHeartbeat))
}

func buildEngineUIBootstrap(
	ctx context.Context,
	eng *localEngine,
	cfg cli.ServeConfig,
	opts cli.GlobalOptions,
) webui.RuntimeBootstrap {
	wsRef := firstNonEmpty(cfg.UIWorkspace, opts.Workspace, "default")
	actorRef := sanitizeActorHandle(firstNonEmpty(cfg.UIActor, opts.Actor, "web-operator"))
	_, ws, ident := eng.ensureWorkspaceAndActor(ctx, wsRef, actorRef, "human")
	bootCfg := webui.RuntimeBootstrap{
		ServerVersion: version.NormalizedTag(),
		WorkspaceSlug: firstNonEmpty(ws.Slug, wsRef),
		ProjectSlug:   firstNonEmpty(cfg.UIProject, opts.Project),
		ActorHandle:   sanitizeActorHandle(firstNonEmpty(ident.Handle, actorRef)),
		GitBranch:     gitref.EffectiveFilter(cfg.UIBranch),
	}
	if instID := eng.InstanceID(); instID != uuid.Nil {
		bootCfg.InstanceID = instID.String()
	}
	if ws.ID != ([16]byte{}) {
		bootCfg.WorkspaceID = ws.ID.String()
	}
	if ident.ActorID != ([16]byte{}) {
		bootCfg.ActorID = ident.ActorID.String()
	}
	return bootCfg
}

type uiConfigUnauthenticatedResponse struct {
	WorkspaceSlug string `json:"workspaceSlug"`
	AuthRequired  bool   `json:"authRequired"`
	Authenticated bool   `json:"authenticated"`
}

type uiConfigAuthenticatedResponse struct {
	InstanceID    string `json:"instanceId,omitempty"`
	ServerVersion string `json:"serverVersion,omitempty"`
	WorkspaceID   string `json:"workspaceId,omitempty"`
	WorkspaceSlug string `json:"workspaceSlug"`
	ProjectSlug   string `json:"projectSlug,omitempty"`
	ActorID       string `json:"actorId,omitempty"`
	ActorHandle   string `json:"actorHandle,omitempty"`
	GitBranch     string `json:"gitBranch,omitempty"`
	AuthRequired  bool   `json:"authRequired"`
	Authenticated bool   `json:"authenticated"`
}

type uiAuthResponse struct {
	Authenticated bool   `json:"authenticated"`
	Error         string `json:"error,omitempty"`
}

type uiUpdateUnauthenticatedResponse struct {
	CurrentVersion  string `json:"currentVersion"`
	UpdateAvailable bool   `json:"updateAvailable"`
}

func mountWebUIRoutes(mux *http.ServeMux, bootCfg webui.RuntimeBootstrap, checker *updatecheck.Checker, expectedToken string, sessionSecret []byte) error {
	deploymentKind := "local"
	if updatecheck.DetectDeploymentMode() == "docker" {
		deploymentKind = "docker"
	}
	if err := mountBaseWebUIRoutes(mux, bootCfg, deploymentKind, expectedToken, sessionSecret); err != nil {
		return err
	}
	mux.HandleFunc("/api/ui-update", newUIUpdateHandler(checker, expectedToken, sessionSecret))
	return nil
}

func mountBaseWebUIRoutes(mux *http.ServeMux, bootCfg webui.RuntimeBootstrap, deploymentKind string, expectedToken string, sessionSecret []byte) error {
	spaHandler, err := webui.NewSPAHandler()
	if err != nil {
		return fmt.Errorf("mount embedded webui: %w", err)
	}
	mux.HandleFunc("/api/ui-auth", newUIAuthHandler(expectedToken, sessionSecret))
	mux.HandleFunc("/api/ui-config", newUIConfigHandler(bootCfg, expectedToken, sessionSecret))
	mux.HandleFunc("/api/ui-profiles", newReadOnlyUIProfilesHandler(bootCfg, deploymentKind, expectedToken, sessionSecret))
	mux.HandleFunc("/api/ui-profiles/select", newForbiddenProfileSelectHandler())
	mux.Handle("/", spaHandler)
	return nil
}

func newReadOnlyUIProfilesHandler(bootCfg webui.RuntimeBootstrap, deploymentKind string, expectedToken string, sessionSecret []byte) http.HandlerFunc {
	if strings.TrimSpace(deploymentKind) == "" {
		deploymentKind = "local"
	}
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		applyUIUpdateSecurityHeaders(w)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		authed := expectedToken == "" || verifyRequestToken(r.Header, r.Cookies(), expectedToken, sessionSecret)
		summary := uiProfileSummary{
			Name:      "current",
			Kind:      deploymentKind,
			Workspace: firstNonEmpty(bootCfg.WorkspaceSlug, "default"),
			Active:    true,
			HasAuth:   expectedToken != "",
		}
		if authed {
			summary.InstanceID = bootCfg.InstanceID
		}

		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(uiProfilesResponse{
				SwitchingEnabled: false,
				ActiveProfile:    "current",
				Profiles:         []uiProfileSummary{summary},
			})
		}
	}
}

func newForbiddenProfileSelectHandler() http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		applyUIUpdateSecurityHeaders(w)
		writeJSONErrorResponse(w, http.StatusForbidden, "profile switching is disabled outside loopback flowsk ui")
	}
}

func applyUIUpdateSecurityHeaders(w http.ResponseWriter) {
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Frame-Options", "DENY")
	w.Header().Set("Referrer-Policy", "same-origin")
	w.Header().Set("Content-Security-Policy", "default-src 'self'; script-src 'self'; style-src 'self' 'unsafe-inline'; img-src 'self' data:; font-src 'self' data:; connect-src 'self'; frame-ancestors 'none'; base-uri 'self'")
}

func newUIUpdateHandler(checker *updatecheck.Checker, expectedToken string, sessionSecret []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		applyUIUpdateSecurityHeaders(w)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		if expectedToken != "" && !verifyRequestToken(r.Header, r.Cookies(), expectedToken, sessionSecret) {
			w.WriteHeader(http.StatusOK)
			if r.Method == http.MethodGet {
				_ = json.NewEncoder(w).Encode(uiUpdateUnauthenticatedResponse{
					CurrentVersion:  "",
					UpdateAvailable: false,
				})
			}
			return
		}

		var status updatecheck.UpdateStatus
		if checker == nil {
			status = updatecheck.UpdateStatus{
				CurrentVersion:  version.NormalizedTag(),
				UpdateAvailable: false,
				DeploymentMode:  updatecheck.DetectDeploymentMode(),
			}
		} else {
			status = checker.Status()
		}

		w.WriteHeader(http.StatusOK)
		if r.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(status)
		}
	}
}

func newUIConfigHandler(bootCfg webui.RuntimeBootstrap, expectedToken string, sessionSecret []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet && r.Method != http.MethodHead {
			w.Header().Set("Allow", "GET, HEAD")
			http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
			return
		}
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		if expectedToken != "" && !verifyRequestToken(r.Header, r.Cookies(), expectedToken, sessionSecret) {
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(uiConfigUnauthenticatedResponse{
				WorkspaceSlug: bootCfg.WorkspaceSlug,
				AuthRequired:  true,
				Authenticated: false,
			})
			return
		}

		w.WriteHeader(http.StatusOK)
		_ = json.NewEncoder(w).Encode(uiConfigAuthenticatedResponse{
			InstanceID:    bootCfg.InstanceID,
			ServerVersion: bootCfg.ServerVersion,
			WorkspaceID:   bootCfg.WorkspaceID,
			WorkspaceSlug: bootCfg.WorkspaceSlug,
			ProjectSlug:   bootCfg.ProjectSlug,
			ActorID:       bootCfg.ActorID,
			ActorHandle:   bootCfg.ActorHandle,
			GitBranch:     gitref.EffectiveFilter(bootCfg.GitBranch),
			AuthRequired:  expectedToken != "",
			Authenticated: true,
		})
	}
}

func newUIAuthHandler(expectedToken string, sessionSecret []byte) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")

		switch r.Method {
		case http.MethodPost:
			limited := http.MaxBytesReader(w, r.Body, maxUIAuthRequestBodyKB)
			defer func() { _ = limited.Close() }()
			raw, err := io.ReadAll(limited)
			if err != nil {
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(uiAuthResponse{
					Authenticated: false,
					Error:         "request body exceeds limit or is unreadable",
				})
				return
			}
			var payload struct {
				Token string `json:"token"`
			}
			if len(bytes.TrimSpace(raw)) > 0 {
				if uErr := json.Unmarshal(raw, &payload); uErr != nil {
					w.WriteHeader(http.StatusBadRequest)
					_ = json.NewEncoder(w).Encode(uiAuthResponse{
						Authenticated: false,
						Error:         "invalid JSON payload",
					})
					return
				}
			}
			if expectedToken != "" {
				if subtle.ConstantTimeCompare([]byte(strings.TrimSpace(payload.Token)), []byte(expectedToken)) != 1 {
					w.WriteHeader(http.StatusUnauthorized)
					_ = json.NewEncoder(w).Encode(uiAuthResponse{
						Authenticated: false,
						Error:         "invalid auth token",
					})
					return
				}
			}
			http.SetCookie(w, &http.Cookie{
				Name:     uiSessionCookieName,
				Value:    hmacSHA256Hex(sessionSecret, expectedToken),
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
				MaxAge:   86400,
			})
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(uiAuthResponse{Authenticated: true})

		case http.MethodDelete:
			http.SetCookie(w, &http.Cookie{
				Name:     uiSessionCookieName,
				Value:    "",
				Path:     "/",
				HttpOnly: true,
				SameSite: http.SameSiteStrictMode,
				MaxAge:   -1,
			})
			w.WriteHeader(http.StatusOK)
			_ = json.NewEncoder(w).Encode(uiAuthResponse{Authenticated: false})

		default:
			w.Header().Set("Allow", "POST, DELETE")
			w.WriteHeader(http.StatusMethodNotAllowed)
			_ = json.NewEncoder(w).Encode(uiAuthResponse{
				Authenticated: false,
				Error:         "method not allowed",
			})
		}
	}
}

func isLoopbackHostHeader(rawHost string) bool {
	trimmed := strings.TrimSpace(rawHost)
	if trimmed == "" {
		return false
	}
	host := trimmed
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		host = h
	} else if strings.HasPrefix(trimmed, "[") && strings.HasSuffix(trimmed, "]") {
		host = trimmed[1 : len(trimmed)-1]
	}
	host = strings.TrimSpace(host)
	if strings.EqualFold(host, "localhost") || strings.HasSuffix(strings.ToLower(host), ".localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return true
	}
	return false
}

func guardLoopbackSameOriginProxy(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !isLoopbackHostHeader(r.Host) {
			http.Error(w, "forbidden: local UI proxy accepts loopback Host headers only", http.StatusForbidden)
			return
		}
		if strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Site")), "cross-site") {
			http.Error(w, "forbidden: cross-site request rejected", http.StatusForbidden)
			return
		}
		if origin := strings.TrimSpace(r.Header.Get("Origin")); origin != "" {
			originURL, err := url.Parse(origin)
			if err != nil || originURL.Host == "" || !strings.EqualFold(originURL.Host, r.Host) {
				http.Error(w, "forbidden: cross-origin request rejected", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

func writeProxyUnauthenticated(w http.ResponseWriter) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.WriteHeader(http.StatusUnauthorized)
	_, _ = w.Write([]byte(`{"code":"unauthenticated","message":"invalid or missing bearer token"}` + "\n"))
}

func (s *appServerRunner) runRemoteUIProxy(ctx context.Context, cfg cli.ServeConfig, opts cli.GlobalOptions, bearerToken string, sessionSecret []byte) error {
	targetURL, err := url.Parse(strings.TrimSpace(opts.ServerURL))
	if err != nil || targetURL.Scheme == "" || targetURL.Host == "" {
		return errs.Validation("app.runRemoteUIProxy", fmt.Sprintf("invalid remote server URL %q", opts.ServerURL))
	}

	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = targetURL.Host
			pr.Out.Header.Del("Origin")
			pr.Out.Header.Del("Cookie")
			if bearerToken != "" && strings.TrimSpace(pr.In.Header.Get("Authorization")) == "" {
				pr.Out.Header.Set("Authorization", "Bearer "+bearerToken)
			}
		},
	}

	authedProxy := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if bearerToken != "" && !verifyRequestToken(r.Header, r.Cookies(), bearerToken, sessionSecret) {
			writeProxyUnauthenticated(w)
			return
		}
		proxy.ServeHTTP(w, r)
	})

	mux := http.NewServeMux()
	for _, svcName := range allConnectServicePrefixes {
		mux.Handle("/"+svcName+"/", authedProxy)
	}
	mux.HandleFunc(connectrpc.EventsPath, func(w http.ResponseWriter, r *http.Request) {
		if bearerToken != "" && !verifyRequestToken(r.Header, r.Cookies(), bearerToken, sessionSecret) {
			writeProxyUnauthenticated(w)
			return
		}
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
		proxy.ServeHTTP(w, r)
	})
	mux.HandleFunc(connectrpc.HealthzPath, func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.Handle("/api/ui-update", authedProxy)
	if err := mountBaseWebUIRoutes(mux, webui.RuntimeBootstrap{
		ServerVersion: version.NormalizedTag(),
		WorkspaceSlug: firstNonEmpty(cfg.UIWorkspace, opts.Workspace, "default"),
		ProjectSlug:   firstNonEmpty(cfg.UIProject, opts.Project),
		ActorHandle:   sanitizeActorHandle(firstNonEmpty(cfg.UIActor, opts.Actor, "web-operator")),
		GitBranch:     gitref.EffectiveFilter(cfg.UIBranch),
	}, "remote", bearerToken, sessionSecret); err != nil {
		return err
	}

	listenAddr := strings.TrimSpace(cfg.ListenAddr)
	if listenAddr == "" {
		listenAddr = cli.DefaultUIListenAddr
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", listenAddr, err)
	}
	if cfg.OnListen != nil {
		cfg.OnListen(ln.Addr().String())
	}

	httpSrv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           guardLoopbackSameOriginProxy(mux),
		ReadHeaderTimeout: connectrpc.DefaultReadHeaderTimeout,
		ReadTimeout:       connectrpc.DefaultReadTimeout,
		WriteTimeout:      connectrpc.DefaultWriteTimeout,
		IdleTimeout:       connectrpc.DefaultIdleTimeout,
	}
	errCh := make(chan error, 1)
	go func() {
		if serveErr := httpSrv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return errors.Join(httpSrv.Shutdown(shutdownCtx), <-errCh)
	case serveErr := <-errCh:
		return serveErr
	}
}

func isLoopbackListenAddr(listenAddr string) bool {
	trimmed := strings.TrimSpace(listenAddr)
	if trimmed == "" {
		return false
	}
	var host string
	if h, _, err := net.SplitHostPort(trimmed); err == nil {
		host = h
	} else {
		host = strings.Trim(trimmed, "[]")
	}
	host = strings.TrimSpace(host)
	if host == "" {
		return false
	}
	if strings.EqualFold(host, "localhost") {
		return true
	}
	if ip := net.ParseIP(host); ip != nil {
		return ip.IsLoopback()
	}
	return false
}

func (s *appServerRunner) runUIProfileServer(
	ctx context.Context,
	cfg cli.ServeConfig,
	opts cli.GlobalOptions,
	sessionSecret []byte,
) error {
	configPath := strings.TrimSpace(opts.ConfigFile)
	if configPath == "" {
		defaultCfg, _ := cli.DefaultConfigFile()
		configPath = defaultCfg
	}

	uiCtx, stopUI := context.WithCancel(ctx)
	checker := updatecheck.NewChecker(updatecheck.ConfigFromEnv())
	checker.Start(uiCtx)
	defer func() {
		stopUI()
		_ = waitFuncWithTimeout(checker.Wait, defaultShutdownGracePeriod)
	}()

	router, err := newUIProfileRouter(uiProfileRouterConfig{
		RootCtx:          ctx,
		ServeCfg:         cfg,
		GlobalOpts:       opts,
		ConfigPath:       configPath,
		SessionSecret:    sessionSecret,
		Checker:          checker,
		SwitchingEnabled: true,
	})
	if err != nil {
		return err
	}
	defer func() {
		_ = router.Close()
	}()

	spaHandler, err := webui.NewSPAHandler()
	if err != nil {
		return fmt.Errorf("mount embedded webui: %w", err)
	}

	mux := http.NewServeMux()
	for _, svcName := range allConnectServicePrefixes {
		mux.Handle("/"+svcName+"/", http.HandlerFunc(router.ServeConnectOrSSE))
	}
	mux.HandleFunc(connectrpc.EventsPath, router.ServeConnectOrSSE)
	mux.HandleFunc(connectrpc.HealthzPath, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok\n"))
	})
	mux.HandleFunc("/api/ui-auth", router.HandleUIAuth)
	mux.HandleFunc("/api/ui-config", router.HandleUIConfig)
	mux.HandleFunc("/api/ui-update", router.HandleUIUpdate)
	mux.HandleFunc("/api/ui-profiles", router.HandleProfilesList)
	mux.HandleFunc("/api/ui-profiles/select", router.HandleProfileSelect)
	mux.Handle("/", spaHandler)

	listenAddr := strings.TrimSpace(cfg.ListenAddr)
	if listenAddr == "" {
		listenAddr = cli.DefaultUIListenAddr
	}
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", listenAddr)
	if err != nil {
		return fmt.Errorf("listen %q: %w", listenAddr, err)
	}
	if cfg.OnListen != nil {
		cfg.OnListen(ln.Addr().String())
	}

	protocols := new(http.Protocols)
	protocols.SetHTTP1(true)
	protocols.SetUnencryptedHTTP2(true)

	httpSrv := &http.Server{
		Addr:              ln.Addr().String(),
		Handler:           guardLoopbackSameOriginProxy(mux),
		ReadHeaderTimeout: connectrpc.DefaultReadHeaderTimeout,
		ReadTimeout:       connectrpc.DefaultReadTimeout,
		WriteTimeout:      connectrpc.DefaultWriteTimeout,
		IdleTimeout:       connectrpc.DefaultIdleTimeout,
		Protocols:         protocols,
	}
	errCh := make(chan error, 1)
	go func() {
		if serveErr := httpSrv.Serve(ln); serveErr != nil && !errors.Is(serveErr, http.ErrServerClosed) {
			errCh <- serveErr
			return
		}
		errCh <- nil
	}()

	select {
	case <-ctx.Done():
		shutdownCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 10*time.Second)
		defer cancel()
		return errors.Join(httpSrv.Shutdown(shutdownCtx), <-errCh)
	case serveErr := <-errCh:
		return serveErr
	}
}

type appMCPRunner struct {
	rt *Runtime
}

// NewMCPServer builds a functional MCP server wired to the dual-mode runtime.
func (m *appMCPRunner) NewMCPServer(cfg mcp.Config) mcp.Server {
	rv := reflect.ValueOf(&cfg).Elem()
	if f := rv.FieldByName("AuthToken"); f.IsValid() && f.CanSet() && f.Kind() == reflect.String && strings.TrimSpace(f.String()) == "" {
		if tok := strings.TrimSpace(os.Getenv("FLOWSK_AUTH_TOKEN")); tok != "" {
			f.SetString(tok)
		}
	}
	if cfg.DynamicBranchCWD && cfg.BranchResolver == nil {
		cfg.BranchResolver = func(ctx context.Context) string {
			cwd, err := os.Getwd()
			if err != nil || strings.TrimSpace(cwd) == "" {
				return ""
			}
			return localpath.InspectDirectoryGit(ctx, cwd).Head.Branch
		}
	}
	bridge := &mcpDepsBridge{
		client: &dualModeClient{rt: m.rt},
		fmt:    formatter.NewOutputFormatter(),
	}
	return mcp.NewServer(cfg, bridge)
}

type mcpDepsBridge struct {
	client *dualModeClient
	fmt    *formatter.Formatter
}

func (b *mcpDepsBridge) LanguageExecutor() mcp.LanguageExecutor         { return b }
func (b *mcpDepsBridge) LanguageGuideProvider() mcp.LanguageGuideProvider { return b }
func (b *mcpDepsBridge) ProjectDigestProvider() mcp.ProjectDigestProvider { return b }
func (b *mcpDepsBridge) SearchProvider() mcp.SearchProvider               { return b }

func (b *mcpDepsBridge) Search(ctx context.Context, in mcp.SearchInput) (mcp.SearchOutput, error) {
	scope := strings.ToLower(strings.TrimSpace(in.Scope))
	parsed := language.ParseSearchQuery(in.Query)
	if scope == "" || scope == "all" {
		if parsed.Scope != language.SearchScopeAll {
			scope = string(parsed.Scope)
		} else {
			scope = "all"
		}
	}
	if scope == "sdk" {
		docs := language.SearchCodeModeSDK(in.Query)
		sdkViews := make([]cli.SDKMethodView, 0, len(docs))
		for _, d := range docs {
			sdkViews = append(sdkViews, cli.SDKMethodView{
				Name:      d.Name,
				Category:  d.Category,
				Signature: d.Signature,
				Summary:   d.Summary,
				Example:   d.Example,
			})
		}
		var buf bytes.Buffer
		_ = cli.Render(&buf, cli.FormatCompact, in.MaxTokens, cli.SearchView{
			Query:      in.Query,
			Scope:      "sdk",
			SDKMethods: sdkViews,
		})
		return mcp.SearchOutput{
			FormattedResults: buf.String(),
			SDKMatches:       len(sdkViews),
		}, nil
	}

	effBranch := in.Branch
	effAllBranches := in.AllBranches
	effUnbranched := false
	if parsed.AllBranches {
		effBranch = ""
		effAllBranches = true
		effUnbranched = false
	} else if parsed.UnbranchedOnly {
		effBranch = ""
		effAllBranches = false
		effUnbranched = true
	} else if parsed.Branch != "" {
		effBranch = parsed.Branch
		effAllBranches = false
		effUnbranched = false
	}

	view := cli.SearchView{
		Query: in.Query,
		Scope: scope,
	}
	if scope == "all" || scope == "tasks" {
		tRes, err := b.client.ListTasks(ctx, cli.ListTasksInput{
			Workspace:      in.WorkspaceID,
			Project:        in.ProjectID,
			State:          in.State,
			Query:          in.Query,
			GitBranch:      effBranch,
			AllBranches:    effAllBranches,
			UnbranchedOnly: effUnbranched,
			Priority:       -1,
			Limit:          in.Limit,
		})
		if err != nil {
			return mcp.SearchOutput{}, err
		}
		view.Tasks = tRes.Items
	}
	if (scope == "all" && in.State == "" && !parsed.HasTaskOnlyStatus && len(parsed.Tags) == 0) || scope == "goals" {
		oRes, err := b.client.ListObjectives(ctx, cli.ListObjectivesInput{
			Workspace:      in.WorkspaceID,
			Project:        in.ProjectID,
			GitBranch:      effBranch,
			AllBranches:    effAllBranches,
			UnbranchedOnly: effUnbranched,
			Limit:          in.Limit,
		})
		if err != nil {
			return mcp.SearchOutput{}, err
		}
		for _, g := range oRes.Items {
			if parsed.MatchesText(g.Key, g.Title, g.Summary, g.Status, g.Owner) {
				view.Goals = append(view.Goals, g)
			}
		}
	}
	includeQuestions := scope == "questions" || (scope == "all" && !parsed.HasTaskOnlyStatus && len(parsed.Tags) == 0 && parsed.Blocked == nil && parsed.Claimed == nil && parsed.ExternalID == "" && parsed.Parent == "" && parsed.HasMarkdownDoc == nil && parsed.Actor == "")
	if includeQuestions && (in.State == "" || scope == "questions" || isQuestionStatusAlias(in.State)) {
		qStatus := ""
		if len(parsed.QuestionStatuses) == 1 {
			qStatus = parsed.QuestionStatuses[0]
		} else if isQuestionStatusAlias(in.State) {
			qStatus = normalizeQuestionStatusAlias(in.State)
		}
		qRes, err := b.client.ListQuestions(ctx, cli.ListQuestionsInput{
			Workspace:      in.WorkspaceID,
			Project:        in.ProjectID,
			Objective:      parsed.Objective,
			Task:           parsed.Task,
			Status:         qStatus,
			GitBranch:      effBranch,
			AllBranches:    effAllBranches,
			UnbranchedOnly: effUnbranched,
			Query:          strings.Join(parsed.Terms, " "),
			Limit:          in.Limit,
		})
		if err != nil {
			return mcp.SearchOutput{}, err
		}
		for _, q := range qRes.Items {
			if len(parsed.QuestionStatuses) > 1 && !sliceContainsFold(parsed.QuestionStatuses, q.Status) {
				continue
			}
			if parsed.Priority != nil && q.Priority != int(*parsed.Priority) {
				continue
			}
			view.Questions = append(view.Questions, q)
		}
	}
	var buf bytes.Buffer
	_ = cli.Render(&buf, cli.FormatCompact, in.MaxTokens, view)
	return mcp.SearchOutput{
		FormattedResults: buf.String(),
		TaskMatches:      len(view.Tasks),
		GoalMatches:      len(view.Goals),
		QuestionMatches:  len(view.Questions),
	}, nil
}

func normalizeQuestionStatusAlias(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "submitted", "sent", "pending_external", "external":
		return "submitted"
	case "open", "answered", "dismissed":
		return strings.ToLower(strings.TrimSpace(raw))
	default:
		return ""
	}
}

func isQuestionStatusAlias(raw string) bool {
	return normalizeQuestionStatusAlias(raw) != ""
}

func sliceContainsFold(list []string, target string) bool {
	for _, s := range list {
		if strings.EqualFold(s, target) {
			return true
		}
	}
	return false
}

func (b *mcpDepsBridge) Execute(ctx context.Context, in mcp.ExecuteScriptInput) (mcp.ExecuteScriptOutput, error) {
	res, err := b.client.ExecuteScript(ctx, cli.ExecuteScriptInput{
		Workspace:      in.WorkspaceID,
		Project:        in.ProjectID,
		Actor:          in.ActorID,
		Script:         in.Script,
		DryRun:         in.DryRun,
		IdempotencyKey: in.IdempotencyKey,
		Density:        string(in.Density),
		MaxTokens:      in.MaxTokens,
		GitBranch:      in.Branch,
		AllBranches:    in.AllBranches,
	})
	if err != nil {
		return mcp.ExecuteScriptOutput{}, err
	}
	summary := res.FormattedSummary
	if in.MaxTokens > 0 && summary != "" {
		var buf bytes.Buffer
		_ = cli.Render(&buf, cli.FormatCompact, in.MaxTokens, res)
		summary = strings.TrimRight(buf.String(), "\n")
	}
	return mcp.ExecuteScriptOutput{
		FormattedSummary: summary,
		AppliedCount:     res.AppliedCount,
		DryRun:           res.DryRun,
	}, nil
}

func (b *mcpDepsBridge) Guide(ctx context.Context, in mcp.GuideInput) (mcp.GuideOutput, error) {
	g, err := b.client.GetGuide(ctx, string(in.Section))
	if err != nil {
		return mcp.GuideOutput{}, err
	}
	md := sliceGuideMarkdown(g.Markdown, string(in.Section))
	if in.MaxTokens > 0 && md != "" {
		var buf bytes.Buffer
		_ = cli.Render(&buf, cli.FormatCompact, in.MaxTokens, cli.LanguageGuideView{
			Section:  string(in.Section),
			Version:  g.Version,
			Markdown: md,
		})
		md = buf.String()
	}
	return mcp.GuideOutput{
		Version:  g.Version,
		MIMEType: mcp.ResourceMIMETextMarkdown,
		Markdown: md,
	}, nil
}

func (b *mcpDepsBridge) Digest(ctx context.Context, in mcp.DigestInput) (mcp.DigestOutput, error) {
	if strings.TrimSpace(in.ProjectID) == "" {
		return b.digestWorkspace(ctx, in)
	}
	return b.digestSingleProject(ctx, in)
}

func (b *mcpDepsBridge) digestSingleProject(ctx context.Context, in mcp.DigestInput) (mcp.DigestOutput, error) {
	dig, err := b.client.Digest(ctx, cli.TaskDigestInput{
		Workspace:      in.WorkspaceID,
		Project:        in.ProjectID,
		Objective:      in.ObjectiveID,
		IncludeBlocked: in.IncludeBlocked,
		GitBranch:      in.Branch,
		AllBranches:    in.AllBranches,
		Limit:          in.Limit,
		MaxTokens:      in.MaxTokens,
	})
	if err != nil {
		return mcp.DigestOutput{}, err
	}
	formatted := formatCompactDigestWithQuestions(dig, in.Limit)
	bounded, truncated := enforceMCPDigestBudget(formatted, in.MaxTokens)
	return mcp.DigestOutput{
		FormattedDigest: bounded,
		ReadyTasks:      len(dig.ReadyQueue),
		InProgressTasks: len(dig.ActiveLeases),
		BlockedTasks:    len(dig.BlockedTasks),
		OpenQuestions:   dig.OpenQuestionsCount,
		Truncated:       truncated,
	}, nil
}

func (b *mcpDepsBridge) digestWorkspace(ctx context.Context, in mcp.DigestInput) (mcp.DigestOutput, error) {
	projs, err := b.client.ListProjects(ctx, cli.ListProjectsInput{
		Workspace: in.WorkspaceID,
		Limit:     20,
	})
	if err != nil {
		return mcp.DigestOutput{}, err
	}
	if len(projs.Items) == 1 {
		scoped := in
		scoped.ProjectID = projs.Items[0].Key
		return b.digestSingleProject(ctx, scoped)
	}

	qLimit := max(5, in.Limit)
	qRes, qErr := b.client.ListQuestions(ctx, cli.ListQuestionsInput{
		Workspace:   in.WorkspaceID,
		Objective:   in.ObjectiveID,
		Status:      "open",
		GitBranch:   in.Branch,
		AllBranches: in.AllBranches,
		Limit:       qLimit,
	})
	if qErr != nil {
		return mcp.DigestOutput{}, qErr
	}

	var readyCount, inProgressCount, blockedCount int
	var projSections []string
	for i, p := range projs.Items {
		if i >= 10 {
			break
		}
		dig, dErr := b.client.Digest(ctx, cli.TaskDigestInput{
			Workspace:      in.WorkspaceID,
			Project:        p.Key,
			Objective:      in.ObjectiveID,
			IncludeBlocked: in.IncludeBlocked,
			GitBranch:      in.Branch,
			AllBranches:    in.AllBranches,
			Limit:          in.Limit,
		})
		if dErr != nil {
			continue
		}
		readyCount += len(dig.ReadyQueue)
		inProgressCount += len(dig.ActiveLeases)
		blockedCount += len(dig.BlockedTasks)
		projSections = append(projSections, strings.TrimRight(formatCompactDigestWithQuestions(dig, in.Limit), "\n"))
	}

	var bld strings.Builder
	branchTag := ""
	if !in.AllBranches {
		if eff := gitref.EffectiveFilter(in.Branch); eff != "" {
			branchTag = " branch=" + eff
		}
	}
	fmt.Fprintf(&bld, "DIGEST WORKSPACE [projects=%d ready=%d in_progress=%d blocked=%d] open_questions=%d%s\n",
		len(projs.Items), readyCount, inProgressCount, blockedCount, len(qRes.Items), branchTag)
	for i, q := range qRes.Items {
		if qLimit > 0 && i >= qLimit {
			break
		}
		bld.WriteString(formatDigestQuestionLine(q))
		bld.WriteByte('\n')
	}
	for _, sec := range projSections {
		if sec != "" {
			bld.WriteString(sec)
			bld.WriteByte('\n')
		}
	}

	bounded, truncated := enforceMCPDigestBudget(bld.String(), in.MaxTokens)
	return mcp.DigestOutput{
		FormattedDigest: bounded,
		ReadyTasks:      readyCount,
		InProgressTasks: inProgressCount,
		BlockedTasks:    blockedCount,
		OpenQuestions:   len(qRes.Items),
		Truncated:       truncated,
	}, nil
}

func formatCompactDigestWithQuestions(dig cli.ProjectDigestView, limit int) string {
	var buf bytes.Buffer
	_ = cli.Render(&buf, cli.FormatCompact, 0, dig)
	raw := strings.TrimRight(buf.String(), "\n")
	if raw == "" {
		return ""
	}
	lines := strings.Split(raw, "\n")
	if len(lines) > 0 && strings.HasPrefix(lines[0], "DIGEST ") {
		if !strings.Contains(lines[0], "open_questions=") {
			lines[0] = fmt.Sprintf("%s open_questions=%d", lines[0], dig.OpenQuestionsCount)
		}
		if dig.GitBranch != "" && !strings.Contains(lines[0], "branch=") {
			lines[0] = fmt.Sprintf("%s branch=%s", lines[0], dig.GitBranch)
		}
	}
	if !strings.Contains(raw, "\nQUESTION ") && len(dig.OpenQuestions) > 0 {
		qLimit := max(5, limit)
		var qLines []string
		for i, q := range dig.OpenQuestions {
			if qLimit > 0 && i >= qLimit {
				break
			}
			qLines = append(qLines, formatDigestQuestionLine(q))
		}
		if len(qLines) > 0 {
			combined := make([]string, 0, len(lines)+len(qLines))
			combined = append(combined, lines[0])
			combined = append(combined, qLines...)
			combined = append(combined, lines[1:]...)
			lines = combined
		}
	}
	return strings.Join(lines, "\n") + "\n"
}

func formatDigestQuestionLine(q cli.QuestionView) string {
	status := strings.ToLower(strings.TrimSpace(q.Status))
	if status == "" {
		status = "open"
	}
	title := strings.Join(strings.Fields(q.Title), " ")
	return fmt.Sprintf("QUESTION %s [P%d|%s] %s", q.Key, q.Priority, status, title)
}

func enforceMCPDigestBudget(text string, maxTokens int) (string, bool) {
	if maxTokens <= 0 {
		return text, false
	}
	maxBytes := maxTokens * 4
	if len(text) <= maxBytes {
		return text, false
	}
	lines := strings.Split(strings.TrimRight(text, "\n"), "\n")
	var kept []string
	used := 0
	for _, line := range lines {
		need := len(line) + 1
		if len(kept) > 0 && used+need > maxBytes {
			break
		}
		if len(kept) == 0 && need > maxBytes && maxBytes > 16 {
			kept = append(kept, truncateMCPDigestRunes(line, maxBytes-3)+"...")
			break
		}
		kept = append(kept, line)
		used += need
	}
	omitted := len(lines) - len(kept)
	if omitted > 0 {
		kept = append(kept, fmt.Sprintf("... (+%d more lines omitted; --max-tokens=%d)", omitted, maxTokens))
	}
	return strings.Join(kept, "\n") + "\n", true
}

func truncateMCPDigestRunes(s string, maxBytes int) string {
	if maxBytes <= 0 {
		return ""
	}
	if len(s) <= maxBytes {
		return s
	}
	var b strings.Builder
	for _, r := range s {
		rLen := utf8.RuneLen(r)
		if rLen < 0 || b.Len()+rLen > maxBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
