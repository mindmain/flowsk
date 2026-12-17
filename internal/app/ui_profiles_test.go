// File ui_profiles_test.go verifies the loopback Web UI dynamic profile
// router (`GET /api/ui-profiles`, `POST /api/ui-profiles/select`), server-side
// Bearer token injection on outbound proxy hops, live ConnectRPC + SSE
// switching between local SQLite and remote servers, unreachable-target
// rollback, zero secret/host-path leakage, and `403` enforcement on `serve --ui`.
package app_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mindmain/flowsk/internal/app"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/config"
)

type uiProfileSummaryJSON struct {
	Name       string `json:"name"`
	Kind       string `json:"kind"`
	ServerURL  string `json:"serverUrl,omitempty"`
	InstanceID string `json:"instanceId,omitempty"`
	Workspace  string `json:"workspace,omitempty"`
	Active     bool   `json:"active"`
	HasAuth    bool   `json:"hasAuth"`
}

type uiProfilesResponseJSON struct {
	SwitchingEnabled bool                   `json:"switchingEnabled"`
	ActiveProfile    string                 `json:"activeProfile"`
	Profiles         []uiProfileSummaryJSON `json:"profiles"`
}

type uiProfileSelectResponseJSON struct {
	ActiveProfile string               `json:"activeProfile"`
	Persisted     bool                 `json:"persisted"`
	Profile       uiProfileSummaryJSON `json:"profile"`
}

func seedSingleProjectForUIProfileTest(t *testing.T, rt *app.Runtime, dbPath, keyPrefix, title string) {
	t.Helper()
	cmd := cli.NewRootCommand(rt.CLIDependencies())
	var buf bytes.Buffer
	cmd.SetOut(&buf)
	cmd.SetErr(&buf)
	cmd.SetArgs([]string{
		"--db-path", dbPath,
		"--format", "json",
		"project", "create",
		keyPrefix,
		"--name", title,
	})
	if err := cmd.Execute(); err != nil {
		t.Fatalf("seed project %s on %s: %v (out=%s)", keyPrefix, dbPath, err, buf.String())
	}
}

func callUIConnectJSON(t *testing.T, baseURL, svcMethod, bodyJSON, wsSlugOrID string) (int, string) {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, baseURL+svcMethod, strings.NewReader(bodyJSON))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Origin", baseURL)
	req.Header.Set("X-Flowsk-Workspace-Id", wsSlugOrID)
	req.Header.Set("X-Flowsk-Actor-Handle", "web-operator")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("POST %s: %v", svcMethod, err)
	}
	defer func() { _ = resp.Body.Close() }()
	raw, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(raw)
}

func verifyLiveSSEConnected(t *testing.T, baseURL, wsID string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, baseURL+"/api/events?workspaceId="+url.QueryEscape(wsID)+"&actorHandle=web-operator", nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Accept", "text/event-stream")
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("GET /api/events: %v", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		raw, _ := io.ReadAll(resp.Body)
		t.Fatalf("GET /api/events status = %d, want 200 (body=%s)", resp.StatusCode, string(raw))
	}
	ct := resp.Header.Get("Content-Type")
	if !strings.Contains(ct, "text/event-stream") {
		t.Fatalf("GET /api/events Content-Type = %q, want text/event-stream", ct)
	}
	reader := bufio.NewReader(resp.Body)
	line, readErr := reader.ReadString('\n')
	if readErr != nil && !strings.Contains(line, ":") {
		t.Fatalf("read initial SSE frame: %v", readErr)
	}
}

