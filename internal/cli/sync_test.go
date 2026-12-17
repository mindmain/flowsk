// File sync_test.go verifies `flowsk sync status|diff|import` flag validation,
// DefaultDependencies sentinel handling, destructive delete confirmation guards
// (interactive TTY [y/N] and non-TTY refusal without --yes), --dry-run bypass,
// 6-format rendering, and live instance_id diagnostics in `doctor` and `config show`.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mindmain/flowsk/internal/config"
)

type mockSyncClient struct {
	infoFn   func(ctx context.Context, target SyncEndpointRef, workspaceSlug string) (SyncInstanceInfoView, error)
	statusFn func(ctx context.Context, in SyncStatusInput) (SyncStatusView, error)
	diffFn   func(ctx context.Context, in SyncDiffInput) (SyncDiffView, error)
	importFn func(ctx context.Context, in SyncImportInput) (SyncImportView, error)
}

func (m *mockSyncClient) GetInstanceInfo(ctx context.Context, target SyncEndpointRef, workspaceSlug string) (SyncInstanceInfoView, error) {
	if m.infoFn != nil {
		return m.infoFn(ctx, target, workspaceSlug)
	}
	return SyncInstanceInfoView{}, nil
}

func (m *mockSyncClient) Status(ctx context.Context, in SyncStatusInput) (SyncStatusView, error) {
	if m.statusFn != nil {
		return m.statusFn(ctx, in)
	}
	return SyncStatusView{}, nil
}

func (m *mockSyncClient) Diff(ctx context.Context, in SyncDiffInput) (SyncDiffView, error) {
	if m.diffFn != nil {
		return m.diffFn(ctx, in)
	}
	return SyncDiffView{}, nil
}

func (m *mockSyncClient) Import(ctx context.Context, in SyncImportInput) (SyncImportView, error) {
	if m.importFn != nil {
		return m.importFn(ctx, in)
	}
	return SyncImportView{}, nil
}

type mockSyncDeps struct {
	Dependencies
	syncClient SyncClient
}

func (d *mockSyncDeps) SyncClient() SyncClient {
	return d.syncClient
}

