// File dockerctl_test.go exercises managed Docker Compose YAML generation,
// security hardening, GHCR tag resolution, mock command execution, `/healthz`
// polling, pre-upgrade SQLite snapshots, rollback safety, status inspection,
// and teardown in `internal/adapter/dockerctl`.
package dockerctl_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mindmain/flowsk/internal/adapter/dockerctl"
	"github.com/mindmain/flowsk/internal/adapter/registry"
	"go.yaml.in/yaml/v3"
)

type recordedCommand struct {
	Dir  string
	Env  []string
	Name string
	Args []string
}

type mockCommandExecutor struct {
	mu    sync.Mutex
	calls []recordedCommand
	runFn func(ctx context.Context, dir string, env []string, name string, args ...string) (string, string, error)
}

func (m *mockCommandExecutor) Run(ctx context.Context, dir string, env []string, name string, args ...string) (string, string, error) {
	m.mu.Lock()
	copiedArgs := append([]string(nil), args...)
	copiedEnv := append([]string(nil), env...)
	m.calls = append(m.calls, recordedCommand{
		Dir:  dir,
		Env:  copiedEnv,
		Name: name,
		Args: copiedArgs,
	})
	fn := m.runFn
	m.mu.Unlock()
	if fn != nil {
		return fn(ctx, dir, env, name, args...)
	}
	return "", "", nil
}

func (m *mockCommandExecutor) Calls() []recordedCommand {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]recordedCommand, len(m.calls))
	copy(out, m.calls)
	return out
}

type mockPortChecker struct {
	err error
}

func (p mockPortChecker) CheckPortFree(_ context.Context, _ string, _ int) error {
	return p.err
}

func newTestGHCRServer(t *testing.T, tags []string, statusByManifest map[string]int) *httptest.Server {
	t.Helper()
	return httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/token":
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{"token": "anon-test-token"})
		case r.Method == http.MethodGet && r.URL.Path == "/v2/mindmain/flowsk/tags/list":
			if tags == nil {
				w.WriteHeader(http.StatusNotFound)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "mindmain/flowsk",
				"tags": tags,
			})
		case r.Method == http.MethodHead && strings.HasPrefix(r.URL.Path, "/v2/mindmain/flowsk/manifests/"):
			tag := strings.TrimPrefix(r.URL.Path, "/v2/mindmain/flowsk/manifests/")
			code, ok := statusByManifest[tag]
			if !ok {
				code = http.StatusNotFound
			}
			if code == http.StatusOK {
				w.Header().Set("Docker-Content-Digest", "sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef")
			}
			w.WriteHeader(code)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
}

func TestRenderManagedComposeYAMLSQLiteAndPostgresHardening(t *testing.T) {
	sqliteYAML, err := dockerctl.RenderManagedComposeYAML(dockerctl.InstallOptions{
		Profile:  "prod",
		Tag:      "v1.2.0",
		Port:     8090,
		DBDriver: "sqlite",
	})
	if err != nil {
		t.Fatalf("RenderManagedComposeYAML(sqlite): %v", err)
	}

	var parsedSQLite map[string]any
	if err := yaml.Unmarshal([]byte(sqliteYAML), &parsedSQLite); err != nil {
		t.Fatalf("unmarshal sqlite compose YAML: %v\n%s", err, sqliteYAML)
	}
	if parsedSQLite["name"] != "flowsk-prod" {
		t.Fatalf("expected compose name flowsk-prod, got %v", parsedSQLite["name"])
	}
	for _, wantSubstr := range []string{
		"image: ghcr.io/mindmain/flowsk:v1.2.0",
		"container_name: flowsk-prod-server",
		"read_only: true",
		"/tmp:mode=1777,size=64m",
		"no-new-privileges:true",
		"flowsk_data:/data/flowsk",
		"name: flowsk_prod_data",
		"/healthz",
		"FLOWSK_HOME: \"/data/flowsk\"",
		"FLOWSK_DOCKER: \"true\"",
		"${FLOWSK_BIND_HOST:-127.0.0.1}:${FLOWSK_PORT:-8090}:8080",
	} {
		if !strings.Contains(sqliteYAML, wantSubstr) {
			t.Fatalf("sqlite compose YAML missing %q:\n%s", wantSubstr, sqliteYAML)
		}
	}
	if strings.Contains(sqliteYAML, "postgres:17-alpine") {
		t.Fatalf("sqlite compose YAML must not include postgres service:\n%s", sqliteYAML)
	}

	pgYAML, err := dockerctl.RenderManagedComposeYAML(dockerctl.InstallOptions{
		Profile:   "office",
		Tag:       "v1.2.0",
		Port:      9090,
		DBDriver:  "postgres",
		DisableUI: true,
	})
	if err != nil {
		t.Fatalf("RenderManagedComposeYAML(postgres): %v", err)
	}
	var parsedPG map[string]any
	if err := yaml.Unmarshal([]byte(pgYAML), &parsedPG); err != nil {
		t.Fatalf("unmarshal postgres compose YAML: %v\n%s", err, pgYAML)
	}
	for _, wantSubstr := range []string{
		"name: flowsk-office",
		"image: postgres:17-alpine",
		"container_name: flowsk-office-postgres",
		"postgres_data:/var/lib/postgresql/data",
		"name: flowsk_office_postgres_data",
		"condition: service_healthy",
		"FLOWSK_UI: \"${FLOWSK_UI:-false}\"",
		"FLOWSK_DB_DRIVER: \"${FLOWSK_DB_DRIVER:-postgres}\"",
	} {
		if !strings.Contains(pgYAML, wantSubstr) {
			t.Fatalf("postgres compose YAML missing %q:\n%s", wantSubstr, pgYAML)
		}
	}

	// Reject malformed / injection inputs cleanly.
	badInputs := []dockerctl.InstallOptions{
		{Profile: "../evil"},
		{Profile: "ok", Port: 70000},
		{Profile: "ok", DBDriver: "mysql"},
		{Profile: "ok", Image: "ghcr.io/mindmain/flowsk:v1.0.0"},
		{Profile: "ok", Tag: "v1.0\nimage: evil"},
		{Profile: "ok", BindHost: "127.0.0.1\n"},
	}
	for _, bad := range badInputs {
		if _, err := dockerctl.RenderManagedComposeYAML(bad); err == nil {
			t.Fatalf("expected error for invalid options %+v", bad)
		}
	}
}

