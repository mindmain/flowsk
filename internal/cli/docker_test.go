// File docker_test.go tests the `flowsk docker` CLI subcommands (`images`,
// `install`, `status`, `start`, `stop`, `remove`), input validation,
// `~/.flowsk/config.yaml` auto-registration, active-profile preservation,
// missing Docker daemon error handling, and all 6 output formats.
package cli_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/config"
	"github.com/spf13/cobra"
)

type mockDockerManager struct {
	listImagesFn func(ctx context.Context, imageRef string, includePrereleases bool) (cli.DockerImageListView, error)
	installFn    func(ctx context.Context, in cli.DockerInstallInput) (cli.DockerInstallView, error)
	statusFn     func(ctx context.Context, in cli.DockerStatusInput) (cli.DockerStatusItemView, error)
	startFn      func(ctx context.Context, composeDir string) error
	stopFn       func(ctx context.Context, composeDir string) error
	removeFn     func(ctx context.Context, composeDir string, purgeVolumes bool) error
}

func (m *mockDockerManager) ListImages(ctx context.Context, imageRef string, includePrereleases bool) (cli.DockerImageListView, error) {
	if m.listImagesFn != nil {
		return m.listImagesFn(ctx, imageRef, includePrereleases)
	}
	return cli.DockerImageListView{}, nil
}

func (m *mockDockerManager) Install(ctx context.Context, in cli.DockerInstallInput) (cli.DockerInstallView, error) {
	if m.installFn != nil {
		return m.installFn(ctx, in)
	}
	return cli.DockerInstallView{}, nil
}

func (m *mockDockerManager) Status(ctx context.Context, in cli.DockerStatusInput) (cli.DockerStatusItemView, error) {
	if m.statusFn != nil {
		return m.statusFn(ctx, in)
	}
	return cli.DockerStatusItemView{}, nil
}

func (m *mockDockerManager) Start(ctx context.Context, composeDir string) error {
	if m.startFn != nil {
		return m.startFn(ctx, composeDir)
	}
	return nil
}

func (m *mockDockerManager) Stop(ctx context.Context, composeDir string) error {
	if m.stopFn != nil {
		return m.stopFn(ctx, composeDir)
	}
	return nil
}

func (m *mockDockerManager) Remove(ctx context.Context, composeDir string, purgeVolumes bool) error {
	if m.removeFn != nil {
		return m.removeFn(ctx, composeDir, purgeVolumes)
	}
	return nil
}

type mockDockerDeps struct {
	cli.Dependencies
	mgr cli.DockerManager
}

func (d *mockDockerDeps) DockerManager() cli.DockerManager {
	return d.mgr
}