func execSyncCLI(t *testing.T, deps Dependencies, stdin string, args ...string) (string, string, error) {
	t.Helper()
	root := NewRootCommand(deps)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	if stdin != "" {
		root.SetIn(strings.NewReader(stdin))
	} else {
		root.SetIn(&bytes.Buffer{})
	}
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

func TestSyncCommandTreeValidationAndSentinel(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	root := NewRootCommand(DefaultDependencies())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"sync", "status"}, want: "status"},
		{args: []string{"sync", "diff"}, want: "diff"},
		{args: []string{"sync", "import"}, want: "import"},
	} {
		found, rem, err := root.Find(tc.args)
		if err != nil {
			t.Fatalf("root.Find(%v): %v", tc.args, err)
		}
		if len(rem) != 0 || found == nil || found.Name() != tc.want || found.Parent() == nil || found.Parent().Name() != "sync" {
			t.Fatalf("root.Find(%v) = (%v, rem=%v), want %s under sync", tc.args, found, rem, tc.want)
		}
	}

	// DefaultDependencies() returns ErrNotImplemented when flags are valid.
	for _, args := range [][]string{
		{"sync", "status", "--from", "docker"},
		{"sync", "diff", "--from", "docker"},
		{"sync", "import", "--from", "docker", "--yes"},
	} {
		_, _, err := execSyncCLI(t, DefaultDependencies(), "", args...)
		if !errors.Is(err, ErrNotImplemented) {
			t.Fatalf("args %v: got err=%v, want ErrNotImplemented", args, err)
		}
	}

	// Invalid flags fail BEFORE hitting ErrNotImplemented.
	for _, args := range [][]string{
		{"sync", "status"},
		{"sync", "diff"},
		{"sync", "import"},
		{"sync", "status", "--from", "   "},
		{"sync", "status", "--from", "docker", "--workspace", "bad/slug"},
		{"sync", "diff", "--from", "docker", "--workspace", "../escape"},
		{"sync", "import", "--from", "docker", "--from-token", "tok\nbad"},
		{"sync", "import", "--from", "docker", "--to-token", "tok\rbad"},
	} {
		_, _, err := execSyncCLI(t, DefaultDependencies(), "", args...)
		if err == nil || errors.Is(err, ErrNotImplemented) {
			t.Fatalf("args %v: expected flag validation error before ErrNotImplemented, got %v", args, err)
		}
	}

	// Pre-canceled context aborts immediately.
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	r := NewRootCommand(DefaultDependencies())
	r.SetArgs([]string{"sync", "status", "--from", "docker"})
	if err := r.ExecuteContext(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

func TestSyncImportDestructiveDeleteGuards(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	importCalled := 0
	var lastImportIn SyncImportInput
	client := &mockSyncClient{
		diffFn: func(_ context.Context, _ SyncDiffInput) (SyncDiffView, error) {
			return SyncDiffView{
				SourceEndpoint: "docker (http://127.0.0.1:8080)",
				TargetEndpoint: "/tmp/local.db",
				Diff: SyncDiffSummaryView{
					Created: 2,
					Updated: 1,
					Deleted: 3,
				},
			}, nil
		},
		importFn: func(_ context.Context, in SyncImportInput) (SyncImportView, error) {
			importCalled++
			lastImportIn = in
			return SyncImportView{
				SourceEndpoint:                "docker (http://127.0.0.1:8080)",
				SourceKind:                    "docker",
				SourceInstanceID:              "019c0000-0000-7000-8000-000000000001",
				TargetEndpoint:                "/tmp/local.db",
				TargetKind:                    "local",
				TargetInstanceID:              "019c0000-0000-7000-8000-000000000002",
				SourceFingerprintSHA256:       strings.Repeat("a", 64),
				TargetFingerprintBeforeSHA256: strings.Repeat("b", 64),
				TargetFingerprintAfterSHA256:  strings.Repeat("a", 64),
				PreSyncSnapshotID:             "20261217T100000Z-pre-sync-abcd",
				Diff: SyncDiffSummaryView{
					Created: 2,
					Updated: 1,
					Deleted: 3,
				},
				DryRun:     in.DryRun,
				Applied:    !in.DryRun,
				ImportedAt: time.Date(2026, 12, 17, 10, 30, 0, 0, time.UTC),
			}, nil
		},
	}
	deps := &mockSyncDeps{Dependencies: DefaultDependencies(), syncClient: client}

	// 1. Non-TTY with deletions and no --yes MUST fail without calling Import.
	_, _, err := execSyncCLI(t, deps, "", "sync", "import", "--from", "docker")
	if err == nil || !strings.Contains(err.Error(), "sync import would delete 3 item(s)") || !strings.Contains(err.Error(), "--yes") {
		t.Fatalf("expected non-TTY delete guard error, got %v", err)
	}
	if importCalled != 0 {
		t.Fatalf("expected Import not to be called when non-TTY delete guard aborts, called=%d", importCalled)
	}

	// 2. --dry-run bypasses delete guard even in non-TTY.
	outDry, _, err := execSyncCLI(t, deps, "", "--format", "json", "sync", "import", "--from", "docker", "--dry-run")
	if err != nil {
		t.Fatalf("sync import --dry-run failed: %v", err)
	}
	if importCalled != 1 || !lastImportIn.DryRun {
		t.Fatalf("expected Import called once with DryRun=true, called=%d in=%+v", importCalled, lastImportIn)
	}
	if !strings.Contains(outDry, `"dry_run": true`) {
		t.Fatalf("expected dry_run=true JSON, got:\n%s", outDry)
	}

	// 3. Interactive TTY with "n\n" aborts cleanly without calling Import.
	origTTY := syncInputIsTTY
	syncInputIsTTY = func(_ io.Reader) bool { return true }
	t.Cleanup(func() { syncInputIsTTY = origTTY })

	_, stderrNo, err := execSyncCLI(t, deps, "n\n", "sync", "import", "--from", "docker")
	if err == nil || !strings.Contains(err.Error(), "canceled") {
		t.Fatalf("expected interactive cancellation on 'n', got %v", err)
	}
	if !strings.Contains(stderrNo, "+2 created / ~1 updated / -3 deleted") || !strings.Contains(stderrNo, "[y/N]") {
		t.Fatalf("expected interactive confirmation summary on stderr, got:\n%s", stderrNo)
	}
	if importCalled != 1 {
		t.Fatalf("expected Import not to be called on 'n', called=%d", importCalled)
	}

	// 4. Interactive TTY with "y\n" confirms and runs Import.
	outYesTTY, stderrYes, err := execSyncCLI(t, deps, "y\n", "--format", "human", "sync", "import", "--from", "docker")
	if err != nil {
		t.Fatalf("expected interactive 'y' confirmation to succeed, got %v", err)
	}
	if !strings.Contains(stderrYes, "[y/N]") || !strings.Contains(outYesTTY, "Pre-Sync Snapshot: 20261217T100000Z-pre-sync-abcd") {
		t.Fatalf("unexpected interactive import output:\nstderr=%s\nstdout=%s", stderrYes, outYesTTY)
	}
	if importCalled != 2 || lastImportIn.DryRun {
		t.Fatalf("expected Import called with DryRun=false, called=%d", importCalled)
	}

	// 5. Non-TTY with --yes succeeds without prompting.
	syncInputIsTTY = func(_ io.Reader) bool { return false }
	outFlagYes, _, err := execSyncCLI(t, deps, "", "--format", "compact", "sync", "import", "--from", "docker", "--yes", "--workspace", "acme")
	if err != nil {
		t.Fatalf("sync import --yes failed: %v", err)
	}
	if importCalled != 3 || lastImportIn.WorkspaceSlug != "acme" {
		t.Fatalf("expected Import called with workspace=acme, called=%d in=%+v", importCalled, lastImportIn)
	}
	if !strings.Contains(outFlagYes, "applied=true") || !strings.Contains(outFlagYes, "deleted=3") {
		t.Fatalf("unexpected compact import output:\n%s", outFlagYes)
	}

	// 6. Non-TTY without --yes succeeds when Diff has 0 deletions!
	client.diffFn = func(_ context.Context, _ SyncDiffInput) (SyncDiffView, error) {
		return SyncDiffView{
			Diff: SyncDiffSummaryView{Created: 1, Updated: 0, Deleted: 0},
		}, nil
	}
	if _, _, err := execSyncCLI(t, deps, "", "sync", "import", "--from", "docker"); err != nil {
		t.Fatalf("expected import without --yes to succeed when Deleted==0, got %v", err)
	}
	if importCalled != 4 {
		t.Fatalf("expected Import called 4 times, got %d", importCalled)
	}
}

func TestSyncAllSixFormatsRendering(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	srcFP := strings.Repeat("1", 64)
	dstFP := strings.Repeat("2", 64)

	client := &mockSyncClient{
		statusFn: func(_ context.Context, _ SyncStatusInput) (SyncStatusView, error) {
			return SyncStatusView{
				Status:                  "DRIFTED",
				Identical:               false,
				WorkspaceSlug:           "core",
				SourceEndpoint:          "docker (http://127.0.0.1:8080)",
				SourceKind:              "docker",
				SourceInstanceID:        "019c0000-0000-7000-8000-000000000011",
				SourceFingerprintSHA256: srcFP,
				SourceCounts:            SyncEntityCountsView{Workspaces: 1, Projects: 1, Tasks: 5, TaskDocs: 2},
				TargetEndpoint:          "/tmp/local.db",
				TargetKind:              "local",
				TargetInstanceID:        "019c0000-0000-7000-8000-000000000022",
				TargetFingerprintSHA256: dstFP,
				TargetCounts:            SyncEntityCountsView{Workspaces: 1, Projects: 1, Tasks: 3, TaskDocs: 1},
				CheckedAt:               time.Date(2026, 12, 17, 10, 40, 0, 0, time.UTC),
			}, nil
		},
		diffFn: func(_ context.Context, _ SyncDiffInput) (SyncDiffView, error) {
			return SyncDiffView{
				Identical:                     false,
				WorkspaceSlug:                 "core",
				SourceEndpoint:                "docker (http://127.0.0.1:8080)",
				SourceKind:                    "docker",
				SourceInstanceID:              "019c0000-0000-7000-8000-000000000011",
				SourceFingerprintSHA256:       srcFP,
				TargetEndpoint:                "/tmp/local.db",
				TargetKind:                    "local",
				TargetInstanceID:              "019c0000-0000-7000-8000-000000000022",
				TargetFingerprintBeforeSHA256: dstFP,
				TargetFingerprintAfterSHA256:  srcFP,
				Diff: SyncDiffSummaryView{
					Created:    2,
					Updated:    1,
					Deleted:    1,
					Tasks:      SyncEntityDiffCountsView{Created: 1, Updated: 1, Deleted: 0},
					TaskDocs:   SyncEntityDiffCountsView{Created: 1, Updated: 0, Deleted: 1},
					SampleKeys: []string{"+ task:CORE-5", "~ task:CORE-2", "- task_doc:old"},
				},
				CheckedAt: time.Date(2026, 12, 17, 10, 41, 0, 0, time.UTC),
			}, nil
		},
		importFn: func(_ context.Context, _ SyncImportInput) (SyncImportView, error) {
			return SyncImportView{
				WorkspaceSlug:                 "core",
				SourceEndpoint:                "docker (http://127.0.0.1:8080)",
				SourceKind:                    "docker",
				SourceInstanceID:              "019c0000-0000-7000-8000-000000000011",
				SourceFingerprintSHA256:       srcFP,
				TargetEndpoint:                "/tmp/local.db",
				TargetKind:                    "local",
				TargetInstanceID:              "019c0000-0000-7000-8000-000000000022",
				TargetFingerprintBeforeSHA256: dstFP,
				TargetFingerprintAfterSHA256:  srcFP,
				PreSyncSnapshotID:             "20261217T104200Z-pre-sync-9999",
				Diff: SyncDiffSummaryView{
					Created:    2,
					Updated:    1,
					Deleted:    1,
					Tasks:      SyncEntityDiffCountsView{Created: 1, Updated: 1, Deleted: 0},
					TaskDocs:   SyncEntityDiffCountsView{Created: 1, Updated: 0, Deleted: 1},
					SampleKeys: []string{"+ task:CORE-5", "~ task:CORE-2"},
				},
				DryRun:     false,
				Applied:    true,
				ImportedAt: time.Date(2026, 12, 17, 10, 42, 0, 0, time.UTC),
			}, nil
		},
	}
	deps := &mockSyncDeps{Dependencies: DefaultDependencies(), syncClient: client}

	for _, format := range []string{"human", "compact", "tsv", "jsonl", "json", "md"} {
		stOut, _, err := execSyncCLI(t, deps, "", "--format", format, "sync", "status", "--from", "docker")
		if err != nil {
			t.Fatalf("sync status format=%s error: %v", format, err)
		}
		if !strings.Contains(stOut, "DRIFTED") || !strings.Contains(stOut, "019c0000-0000-7000-8000-000000000011") {
			t.Fatalf("sync status format=%s missing expected data:\n%s", format, stOut)
		}

		diffOut, _, err := execSyncCLI(t, deps, "", "--format", format, "sync", "diff", "--from", "docker")
		if err != nil {
			t.Fatalf("sync diff format=%s error: %v", format, err)
		}
		if !strings.Contains(diffOut, "019c0000-0000-7000-8000-000000000011") {
			t.Fatalf("sync diff format=%s missing source instance id:\n%s", format, diffOut)
		}

		impOut, _, err := execSyncCLI(t, deps, "", "--format", format, "sync", "import", "--from", "docker", "--yes")
		if err != nil {
			t.Fatalf("sync import format=%s error: %v", format, err)
		}
		if !strings.Contains(impOut, "20261217T104200Z-pre-sync-9999") {
			t.Fatalf("sync import format=%s missing pre-sync snapshot id:\n%s", format, impOut)
		}
	}
}

type doctorAndConfigSyncEnv struct {
	Dependencies
	syncClient SyncClient
	dbAdmin    DatabaseAdmin
	wsClient   WorkspaceClient
	taskClient TaskClient
	localPaths LocalPathRegistry
}

func (e *doctorAndConfigSyncEnv) SyncClient() SyncClient           { return e.syncClient }
func (e *doctorAndConfigSyncEnv) DatabaseAdmin() DatabaseAdmin     { return e.dbAdmin }
func (e *doctorAndConfigSyncEnv) WorkspaceClient() WorkspaceClient { return e.wsClient }
func (e *doctorAndConfigSyncEnv) TaskClient() TaskClient           { return e.taskClient }
func (e *doctorAndConfigSyncEnv) LocalPathRegistry() LocalPathRegistry {
	return e.localPaths
}

type stubDoctorDBAdmin struct{}

func (stubDoctorDBAdmin) MigrateUp(context.Context, MigrateUpInput) (MigrationResult, error) {
	return MigrationResult{}, nil
}
func (stubDoctorDBAdmin) MigrateDown(context.Context, MigrateDownInput) (MigrationResult, error) {
	return MigrationResult{}, nil
}
func (stubDoctorDBAdmin) MigrateStatus(context.Context, string, string) ([]MigrationStatusEntry, error) {
	return []MigrationStatusEntry{{Version: 1, Name: "init", Applied: true}}, nil
}
func (stubDoctorDBAdmin) PingDB(context.Context, string, string) error { return nil }

type stubDoctorWSClient struct{}

func (stubDoctorWSClient) CreateWorkspace(context.Context, CreateWorkspaceInput) (WorkspaceView, error) {
	return WorkspaceView{}, nil
}
func (stubDoctorWSClient) ListWorkspaces(context.Context, ListWorkspacesInput) (WorkspaceListResult, error) {
	return WorkspaceListResult{}, nil
}
func (stubDoctorWSClient) GetWorkspace(context.Context, string) (WorkspaceView, error) {
	return WorkspaceView{}, nil
}
func (stubDoctorWSClient) RegisterActor(context.Context, RegisterActorInput) (ActorView, error) {
	return ActorView{}, nil
}
func (stubDoctorWSClient) ListActors(context.Context, ListActorsInput) (ActorListResult, error) {
	return ActorListResult{}, nil
}

func TestDoctorAndConfigShowInstanceIDDiagnostics(t *testing.T) {
	flowskHome := filepath.Join(t.TempDir(), ".flowsk")
	userHome := t.TempDir()
	t.Setenv("FLOWSK_HOME", flowskHome)
	t.Setenv("HOME", userHome)

	cfgFile := filepath.Join(flowskHome, "config.yaml")
	const cachedUUID = "019c8e12-4a20-7000-8000-00000000aaaa"
	const liveUUID = "019c8e12-4a20-7000-8000-00000000bbbb"

	if err := config.SaveProfileStore(cfgFile, config.ProfileStore{
		ActiveProfile: "docker-node",
		Profiles: map[string]config.ProfileConfig{
			"docker-node": {
				Kind:       config.ProfileKindDocker,
				ServerURL:  "http://127.0.0.1:18080",
				InstanceID: cachedUUID,
				Workspace:  "default",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	var liveRespID string
	var liveErr error
	env := &doctorAndConfigSyncEnv{
		Dependencies: DefaultDependencies(),
		dbAdmin:      stubDoctorDBAdmin{},
		wsClient:     stubDoctorWSClient{},
		syncClient: &mockSyncClient{
			infoFn: func(_ context.Context, _ SyncEndpointRef, _ string) (SyncInstanceInfoView, error) {
				if liveErr != nil {
					return SyncInstanceInfoView{}, liveErr
				}
				return SyncInstanceInfoView{
					InstanceID: liveRespID,
				}, nil
			},
		},
	}

	// 1. config show prefers live instance_id when reachable, and falls back to cached when offline.
	liveRespID = liveUUID
	outLiveCfg, _, err := execSyncCLI(t, env, "", "--config", cfgFile, "--format", "json", "config", "show")
	if err != nil {
		t.Fatalf("config show (live) failed: %v", err)
	}
	var cfgLive ConfigShowView
	if err := json.Unmarshal([]byte(outLiveCfg), &cfgLive); err != nil {
		t.Fatalf("unmarshal config show: %v", err)
	}
	if cfgLive.InstanceID != liveUUID {
		t.Fatalf("expected live instance_id %q, got %q", liveUUID, cfgLive.InstanceID)
	}

	liveErr = errors.New("connection refused")
	outCachedCfg, _, err := execSyncCLI(t, env, "", "--config", cfgFile, "--format", "json", "config", "show")
	if err != nil {
		t.Fatalf("config show (offline fallback) failed: %v", err)
	}
	var cfgCached ConfigShowView
	if err := json.Unmarshal([]byte(outCachedCfg), &cfgCached); err != nil {
		t.Fatalf("unmarshal config show fallback: %v", err)
	}
	if cfgCached.InstanceID != cachedUUID {
		t.Fatalf("expected cached fallback instance_id %q, got %q", cachedUUID, cfgCached.InstanceID)
	}

	// 2. doctor warns on mismatch between cached and live instance_id.
	liveErr = nil
	liveRespID = liveUUID
	outDocMismatch, _, err := execSyncCLI(t, env, "", "--config", cfgFile, "--format", "json", "doctor", "--home", userHome)
	if err != nil {
		t.Fatalf("doctor (mismatch) failed: %v", err)
	}
	var repMismatch DoctorReportView
	if err := json.Unmarshal([]byte(outDocMismatch), &repMismatch); err != nil {
		t.Fatalf("unmarshal doctor report: %v", err)
	}
	if repMismatch.InstanceID != liveUUID {
		t.Fatalf("expected DoctorReportView.InstanceID=%q, got %q", liveUUID, repMismatch.InstanceID)
	}
	foundIdentityWarn := false
	for _, c := range repMismatch.Checks {
		if c.Name == "identity" && c.Status == "warn" && strings.Contains(c.Summary, liveUUID) && strings.Contains(c.Summary, cachedUUID) {
			foundIdentityWarn = true
		}
	}
	if !foundIdentityWarn {
		t.Fatalf("expected warning 'identity' check on mismatch, got %+v", repMismatch.Checks)
	}

	// 3. doctor reports identity=ok when live matches cached.
	liveRespID = cachedUUID
	outDocMatch, _, err := execSyncCLI(t, env, "", "--config", cfgFile, "--format", "human", "doctor", "--home", userHome)
	if err != nil {
		t.Fatalf("doctor (match) failed: %v", err)
	}
	if !strings.Contains(outDocMatch, "identity") || !strings.Contains(outDocMatch, cachedUUID) {
		t.Fatalf("expected human doctor output to include identity check and %q, got:\n%s", cachedUUID, outDocMatch)
	}
}