func TestInstallHealthzPollingAuthAndInstanceIDCapture(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	const expectedInstanceID = "01941234-5678-7000-8000-000000000041"

	ghcrSrv := newTestGHCRServer(t, []string{"v1.3.0-rc.1", "v1.2.0", "v1.1.0", "latest"}, nil)
	defer ghcrSrv.Close()

	var healthAttempts atomic.Int32
	var capturedAuthHeader atomic.Value
	appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			if healthAttempts.Add(1) == 1 {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("ok\n"))
		case "/api/ui-config":
			capturedAuthHeader.Store(r.Header.Get("Authorization"))
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{
				"instanceId":    expectedInstanceID,
				"serverVersion": "v1.2.0",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer appSrv.Close()

	tcpAddr := appSrv.Listener.Addr().(*net.TCPAddr)
	execMock := &mockCommandExecutor{}
	regClient := registry.NewClient(registry.Config{
		HTTPClient:    ghcrSrv.Client(),
		GHCRBase:      ghcrSrv.URL,
		GHCRTokenBase: ghcrSrv.URL,
	})

	mgr := dockerctl.NewManager(dockerctl.Config{
		FlowskHome:   flowskHome,
		Executor:     execMock,
		Registry:     regClient,
		PortChecker:  mockPortChecker{},
		HTTPClient:   appSrv.Client(),
		PollTimeout:  5 * time.Second,
		PollInterval: 10 * time.Millisecond,
	})

	res, err := mgr.Install(context.Background(), dockerctl.InstallOptions{
		Profile:    "prod",
		Port:       tcpAddr.Port,
		BindHost:   "127.0.0.1",
		DBDriver:   "sqlite",
		EnableAuth: true,
	})
	if err != nil {
		t.Fatalf("Install: %v", err)
	}

	if res.Tag != "v1.2.0" {
		t.Fatalf("expected latest non-prerelease tag v1.2.0, got %q", res.Tag)
	}
	if res.InstanceID != expectedInstanceID {
		t.Fatalf("expected InstanceID %q, got %q", expectedInstanceID, res.InstanceID)
	}
	if !res.HasAuth || len(res.AuthToken) != 64 {
		t.Fatalf("expected 64-char random hex AuthToken, got HasAuth=%t len=%d", res.HasAuth, len(res.AuthToken))
	}
	if gotAuth, _ := capturedAuthHeader.Load().(string); gotAuth != "Bearer "+res.AuthToken {
		t.Fatalf("expected /api/ui-config Bearer token %q, got %q", "Bearer "+res.AuthToken, gotAuth)
	}
	if healthAttempts.Load() < 2 {
		t.Fatalf("expected /healthz polling retry after initial 503, got %d attempt(s)", healthAttempts.Load())
	}

	wantComposeDir := filepath.Join(flowskHome, "docker", "prod")
	if res.ComposeDir != wantComposeDir {
		t.Fatalf("ComposeDir = %q, want %q", res.ComposeDir, wantComposeDir)
	}

	// Verify 0700 dir and 0600 file permissions.
	dirInfo, err := os.Stat(wantComposeDir)
	if err != nil {
		t.Fatalf("stat composeDir: %v", err)
	}
	if dirInfo.Mode().Perm() != 0o700 {
		t.Fatalf("composeDir mode = %o, want 0700", dirInfo.Mode().Perm())
	}
	for _, fn := range []string{"docker-compose.yml", ".env"} {
		fInfo, statErr := os.Stat(filepath.Join(wantComposeDir, fn))
		if statErr != nil {
			t.Fatalf("stat %s: %v", fn, statErr)
		}
		if fInfo.Mode().Perm() != 0o600 {
			t.Fatalf("%s mode = %o, want 0600", fn, fInfo.Mode().Perm())
		}
	}

	envBytes, err := os.ReadFile(filepath.Join(wantComposeDir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envBytes), "FLOWSK_AUTH_TOKEN="+res.AuthToken) {
		t.Fatalf(".env missing generated FLOWSK_AUTH_TOKEN:\n%s", string(envBytes))
	}

	// Verify exact docker CLI sequence.
	calls := execMock.Calls()
	if len(calls) != 3 {
		t.Fatalf("expected 3 docker calls (info, pull, up), got %d: %+v", len(calls), calls)
	}
	if !slices.Equal(calls[0].Args, []string{"info"}) {
		t.Fatalf("call[0] = %v, want [info]", calls[0].Args)
	}
	if !slices.Equal(calls[1].Args, []string{"compose", "pull"}) || calls[1].Dir != wantComposeDir {
		t.Fatalf("call[1] = %+v, want compose pull in %s", calls[1], wantComposeDir)
	}
	if !slices.Equal(calls[2].Args, []string{"compose", "up", "-d", "--wait"}) || calls[2].Dir != wantComposeDir {
		t.Fatalf("call[2] = %+v, want compose up -d --wait in %s", calls[2], wantComposeDir)
	}
}

func TestInstallDryRunLocalImageAndErrorGuards(t *testing.T) {
	t.Run("dry run writes no files and skips docker commands", func(t *testing.T) {
		flowskHome := filepath.Join(t.TempDir(), ".flowsk")
		ghcrSrv := newTestGHCRServer(t, []string{"v1.4.0", "latest"}, nil)
		defer ghcrSrv.Close()

		execMock := &mockCommandExecutor{}
		mgr := dockerctl.NewManager(dockerctl.Config{
			FlowskHome:  flowskHome,
			Executor:    execMock,
			Registry:    registry.NewClient(registry.Config{HTTPClient: ghcrSrv.Client(), GHCRBase: ghcrSrv.URL, GHCRTokenBase: ghcrSrv.URL}),
			PortChecker: mockPortChecker{err: errors.New("port check should not run in dry-run")},
		})

		res, err := mgr.Install(context.Background(), dockerctl.InstallOptions{
			Profile: "dry",
			DryRun:  true,
		})
		if err != nil {
			t.Fatalf("DryRun Install: %v", err)
		}
		if !res.DryRun || res.Tag != "v1.4.0" {
			t.Fatalf("unexpected dry-run result: %+v", res)
		}
		if len(execMock.Calls()) != 0 {
			t.Fatalf("expected 0 docker commands in dry-run, got %+v", execMock.Calls())
		}
		if _, err := os.Stat(res.ComposeDir); !os.IsNotExist(err) {
			t.Fatalf("expected composeDir %q not to exist in dry-run", res.ComposeDir)
		}
	})

	t.Run("local image skips pull and defaults tag to local", func(t *testing.T) {
		flowskHome := filepath.Join(t.TempDir(), ".flowsk")
		appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/healthz" {
				w.WriteHeader(http.StatusOK)
				return
			}
			w.WriteHeader(http.StatusNotFound)
		}))
		defer appSrv.Close()
		port := appSrv.Listener.Addr().(*net.TCPAddr).Port

		execMock := &mockCommandExecutor{}
		mgr := dockerctl.NewManager(dockerctl.Config{
			FlowskHome:   flowskHome,
			Executor:     execMock,
			PortChecker:  mockPortChecker{},
			HTTPClient:   appSrv.Client(),
			PollTimeout:  2 * time.Second,
			PollInterval: 10 * time.Millisecond,
		})

		res, err := mgr.Install(context.Background(), dockerctl.InstallOptions{
			Profile:    "localdev",
			Image:      "flowsk",
			Port:       port,
			LocalImage: true,
			DisableUI:  true,
		})
		if err != nil {
			t.Fatalf("LocalImage Install: %v", err)
		}
		if res.Tag != "local" || !res.LocalImage || res.UIEnabled {
			t.Fatalf("unexpected local image result: %+v", res)
		}
		calls := execMock.Calls()
		if len(calls) != 2 {
			t.Fatalf("expected 2 docker calls (info, up), got %d: %+v", len(calls), calls)
		}
		if !slices.Equal(calls[1].Args, []string{"compose", "up", "-d", "--wait"}) {
			t.Fatalf("expected compose up without pull, got %v", calls[1].Args)
		}
	})

	t.Run("missing docker daemon, occupied port, unpublished GHCR, and missing tag", func(t *testing.T) {
		flowskHome := filepath.Join(t.TempDir(), ".flowsk")

		// Missing docker CLI.
		mgrNoDocker := dockerctl.NewManager(dockerctl.Config{
			FlowskHome: flowskHome,
			Executor: &mockCommandExecutor{
				runFn: func(context.Context, string, []string, string, ...string) (string, string, error) {
					return "", "", exec.ErrNotFound
				},
			},
		})
		if _, err := mgrNoDocker.Install(context.Background(), dockerctl.InstallOptions{LocalImage: true}); err == nil || !strings.Contains(err.Error(), "docker CLI not found") {
			t.Fatalf("expected docker CLI not found error, got %v", err)
		}

		// Real occupied TCP port via default netPortChecker.
		var lc net.ListenConfig
		ln, err := lc.Listen(context.Background(), "tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = ln.Close() }()
		busyPort := ln.Addr().(*net.TCPAddr).Port

		mgrBusyPort := dockerctl.NewManager(dockerctl.Config{
			FlowskHome: flowskHome,
			Executor:   &mockCommandExecutor{},
		})
		if _, err := mgrBusyPort.Install(context.Background(), dockerctl.InstallOptions{Port: busyPort, LocalImage: true}); err == nil || !strings.Contains(err.Error(), "already in use") {
			t.Fatalf("expected occupied port error, got %v", err)
		}

		// Unpublished GHCR repo.
		unpubSrv := newTestGHCRServer(t, nil, nil)
		defer unpubSrv.Close()
		mgrUnpub := dockerctl.NewManager(dockerctl.Config{
			FlowskHome:  flowskHome,
			Executor:    &mockCommandExecutor{},
			PortChecker: mockPortChecker{},
			Registry:    registry.NewClient(registry.Config{HTTPClient: unpubSrv.Client(), GHCRBase: unpubSrv.URL, GHCRTokenBase: unpubSrv.URL}),
		})
		if _, err := mgrUnpub.Install(context.Background(), dockerctl.InstallOptions{}); err == nil || !strings.Contains(err.Error(), "--local-image") {
			t.Fatalf("expected ErrUnpublished hint mentioning --local-image, got %v", err)
		}

		// Explicit tag not found in GHCR.
		tagSrv := newTestGHCRServer(t, []string{"v1.0.0"}, map[string]int{"v1.0.0": http.StatusOK})
		defer tagSrv.Close()
		mgrMissingTag := dockerctl.NewManager(dockerctl.Config{
			FlowskHome:  flowskHome,
			Executor:    &mockCommandExecutor{},
			PortChecker: mockPortChecker{},
			Registry:    registry.NewClient(registry.Config{HTTPClient: tagSrv.Client(), GHCRBase: tagSrv.URL, GHCRTokenBase: tagSrv.URL}),
		})
		if _, err := mgrMissingTag.Install(context.Background(), dockerctl.InstallOptions{Tag: "v9.9.9"}); err == nil || !strings.Contains(err.Error(), "not found in GHCR") {
			t.Fatalf("expected not found in GHCR error, got %v", err)
		}
	})
}