func executeCLIRoot(t *testing.T, deps cli.Dependencies, args ...string) (string, string, error) {
	t.Helper()
	root := cli.NewRootCommand(deps)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

func TestDockerCommandTreeValidationAndSentinel(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	// Verify Cobra tree structure & aliases without executing commands.
	root := cli.NewRootCommand(cli.DefaultDependencies())
	findCases := []struct {
		args       []string
		wantName   string
		wantParent string
	}{
		{args: []string{"docker", "images"}, wantName: "images", wantParent: "docker"},
		{args: []string{"docker", "tags"}, wantName: "images", wantParent: "docker"},
		{args: []string{"docker", "install"}, wantName: "install", wantParent: "docker"},
		{args: []string{"docker", "status"}, wantName: "status", wantParent: "docker"},
		{args: []string{"docker", "start"}, wantName: "start", wantParent: "docker"},
		{args: []string{"docker", "stop"}, wantName: "stop", wantParent: "docker"},
		{args: []string{"docker", "remove"}, wantName: "remove", wantParent: "docker"},
		{args: []string{"docker", "rm"}, wantName: "remove", wantParent: "docker"},
		{args: []string{"docker", "delete"}, wantName: "remove", wantParent: "docker"},
	}
	for _, tc := range findCases {
		found, rem, err := root.Find(tc.args)
		if err != nil {
			t.Fatalf("root.Find(%v) error: %v", tc.args, err)
		}
		if len(rem) != 0 || found == nil || found.Name() != tc.wantName || found.Parent() == nil || found.Parent().Name() != tc.wantParent {
			t.Fatalf("root.Find(%v) = (%v, rem=%v), want %s under %s", tc.args, found, rem, tc.wantName, tc.wantParent)
		}
	}

	// Valid arguments with DefaultDependencies() must return ErrNotImplemented.
	for _, args := range [][]string{
		{"docker", "images"},
		{"docker", "install"},
		{"docker", "status"},
		{"docker", "start"},
		{"docker", "stop"},
		{"docker", "remove", "docker"},
	} {
		_, _, err := executeCLIRoot(t, cli.DefaultDependencies(), args...)
		if !errors.Is(err, cli.ErrNotImplemented) {
			t.Fatalf("args %v: got err=%v, want ErrNotImplemented", args, err)
		}
	}

	// Invalid inputs must fail validation BEFORE hitting ErrNotImplemented.
	for _, args := range [][]string{
		{"docker", "images", "--image", ""},
		{"docker", "images", "--image", "ghcr.io/mindmain/flowsk:v1.0.0"},
		{"docker", "install", "BAD_NAME!"},
		{"docker", "install", "--port", "0"},
		{"docker", "install", "--port", "70000"},
		{"docker", "install", "--db-driver", "mysql"},
		{"docker", "install", "--tag", "bad/tag"},
		{"docker", "status", "BAD_NAME!"},
		{"docker", "start", "BAD_NAME!"},
		{"docker", "stop", "BAD_NAME!"},
		{"docker", "remove", "BAD_NAME!"},
	} {
		_, _, err := executeCLIRoot(t, cli.DefaultDependencies(), args...)
		if err == nil || errors.Is(err, cli.ErrNotImplemented) {
			t.Fatalf("args %v: expected validation error before ErrNotImplemented, got %v", args, err)
		}
	}

	// Canceled context must abort cleanly.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := cli.NewRootCommand(cli.DefaultDependencies())
	r.SetArgs([]string{"docker", "images"})
	if err := r.ExecuteContext(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestDockerImagesMarksRegisteredProfilesAndUnpublished(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	cfgFile := filepath.Join(flowskHome, "config.yaml")

	if err := config.SaveProfileStore(cfgFile, config.ProfileStore{
		Workspace: "default",
		Profiles: map[string]config.ProfileConfig{
			"prod": {
				Kind:      config.ProfileKindDocker,
				ServerURL: "http://127.0.0.1:8080",
				Docker: &config.DockerProfileMeta{
					Image: "ghcr.io/mindmain/flowsk",
					Tag:   "v1.2.0",
				},
			},
			"staging": {
				Kind:      config.ProfileKindDocker,
				ServerURL: "http://127.0.0.1:8081",
				Docker: &config.DockerProfileMeta{
					Image: "ghcr.io/mindmain/flowsk",
					Tag:   "v1.1.0",
				},
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	mgr := &mockDockerManager{
		listImagesFn: func(_ context.Context, imageRef string, includePre bool) (cli.DockerImageListView, error) {
			items := []cli.DockerImageTagView{
				{Image: imageRef, Tag: "v1.2.0", Available: true, IsSemver: true},
				{Image: imageRef, Tag: "v1.1.0", Available: true, IsSemver: true},
				{Image: imageRef, Tag: "latest", Available: true},
			}
			if includePre {
				items = append([]cli.DockerImageTagView{
					{Image: imageRef, Tag: "v1.3.0-rc.1", Available: true, IsSemver: true, IsPrerelease: true},
				}, items...)
			}
			return cli.DockerImageListView{
				Image:              imageRef,
				IncludePrereleases: includePre,
				Status:             "ok",
				Items:              items,
			}, nil
		},
	}
	deps := &mockDockerDeps{Dependencies: cli.DefaultDependencies(), mgr: mgr}

	out, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "json", "docker", "images", "--include-prereleases")
	if err != nil {
		t.Fatalf("docker images: %v", err)
	}
	var got cli.DockerImageListView
	if err := json.Unmarshal([]byte(out), &got); err != nil {
		t.Fatalf("unmarshal images json: %v\n%s", err, out)
	}
	if len(got.Items) != 4 || got.Items[0].Tag != "v1.3.0-rc.1" {
		t.Fatalf("unexpected images list: %+v", got)
	}
	if len(got.Items[1].UsedBy) != 1 || got.Items[1].UsedBy[0] != "prod" {
		t.Fatalf("expected v1.2.0 used_by=[prod], got %+v", got.Items[1].UsedBy)
	}
	if len(got.Items[2].UsedBy) != 1 || got.Items[2].UsedBy[0] != "staging" {
		t.Fatalf("expected v1.1.0 used_by=[staging], got %+v", got.Items[2].UsedBy)
	}

	// Verify unpublished response renders cleanly across formats.
	mgr.listImagesFn = func(_ context.Context, imageRef string, _ bool) (cli.DockerImageListView, error) {
		return cli.DockerImageListView{
			Image:   imageRef,
			Status:  "unpublished",
			Message: "No public images published yet.",
			Items:   []cli.DockerImageTagView{},
		}, nil
	}
	outUnpub, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "human", "docker", "images")
	if err != nil {
		t.Fatalf("docker images unpublished: %v", err)
	}
	if !strings.Contains(outUnpub, "no published tags yet") {
		t.Fatalf("unexpected unpublished human output:\n%s", outUnpub)
	}
}

func TestDockerInstallAutoRegistersConfigPreservingActiveProfileAndErrors(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	cfgFile := filepath.Join(flowskHome, "config.yaml")

	// Seed an existing local active profile so we can verify --use=false preserves it.
	if err := config.SaveProfileStore(cfgFile, config.ProfileStore{
		Workspace:     "default",
		ActiveProfile: "work-local",
		Profiles: map[string]config.ProfileConfig{
			"work-local": {
				Kind:   config.ProfileKindLocal,
				DBPath: filepath.Join(flowskHome, "flowsk.db"),
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var installCalls int
	mgr := &mockDockerManager{
		installFn: func(_ context.Context, in cli.DockerInstallInput) (cli.DockerInstallView, error) {
			installCalls++
			tok := in.AuthToken
			if in.EnableAuth && tok == "" {
				tok = "generated-secret-token-xyz"
			}
			return cli.DockerInstallView{
				Profile:       in.Profile,
				Image:         in.Image,
				Tag:           "v1.2.0",
				ContainerName: "flowsk-" + in.Profile + "-server",
				StackPrefix:   "flowsk-" + in.Profile,
				ComposeDir:    in.ComposeDir,
				Port:          in.Port,
				BindHost:      in.BindHost,
				DBDriver:      in.DBDriver,
				ServerURL:     "http://127.0.0.1:8090",
				AuthToken:     tok,
				HasAuth:       tok != "",
				InstanceID:    "01941234-5678-7000-8000-000000000099",
				UIEnabled:     !in.DisableUI,
				LocalImage:    in.LocalImage,
				DryRun:        in.DryRun,
			}, nil
		},
	}
	deps := &mockDockerDeps{Dependencies: cli.DefaultDependencies(), mgr: mgr}

	// 1. Dry-run must NOT persist config.yaml.
	dryOut, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "human", "docker", "install", "staging", "--port", "8090", "--dry-run")
	if err != nil {
		t.Fatalf("docker install --dry-run: %v", err)
	}
	if !strings.Contains(dryOut, "Dry-Run") {
		t.Fatalf("expected Dry-Run in output:\n%s", dryOut)
	}
	storeAfterDry, err := config.LoadProfileStore(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := storeAfterDry.Profiles["staging"]; exists {
		t.Fatal("dry-run must not register staging profile in config.yaml")
	}

	// 2. Real install WITHOUT --use: preserves active-profile: work-local and redacts token in output.
	out, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "human", "docker", "install", "staging", "--port", "8090", "--db-driver", "postgres", "--auth")
	if err != nil {
		t.Fatalf("docker install staging: %v", err)
	}
	if strings.Contains(out, "generated-secret-token-xyz") {
		t.Fatalf("expected auth_token redacted by default in output:\n%s", out)
	}
	if !strings.Contains(out, config.RedactedMask) || !strings.Contains(out, "flowsk config use staging") {
		t.Fatalf("expected redacted mask and switch command in output:\n%s", out)
	}

	store, err := config.LoadProfileStore(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if store.ActiveProfile != "work-local" {
		t.Fatalf("expected active-profile preserved as work-local, got %q", store.ActiveProfile)
	}
	prof, ok := store.Profiles["staging"]
	if !ok {
		t.Fatal("expected staging profile auto-registered in config.yaml")
	}
	if prof.Kind != config.ProfileKindDocker ||
		prof.ServerURL != "http://127.0.0.1:8090" ||
		prof.AuthToken != "generated-secret-token-xyz" ||
		prof.InstanceID != "01941234-5678-7000-8000-000000000099" ||
		prof.Docker == nil ||
		prof.Docker.Tag != "v1.2.0" ||
		prof.Docker.Port != 8090 ||
		prof.Docker.DBDriver != "postgres" ||
		prof.Docker.ComposeDir != filepath.Join(flowskHome, "docker", "staging") {
		t.Fatalf("unexpected persisted docker profile: %+v (docker=%+v)", prof, prof.Docker)
	}

	cfgInfo, err := os.Stat(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if cfgInfo.Mode().Perm() != 0o600 {
		t.Fatalf("config.yaml permissions = %o, want 0600", cfgInfo.Mode().Perm())
	}

	// 3. Duplicate install without --force must fail BEFORE invoking dockerMgr.Install.
	callsBefore := installCalls
	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "docker", "install", "staging"); err == nil || !strings.Contains(err.Error(), "--force") {
		t.Fatalf("expected duplicate profile error mentioning --force, got %v", err)
	}
	if installCalls != callsBefore {
		t.Fatalf("duplicate check must fail before invoking dockerMgr.Install")
	}

	// 4. --force --use --redact=false updates active-profile and reveals token when requested.
	outUse, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "json", "docker", "install", "staging", "--port", "8090", "--auth-token", "explicit-tok", "--force", "--use", "--redact=false")
	if err != nil {
		t.Fatalf("docker install --force --use: %v", err)
	}
	var viewUse cli.DockerInstallView
	if err := json.Unmarshal([]byte(outUse), &viewUse); err != nil {
		t.Fatal(err)
	}
	if !viewUse.Active || viewUse.AuthToken != "explicit-tok" || viewUse.SwitchCommand != "" {
		t.Fatalf("unexpected --use --redact=false view: %+v", viewUse)
	}
	storeAfterUse, err := config.LoadProfileStore(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if storeAfterUse.ActiveProfile != "staging" {
		t.Fatalf("expected active-profile=staging after --use, got %q", storeAfterUse.ActiveProfile)
	}

	// 5. Missing Docker daemon error must fail cleanly without touching config.yaml.
	mgr.installFn = func(context.Context, cli.DockerInstallInput) (cli.DockerInstallView, error) {
		return cli.DockerInstallView{}, errors.New("docker daemon is unreachable")
	}
	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "docker", "install", "broken"); err == nil || !strings.Contains(err.Error(), "docker daemon is unreachable") {
		t.Fatalf("expected docker daemon error, got %v", err)
	}
	storeAfterFail, err := config.LoadProfileStore(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := storeAfterFail.Profiles["broken"]; exists {
		t.Fatal("failed install must not register profile in config.yaml")
	}
}

func TestDockerStatusStartStopRemoveAndAllSixFormats(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	cfgFile := filepath.Join(flowskHome, "config.yaml")

	alphaDir := filepath.Join(flowskHome, "docker", "alpha")
	betaDir := filepath.Join(flowskHome, "docker", "beta")

	if err := config.SaveProfileStore(cfgFile, config.ProfileStore{
		Workspace:     "default",
		ActiveProfile: "alpha",
		Profiles: map[string]config.ProfileConfig{
			"alpha": {
				Kind:       config.ProfileKindDocker,
				InstanceID: "inst-alpha-001",
				ServerURL:  "http://127.0.0.1:8080",
				Docker: &config.DockerProfileMeta{
					Image:         "ghcr.io/mindmain/flowsk",
					Tag:           "v1.2.0",
					ContainerName: "flowsk-alpha-server",
					StackPrefix:   "flowsk-alpha",
					ComposeDir:    alphaDir,
					Port:          8080,
					DBDriver:      "sqlite",
				},
			},
			"beta": {
				Kind:       config.ProfileKindDocker,
				InstanceID: "inst-beta-002",
				ServerURL:  "http://127.0.0.1:8081",
				Docker: &config.DockerProfileMeta{
					Image:         "ghcr.io/mindmain/flowsk",
					Tag:           "v1.1.0",
					ContainerName: "flowsk-beta-server",
					StackPrefix:   "flowsk-beta",
					ComposeDir:    betaDir,
					Port:          8081,
					DBDriver:      "postgres",
				},
			},
			"office": {
				Kind:      config.ProfileKindRemote,
				ServerURL: "https://flowsk.example.com",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var startedDirs, stoppedDirs []string
	var removedCalls []struct {
		dir   string
		purge bool
	}

	mgr := &mockDockerManager{
		statusFn: func(_ context.Context, in cli.DockerStatusInput) (cli.DockerStatusItemView, error) {
			return cli.DockerStatusItemView{
				Profile:   in.Profile,
				State:     "running",
				Health:    "healthy",
				Running:   true,
				HealthzOK: true,
			}, nil
		},
		startFn: func(_ context.Context, composeDir string) error {
			startedDirs = append(startedDirs, composeDir)
			return nil
		},
		stopFn: func(_ context.Context, composeDir string) error {
			stoppedDirs = append(stoppedDirs, composeDir)
			return nil
		},
		removeFn: func(_ context.Context, composeDir string, purgeVolumes bool) error {
			removedCalls = append(removedCalls, struct {
				dir   string
				purge bool
			}{dir: composeDir, purge: purgeVolumes})
			return nil
		},
	}
	deps := &mockDockerDeps{Dependencies: cli.DefaultDependencies(), mgr: mgr}

	// Status without name checks alpha and beta (excludes remote profile "office").
	statusJSON, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "--format", "json", "docker", "status")
	if err != nil {
		t.Fatalf("docker status: %v", err)
	}
	var stList cli.DockerStatusListView
	if err := json.Unmarshal([]byte(statusJSON), &stList); err != nil {
		t.Fatal(err)
	}
	if len(stList.Items) != 2 || stList.Items[0].Profile != "alpha" || !stList.Items[0].Active || stList.Items[1].Profile != "beta" || stList.Items[1].Active {
		t.Fatalf("unexpected docker status list: %+v", stList)
	}

	// Status targeting non-docker profile must fail cleanly.
	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "docker", "status", "office"); err == nil || !strings.Contains(err.Error(), "kind") {
		t.Fatalf("expected non-docker profile rejection, got %v", err)
	}

	// Start/stop active or explicit profile.
	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "docker", "stop", "beta"); err != nil {
		t.Fatalf("docker stop beta: %v", err)
	}
	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "docker", "start", "beta"); err != nil {
		t.Fatalf("docker start beta: %v", err)
	}
	if len(stoppedDirs) != 1 || stoppedDirs[0] != betaDir || len(startedDirs) != 1 || startedDirs[0] != betaDir {
		t.Fatalf("unexpected start/stop dirs: started=%v stopped=%v", startedDirs, stoppedDirs)
	}

	// Remove active profile "alpha" with --purge-volumes -> clears active-profile in config.yaml.
	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "docker", "remove", "alpha", "--purge-volumes"); err != nil {
		t.Fatalf("docker remove alpha: %v", err)
	}
	if len(removedCalls) != 1 || removedCalls[0].dir != alphaDir || !removedCalls[0].purge {
		t.Fatalf("unexpected remove calls: %+v", removedCalls)
	}
	storeAfterRemove, err := config.LoadProfileStore(cfgFile)
	if err != nil {
		t.Fatal(err)
	}
	if _, exists := storeAfterRemove.Profiles["alpha"]; exists {
		t.Fatal("expected alpha deleted from config.yaml")
	}
	if storeAfterRemove.ActiveProfile != "" {
		t.Fatalf("expected active-profile cleared when active docker profile removed, got %q", storeAfterRemove.ActiveProfile)
	}

	// Now beta is the SOLE remaining docker profile -> `flowsk docker stop` without args auto-resolves beta!
	if _, _, err := executeCLIRoot(t, deps, "--config", cfgFile, "docker", "stop"); err != nil {
		t.Fatalf("docker stop (sole profile): %v", err)
	}
	if len(stoppedDirs) != 2 || stoppedDirs[1] != betaDir {
		t.Fatalf("expected sole profile auto-resolved to betaDir, got %v", stoppedDirs)
	}

	// Verify all 6 output formats render non-empty valid text across all Docker views.
	formats := []cli.OutputFormat{
		cli.FormatHuman,
		cli.FormatCompact,
		cli.FormatTSV,
		cli.FormatJSONL,
		cli.FormatJSON,
		cli.FormatMarkdown,
	}
	payloads := []any{
		cli.DockerImageListView{
			Image:  "ghcr.io/mindmain/flowsk",
			Status: "ok",
			Items:  []cli.DockerImageTagView{{Image: "ghcr.io/mindmain/flowsk", Tag: "v1.2.0", Available: true, IsSemver: true, UsedBy: []string{"beta"}}},
		},
		cli.DockerInstallView{
			Profile:       "beta",
			Image:         "ghcr.io/mindmain/flowsk",
			Tag:           "v1.2.0",
			ContainerName: "flowsk-beta-server",
			StackPrefix:   "flowsk-beta",
			ComposeDir:    betaDir,
			Port:          8081,
			BindHost:      "127.0.0.1",
			DBDriver:      "postgres",
			ServerURL:     "http://127.0.0.1:8081",
			HasAuth:       true,
			AuthToken:     config.RedactedMask,
			InstanceID:    "inst-beta-002",
			UIEnabled:     true,
			ConfigFile:    cfgFile,
			SwitchCommand: "flowsk config use beta",
		},
		stList,
		cli.DockerActionView{
			Action:        "removed",
			Profile:       "alpha",
			ContainerName: "flowsk-alpha-server",
			PurgedVolumes: true,
		},
	}

	for _, f := range formats {
		for i, p := range payloads {
			var buf bytes.Buffer
			if err := cli.Render(&buf, f, 0, p); err != nil {
				t.Fatalf("Render format=%s payload[%d]: %v", f, i, err)
			}
			if strings.TrimSpace(buf.String()) == "" {
				t.Fatalf("Render format=%s payload[%d] produced empty output", f, i)
			}
			if f == cli.FormatJSON || f == cli.FormatJSONL {
				for _, line := range strings.Split(strings.TrimSpace(buf.String()), "\n") {
					if f == cli.FormatJSON {
						if !json.Valid(buf.Bytes()) {
							t.Fatalf("Render JSON invalid for payload[%d]:\n%s", i, buf.String())
						}
						break
					}
					if !json.Valid([]byte(line)) {
						t.Fatalf("Render JSONL line invalid for payload[%d]: %s", i, line)
					}
				}
			}
		}
	}

	// Ensure root.ExecuteContext helper compiles cleanly.
	_ = (*cobra.Command)(nil)
}