func TestUIProfileRouterLocalToRemoteLiveSwitch(t *testing.T) {
	t.Setenv("FLOWSK_AUTH_TOKEN", "")
	t.Setenv("FLOWSK_SERVER_URL", "")
	t.Setenv("FLOWSK_PROFILE", "")

	tmpRoot := t.TempDir()
	localHome := filepath.Join(tmpRoot, "local-home")
	remoteDir := filepath.Join(tmpRoot, "remote-home")
	if err := os.MkdirAll(localHome, 0o750); err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(remoteDir, 0o750); err != nil {
		t.Fatal(err)
	}
	t.Setenv("FLOWSK_HOME", localHome)

	localDB := filepath.Join(localHome, "flowsk.db")
	remoteDB := filepath.Join(remoteDir, "remote.db")

	seedRT := app.NewRuntime()
	t.Cleanup(func() { _ = seedRT.Close() })
	seedSingleProjectForUIProfileTest(t, seedRT, localDB, "LOCPRJ", "Local Only Project")
	seedSingleProjectForUIProfileTest(t, seedRT, remoteDB, "REMPRJ", "Remote Docker Project")

	// Find an unused closed loopback port to deterministically simulate a stopped container.
	deadLn, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	deadAddr := deadLn.Addr().String()
	_ = deadLn.Close()

	// Start remote authenticated ConnectRPC server (`flowsk serve`) in parallel.
	remoteSecret := "remote-bearer-secret-999"
	remoteAddr := allocateLoopbackAddr(t)
	remoteURL := "http://" + remoteAddr
	remoteRT := app.NewRuntime()
	t.Cleanup(func() { _ = remoteRT.Close() })

	srvCtx, stopRemote := context.WithCancel(context.Background())
	defer stopRemote()

	// Run remote server with explicit auth token env only while remote goroutine reads opts,
	// or supply via Runner ServeConfig? Wait: RunServer reads os.Getenv("FLOWSK_AUTH_TOKEN") or opts.AuthToken.
	// Using ExecuteContext with `--auth-token` passes opts.AuthToken cleanly without leaking into UI process env!
	remoteCfgPath := filepath.Join(remoteDir, "config.yaml")
	if err := os.WriteFile(remoteCfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remoteErrCh := make(chan error, 1)
	go func() {
		cmd := cli.NewRootCommand(remoteRT.CLIDependencies())
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"--config", remoteCfgPath,
			"--auth-token", remoteSecret,
			"serve",
			"--listen", remoteAddr,
			"--db-driver", "sqlite",
			"--db-dsn", remoteDB,
			"--volume-dir", remoteDir,
			"--ui",
		})
		remoteErrCh <- cmd.ExecuteContext(srvCtx)
	}()
	waitHealthy(t, remoteURL)

	// Fetch remote instanceId via authenticated /api/ui-config for assertion comparison.
	remCfgReq, _ := http.NewRequest(http.MethodGet, remoteURL+"/api/ui-config", nil)
	remCfgReq.Header.Set("Authorization", "Bearer "+remoteSecret)
	remCfgResp, err := http.DefaultClient.Do(remCfgReq)
	if err != nil {
		t.Fatal(err)
	}
	var remBootCfg struct {
		InstanceID string `json:"instanceId"`
	}
	if err := json.NewDecoder(remCfgResp.Body).Decode(&remBootCfg); err != nil {
		_ = remCfgResp.Body.Close()
		t.Fatal(err)
	}
	_ = remCfgResp.Body.Close()
	if remBootCfg.InstanceID == "" {
		t.Fatalf("expected non-empty remote instanceId")
	}

	// Write user config.yaml containing local, docker, and stopped profiles.
	cfgPath := filepath.Join(localHome, "config.yaml")
	store := config.ProfileStore{
		ActiveProfile: "local",
		Profiles: map[string]config.ProfileConfig{
			"local": {
				Kind:      config.ProfileKindLocal,
				DBPath:    localDB,
				Workspace: "default",
				Actor:     "local-op",
			},
			"docker": {
				Kind:      config.ProfileKindDocker,
				ServerURL: "http://ignored-user:pass@" + remoteAddr,
				AuthToken: remoteSecret,
				Workspace: "default",
				Actor:     "docker-op",
				Docker: &config.DockerProfileMeta{
					ComposeDir: filepath.Join(localHome, "docker", "docker"),
				},
			},
			"stopped": {
				Kind:      config.ProfileKindRemote,
				ServerURL: "http://" + deadAddr,
				Workspace: "default",
			},
		},
	}
	if err := config.SaveProfileStore(cfgPath, store); err != nil {
		t.Fatal(err)
	}

	uiAddr := allocateLoopbackAddr(t)
	uiURL := "http://" + uiAddr
	uiRT := app.NewRuntime()
	t.Cleanup(func() { _ = uiRT.Close() })

	uiCtx, stopUI := context.WithCancel(context.Background())
	defer stopUI()
	uiErrCh := make(chan error, 1)
	go func() {
		cmd := cli.NewRootCommand(uiRT.CLIDependencies())
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"--config", cfgPath,
			"ui",
			"--listen", uiAddr,
			"--no-open",
		})
		uiErrCh <- cmd.ExecuteContext(uiCtx)
	}()
	waitHealthy(t, uiURL)

	// 1. Inspect GET /api/ui-profiles: zero secret token or host path exposure!
	profResp, err := http.Get(uiURL + "/api/ui-profiles")
	if err != nil {
		t.Fatalf("GET /api/ui-profiles: %v", err)
	}
	profRaw, _ := io.ReadAll(profResp.Body)
	_ = profResp.Body.Close()
	if profResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/ui-profiles status = %d, want 200 (body=%s)", profResp.StatusCode, string(profRaw))
	}
	if strings.Contains(string(profRaw), remoteSecret) {
		t.Fatalf("SECURITY: /api/ui-profiles leaked bearer token: %s", string(profRaw))
	}
	if strings.Contains(string(profRaw), localDB) || strings.Contains(string(profRaw), localHome) {
		t.Fatalf("SECURITY: /api/ui-profiles leaked host path %q: %s", localHome, string(profRaw))
	}
	if strings.Contains(string(profRaw), "ignored-user") || strings.Contains(string(profRaw), "pass") {
		t.Fatalf("SECURITY: /api/ui-profiles leaked URL userinfo: %s", string(profRaw))
	}
	var profPayload uiProfilesResponseJSON
	if err := json.Unmarshal(profRaw, &profPayload); err != nil {
		t.Fatalf("decode /api/ui-profiles: %v", err)
	}
	if !profPayload.SwitchingEnabled || profPayload.ActiveProfile != "local" || len(profPayload.Profiles) != 3 {
		t.Fatalf("unexpected initial /api/ui-profiles payload: %+v", profPayload)
	}
	var sawDockerHasAuth bool
	for _, p := range profPayload.Profiles {
		if p.Name == "docker" && p.HasAuth && p.Kind == "docker" {
			sawDockerHasAuth = true
		}
	}
	if !sawDockerHasAuth {
		t.Fatalf("expected docker profile with hasAuth=true, got %+v", profPayload.Profiles)
	}

	// 2. Verify initial /api/ui-config, ListProjects, and SSE serve the LOCAL instance.
	cfgResp, err := http.Get(uiURL + "/api/ui-config")
	if err != nil {
		t.Fatal(err)
	}
	var localBoot struct {
		InstanceID  string `json:"instanceId"`
		WorkspaceID string `json:"workspaceId"`
		ActorID     string `json:"actorId"`
	}
	_ = json.NewDecoder(cfgResp.Body).Decode(&localBoot)
	_ = cfgResp.Body.Close()
	if localBoot.InstanceID == "" || localBoot.InstanceID == remBootCfg.InstanceID {
		t.Fatalf("expected distinct local instanceId, got local=%q remote=%q", localBoot.InstanceID, remBootCfg.InstanceID)
	}

	status, listRaw := callUIConnectJSON(t, uiURL, "/flowsk.project.v1.ProjectService/ListProjects", `{"workspaceId":"`+localBoot.WorkspaceID+`","actorId":"`+localBoot.ActorID+`"}`, localBoot.WorkspaceID)
	if status != http.StatusOK || !strings.Contains(listRaw, "LOCPRJ") || strings.Contains(listRaw, "REMPRJ") {
		t.Fatalf("initial local ListProjects status=%d body=%s", status, listRaw)
	}
	verifyLiveSSEConnected(t, uiURL, localBoot.WorkspaceID)

	// 3. Enforce loopback / same-origin guards on mutating profile select!
	xsiteReq, _ := http.NewRequest(http.MethodPost, uiURL+"/api/ui-profiles/select", strings.NewReader(`{"name":"docker"}`))
	xsiteReq.Header.Set("Content-Type", "application/json")
	xsiteReq.Header.Set("Sec-Fetch-Site", "cross-site")
	xsiteResp, err := http.DefaultClient.Do(xsiteReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = xsiteResp.Body.Close()
	if xsiteResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-site POST /api/ui-profiles/select status = %d, want 403", xsiteResp.StatusCode)
	}

	xorigReq, _ := http.NewRequest(http.MethodPost, uiURL+"/api/ui-profiles/select", strings.NewReader(`{"name":"docker"}`))
	xorigReq.Header.Set("Content-Type", "application/json")
	xorigReq.Header.Set("Origin", "https://attacker.example")
	xorigResp, err := http.DefaultClient.Do(xorigReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = xorigResp.Body.Close()
	if xorigResp.StatusCode != http.StatusForbidden {
		t.Fatalf("cross-origin POST /api/ui-profiles/select status = %d, want 403", xorigResp.StatusCode)
	}

	// 4. Switch to "docker" (persist: false) -> server-side Bearer injection proxies ConnectRPC + SSE!
	selReq, _ := http.NewRequest(http.MethodPost, uiURL+"/api/ui-profiles/select", strings.NewReader(`{"name":"docker","persist":false}`))
	selReq.Header.Set("Content-Type", "application/json")
	selReq.Header.Set("Origin", uiURL)
	selResp, err := http.DefaultClient.Do(selReq)
	if err != nil {
		t.Fatal(err)
	}
	selRaw, _ := io.ReadAll(selResp.Body)
	_ = selResp.Body.Close()
	if selResp.StatusCode != http.StatusOK {
		t.Fatalf("switch to docker failed: status=%d body=%s", selResp.StatusCode, string(selRaw))
	}
	var selPayload uiProfileSelectResponseJSON
	if err := json.Unmarshal(selRaw, &selPayload); err != nil {
		t.Fatal(err)
	}
	if selPayload.ActiveProfile != "docker" || selPayload.Persisted {
		t.Fatalf("unexpected select payload: %+v", selPayload)
	}
	if diskStore, err := config.LoadProfileStore(cfgPath); err != nil || diskStore.ActiveProfile != "local" {
		t.Fatalf("expected non-persistent switch to keep config active-profile='local', got %q (%v)", diskStore.ActiveProfile, err)
	}

	// /api/ui-config now reflects REMOTE instanceId cleanly.
	cfgAfterResp, err := http.Get(uiURL + "/api/ui-config")
	if err != nil {
		t.Fatal(err)
	}
	var dockerBoot struct {
		InstanceID  string `json:"instanceId"`
		WorkspaceID string `json:"workspaceId"`
		ActorHandle string `json:"actorHandle"`
	}
	_ = json.NewDecoder(cfgAfterResp.Body).Decode(&dockerBoot)
	_ = cfgAfterResp.Body.Close()
	if dockerBoot.InstanceID != remBootCfg.InstanceID {
		t.Fatalf("after switch /api/ui-config instanceId = %q, want %q", dockerBoot.InstanceID, remBootCfg.InstanceID)
	}

	// Register operator actor through proxied WorkspaceService (no Authorization header from browser -> Bearer injected!).
	regStatus, regRaw := callUIConnectJSON(t, uiURL, "/flowsk.workspace.v1.WorkspaceService/RegisterActor", `{"workspaceId":"`+dockerBoot.WorkspaceID+`","kind":"ACTOR_KIND_HUMAN","handle":"`+dockerBoot.ActorHandle+`","displayName":"`+dockerBoot.ActorHandle+`"}`, dockerBoot.WorkspaceID)
	if regStatus != http.StatusOK {
		t.Fatalf("after switch RegisterActor status=%d body=%s", regStatus, regRaw)
	}
	var regParsed struct {
		Actor struct {
			ID string `json:"id"`
		} `json:"actor"`
	}
	if err := json.Unmarshal([]byte(regRaw), &regParsed); err != nil || regParsed.Actor.ID == "" {
		t.Fatalf("parse proxied RegisterActor: err=%v raw=%s", err, regRaw)
	}

	// Proxied ListProjects without Authorization header from browser -> 200 OK via server-side Bearer injection!
	status, listAfter := callUIConnectJSON(t, uiURL, "/flowsk.project.v1.ProjectService/ListProjects", `{"workspaceId":"`+dockerBoot.WorkspaceID+`","actorId":"`+regParsed.Actor.ID+`"}`, dockerBoot.WorkspaceID)
	if status != http.StatusOK || !strings.Contains(listAfter, "REMPRJ") || strings.Contains(listAfter, "LOCPRJ") {
		t.Fatalf("after switch ListProjects status=%d body=%s", status, listAfter)
	}
	verifyLiveSSEConnected(t, uiURL, dockerBoot.WorkspaceID)

	// 5. Switch to unreachable profile "stopped" -> 502 Bad Gateway, preserves "docker" active!
	failReq, _ := http.NewRequest(http.MethodPost, uiURL+"/api/ui-profiles/select", strings.NewReader(`{"name":"stopped"}`))
	failReq.Header.Set("Content-Type", "application/json")
	failReq.Header.Set("Origin", uiURL)
	failResp, err := http.DefaultClient.Do(failReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = failResp.Body.Close()
	if failResp.StatusCode != http.StatusBadGateway {
		t.Fatalf("switch to stopped target status = %d, want 502", failResp.StatusCode)
	}
	statusAfterFail, listAfterFail := callUIConnectJSON(t, uiURL, "/flowsk.project.v1.ProjectService/ListProjects", `{"workspaceId":"`+dockerBoot.WorkspaceID+`","actorId":"`+regParsed.Actor.ID+`"}`, dockerBoot.WorkspaceID)
	if statusAfterFail != http.StatusOK || !strings.Contains(listAfterFail, "REMPRJ") {
		t.Fatalf("expected active docker session preserved after failed switch, got status=%d body=%s", statusAfterFail, listAfterFail)
	}

	// 6. Switch with persist=true -> writes active-profile to config.yaml!
	persistReq, _ := http.NewRequest(http.MethodPost, uiURL+"/api/ui-profiles/select", strings.NewReader(`{"name":"docker","persist":true}`))
	persistReq.Header.Set("Content-Type", "application/json")
	persistReq.Header.Set("Origin", uiURL)
	persistResp, err := http.DefaultClient.Do(persistReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = persistResp.Body.Close()
	if persistResp.StatusCode != http.StatusOK {
		t.Fatalf("persist switch status = %d, want 200", persistResp.StatusCode)
	}
	if diskStore, err := config.LoadProfileStore(cfgPath); err != nil || diskStore.ActiveProfile != "docker" {
		t.Fatalf("expected persist=true to write active-profile='docker', got %q (%v)", diskStore.ActiveProfile, err)
	}

	// 7. Switch back to "local" live without restart!
	backReq, _ := http.NewRequest(http.MethodPost, uiURL+"/api/ui-profiles/select", strings.NewReader(`{"name":"local","persist":true}`))
	backReq.Header.Set("Content-Type", "application/json")
	backReq.Header.Set("Origin", uiURL)
	backResp, err := http.DefaultClient.Do(backReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = backResp.Body.Close()
	if backResp.StatusCode != http.StatusOK {
		t.Fatalf("switch back to local status = %d, want 200", backResp.StatusCode)
	}
	statusBack, listBack := callUIConnectJSON(t, uiURL, "/flowsk.project.v1.ProjectService/ListProjects", `{"workspaceId":"`+localBoot.WorkspaceID+`","actorId":"`+localBoot.ActorID+`"}`, localBoot.WorkspaceID)
	if statusBack != http.StatusOK || !strings.Contains(listBack, "LOCPRJ") {
		t.Fatalf("expected LOCPRJ after switching back to local, got status=%d body=%s", statusBack, listBack)
	}

	stopUI()
	stopRemote()
	if uErr := <-uiErrCh; uErr != nil {
		t.Fatalf("UI shutdown error: %v", uErr)
	}
	if rErr := <-remoteErrCh; rErr != nil {
		t.Fatalf("remote shutdown error: %v", rErr)
	}
}

func TestServeUIDisablesProfileSwitching(t *testing.T) {
	t.Setenv("FLOWSK_AUTH_TOKEN", "")
	t.Setenv("FLOWSK_SERVER_URL", "")
	t.Setenv("FLOWSK_PROFILE", "")

	tmpHome := t.TempDir()
	t.Setenv("FLOWSK_HOME", tmpHome)
	dbPath := filepath.Join(tmpHome, "serve.db")
	listenAddr := allocateLoopbackAddr(t)
	baseURL := "http://" + listenAddr

	rt := app.NewRuntime()
	t.Cleanup(func() { _ = rt.Close() })

	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	errCh := make(chan error, 1)
	go func() {
		cmd := cli.NewRootCommand(rt.CLIDependencies())
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"serve",
			"--listen", listenAddr,
			"--db-driver", "sqlite",
			"--db-dsn", dbPath,
			"--volume-dir", tmpHome,
			"--ui",
		})
		errCh <- cmd.ExecuteContext(ctx)
	}()
	waitHealthy(t, baseURL)

	resp, err := http.Get(baseURL + "/api/ui-profiles")
	if err != nil {
		t.Fatal(err)
	}
	raw, _ := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/ui-profiles on serve --ui status = %d, want 200", resp.StatusCode)
	}
	var parsed uiProfilesResponseJSON
	if err := json.Unmarshal(raw, &parsed); err != nil {
		t.Fatal(err)
	}
	if parsed.SwitchingEnabled {
		t.Fatalf("expected switchingEnabled=false on flowsk serve --ui, got true (%s)", string(raw))
	}
	if parsed.ActiveProfile != "current" || len(parsed.Profiles) != 1 || parsed.Profiles[0].InstanceID == "" {
		t.Fatalf("unexpected read-only profiles response on serve --ui: %+v", parsed)
	}

	selReq, _ := http.NewRequest(http.MethodPost, baseURL+"/api/ui-profiles/select", strings.NewReader(`{"name":"local"}`))
	selReq.Header.Set("Content-Type", "application/json")
	selResp, err := http.DefaultClient.Do(selReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = selResp.Body.Close()
	if selResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /api/ui-profiles/select on serve --ui status = %d, want 403", selResp.StatusCode)
	}

	stop()
	if sErr := <-errCh; sErr != nil {
		t.Fatalf("serve --ui shutdown error: %v", sErr)
	}
}