func TestUpgradeSnapshotRollbackAndPreservesPostgres(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	ghcrSrv := newTestGHCRServer(t, []string{"v1.3.0", "v1.2.0"}, map[string]int{
		"v1.2.0": http.StatusOK,
		"v1.3.0": http.StatusOK,
	})
	defer ghcrSrv.Close()

	appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/api/ui-config":
			_ = json.NewEncoder(w).Encode(map[string]string{"instanceId": "inst-up-1"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer appSrv.Close()
	port := appSrv.Listener.Addr().(*net.TCPAddr).Port

	var failPull atomic.Bool
	execMock := &mockCommandExecutor{
		runFn: func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, string, error) {
			if slices.Equal(args, []string{"compose", "ps", "-a", "--format", "json"}) {
				return `{"Name":"flowsk-sqlstack-server","Service":"flowsk","State":"running","Health":"healthy","Image":"ghcr.io/mindmain/flowsk:v1.2.0"}` + "\n", "", nil
			}
			if len(args) >= 3 && args[0] == "compose" && args[1] == "exec" {
				return "snapshot 20261217T100000Z-pre-upgrade size=8192 sha256=deadbeef1234 file=snap.db\n", "", nil
			}
			if len(args) >= 2 && args[0] == "compose" && args[1] == "pull" && failPull.Load() {
				return "", "manifest pull failed", errors.New("exit status 1")
			}
			return "", "", nil
		},
	}

	mgr := dockerctl.NewManager(dockerctl.Config{
		FlowskHome:   flowskHome,
		Executor:     execMock,
		Registry:     registry.NewClient(registry.Config{HTTPClient: ghcrSrv.Client(), GHCRBase: ghcrSrv.URL, GHCRTokenBase: ghcrSrv.URL}),
		PortChecker:  mockPortChecker{},
		HTTPClient:   appSrv.Client(),
		PollTimeout:  2 * time.Second,
		PollInterval: 10 * time.Millisecond,
	})

	// Seed a postgres-backed stack at v1.2.0 to ensure postgres:17-alpine stays intact,
	// plus an sqlite stack to verify pre-upgrade snapshot execution.
	if _, err := mgr.Install(context.Background(), dockerctl.InstallOptions{
		Profile:  "pgstack",
		Tag:      "v1.2.0",
		Port:     port,
		DBDriver: "postgres",
	}); err != nil {
		t.Fatalf("seed pgstack: %v", err)
	}
	if _, err := mgr.Install(context.Background(), dockerctl.InstallOptions{
		Profile:   "sqlstack",
		Tag:       "v1.2.0",
		Port:      port,
		DBDriver:  "sqlite",
		AuthToken: "keep-secret-token",
	}); err != nil {
		t.Fatalf("seed sqlstack: %v", err)
	}

	// Test rollback when pull fails.
	failPull.Store(true)
	sqlComposeDir := filepath.Join(flowskHome, "docker", "sqlstack")
	if _, err := mgr.Upgrade(context.Background(), dockerctl.UpgradeOptions{
		Profile:    "sqlstack",
		ComposeDir: sqlComposeDir,
		NewTag:     "v1.3.0",
	}); err == nil {
		t.Fatal("expected error when docker compose pull fails")
	}
	rolledBackCompose, err := os.ReadFile(filepath.Join(sqlComposeDir, "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rolledBackCompose), "ghcr.io/mindmain/flowsk:v1.2.0") {
		t.Fatalf("expected compose file rolled back to v1.2.0, got:\n%s", string(rolledBackCompose))
	}

	// Now succeed with pre-upgrade snapshot.
	failPull.Store(false)
	upRes, err := mgr.Upgrade(context.Background(), dockerctl.UpgradeOptions{
		Profile:                "sqlstack",
		ComposeDir:             sqlComposeDir,
		NewTag:                 "v1.3.0",
		TakePreUpgradeSnapshot: true,
	})
	if err != nil {
		t.Fatalf("Upgrade(sqlstack): %v", err)
	}
	if upRes.PreviousTag != "v1.2.0" || upRes.NewTag != "v1.3.0" || upRes.SnapshotID != "20261217T100000Z-pre-upgrade" || upRes.InstanceID != "inst-up-1" {
		t.Fatalf("unexpected UpgradeResult: %+v", upRes)
	}
	envAfter, err := os.ReadFile(filepath.Join(sqlComposeDir, ".env"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(envAfter), "FLOWSK_TAG=v1.3.0") || !strings.Contains(string(envAfter), "FLOWSK_AUTH_TOKEN=keep-secret-token") {
		t.Fatalf("expected updated FLOWSK_TAG and preserved FLOWSK_AUTH_TOKEN in .env:\n%s", string(envAfter))
	}

	// Upgrade postgres stack and ensure postgres:17-alpine image was NOT modified.
	pgComposeDir := filepath.Join(flowskHome, "docker", "pgstack")
	pgUpRes, err := mgr.Upgrade(context.Background(), dockerctl.UpgradeOptions{
		Profile:                "pgstack",
		ComposeDir:             pgComposeDir,
		NewTag:                 "v1.3.0",
		TakePreUpgradeSnapshot: true, // skipped automatically for postgres
	})
	if err != nil {
		t.Fatalf("Upgrade(pgstack): %v", err)
	}
	if pgUpRes.SnapshotID != "" || pgUpRes.DBDriver != "postgres" {
		t.Fatalf("expected no SQLite snapshot for postgres stack, got %+v", pgUpRes)
	}
	pgYAMLAfter, err := os.ReadFile(filepath.Join(pgComposeDir, "docker-compose.yml"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(pgYAMLAfter), "ghcr.io/mindmain/flowsk:v1.3.0") || !strings.Contains(string(pgYAMLAfter), "postgres:17-alpine") {
		t.Fatalf("expected flowsk updated and postgres:17-alpine preserved:\n%s", string(pgYAMLAfter))
	}
}

func TestUpgradeAlreadyLatestForceAndStoppedSQLite(t *testing.T) {
	ghcrSrv := newTestGHCRServer(t, []string{"v1.3.0", "v1.2.0"}, map[string]int{
		"v1.2.0": http.StatusOK,
		"v1.3.0": http.StatusOK,
	})
	defer ghcrSrv.Close()

	appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/api/ui-config":
			_ = json.NewEncoder(w).Encode(map[string]string{"instanceId": "inst-up-force"})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer appSrv.Close()
	port := appSrv.Listener.Addr().(*net.TCPAddr).Port

	regClient := registry.NewClient(registry.Config{
		HTTPClient:    ghcrSrv.Client(),
		GHCRBase:      ghcrSrv.URL,
		GHCRTokenBase: ghcrSrv.URL,
	})

	t.Run("alreadyLatest without Force short-circuits with zero docker commands", func(t *testing.T) {
		flowskHome := filepath.Join(t.TempDir(), ".flowsk")
		seedMgr := dockerctl.NewManager(dockerctl.Config{
			FlowskHome:   flowskHome,
			Executor:     &mockCommandExecutor{},
			Registry:     regClient,
			PortChecker:  mockPortChecker{},
			HTTPClient:   appSrv.Client(),
			PollTimeout:  2 * time.Second,
			PollInterval: 10 * time.Millisecond,
		})
		if _, err := seedMgr.Install(context.Background(), dockerctl.InstallOptions{
			Profile:  "latest",
			Tag:      "v1.3.0",
			Port:     port,
			DBDriver: "sqlite",
		}); err != nil {
			t.Fatalf("seed latest: %v", err)
		}

		composeDir := filepath.Join(flowskHome, "docker", "latest")
		composeBefore, err := os.ReadFile(filepath.Join(composeDir, "docker-compose.yml"))
		if err != nil {
			t.Fatal(err)
		}
		envBefore, err := os.ReadFile(filepath.Join(composeDir, ".env"))
		if err != nil {
			t.Fatal(err)
		}

		upgradeExec := &mockCommandExecutor{}
		mgr := dockerctl.NewManager(dockerctl.Config{
			FlowskHome:   flowskHome,
			Executor:     upgradeExec,
			Registry:     regClient,
			PortChecker:  mockPortChecker{},
			HTTPClient:   appSrv.Client(),
			PollTimeout:  2 * time.Second,
			PollInterval: 10 * time.Millisecond,
		})

		res, err := mgr.Upgrade(context.Background(), dockerctl.UpgradeOptions{
			Profile:                "latest",
			ComposeDir:             composeDir,
			TakePreUpgradeSnapshot: true,
		})
		if err != nil {
			t.Fatalf("Upgrade(alreadyLatest): %v", err)
		}
		if !res.AlreadyLatest || res.PreviousTag != "v1.3.0" || res.NewTag != "v1.3.0" || res.SnapshotID != "" || res.DBDriver != "sqlite" {
			t.Fatalf("unexpected UpgradeResult: %+v", res)
		}
		if len(upgradeExec.Calls()) != 0 {
			t.Fatalf("expected zero docker commands on alreadyLatest without Force, got %+v", upgradeExec.Calls())
		}

		composeAfter, err := os.ReadFile(filepath.Join(composeDir, "docker-compose.yml"))
		if err != nil {
			t.Fatal(err)
		}
		envAfter, err := os.ReadFile(filepath.Join(composeDir, ".env"))
		if err != nil {
			t.Fatal(err)
		}
		if string(composeAfter) != string(composeBefore) || string(envAfter) != string(envBefore) {
			t.Fatal("expected docker-compose.yml and .env to remain untouched on alreadyLatest short-circuit")
		}
	})

	t.Run("alreadyLatest with Force executes full upgrade", func(t *testing.T) {
		flowskHome := filepath.Join(t.TempDir(), ".flowsk")
		seedMgr := dockerctl.NewManager(dockerctl.Config{
			FlowskHome:   flowskHome,
			Executor:     &mockCommandExecutor{},
			Registry:     regClient,
			PortChecker:  mockPortChecker{},
			HTTPClient:   appSrv.Client(),
			PollTimeout:  2 * time.Second,
			PollInterval: 10 * time.Millisecond,
		})
		if _, err := seedMgr.Install(context.Background(), dockerctl.InstallOptions{
			Profile:  "forced",
			Tag:      "v1.3.0",
			Port:     port,
			DBDriver: "sqlite",
		}); err != nil {
			t.Fatalf("seed forced: %v", err)
		}

		upgradeExec := &mockCommandExecutor{
			runFn: func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, string, error) {
				if slices.Equal(args, []string{"compose", "ps", "-a", "--format", "json"}) {
					return `{"Name":"flowsk-forced-server","Service":"flowsk","State":"running","Health":"healthy","Image":"ghcr.io/mindmain/flowsk:v1.3.0"}` + "\n", "", nil
				}
				if len(args) >= 3 && args[0] == "compose" && args[1] == "exec" {
					return "snapshot 20261217T100001Z-pre-upgrade size=4096 sha256=abcdef123456 file=snap.db\n", "", nil
				}
				return "", "", nil
			},
		}
		mgr := dockerctl.NewManager(dockerctl.Config{
			FlowskHome:   flowskHome,
			Executor:     upgradeExec,
			Registry:     regClient,
			PortChecker:  mockPortChecker{},
			HTTPClient:   appSrv.Client(),
			PollTimeout:  2 * time.Second,
			PollInterval: 10 * time.Millisecond,
		})

		composeDir := filepath.Join(flowskHome, "docker", "forced")
		res, err := mgr.Upgrade(context.Background(), dockerctl.UpgradeOptions{
			Profile:                "forced",
			ComposeDir:             composeDir,
			NewTag:                 "v1.3.0",
			TakePreUpgradeSnapshot: true,
			Force:                  true,
		})
		if err != nil {
			t.Fatalf("Upgrade(Force): %v", err)
		}
		if !res.AlreadyLatest || res.NewTag != "v1.3.0" || res.SnapshotID != "20261217T100001Z-pre-upgrade" || res.InstanceID != "inst-up-force" {
			t.Fatalf("unexpected forced UpgradeResult: %+v", res)
		}

		calls := upgradeExec.Calls()
		var sawExec, sawPull, sawUp bool
		for _, c := range calls {
			if len(c.Args) >= 2 && c.Args[0] == "compose" && c.Args[1] == "exec" {
				sawExec = true
			}
			if slices.Equal(c.Args, []string{"compose", "pull"}) {
				sawPull = true
			}
			if slices.Equal(c.Args, []string{"compose", "up", "-d", "--wait"}) {
				sawUp = true
			}
		}
		if !sawExec || !sawPull || !sawUp {
			t.Fatalf("expected compose exec, pull, and up calls under Force=true, got %+v", calls)
		}
	})

	t.Run("stopped SQLite container skips pre-upgrade snapshot cleanly", func(t *testing.T) {
		for _, tc := range []struct {
			name     string
			psStdout string
		}{
			{
				name:     "exited container",
				psStdout: `{"Name":"flowsk-stopped-server","Service":"flowsk","State":"exited","Health":"","Image":"ghcr.io/mindmain/flowsk:v1.2.0"}` + "\n",
			},
			{
				name:     "absent container",
				psStdout: "",
			},
		} {
			t.Run(tc.name, func(t *testing.T) {
				flowskHome := filepath.Join(t.TempDir(), ".flowsk")
				seedMgr := dockerctl.NewManager(dockerctl.Config{
					FlowskHome:   flowskHome,
					Executor:     &mockCommandExecutor{},
					Registry:     regClient,
					PortChecker:  mockPortChecker{},
					HTTPClient:   appSrv.Client(),
					PollTimeout:  2 * time.Second,
					PollInterval: 10 * time.Millisecond,
				})
				if _, err := seedMgr.Install(context.Background(), dockerctl.InstallOptions{
					Profile:  "stopped",
					Tag:      "v1.2.0",
					Port:     port,
					DBDriver: "sqlite",
				}); err != nil {
					t.Fatalf("seed stopped: %v", err)
				}

				upgradeExec := &mockCommandExecutor{
					runFn: func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, string, error) {
						if slices.Equal(args, []string{"compose", "ps", "-a", "--format", "json"}) {
							return tc.psStdout, "", nil
						}
						if len(args) >= 2 && args[0] == "compose" && args[1] == "exec" {
							return "", "container is not running", errors.New("exit status 1")
						}
						return "", "", nil
					},
				}
				mgr := dockerctl.NewManager(dockerctl.Config{
					FlowskHome:   flowskHome,
					Executor:     upgradeExec,
					Registry:     regClient,
					PortChecker:  mockPortChecker{},
					HTTPClient:   appSrv.Client(),
					PollTimeout:  2 * time.Second,
					PollInterval: 10 * time.Millisecond,
				})

				composeDir := filepath.Join(flowskHome, "docker", "stopped")
				res, err := mgr.Upgrade(context.Background(), dockerctl.UpgradeOptions{
					Profile:                "stopped",
					ComposeDir:             composeDir,
					NewTag:                 "v1.3.0",
					TakePreUpgradeSnapshot: true,
				})
				if err != nil {
					t.Fatalf("Upgrade(stopped SQLite): %v", err)
				}
				if res.SnapshotID != "" || res.PreviousTag != "v1.2.0" || res.NewTag != "v1.3.0" {
					t.Fatalf("unexpected UpgradeResult for stopped SQLite: %+v", res)
				}
				for _, c := range upgradeExec.Calls() {
					if len(c.Args) >= 2 && c.Args[0] == "compose" && c.Args[1] == "exec" {
						t.Fatalf("expected no docker compose exec on stopped container, got %+v", upgradeExec.Calls())
					}
				}
				composeAfter, err := os.ReadFile(filepath.Join(composeDir, "docker-compose.yml"))
				if err != nil {
					t.Fatal(err)
				}
				if !strings.Contains(string(composeAfter), "ghcr.io/mindmain/flowsk:v1.3.0") {
					t.Fatalf("expected compose file updated to v1.3.0, got:\n%s", string(composeAfter))
				}
			})
		}
	})
}

func TestStartStopStatusListImagesAndRemove(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	composeDir := filepath.Join(flowskHome, "docker", "alpha")
	if err := os.MkdirAll(composeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(composeDir, "docker-compose.yml"), []byte("name: flowsk-alpha\nservices:\n  flowsk:\n    image: ghcr.io/mindmain/flowsk:v1.2.0\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	ghcrSrv := newTestGHCRServer(t, []string{"v1.3.0-rc.1", "v1.2.0", "latest"}, nil)
	defer ghcrSrv.Close()

	appSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/healthz":
			w.WriteHeader(http.StatusOK)
		case "/api/ui-config":
			_ = json.NewEncoder(w).Encode(map[string]string{
				"instanceId":    "inst-alpha-1",
				"serverVersion": "v1.2.0",
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer appSrv.Close()

	var psStdout atomic.Value
	psStdout.Store(`{"Name":"flowsk-alpha-server","Service":"flowsk","State":"running","Health":"healthy","Image":"ghcr.io/mindmain/flowsk:v1.2.0"}` + "\n")

	execMock := &mockCommandExecutor{
		runFn: func(_ context.Context, _ string, _ []string, _ string, args ...string) (string, string, error) {
			if slices.Equal(args, []string{"compose", "ps", "-a", "--format", "json"}) {
				v, _ := psStdout.Load().(string)
				return v, "", nil
			}
			return "", "", nil
		},
	}

	mgr := dockerctl.NewManager(dockerctl.Config{
		FlowskHome: flowskHome,
		Executor:   execMock,
		Registry:   registry.NewClient(registry.Config{HTTPClient: ghcrSrv.Client(), GHCRBase: ghcrSrv.URL, GHCRTokenBase: ghcrSrv.URL}),
		HTTPClient: appSrv.Client(),
	})

	// ListImages filtering prereleases vs including them.
	stableTags, err := mgr.ListImages(context.Background(), "", false)
	if err != nil {
		t.Fatalf("ListImages(false): %v", err)
	}
	if len(stableTags) != 2 || stableTags[0].Tag != "v1.2.0" || stableTags[1].Tag != "latest" {
		t.Fatalf("unexpected stableTags: %+v", stableTags)
	}
	allTags, err := mgr.ListImages(context.Background(), "", true)
	if err != nil {
		t.Fatalf("ListImages(true): %v", err)
	}
	if len(allTags) != 3 || allTags[0].Tag != "v1.3.0-rc.1" {
		t.Fatalf("unexpected allTags: %+v", allTags)
	}

	// Status while running (NDJSON format).
	st, err := mgr.Status(context.Background(), "alpha", composeDir, appSrv.URL, "")
	if err != nil {
		t.Fatalf("Status(running): %v", err)
	}
	if !st.Running || !st.HealthzOK || st.State != "running" || st.Health != "healthy" || st.InstanceID != "inst-alpha-1" || st.ServerVersion != "v1.2.0" {
		t.Fatalf("unexpected running status: %+v", st)
	}

	// Start & Stop.
	if err := mgr.Start(context.Background(), composeDir); err != nil {
		t.Fatalf("Start: %v", err)
	}
	if err := mgr.Stop(context.Background(), composeDir); err != nil {
		t.Fatalf("Stop: %v", err)
	}

	// Status when exited and server closed (JSON array output, unreachable /healthz).
	appSrv.Close()
	psStdout.Store(`[{"Name":"flowsk-alpha-server","Service":"flowsk","State":"exited","Health":"","Image":"ghcr.io/mindmain/flowsk:v1.2.0"}]`)
	stStopped, err := mgr.Status(context.Background(), "alpha", composeDir, appSrv.URL, "")
	if err != nil {
		t.Fatalf("Status(stopped): %v", err)
	}
	if stStopped.Running || stStopped.HealthzOK || stStopped.State != "exited" {
		t.Fatalf("unexpected stopped status: %+v", stStopped)
	}

	// Remove with purgeVolumes=true.
	rmRes, err := mgr.Remove(context.Background(), composeDir, true)
	if err != nil {
		t.Fatalf("Remove: %v", err)
	}
	if !rmRes.PurgedVolumes || !rmRes.ComposeRemoved {
		t.Fatalf("unexpected RemoveResult: %+v", rmRes)
	}
	if _, err := os.Stat(composeDir); !os.IsNotExist(err) {
		t.Fatalf("expected composeDir %q deleted after Remove", composeDir)
	}

	// Idempotent remove on already-missing directory.
	rmAgain, err := mgr.Remove(context.Background(), composeDir, false)
	if err != nil {
		t.Fatalf("Remove(missing): %v", err)
	}
	if rmAgain.ComposeRemoved {
		t.Fatalf("expected ComposeRemoved=false on already deleted dir, got %+v", rmAgain)
	}

	// Verify down -v was called.
	calls := execMock.Calls()
	var sawDownV bool
	for _, c := range calls {
		if slices.Equal(c.Args, []string{"compose", "down", "-v"}) {
			sawDownV = true
		}
	}
	if !sawDownV {
		t.Fatalf("expected 'docker compose down -v' call, got %+v", calls)
	}
	_ = fmt.Sprintf("verified %d executor calls", len(calls))
}
