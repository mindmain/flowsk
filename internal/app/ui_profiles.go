// File ui_profiles.go implements the loopback-only Web UI dynamic profile
// router (`/api/ui-profiles`, `/api/ui-profiles/select`, live `/api/ui-config`,
// `/api/ui-update`, `/api/events` SSE, and ConnectRPC multiplexing) so `flowsk ui`
// can inspect and switch cleanly between local, Docker, and remote profiles
// registered in `~/.flowsk/config.yaml` without restarting the local server or
// leaking bearer tokens or host filesystem paths to browser clients.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/mindmain/flowsk/gen/go/flowsk/audit/v1/flowsk_audit_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/language/v1/flowsk_language_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/objective/v1/flowsk_objective_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/project/v1/flowsk_project_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/question/v1/flowsk_question_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/sync/v1/flowsk_sync_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/task/v1/flowsk_task_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/tracker/v1/flowsk_tracker_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/webhook/v1/flowsk_webhook_pbconnect"
	"github.com/mindmain/flowsk/gen/go/flowsk/workspace/v1/flowsk_workspace_pbconnect"
	"github.com/mindmain/flowsk/internal/adapter/updatecheck"
	"github.com/mindmain/flowsk/internal/adapter/volume"
	"github.com/mindmain/flowsk/internal/adapter/webui"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/config"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/gitref"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"github.com/mindmain/flowsk/internal/version"
)

const (
	uiProfileProbeTimeout      = 3 * time.Second
	uiProfileSelectMaxBodySize = 4096
)

var allConnectServicePrefixes = []string{
	flowsk_workspace_pbconnect.WorkspaceServiceName,
	flowsk_project_pbconnect.ProjectServiceName,
	flowsk_objective_pbconnect.ObjectiveServiceName,
	flowsk_task_pbconnect.TaskServiceName,
	flowsk_question_pbconnect.QuestionServiceName,
	flowsk_language_pbconnect.LanguageServiceName,
	flowsk_audit_pbconnect.AuditServiceName,
	flowsk_sync_pbconnect.SyncServiceName,
	flowsk_tracker_pbconnect.TrackerServiceName,
	flowsk_webhook_pbconnect.WebhookServiceName,
}