func TestUIProfileInitialRemoteStartup(t *testing.T) {
	t.Setenv("FLOWSK_AUTH_TOKEN", "")
	t.Setenv("FLOWSK_SERVER_URL", "")
	t.Setenv("FLOWSK_PROFILE", "")

	tmpRoot := t.TempDir()
	localHome := filepath.Join(tmpRoot, "local-home")
	remoteDir := filepath.Join(tmpRoot, "remote-home")
	_ = os.MkdirAll(localHome, 0o750)
	_ = os.MkdirAll(remoteDir, 0o750)
	t.Setenv("FLOWSK_HOME", localHome)

	localDB := filepath.Join(localHome, "flowsk.db")
	remoteDB := filepath.Join(remoteDir, "remote.db")

	seedRT := app.NewRuntime()
	t.Cleanup(func() { _ = seedRT.Close() })
	seedSingleProjectForUIProfileTest(t, seedRT, localDB, "LOCINI", "Local Lazy")
	seedSingleProjectForUIProfileTest(t, seedRT, remoteDB, "REMINI", "Remote Initial")

	remoteSecret := "init-remote-secret"
	remoteAddr := allocateLoopbackAddr(t)
	remoteURL := "http://" + remoteAddr
	remoteRT := app.NewRuntime()
	t.Cleanup(func() { _ = remoteRT.Close() })
	srvCtx, stopRemote := context.WithCancel(context.Background())
	defer stopRemote()

	remoteCfgPath := filepath.Join(remoteDir, "config.yaml")
	if err := os.WriteFile(remoteCfgPath, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	remErrCh := make(chan error, 1)
	go func() {
		cmd := cli.NewRootCommand(remoteRT.CLIDependencies())
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{
			"--config", remoteCfgPath,
			"--auth-token", remoteSecret,
			"serve",
			"--listen", remoteAddr,
			"--db-driver", "sqlite",
			"--db-dsn", remoteDB,
			"--volume-dir", remoteDir,
			"--ui",
		})
		remErrCh <- cmd.ExecuteContext(srvCtx)
	}()
	waitHealthy(t, remoteURL)

	cfgPath := filepath.Join(localHome, "config.yaml")
	if err := config.SaveProfileStore(cfgPath, config.ProfileStore{
		ActiveProfile: "docker",
		Profiles: map[string]config.ProfileConfig{
			"local": {Kind: config.ProfileKindLocal, DBPath: localDB, Workspace: "default"},
			"docker": {
				Kind:      config.ProfileKindDocker,
				ServerURL: remoteURL,
				AuthToken: remoteSecret,
				Workspace: "default",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	uiAddr := allocateLoopbackAddr(t)
	uiURL := "http://" + uiAddr
	uiRT := app.NewRuntime()
	t.Cleanup(func() { _ = uiRT.Close() })
	uiCtx, stopUI := context.WithCancel(context.Background())
	defer stopUI()

	uiErrCh := make(chan error, 1)
	go func() {
		cmd := cli.NewRootCommand(uiRT.CLIDependencies())
		cmd.SetOut(&bytes.Buffer{})
		cmd.SetErr(&bytes.Buffer{})
		cmd.SetArgs([]string{"--config", cfgPath, "ui", "--listen", uiAddr, "--no-open"})
		uiErrCh <- cmd.ExecuteContext(uiCtx)
	}()
	waitHealthy(t, uiURL)

	profResp, err := http.Get(uiURL + "/api/ui-profiles")
	if err != nil {
		t.Fatal(err)
	}
	var profs uiProfilesResponseJSON
	_ = json.NewDecoder(profResp.Body).Decode(&profs)
	_ = profResp.Body.Close()
	if !profs.SwitchingEnabled || profs.ActiveProfile != "docker" {
		t.Fatalf("expected activeProfile=docker switchingEnabled=true, got %+v", profs)
	}

	cfgResp, err := http.Get(uiURL + "/api/ui-config")
	if err != nil {
		t.Fatal(err)
	}
	var boot struct {
		InstanceID    string `json:"instanceId"`
		WorkspaceID   string `json:"workspaceId"`
		ActorID       string `json:"actorId"`
		Authenticated bool   `json:"authenticated"`
	}
	_ = json.NewDecoder(cfgResp.Body).Decode(&boot)
	_ = cfgResp.Body.Close()
	if boot.InstanceID == "" || !boot.Authenticated {
		t.Fatalf("expected remote /api/ui-config authenticated with instanceId, got %+v", boot)
	}

	status, listRaw := callUIConnectJSON(t, uiURL, "/flowsk.project.v1.ProjectService/ListProjects", `{"workspaceId":"`+boot.WorkspaceID+`","actorId":"`+boot.ActorID+`"}`, boot.WorkspaceID)
	if status != http.StatusOK || !strings.Contains(listRaw, "REMINI") {
		t.Fatalf("initial remote ListProjects status=%d body=%s", status, listRaw)
	}

	// Switch lazily to "local" SQLite
	swReq, _ := http.NewRequest(http.MethodPost, uiURL+"/api/ui-profiles/select", strings.NewReader(`{"name":"local"}`))
	swReq.Header.Set("Content-Type", "application/json")
	swReq.Header.Set("Origin", uiURL)
	swResp, err := http.DefaultClient.Do(swReq)
	if err != nil {
		t.Fatal(err)
	}
	_ = swResp.Body.Close()
	if swResp.StatusCode != http.StatusOK {
		t.Fatalf("switch to local status = %d, want 200", swResp.StatusCode)
	}

	cfgLocalResp, err := http.Get(uiURL + "/api/ui-config")
	if err != nil {
		t.Fatal(err)
	}
	var bootLocal struct {
		InstanceID  string `json:"instanceId"`
		WorkspaceID string `json:"workspaceId"`
		ActorID     string `json:"actorId"`
	}
	_ = json.NewDecoder(cfgLocalResp.Body).Decode(&bootLocal)
	_ = cfgLocalResp.Body.Close()
	if bootLocal.InstanceID == "" || bootLocal.InstanceID == boot.InstanceID {
		t.Fatalf("expected distinct local instanceId after switch, got local=%q remote=%q", bootLocal.InstanceID, boot.InstanceID)
	}
	statusLoc, rawLoc := callUIConnectJSON(t, uiURL, "/flowsk.project.v1.ProjectService/ListProjects", `{"workspaceId":"`+bootLocal.WorkspaceID+`","actorId":"`+bootLocal.ActorID+`"}`, bootLocal.WorkspaceID)
	if statusLoc != http.StatusOK || !strings.Contains(rawLoc, "LOCINI") {
		t.Fatalf("after switch ListProjects status=%d body=%s", statusLoc, rawLoc)
	}

	stopUI()
	stopRemote()
	if uErr := <-uiErrCh; uErr != nil {
		t.Fatalf("UI shutdown error: %v", uErr)
	}
	if rErr := <-remErrCh; rErr != nil {
		t.Fatalf("remote shutdown error: %v", rErr)
	}
}