// uiProfileSummary represents a single sanitized profile descriptor returned by
// `GET /api/ui-profiles`. Secret bearer tokens and host filesystem paths
// (`db_path`, `compose_dir`) are strictly omitted.
type uiProfileSummary struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	ServerURL  string `json:"serverUrl,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	Active     bool   `json:"active"`
	HasAuth    bool   `json:"hasAuth"`
}

// uiProfilesResponse models the JSON payload returned by `GET /api/ui-profiles`.
type uiProfilesResponse struct {
	SwitchingEnabled bool               `json:"switchingEnabled"`
	ActiveProfile    string             `json:"activeProfile"`
	Profiles         []uiProfileSummary `json:"profiles"`
}

// uiProfileSelectRequest models the JSON body accepted by `POST /api/ui-profiles/select`.
type uiProfileSelectRequest struct {
	Name    string `json:"name"`
	Persist bool   `json:"persist,omitempty"`
}

// uiProfileSelectResponse models the JSON payload returned on a successful profile switch.
type uiProfileSelectResponse struct {
	ActiveProfile string           `json:"activeProfile"`
	Persisted     bool             `json:"persisted"`
	Profile       uiProfileSummary `json:"profile"`
}

type uiProfileTarget struct {
	Name        string
	Kind        config.ProfileKind
	Synthetic   bool
	DBDriver    string
	DBDSN       string
	VolumeDir   string
	AutoMigrate bool
	ServerURL   string
	targetURL   *url.URL
	AuthToken   string
	Workspace   string
	Project     string
	Actor       string
	InstanceID  string
	proxy       *httputil.ReverseProxy
}

type localProfileBackend struct {
	dsn           string
	driver        string
	engine        *localEngine
	mux           *http.ServeMux
	bootCfg       webui.RuntimeBootstrap
	backendCtx    context.Context
	cancelBackend context.CancelFunc
	stopRelay     context.CancelFunc
	relayWG       *sync.WaitGroup
	inflightWG    sync.WaitGroup
}

func (b *localProfileBackend) close() error {
	if b == nil {
		return nil
	}
	if b.stopRelay != nil {
		b.stopRelay()
	}
	if b.cancelBackend != nil {
		b.cancelBackend()
	}
	if b.relayWG != nil {
		_ = waitGroupWithTimeout(b.relayWG, 5*time.Second)
	}
	b.inflightWG.Wait()
	if b.engine != nil && b.engine.adapter != nil {
		return b.engine.adapter.Close()
	}
	return nil
}

type uiProfileRouterConfig struct {
	RootCtx          context.Context
	ServeCfg         cli.ServeConfig
	GlobalOpts       cli.GlobalOptions
	ConfigPath       string
	ProfileStore     *config.ProfileStore
	InboundToken     string
	SessionSecret    []byte
	Checker          *updatecheck.Checker
	SwitchingEnabled bool
	ProbeClient      *http.Client
	OpenLocalFn      func(ctx context.Context, target *uiProfileTarget) (*localProfileBackend, error)
}

// uiProfileRouter coordinates live loopback profile inspection and switching across
// local SQLite/PostgreSQL engines and Docker/remote ConnectRPC reverse proxies.
type uiProfileRouter struct {
	cfg              cli.ServeConfig
	opts             cli.GlobalOptions
	configPath       string
	inboundToken     string
	sessionSecret    []byte
	checker          *updatecheck.Checker
	switchingEnabled bool
	probeClient      *http.Client
	openLocalFn      func(ctx context.Context, target *uiProfileTarget) (*localProfileBackend, error)
	rootCtx          context.Context

	mu            sync.RWMutex
	profiles      map[string]*uiProfileTarget
	order         []string
	activeName    string
	activeLocal   *localProfileBackend
	sessionTokens map[string]string
}

func newUIProfileRouter(rc uiProfileRouterConfig) (*uiProfileRouter, error) {
	rootCtx := rc.RootCtx
	if rootCtx == nil {
		rootCtx = context.Background()
	}

	var store config.ProfileStore
	configPath := strings.TrimSpace(rc.ConfigPath)
	if rc.ProfileStore != nil {
		store = *rc.ProfileStore
		if store.Profiles == nil {
			store.Profiles = map[string]config.ProfileConfig{}
		}
	} else if configPath != "" {
		loaded, err := config.LoadProfileStore(configPath)
		if err != nil {
			return nil, fmt.Errorf("load profile store %q: %w", configPath, err)
		}
		store = loaded
	} else {
		store = config.ProfileStore{
			Profiles: map[string]config.ProfileConfig{},
			Extra:    map[string]any{},
		}
	}

	probeClient := rc.ProbeClient
	if probeClient == nil {
		probeClient = &http.Client{Timeout: uiProfileProbeTimeout}
	}

	router := &uiProfileRouter{
		cfg:              rc.ServeCfg,
		opts:             rc.GlobalOpts,
		configPath:       configPath,
		inboundToken:     strings.TrimSpace(rc.InboundToken),
		sessionSecret:    rc.SessionSecret,
		checker:          rc.Checker,
		switchingEnabled: rc.SwitchingEnabled,
		probeClient:      probeClient,
		rootCtx:          rootCtx,
		profiles:         map[string]*uiProfileTarget{},
		sessionTokens:    map[string]string{},
	}
	if rc.OpenLocalFn != nil {
		router.openLocalFn = rc.OpenLocalFn
	} else {
		router.openLocalFn = router.defaultOpenLocalBackend
	}

	effName, effProf, fromNamed, resolveErr := config.ResolveEffectiveProfile(store, rc.GlobalOpts.Profile)
	if resolveErr != nil && strings.TrimSpace(rc.GlobalOpts.Profile) != "" {
		return nil, resolveErr
	}
	if router.inboundToken == "" && strings.TrimSpace(rc.GlobalOpts.AuthToken) != "" {
		if strings.TrimSpace(os.Getenv("FLOWSK_AUTH_TOKEN")) != "" ||
			!fromNamed ||
			strings.TrimSpace(rc.GlobalOpts.AuthToken) != strings.TrimSpace(effProf.AuthToken) {
			router.inboundToken = strings.TrimSpace(rc.GlobalOpts.AuthToken)
		}
	}

	router.mu.Lock()
	router.applyStoreLocked(store, effName, fromNamed, true)
	initialTarget := router.profiles[router.activeName]
	router.mu.Unlock()

	if initialTarget == nil {
		return nil, errors.New("app.newUIProfileRouter: no active UI profile resolved")
	}

	if initialTarget.Kind == config.ProfileKindLocal {
		localBackend, err := router.openLocalFn(rootCtx, initialTarget)
		if err != nil {
			return nil, err
		}
		router.mu.Lock()
		router.activeLocal = localBackend
		if initialTarget.InstanceID == "" && localBackend.bootCfg.InstanceID != "" {
			initialTarget.InstanceID = localBackend.bootCfg.InstanceID
		}
		router.mu.Unlock()
	} else if initialTarget.targetURL != nil {
		// Best-effort non-fatal probe so startup succeeds even before an external
		// peer finishes booting, while capturing instanceId if already healthy.
		probeCtx, cancel := context.WithTimeout(rootCtx, uiProfileProbeTimeout)
		if remoteCfg, ok := router.fetchRemoteUIConfig(probeCtx, initialTarget); ok && remoteCfg.InstanceID != "" {
			router.mu.Lock()
			if initialTarget.InstanceID == "" {
				initialTarget.InstanceID = remoteCfg.InstanceID
			}
			router.mu.Unlock()
		}
		cancel()
	}

	return router, nil
}

func (r *uiProfileRouter) Close() error {
	r.mu.Lock()
	local := r.activeLocal
	r.activeLocal = nil
	r.mu.Unlock()
	return local.close()
}

func (r *uiProfileRouter) applyStoreLocked(store config.ProfileStore, preferredActive string, fromNamed bool, initial bool) {
	existingInstances := make(map[string]string, len(r.profiles))
	for name, t := range r.profiles {
		if t.InstanceID != "" {
			existingInstances[name] = t.InstanceID
		}
	}

	nextProfiles := make(map[string]*uiProfileTarget, len(store.Profiles)+2)
	names := make([]string, 0, len(store.Profiles))
	hasLocal := false

	for name, prof := range store.Profiles {
		norm, normErr := normalizeRouterProfile(name, prof)
		if normErr != nil {
			continue
		}
		target, err := r.buildProfileTarget(name, norm, false, store)
		if err != nil {
			continue
		}
		if target.InstanceID == "" {
			target.InstanceID = existingInstances[name]
		}
		if target.Kind == config.ProfileKindLocal {
			hasLocal = true
		}
		nextProfiles[name] = target
		names = append(names, name)
	}
	sort.Strings(names)

	remoteOverride := r.opts.IsRemoteMode() &&
		(!fromNamed || !sameServerTarget(r.opts.ServerURL, store.Profiles[preferredActive].ServerURL))

	if remoteOverride {
		syntheticName := "current"
		if _, exists := nextProfiles[syntheticName]; exists {
			syntheticName = "cli-remote"
		}
		prof := config.ProfileConfig{
			Kind:      config.ProfileKindRemote,
			ServerURL: strings.TrimSpace(r.opts.ServerURL),
			AuthToken: strings.TrimSpace(r.opts.AuthToken),
			Workspace: strings.TrimSpace(r.opts.Workspace),
			Project:   strings.TrimSpace(r.opts.Project),
			Actor:     strings.TrimSpace(r.opts.Actor),
		}
		if target, err := r.buildProfileTarget(syntheticName, prof, true, store); err == nil {
			if target.InstanceID == "" {
				target.InstanceID = existingInstances[syntheticName]
			}
			nextProfiles[syntheticName] = target
			names = append([]string{syntheticName}, names...)
			if initial || r.activeName == "" {
				r.activeName = syntheticName
			}
		}
	}

	if !hasLocal && (!r.opts.IsRemoteMode() || len(store.Profiles) > 0) {
		localName := "local"
		if _, exists := nextProfiles[localName]; !exists {
			localProf := config.ProfileConfig{
				Kind:      config.ProfileKindLocal,
				DBPath:    strings.TrimSpace(store.DBPath),
				Workspace: strings.TrimSpace(store.Workspace),
				Project:   strings.TrimSpace(store.Project),
				Actor:     strings.TrimSpace(store.Actor),
			}
			if target, err := r.buildProfileTarget(localName, localProf, true, store); err == nil {
				if target.InstanceID == "" {
					target.InstanceID = existingInstances[localName]
				}
				nextProfiles[localName] = target
				names = append([]string{localName}, names...)
			}
		}
	}

	if len(nextProfiles) == 0 {
		localProf := config.ProfileConfig{
			Kind:      config.ProfileKindLocal,
			DBPath:    strings.TrimSpace(r.cfg.DBDSN),
			Workspace: strings.TrimSpace(r.opts.Workspace),
			Project:   strings.TrimSpace(r.opts.Project),
			Actor:     strings.TrimSpace(r.opts.Actor),
		}
		if target, err := r.buildProfileTarget("local", localProf, true, store); err == nil {
			if target.InstanceID == "" {
				target.InstanceID = existingInstances["local"]
			}
			nextProfiles["local"] = target
			names = []string{"local"}
		}
	}

	for name := range r.sessionTokens {
		nextTarget, exists := nextProfiles[name]
		if !exists || nextTarget == nil || nextTarget.Kind == config.ProfileKindLocal {
			delete(r.sessionTokens, name)
			continue
		}
		prevTarget := r.profiles[name]
		if prevTarget != nil && (prevTarget.Kind != nextTarget.Kind ||
			prevTarget.AuthToken != nextTarget.AuthToken ||
			!sameServerTarget(prevTarget.ServerURL, nextTarget.ServerURL)) {
			delete(r.sessionTokens, name)
		}
	}

	r.profiles = nextProfiles
	r.order = names

	if initial || r.activeName == "" {
		switch {
		case r.activeName != "" && nextProfiles[r.activeName] != nil:
		case preferredActive != "" && nextProfiles[preferredActive] != nil:
			r.activeName = preferredActive
		case nextProfiles["local"] != nil:
			r.activeName = "local"
		case len(names) > 0:
			r.activeName = names[0]
		}
	} else if nextProfiles[r.activeName] == nil {
		if len(names) > 0 {
			r.activeName = names[0]
		} else {
			r.activeName = ""
		}
	}
}

func (r *uiProfileRouter) buildProfileTarget(name string, prof config.ProfileConfig, synthetic bool, store config.ProfileStore) (*uiProfileTarget, error) {
	defaultWS := firstNonEmpty(prof.Workspace, store.Workspace, r.cfg.UIWorkspace, r.opts.Workspace, "default")
	defaultProj := firstNonEmpty(prof.Project, store.Project, r.cfg.UIProject, r.opts.Project)
	defaultActor := sanitizeActorHandle(firstNonEmpty(prof.Actor, store.Actor, r.cfg.UIActor, r.opts.Actor, "web-operator"))

	target := &uiProfileTarget{
		Name:        name,
		Kind:        prof.Kind,
		Synthetic:   synthetic,
		AuthToken:   strings.TrimSpace(prof.AuthToken),
		Workspace:   defaultWS,
		Project:     defaultProj,
		Actor:       defaultActor,
		InstanceID:  strings.TrimSpace(prof.InstanceID),
		AutoMigrate: true,
	}

	if prof.Kind == config.ProfileKindLocal {
		driver := strings.ToLower(strings.TrimSpace(r.cfg.DBDriver))
		if driver == "" {
			driver = "sqlite"
		}
		target.DBDriver = driver
		if prof.DBPath != "" {
			target.DBDriver = "sqlite"
			target.DBDSN = expandHomePath(prof.DBPath)
		} else if !r.opts.IsRemoteMode() && strings.TrimSpace(r.cfg.DBDSN) != "" {
			target.DBDSN = strings.TrimSpace(r.cfg.DBDSN)
			target.AutoMigrate = r.cfg.AutoMigrate
		} else {
			defaultDB, err := cli.DefaultLocalDBFile()
			if err != nil {
				return nil, err
			}
			target.DBDSN = defaultDB
		}
		if target.DBDriver == "sqlite" {
			target.VolumeDir = strings.TrimSpace(r.cfg.VolumeDir)
		}
		return target, nil
	}

	parsedURL, err := parseRemoteTargetURL(prof.ServerURL)
	if err != nil {
		return nil, err
	}
	target.targetURL = parsedURL
	target.ServerURL = sanitizePublicServerURL(parsedURL)
	targetName := target.Name
	staticToken := target.AuthToken
	target.proxy = buildProfileReverseProxy(parsedURL, func() string {
		return firstNonEmpty(r.sessionTokenFor(targetName), staticToken)
	})
	return target, nil
}

func normalizeRouterProfile(name string, prof config.ProfileConfig) (config.ProfileConfig, error) {
	out := prof
	if out.Kind == "" {
		switch {
		case out.Docker != nil:
			out.Kind = config.ProfileKindDocker
		case strings.TrimSpace(out.ServerURL) != "":
			out.Kind = config.ProfileKindRemote
		default:
			out.Kind = config.ProfileKindLocal
		}
	}
	if !out.Kind.Valid() {
		return config.ProfileConfig{}, fmt.Errorf("profile %q has invalid kind %q", name, out.Kind)
	}
	return out, nil
}

func parseRemoteTargetURL(raw string) (*url.URL, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil, errs.Validation("app.parseRemoteTargetURL", "remote profile server_url must not be empty")
	}
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, errs.Validation("app.parseRemoteTargetURL", fmt.Sprintf("invalid HTTP/HTTPS target URL %q", trimmed))
	}
	return parsed, nil
}

func sanitizePublicServerURL(u *url.URL) string {
	if u == nil {
		return ""
	}
	cloned := *u
	cloned.User = nil
	cloned.RawQuery = ""
	cloned.Fragment = ""
	return strings.TrimRight(cloned.String(), "/")
}

func sameServerTarget(a, b string) bool {
	return strings.TrimRight(strings.TrimSpace(a), "/") == strings.TrimRight(strings.TrimSpace(b), "/")
}

func expandHomePath(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "~" || strings.HasPrefix(trimmed, "~/") {
		if home, err := os.UserHomeDir(); err == nil && home != "" {
			if trimmed == "~" {
				return home
			}
			return strings.Replace(trimmed, "~", home, 1)
		}
	}
	return trimmed
}

func (r *uiProfileRouter) sessionTokenFor(name string) string {
	if r == nil || name == "" {
		return ""
	}
	r.mu.RLock()
	tok := r.sessionTokens[name]
	r.mu.RUnlock()
	return tok
}

func buildProfileReverseProxy(targetURL *url.URL, tokenFn func() string) *httputil.ReverseProxy {
	transport := &http.Transport{
		Proxy: http.ProxyFromEnvironment,
		DialContext: (&net.Dialer{
			Timeout:   5 * time.Second,
			KeepAlive: 30 * time.Second,
		}).DialContext,
		TLSHandshakeTimeout:   5 * time.Second,
		ExpectContinueTimeout: 1 * time.Second,
	}
	proxy := &httputil.ReverseProxy{
		FlushInterval: -1,
		Transport:     transport,
		Rewrite: func(pr *httputil.ProxyRequest) {
			pr.SetURL(targetURL)
			pr.Out.Host = targetURL.Host
			pr.Out.Header.Del("Origin")
			pr.Out.Header.Del("Cookie")
			var authToken string
			if tokenFn != nil {
				authToken = strings.TrimSpace(tokenFn())
			}
			if authToken != "" && strings.TrimSpace(pr.In.Header.Get("Authorization")) == "" {
				pr.Out.Header.Set("Authorization", "Bearer "+authToken)
			}
		},
		ErrorHandler: func(w http.ResponseWriter, _ *http.Request, _ error) {
			writeJSONErrorResponse(w, http.StatusBadGateway, "upstream Flowsk profile is unreachable")
		},
	}
	return proxy
}

func (r *uiProfileRouter) defaultOpenLocalBackend(rootCtx context.Context, target *uiProfileTarget) (*localProfileBackend, error) {
	driver := strings.ToLower(strings.TrimSpace(target.DBDriver))
	if driver == "" {
		driver = "sqlite"
	}
	if driver == "sqlite" && strings.TrimSpace(target.VolumeDir) != "" {
		if vol, vErr := volume.NewSharedVolumeAdapterWithDB(target.VolumeDir, target.DBDSN); vErr == nil {
			_, _ = vol.EnsureLayout(rootCtx)
		}
	}

	var (
		eng *localEngine
		err error
	)
	switch driver {
	case "sqlite":
		eng, err = newSQLiteEngine(rootCtx, target.DBDSN, target.AutoMigrate)
	case "postgres":
		eng, err = newPostgresEngine(rootCtx, target.DBDSN, target.AutoMigrate)
	default:
		return nil, errs.Validation("app.defaultOpenLocalBackend", fmt.Sprintf("unsupported db driver %q", driver))
	}
	if err != nil {
		return nil, err
	}

	handlers, opts, broker, err := newLocalEngineConnectHandlers(eng, r.inboundToken, r.sessionSecret)
	if err != nil {
		_ = eng.adapter.Close()
		return nil, err
	}

	mux := connectrpc.NewMux(handlers, opts...)
	mountSSEOnMux(mux, eng, broker, r.inboundToken, r.sessionSecret)

	backendCtx, cancelBackend := context.WithCancel(rootCtx)
	stopRelay, relayWG := startEngineAuditRelay(backendCtx, eng, broker)

	bootCfg := buildEngineUIBootstrap(backendCtx, eng, r.cfg, cli.GlobalOptions{
		Workspace: target.Workspace,
		Project:   target.Project,
		Actor:     target.Actor,
	})

	return &localProfileBackend{
		dsn:           target.DBDSN,
		driver:        driver,
		engine:        eng,
		mux:           mux,
		bootCfg:       bootCfg,
		backendCtx:    backendCtx,
		cancelBackend: cancelBackend,
		stopRelay:     stopRelay,
		relayWG:       relayWG,
	}, nil
}

func (r *uiProfileRouter) syncProfilesFromDiskLocked() {
	if r.configPath == "" {
		return
	}
	store, err := config.LoadProfileStore(r.configPath)
	if err != nil {
		return
	}
	r.applyStoreLocked(store, "", false, false)
}

func (r *uiProfileRouter) buildProfileSummaryLocked(target *uiProfileTarget, activeName string, includeSensitiveMeta bool) uiProfileSummary {
	hasAuth := target.Kind != config.ProfileKindLocal &&
		(target.AuthToken != "" || r.sessionTokens[target.Name] != "")
	summary := uiProfileSummary{
		Name:      target.Name,
		Kind:      string(target.Kind),
		Workspace: target.Workspace,
		Active:    target.Name == activeName,
		HasAuth:   hasAuth,
	}
	if includeSensitiveMeta {
		summary.ServerURL = target.ServerURL
		summary.InstanceID = target.InstanceID
		if target.Name == activeName && r.activeLocal != nil && r.activeLocal.bootCfg.InstanceID != "" {
			summary.InstanceID = r.activeLocal.bootCfg.InstanceID
		}
	}
	return summary
}

// HandleProfilesList serves `GET /api/ui-profiles`, returning sanitized profile
// summaries without exposing `auth_token`, `db_path`, or `compose_dir`.
func (r *uiProfileRouter) HandleProfilesList(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	applyUIUpdateSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	authed := r.inboundToken == "" || verifyRequestToken(req.Header, req.Cookies(), r.inboundToken, r.sessionSecret)

	r.mu.Lock()
	r.syncProfilesFromDiskLocked()
	activeName := r.activeName
	if !authed {
		resp := uiProfilesResponse{
			SwitchingEnabled: false,
			ActiveProfile:    activeName,
			Profiles:         []uiProfileSummary{},
		}
		if t, ok := r.profiles[activeName]; ok {
			resp.Profiles = append(resp.Profiles, r.buildProfileSummaryLocked(t, activeName, false))
		}
		r.mu.Unlock()
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(resp)
		}
		return
	}

	profilesOut := make([]uiProfileSummary, 0, len(r.order))
	for _, name := range r.order {
		if t, ok := r.profiles[name]; ok {
			profilesOut = append(profilesOut, r.buildProfileSummaryLocked(t, activeName, true))
		}
	}
	resp := uiProfilesResponse{
		SwitchingEnabled: r.switchingEnabled,
		ActiveProfile:    activeName,
		Profiles:         profilesOut,
	}
	r.mu.Unlock()

	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// HandleProfileSelect serves `POST /api/ui-profiles/select` on loopback
// `flowsk ui` listeners, verifying target health before committing the switch.
func (r *uiProfileRouter) HandleProfileSelect(w http.ResponseWriter, req *http.Request) {
	applyUIUpdateSecurityHeaders(w)
	if req.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONErrorResponse(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	if !r.switchingEnabled {
		writeJSONErrorResponse(w, http.StatusForbidden, "profile switching is disabled outside loopback flowsk ui")
		return
	}
	if r.inboundToken != "" && !verifyRequestToken(req.Header, req.Cookies(), r.inboundToken, r.sessionSecret) {
		writeProxyUnauthenticated(w)
		return
	}

	limited := http.MaxBytesReader(w, req.Body, uiProfileSelectMaxBodySize)
	defer func() { _ = limited.Close() }()
	raw, err := io.ReadAll(limited)
	if err != nil {
		writeJSONErrorResponse(w, http.StatusBadRequest, "request body exceeds limit or is unreadable")
		return
	}
	var payload uiProfileSelectRequest
	if len(bytes.TrimSpace(raw)) == 0 {
		writeJSONErrorResponse(w, http.StatusBadRequest, "profile name is required")
		return
	}
	if err := json.Unmarshal(raw, &payload); err != nil {
		writeJSONErrorResponse(w, http.StatusBadRequest, "invalid JSON payload")
		return
	}
	targetName := strings.TrimSpace(payload.Name)
	if targetName == "" {
		writeJSONErrorResponse(w, http.StatusBadRequest, "profile name is required")
		return
	}

	r.mu.Lock()
	r.syncProfilesFromDiskLocked()
	target, ok := r.profiles[targetName]
	currentActive := r.activeName
	currentLocal := r.activeLocal
	r.mu.Unlock()

	if !ok || target == nil {
		writeJSONErrorResponse(w, http.StatusBadRequest, fmt.Sprintf("profile %q not found", targetName))
		return
	}

	if target.Kind != config.ProfileKindLocal {
		probeCtx, cancel := context.WithTimeout(req.Context(), uiProfileProbeTimeout)
		probeErr := r.probeRemoteHealth(probeCtx, target.targetURL)
		if probeErr != nil {
			cancel()
			writeJSONErrorResponse(w, http.StatusBadGateway, fmt.Sprintf("profile %q is unreachable (%v)", targetName, probeErr))
			return
		}
		remoteCfg, hasCfg := r.fetchRemoteUIConfig(probeCtx, target)
		cancel()

		var toClose *localProfileBackend
		r.mu.Lock()
		if hasCfg && remoteCfg.InstanceID != "" {
			target.InstanceID = remoteCfg.InstanceID
		}
		if currentActive != targetName || r.activeLocal != nil {
			toClose = r.activeLocal
			r.activeLocal = nil
		}
		r.activeName = targetName
		summary := r.buildProfileSummaryLocked(target, r.activeName, true)
		r.mu.Unlock()

		_ = toClose.close()

		persisted, err := r.maybePersistActiveProfile(payload.Persist, targetName, target)
		if err != nil {
			writeJSONErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("persist active profile: %v", err))
			return
		}
		writeJSONResponse(w, http.StatusOK, uiProfileSelectResponse{
			ActiveProfile: targetName,
			Persisted:     persisted,
			Profile:       summary,
		})
		return
	}

	sameRunningLocal := currentLocal != nil &&
		currentLocal.driver == target.DBDriver &&
		currentLocal.dsn == target.DBDSN

	var newLocal *localProfileBackend
	if !sameRunningLocal {
		newLocal, err = r.openLocalFn(r.rootCtx, target)
		if err != nil {
			writeJSONErrorResponse(w, http.StatusBadGateway, fmt.Sprintf("open local profile %q: %v", targetName, err))
			return
		}
	}

	var toClose *localProfileBackend
	r.mu.Lock()
	if newLocal != nil {
		toClose = r.activeLocal
		r.activeLocal = newLocal
		if newLocal.bootCfg.InstanceID != "" {
			target.InstanceID = newLocal.bootCfg.InstanceID
		}
	} else if r.activeLocal != nil {
		r.activeLocal.bootCfg = buildEngineUIBootstrap(r.rootCtx, r.activeLocal.engine, r.cfg, cli.GlobalOptions{
			Workspace: target.Workspace,
			Project:   target.Project,
			Actor:     target.Actor,
		})
		if r.activeLocal.bootCfg.InstanceID != "" {
			target.InstanceID = r.activeLocal.bootCfg.InstanceID
		}
	}
	r.activeName = targetName
	summary := r.buildProfileSummaryLocked(target, r.activeName, true)
	r.mu.Unlock()

	if toClose != nil {
		_ = toClose.close()
	}

	persisted, err := r.maybePersistActiveProfile(payload.Persist, targetName, target)
	if err != nil {
		writeJSONErrorResponse(w, http.StatusInternalServerError, fmt.Sprintf("persist active profile: %v", err))
		return
	}
	writeJSONResponse(w, http.StatusOK, uiProfileSelectResponse{
		ActiveProfile: targetName,
		Persisted:     persisted,
		Profile:       summary,
	})
}

func (r *uiProfileRouter) maybePersistActiveProfile(persist bool, targetName string, target *uiProfileTarget) (bool, error) {
	if !persist || r.configPath == "" {
		return false, nil
	}
	store, err := config.LoadProfileStore(r.configPath)
	if err != nil {
		return false, err
	}
	if store.Profiles == nil {
		store.Profiles = map[string]config.ProfileConfig{}
	}
	if _, exists := store.Profiles[targetName]; exists {
		store.ActiveProfile = targetName
	} else if target != nil && target.Synthetic && target.Kind == config.ProfileKindLocal {
		if strings.TrimSpace(store.ServerURL) == "" {
			store.ActiveProfile = ""
		} else {
			store.Profiles[targetName] = config.ProfileConfig{
				Kind:      config.ProfileKindLocal,
				DBPath:    target.DBDSN,
				Workspace: target.Workspace,
				Project:   target.Project,
				Actor:     target.Actor,
			}
			store.ActiveProfile = targetName
		}
	} else {
		return false, fmt.Errorf("profile %q cannot be persisted as CLI active-profile", targetName)
	}
	if err := config.SaveProfileStore(r.configPath, store); err != nil {
		return false, err
	}
	r.mu.Lock()
	if target != nil {
		target.Synthetic = false
	}
	r.mu.Unlock()
	return true, nil
}

// HandleUIAuth serves `POST` and `DELETE /api/ui-auth` for loopback `flowsk ui`,
// delegating local/inbound-token authentication to session cookies while supporting
// strictly in-memory per-profile bearer token unlock for remote/Docker profiles.
func (r *uiProfileRouter) HandleUIAuth(w http.ResponseWriter, req *http.Request) {
	applyUIUpdateSecurityHeaders(w)
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	r.mu.RLock()
	active := r.profiles[r.activeName]
	r.mu.RUnlock()

	if r.inboundToken != "" || active == nil || active.Kind == config.ProfileKindLocal {
		newUIAuthHandler(r.inboundToken, r.sessionSecret)(w, req)
		return
	}

	switch req.Method {
	case http.MethodPost:
		limited := http.MaxBytesReader(w, req.Body, uiProfileSelectMaxBodySize)
		defer func() { _ = limited.Close() }()
		raw, err := io.ReadAll(limited)
		if err != nil {
			writeJSONResponse(w, http.StatusBadRequest, uiAuthResponse{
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
				writeJSONResponse(w, http.StatusBadRequest, uiAuthResponse{
					Authenticated: false,
					Error:         "invalid JSON payload",
				})
				return
			}
		}
		token := strings.TrimSpace(payload.Token)
		if token == "" {
			writeJSONResponse(w, http.StatusUnauthorized, uiAuthResponse{
				Authenticated: false,
				Error:         "invalid authentication token",
			})
			return
		}

		probeCtx, cancel := context.WithTimeout(req.Context(), uiProfileProbeTimeout)
		remoteCfg, statusCode, probeErr := r.fetchRemoteUIConfigWithToken(probeCtx, active.targetURL, token)
		cancel()

		if probeErr != nil {
			writeJSONResponse(w, http.StatusBadGateway, uiAuthResponse{
				Authenticated: false,
				Error:         fmt.Sprintf("upstream profile %q is unreachable (%v)", active.Name, probeErr),
			})
			return
		}
		if statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden {
			writeJSONResponse(w, http.StatusUnauthorized, uiAuthResponse{
				Authenticated: false,
				Error:         "invalid authentication token",
			})
			return
		}
		if statusCode != http.StatusOK {
			writeJSONResponse(w, http.StatusBadGateway, uiAuthResponse{
				Authenticated: false,
				Error:         fmt.Sprintf("upstream profile %q returned HTTP %d during auth probe", active.Name, statusCode),
			})
			return
		}
		if !remoteCfg.Authenticated {
			writeJSONResponse(w, http.StatusUnauthorized, uiAuthResponse{
				Authenticated: false,
				Error:         "invalid authentication token",
			})
			return
		}

		r.mu.Lock()
		if current := r.profiles[active.Name]; current != nil && current.Kind != config.ProfileKindLocal && sameServerTarget(current.ServerURL, active.ServerURL) {
			if r.sessionTokens == nil {
				r.sessionTokens = map[string]string{}
			}
			r.sessionTokens[active.Name] = token
			if remoteCfg.InstanceID != "" && current.InstanceID == "" {
				current.InstanceID = remoteCfg.InstanceID
			}
		}
		r.mu.Unlock()

		writeJSONResponse(w, http.StatusOK, uiAuthResponse{Authenticated: true})

	case http.MethodDelete:
		r.mu.Lock()
		delete(r.sessionTokens, active.Name)
		r.mu.Unlock()
		writeJSONResponse(w, http.StatusOK, uiAuthResponse{Authenticated: false})

	default:
		w.Header().Set("Allow", "POST, DELETE")
		writeJSONResponse(w, http.StatusMethodNotAllowed, uiAuthResponse{
			Authenticated: false,
			Error:         "method not allowed",
		})
	}
}

// HandleUIConfig serves `GET /api/ui-config` reflecting the currently active
// profile's instance ID, workspace, project, actor, server version, and auth state.
func (r *uiProfileRouter) HandleUIConfig(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	r.mu.RLock()
	active := r.profiles[r.activeName]
	local := r.activeLocal
	activeInstanceID := ""
	if active != nil {
		activeInstanceID = active.InstanceID
	}
	r.mu.RUnlock()

	wsSlug := "default"
	if active != nil && strings.TrimSpace(active.Workspace) != "" {
		wsSlug = active.Workspace
	}
	if r.inboundToken != "" && !verifyRequestToken(req.Header, req.Cookies(), r.inboundToken, r.sessionSecret) {
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(uiConfigUnauthenticatedResponse{
				WorkspaceSlug: wsSlug,
				AuthRequired:  true,
				Authenticated: false,
			})
		}
		return
	}

	if active != nil && active.Kind == config.ProfileKindLocal && local != nil {
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(uiConfigAuthenticatedResponse{
				InstanceID:    local.bootCfg.InstanceID,
				ServerVersion: local.bootCfg.ServerVersion,
				WorkspaceID:   local.bootCfg.WorkspaceID,
				WorkspaceSlug: local.bootCfg.WorkspaceSlug,
				ProjectSlug:   local.bootCfg.ProjectSlug,
				ActorID:       local.bootCfg.ActorID,
				ActorHandle:   local.bootCfg.ActorHandle,
				GitBranch:     gitref.EffectiveFilter(local.bootCfg.GitBranch),
				AuthRequired:  r.inboundToken != "",
				Authenticated: true,
			})
		}
		return
	}

	if active == nil {
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(uiConfigAuthenticatedResponse{
				ServerVersion: version.NormalizedTag(),
				WorkspaceSlug: "default",
				AuthRequired:  r.inboundToken != "",
				Authenticated: true,
			})
		}
		return
	}

	usedToken := firstNonEmpty(r.sessionTokenFor(active.Name), active.AuthToken)
	probeCtx, cancel := context.WithTimeout(req.Context(), uiProfileProbeTimeout)
	remoteCfg, statusCode, probeErr := r.fetchRemoteUIConfigWithToken(probeCtx, active.targetURL, usedToken)
	cancel()
	ok := probeErr == nil && statusCode == http.StatusOK

	resp := uiConfigAuthenticatedResponse{
		InstanceID:    activeInstanceID,
		ServerVersion: version.NormalizedTag(),
		WorkspaceSlug: wsSlug,
		ProjectSlug:   firstNonEmpty(active.Project, r.cfg.UIProject, r.opts.Project),
		ActorHandle:   sanitizeActorHandle(firstNonEmpty(active.Actor, r.cfg.UIActor, r.opts.Actor, "web-operator")),
		GitBranch:     gitref.EffectiveFilter(r.cfg.UIBranch),
		AuthRequired:  r.inboundToken != "",
		Authenticated: true,
	}
	if ok {
		if remoteCfg.InstanceID != "" {
			resp.InstanceID = remoteCfg.InstanceID
			r.mu.Lock()
			if current := r.profiles[active.Name]; current == active {
				current.InstanceID = remoteCfg.InstanceID
			}
			r.mu.Unlock()
		}
		resp.ServerVersion = firstNonEmpty(remoteCfg.ServerVersion, resp.ServerVersion)
		if active.Workspace == "" || strings.EqualFold(active.Workspace, remoteCfg.WorkspaceSlug) {
			resp.WorkspaceID = remoteCfg.WorkspaceID
			resp.WorkspaceSlug = firstNonEmpty(remoteCfg.WorkspaceSlug, resp.WorkspaceSlug)
		} else {
			resp.WorkspaceSlug = active.Workspace
		}
		resp.ProjectSlug = firstNonEmpty(active.Project, r.cfg.UIProject, remoteCfg.ProjectSlug)
		if resp.GitBranch == "" {
			resp.GitBranch = gitref.EffectiveFilter(remoteCfg.GitBranch)
		}
		if remoteCfg.ActorHandle != "" && active.Actor == "" {
			resp.ActorHandle = sanitizeActorHandle(remoteCfg.ActorHandle)
			resp.ActorID = remoteCfg.ActorID
		} else if strings.EqualFold(resp.ActorHandle, remoteCfg.ActorHandle) {
			resp.ActorID = remoteCfg.ActorID
		}
		if r.inboundToken == "" && remoteCfg.AuthRequired {
			resp.AuthRequired = true
			if !remoteCfg.Authenticated {
				resp.Authenticated = false
				resp.InstanceID = ""
				resp.ServerVersion = ""
				resp.ProjectSlug = ""
				resp.WorkspaceID = ""
				resp.ActorID = ""
				resp.GitBranch = ""
				if usedToken != "" {
					r.mu.Lock()
					if r.sessionTokens[active.Name] == usedToken {
						delete(r.sessionTokens, active.Name)
					}
					r.mu.Unlock()
				}
			}
		}
	} else if r.inboundToken == "" && probeErr == nil && (statusCode == http.StatusUnauthorized || statusCode == http.StatusForbidden) {
		resp.AuthRequired = true
		resp.Authenticated = false
		resp.InstanceID = ""
		resp.ServerVersion = ""
		resp.ProjectSlug = ""
		resp.WorkspaceID = ""
		resp.ActorID = ""
		resp.GitBranch = ""
		if usedToken != "" {
			r.mu.Lock()
			if r.sessionTokens[active.Name] == usedToken {
				delete(r.sessionTokens, active.Name)
			}
			r.mu.Unlock()
		}
	}

	w.WriteHeader(http.StatusOK)
	if req.Method == http.MethodGet {
		_ = json.NewEncoder(w).Encode(resp)
	}
}

// HandleUIUpdate serves `GET /api/ui-update` either from the local update checker
// (for local profiles) or proxied with server-side Bearer injection from the
// active Docker/remote profile.
func (r *uiProfileRouter) HandleUIUpdate(w http.ResponseWriter, req *http.Request) {
	if req.Method != http.MethodGet && req.Method != http.MethodHead {
		w.Header().Set("Allow", "GET, HEAD")
		http.Error(w, "method not allowed", http.StatusMethodNotAllowed)
		return
	}
	if r.inboundToken != "" && !verifyRequestToken(req.Header, req.Cookies(), r.inboundToken, r.sessionSecret) {
		applyUIUpdateSecurityHeaders(w)
		w.Header().Set("Content-Type", "application/json; charset=utf-8")
		w.Header().Set("Cache-Control", "no-store")
		w.WriteHeader(http.StatusOK)
		if req.Method == http.MethodGet {
			_ = json.NewEncoder(w).Encode(uiUpdateUnauthenticatedResponse{
				CurrentVersion:  "",
				UpdateAvailable: false,
			})
		}
		return
	}

	r.mu.RLock()
	active := r.profiles[r.activeName]
	r.mu.RUnlock()

	if active != nil && active.Kind != config.ProfileKindLocal && active.proxy != nil {
		active.proxy.ServeHTTP(w, req)
		return
	}
	newUIUpdateHandler(r.checker, r.inboundToken, r.sessionSecret)(w, req)
}

// ServeConnectOrSSE routes ConnectRPC requests and `/api/events` SSE streams
// dynamically to the active local engine mux or remote reverse proxy.
func (r *uiProfileRouter) ServeConnectOrSSE(w http.ResponseWriter, req *http.Request) {
	isSSE := req.URL != nil && req.URL.Path == connectrpc.EventsPath
	if isSSE {
		_ = http.NewResponseController(w).SetWriteDeadline(time.Time{})
	}

	if r.inboundToken != "" && !verifyRequestToken(req.Header, req.Cookies(), r.inboundToken, r.sessionSecret) {
		writeProxyUnauthenticated(w)
		return
	}

	r.mu.RLock()
	active := r.profiles[r.activeName]
	local := r.activeLocal
	if local != nil && active != nil && active.Kind == config.ProfileKindLocal {
		local.inflightWG.Add(1)
	}
	r.mu.RUnlock()

	if active == nil {
		writeJSONErrorResponse(w, http.StatusServiceUnavailable, "no active Flowsk profile configured")
		return
	}

	if active.Kind == config.ProfileKindLocal && local != nil {
		defer local.inflightWG.Done()
		if isSSE {
			// Bind the request context to local backend lifecycle so switching away
			// cleanly cancels SSE streams before closing the database adapter.
			streamCtx, cancel := context.WithCancelCause(req.Context())
			stop := context.AfterFunc(local.backendCtx, func() {
				cancel(errors.New("profile switched"))
			})
			defer func() {
				stop()
				cancel(nil)
			}()
			local.mux.ServeHTTP(w, req.WithContext(streamCtx))
			return
		}
		local.mux.ServeHTTP(w, req)
		return
	}

	if active.proxy != nil {
		active.proxy.ServeHTTP(w, req)
		return
	}

	writeJSONErrorResponse(w, http.StatusServiceUnavailable, "active profile backend is not initialized")
}

func (r *uiProfileRouter) probeRemoteHealth(ctx context.Context, targetURL *url.URL) error {
	if targetURL == nil {
		return errors.New("missing server URL")
	}
	probeURL := *targetURL
	probeURL.Path = strings.TrimRight(probeURL.Path, "/") + connectrpc.HealthzPath
	probeURL.RawQuery = ""
	probeURL.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, probeURL.String(), nil)
	if err != nil {
		return err
	}
	resp, err := r.probeClient.Do(req)
	if err != nil {
		return err
	}
	_ = resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("health check returned HTTP %d", resp.StatusCode)
	}
	return nil
}

func (r *uiProfileRouter) fetchRemoteUIConfig(ctx context.Context, target *uiProfileTarget) (uiConfigAuthenticatedResponse, bool) {
	if target == nil || target.targetURL == nil {
		return uiConfigAuthenticatedResponse{}, false
	}
	token := firstNonEmpty(r.sessionTokenFor(target.Name), target.AuthToken)
	out, status, err := r.fetchRemoteUIConfigWithToken(ctx, target.targetURL, token)
	if err != nil || status != http.StatusOK {
		return uiConfigAuthenticatedResponse{}, false
	}
	return out, true
}

func (r *uiProfileRouter) fetchRemoteUIConfigWithToken(
	ctx context.Context,
	targetURL *url.URL,
	token string,
) (uiConfigAuthenticatedResponse, int, error) {
	if targetURL == nil {
		return uiConfigAuthenticatedResponse{}, 0, errors.New("missing target URL")
	}
	cfgURL := *targetURL
	cfgURL.Path = strings.TrimRight(cfgURL.Path, "/") + "/api/ui-config"
	cfgURL.RawQuery = ""
	cfgURL.Fragment = ""

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, cfgURL.String(), nil)
	if err != nil {
		return uiConfigAuthenticatedResponse{}, 0, err
	}
	req.Header.Set("Accept", "application/json")
	if tok := strings.TrimSpace(token); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := r.probeClient.Do(req)
	if err != nil {
		return uiConfigAuthenticatedResponse{}, 0, err
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return uiConfigAuthenticatedResponse{}, resp.StatusCode, nil
	}
	var out uiConfigAuthenticatedResponse
	if err := json.NewDecoder(io.LimitReader(resp.Body, 64*1024)).Decode(&out); err != nil {
		return uiConfigAuthenticatedResponse{}, resp.StatusCode, err
	}
	return out, resp.StatusCode, nil
}

func writeJSONResponse(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

func writeJSONErrorResponse(w http.ResponseWriter, status int, message string) {
	writeJSONResponse(w, status, map[string]string{"error": strings.TrimSpace(message)})
}
