// File sync_test.go verifies end-to-end peer-to-peer sync across real local
// SQLite instances, `~/.flowsk/config.yaml` named profiles, and live ConnectRPC
// HTTP servers (`flowsk serve` with `FLOWSK_AUTH_TOKEN`), covering drift status,
// diff previews, full-mirror create/update/delete, mdstore `.md` document sync,
// `--workspace` filtering, pre-sync SQLite snapshot backups, self-sync rejection,
// immutable target `instance_id` preservation, and `doctor`/`config show` identity checks.
package app_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	flowsk_sync_pb "github.com/mindmain/flowsk/gen/go/flowsk/sync/v1"
	"github.com/mindmain/flowsk/gen/go/flowsk/sync/v1/flowsk_sync_pbconnect"
	"github.com/mindmain/flowsk/internal/app"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/config"
)

func execAppCLIWithStatus(t *testing.T, rt *app.Runtime, args ...string) (string, string, error) {
	t.Helper()
	cmd := cli.NewRootCommand(rt.CLIDependencies())
	var out, errBuf bytes.Buffer
	cmd.SetOut(&out)
	cmd.SetErr(&errBuf)
	cmd.SetIn(&bytes.Buffer{})
	cmd.SetArgs(args)
	err := cmd.ExecuteContext(context.Background())
	return out.String(), errBuf.String(), err
}

func startSyncHTTPServer(t *testing.T, dbPath, authToken string) string {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen ephemeral port: %v", err)
	}
	addr := ln.Addr().String()
	_ = ln.Close()

	srvRT := app.NewRuntime()
	t.Cleanup(func() { _ = srvRT.Close() })

	srvCtx, stopSrv := context.WithCancel(context.Background())
	srvErrCh := make(chan error, 1)
	go func() {
		cmd := cli.NewRootCommand(srvRT.CLIDependencies())
		cmd.SetArgs([]string{
			"--auth-token", authToken,
			"serve",
			"--listen", addr,
			"--db-driver", "sqlite",
			"--db-dsn", dbPath,
			"--volume-dir", filepath.Dir(dbPath),
			"--auto-migrate=true",
		})
		srvErrCh <- cmd.ExecuteContext(srvCtx)
	}()

	t.Cleanup(func() {
		stopSrv()
		select {
		case <-srvErrCh:
		case <-time.After(5 * time.Second):
		}
	})

	serverURL := "http://" + addr
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		resp, reqErr := http.Get(serverURL + "/healthz")
		if reqErr == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				return serverURL
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("server at %s did not become healthy in time", serverURL)
	return ""
}

func TestSyncLocalToLocalFullMirrorLifecycleAndWorkspaceFilter(t *testing.T) {
	tmpRoot := t.TempDir()
	flowskHome := filepath.Join(tmpRoot, "home", ".flowsk")
	t.Setenv("FLOWSK_HOME", flowskHome)
	t.Setenv("HOME", filepath.Join(tmpRoot, "home"))

	srcDB := filepath.Join(tmpRoot, "peer-src", "src.db")
	dstDB := filepath.Join(tmpRoot, "peer-dst", "dst.db")

	srcRT := app.NewRuntime()
	t.Cleanup(func() { _ = srcRT.Close() })
	dstRT := app.NewRuntime()
	t.Cleanup(func() { _ = dstRT.Close() })

	// 1. Seed source DB with two workspaces ("default" and "acme"), tasks, comments, questions, and .md docs.
	runCLI(t, srcRT, "--db-path", srcDB, "--actor", "alice", "project", "create", "CORE", "--name", "Core Platform")
	runCLI(t, srcRT, "--db-path", srcDB, "--project", "CORE", "--actor", "alice", "task", "create", "Source Task One", "--priority", "1")
	runCLI(t, srcRT, "--db-path", srcDB, "--project", "CORE", "--actor", "alice", "task", "create", "Source Task Two", "--priority", "2")
	runCLI(t, srcRT, "--db-path", srcDB, "--project", "CORE", "--actor", "alice", "task", "comment", "CORE-1", "-m", "Replicated comment")
	runCLI(t, srcRT, "--db-path", srcDB, "--project", "CORE", "--actor", "alice", "task", "doc", "CORE-1", "--set", "# CORE-1 Spec\n\nSynced markdown body.")
	runCLI(t, srcRT, "--db-path", srcDB, "--project", "CORE", "--actor", "alice", "question", "ask", "Verify mirror parity?", "--task", "CORE-1")

	runCLI(t, srcRT, "--db-path", srcDB, "--actor", "alice", "workspace", "create", "acme", "--name", "Acme Corp")
	runCLI(t, srcRT, "--db-path", srcDB, "--workspace", "acme", "--actor", "alice", "project", "create", "ACME", "--name", "Acme App")
	runCLI(t, srcRT, "--db-path", srcDB, "--workspace", "acme", "--project", "ACME", "--actor", "alice", "task", "create", "Acme Feature", "--priority", "1")
	runCLI(t, srcRT, "--db-path", srcDB, "--workspace", "acme", "--project", "ACME", "--actor", "alice", "task", "doc", "ACME-1", "--set", "# ACME-1 Spec\n\nAcme markdown body.")

	// 2. Seed target DB with divergent data (to test update + delete + pre-sync backup + immutable instance_id).
	runCLI(t, dstRT, "--db-path", dstDB, "--actor", "bob", "project", "create", "OLD", "--name", "Legacy Project")
	runCLI(t, dstRT, "--db-path", dstDB, "--project", "OLD", "--actor", "bob", "task", "create", "Obsolete Target Task", "--priority", "3")
	runCLI(t, dstRT, "--db-path", dstDB, "--project", "OLD", "--actor", "bob", "task", "doc", "OLD-1", "--set", "# OLD-1\n\nShould be deleted on full mirror.")

	// Record target's original permanent instance_id via `doctor`.
	docBeforeJSON := runCLI(t, dstRT, "--db-path", dstDB, "--format", "json", "doctor")
	var docBefore cli.DoctorReportView
	if err := json.Unmarshal([]byte(docBeforeJSON), &docBefore); err != nil {
		t.Fatalf("unmarshal doctor before: %v", err)
	}
	if docBefore.InstanceID == "" {
		t.Fatal("expected doctor to resolve non-empty target instance_id")
	}

	// 3. Self-sync MUST fail cleanly before exporting or mutating anything.
	if _, _, err := execAppCLIWithStatus(t, srcRT, "--db-path", srcDB, "sync", "import", "--from", srcDB, "--yes"); err == nil {
		t.Fatal("expected self-sync import to fail")
	}
	if _, _, err := execAppCLIWithStatus(t, srcRT, "--db-path", srcDB, "sync", "diff", "--from", srcDB); err == nil {
		t.Fatal("expected self-sync diff to fail")
	}

	// 4. `sync status` reports DRIFTED without mutating either DB.
	statusBeforeJSON := runCLI(t, dstRT, "--db-path", dstDB, "--format", "json", "sync", "status", "--from", srcDB)
	var statusBefore cli.SyncStatusView
	if err := json.Unmarshal([]byte(statusBeforeJSON), &statusBefore); err != nil {
		t.Fatalf("unmarshal status before: %v", err)
	}
	if statusBefore.Status != "DRIFTED" || statusBefore.Identical || statusBefore.SelfSync {
		t.Fatalf("expected DRIFTED status, got %+v", statusBefore)
	}
	if statusBefore.TargetInstanceID != docBefore.InstanceID || statusBefore.SourceInstanceID == statusBefore.TargetInstanceID {
		t.Fatalf("unexpected instance IDs: %+v", statusBefore)
	}

	// 5. `sync diff` and `--dry-run` preview exact creates/updates/deletes without mutating target.
	diffJSON := runCLI(t, dstRT, "--db-path", dstDB, "--format", "json", "sync", "diff", "--from", srcDB)
	var diffView cli.SyncDiffView
	if err := json.Unmarshal([]byte(diffJSON), &diffView); err != nil {
		t.Fatalf("unmarshal diff: %v", err)
	}
	if diffView.Identical || diffView.Diff.Created == 0 || diffView.Diff.Deleted == 0 {
		t.Fatalf("expected non-zero created and deleted in diff, got %+v", diffView.Diff)
	}

	dryJSON := runCLI(t, dstRT, "--db-path", dstDB, "--format", "json", "sync", "import", "--from", srcDB, "--dry-run")
	var dryView cli.SyncImportView
	if err := json.Unmarshal([]byte(dryJSON), &dryView); err != nil {
		t.Fatalf("unmarshal dry-run import: %v", err)
	}
	if !dryView.DryRun || dryView.Applied || dryView.PreSyncSnapshotID != "" {
		t.Fatalf("expected dry-run with no snapshot and applied=false, got %+v", dryView)
	}

	// 6. Non-TTY import without `--yes` MUST be blocked because target has deletions.
	if _, _, err := execAppCLIWithStatus(t, dstRT, "--db-path", dstDB, "sync", "import", "--from", srcDB); err == nil {
		t.Fatal("expected non-TTY sync import with deletions to refuse without --yes")
	}

	// 7. Full-mirror import with `--yes` creates pre-sync snapshot, mirrors all entities + .md docs, and preserves target instance_id.
	impJSON := runCLI(t, dstRT, "--db-path", dstDB, "--format", "json", "sync", "import", "--from", srcDB, "--yes")
	var impView cli.SyncImportView
	if err := json.Unmarshal([]byte(impJSON), &impView); err != nil {
		t.Fatalf("unmarshal sync import: %v", err)
	}
	if !impView.Applied || impView.DryRun || impView.PreSyncSnapshotID == "" {
		t.Fatalf("expected applied=true and non-empty pre_sync_snapshot_id, got %+v", impView)
	}
	if impView.TargetInstanceID != docBefore.InstanceID {
		t.Fatalf("target instance_id changed! before=%q after=%q", docBefore.InstanceID, impView.TargetInstanceID)
	}
	if impView.SourceFingerprintSHA256 != impView.TargetFingerprintAfterSHA256 {
		t.Fatalf("expected source and target_after fingerprints to match, got %q != %q",
			impView.SourceFingerprintSHA256, impView.TargetFingerprintAfterSHA256)
	}

	// Verify the pre-sync snapshot exists in dstDB's directory and passes SHA-256 + PRAGMA integrity_check.
	verifySnapOut := runCLI(t, dstRT, "--db-path", dstDB, "--format", "json", "db", "snapshot", "verify", "--volume-dir", filepath.Dir(dstDB), impView.PreSyncSnapshotID)
	var snapVerify cli.SnapshotVerifyView
	if err := json.Unmarshal([]byte(verifySnapOut), &snapVerify); err != nil {
		t.Fatalf("unmarshal pre-sync snapshot verify: %v", err)
	}
	if !snapVerify.Valid {
		t.Fatalf("expected pre-sync snapshot to verify cleanly, got %+v", snapVerify)
	}

	// Verify `sync status` now reports IDENTICAL!
	statusAfterJSON := runCLI(t, dstRT, "--db-path", dstDB, "--format", "json", "sync", "status", "--from", srcDB)
	var statusAfter cli.SyncStatusView
	if err := json.Unmarshal([]byte(statusAfterJSON), &statusAfter); err != nil {
		t.Fatalf("unmarshal status after: %v", err)
	}
	if statusAfter.Status != "IDENTICAL" || !statusAfter.Identical {
		t.Fatalf("expected IDENTICAL after full mirror, got %+v", statusAfter)
	}

	// Verify replicated task doc and question are readable on target, and OLD-1 was deleted.
	docOut := runCLI(t, dstRT, "--db-path", dstDB, "--project", "CORE", "task", "doc", "CORE-1")
	if !strings.Contains(docOut, "Synced markdown body.") {
		t.Fatalf("expected synced task doc on target, got:\n%s", docOut)
	}
	qOut := runCLI(t, dstRT, "--db-path", dstDB, "--project", "CORE", "--format", "compact", "question", "list")
	if !strings.Contains(qOut, "Verify mirror parity?") {
		t.Fatalf("expected synced question on target, got:\n%s", qOut)
	}
	if _, _, err := execAppCLIWithStatus(t, dstRT, "--db-path", dstDB, "--project", "OLD", "task", "get", "OLD-1"); err == nil {
		t.Fatal("expected OLD-1 to be deleted from target after full mirror")
	}

	// 8. Test `--workspace acme` scoped sync: mutate acme on source + mutate default on target, then sync only acme.
	runCLI(t, srcRT, "--db-path", srcDB, "--workspace", "acme", "--project", "ACME", "--actor", "alice", "task", "create", "Acme Second Task", "--priority", "2")
	runCLI(t, dstRT, "--db-path", dstDB, "--project", "CORE", "--actor", "bob", "task", "create", "Target Local Only Task", "--priority", "2")

	scopedImpJSON := runCLI(t, dstRT, "--db-path", dstDB, "--format", "json", "sync", "import", "--from", srcDB, "--workspace", "acme", "--yes")
	var scopedImp cli.SyncImportView
	if err := json.Unmarshal([]byte(scopedImpJSON), &scopedImp); err != nil {
		t.Fatalf("unmarshal scoped import: %v", err)
	}
	if scopedImp.Diff.Created != 1 || scopedImp.Diff.Deleted != 0 {
		t.Fatalf("expected 1 created in acme without deleting default tasks, got %+v", scopedImp.Diff)
	}
	// Target's `default` workspace task ("Target Local Only Task" -> CORE-3) MUST still exist untouched!
	coreTasks := runCLI(t, dstRT, "--db-path", dstDB, "--project", "CORE", "--format", "compact", "task", "list")
	if !strings.Contains(coreTasks, "Target Local Only Task") {
		t.Fatalf("expected default workspace task to remain untouched after --workspace acme sync, got:\n%s", coreTasks)
	}
	acmeTasks := runCLI(t, dstRT, "--db-path", dstDB, "--workspace", "acme", "--project", "ACME", "--format", "compact", "task", "list")
	if !strings.Contains(acmeTasks, "Acme Second Task") {
		t.Fatalf("expected Acme Second Task to arrive via --workspace acme sync, got:\n%s", acmeTasks)
	}

	// 9. Brand-new target .db file: --dry-run creates nothing on disk, real import initializes and mirrors cleanly.
	freshDB := filepath.Join(tmpRoot, "brand-new", "fresh.db")
	runCLI(t, srcRT, "--db-path", srcDB, "--format", "json", "sync", "import", "--from", srcDB, "--to", freshDB, "--dry-run")
	if _, statErr := os.Stat(freshDB); !os.IsNotExist(statErr) {
		t.Fatalf("expected --dry-run not to create %q on disk", freshDB)
	}
	freshImpJSON := runCLI(t, srcRT, "--db-path", srcDB, "--format", "json", "sync", "import", "--from", srcDB, "--to", freshDB, "--yes")
	var freshImp cli.SyncImportView
	if err := json.Unmarshal([]byte(freshImpJSON), &freshImp); err != nil {
		t.Fatalf("unmarshal fresh target import: %v", err)
	}
	if !freshImp.Applied || freshImp.PreSyncSnapshotID != "" || freshImp.TargetInstanceID == "" || freshImp.TargetInstanceID == freshImp.SourceInstanceID {
		t.Fatalf("unexpected fresh target import result: %+v", freshImp)
	}
	freshStatusJSON := runCLI(t, srcRT, "--db-path", srcDB, "--format", "json", "sync", "status", "--from", srcDB, "--to", freshDB)
	var freshStatus cli.SyncStatusView
	if err := json.Unmarshal([]byte(freshStatusJSON), &freshStatus); err != nil {
		t.Fatalf("unmarshal fresh status: %v", err)
	}
	if freshStatus.Status != "IDENTICAL" {
		t.Fatalf("expected IDENTICAL against newly created mirror DB, got %+v", freshStatus)
	}
}

func TestSyncLocalToRemoteConnectRPCAndProfilesEndToEnd(t *testing.T) {
	tmpRoot := t.TempDir()
	flowskHome := filepath.Join(tmpRoot, "home", ".flowsk")
	t.Setenv("FLOWSK_HOME", flowskHome)
	t.Setenv("HOME", filepath.Join(tmpRoot, "home"))

	const serverToken = "sync-e2e-bearer-secret"
	serverDB := filepath.Join(tmpRoot, "server-vol", "flowsk.db")
	serverURL := startSyncHTTPServer(t, serverDB, serverToken)

	// 1. Verify SyncService enforces bearer token and works WITHOUT X-Flowsk-Workspace-Id.
	unauthCli := flowsk_sync_pbconnect.NewSyncServiceClient(http.DefaultClient, serverURL)
	if _, err := unauthCli.GetInstanceInfo(context.Background(), connect.NewRequest(&flowsk_sync_pb.GetInstanceInfoRequest{})); connect.CodeOf(err) != connect.CodeUnauthenticated {
		t.Fatalf("expected CodeUnauthenticated on SyncService without bearer token, got %v (err=%v)", connect.CodeOf(err), err)
	}

	// 2. Register local and remote profiles in ~/.flowsk/config.yaml.
	localDB := filepath.Join(flowskHome, "flowsk.db")
	cfgFile := filepath.Join(flowskHome, "config.yaml")
	if err := config.SaveProfileStore(cfgFile, config.ProfileStore{
		ActiveProfile: "local-node",
		Profiles: map[string]config.ProfileConfig{
			"local-node": {
				Kind:      config.ProfileKindLocal,
				DBPath:    localDB,
				Workspace: "default",
				Actor:     "mario",
			},
			"remote-node": {
				Kind:      config.ProfileKindRemote,
				ServerURL: serverURL,
				AuthToken: serverToken,
				Workspace: "default",
				Actor:     "mario",
			},
		},
	}); err != nil {
		t.Fatal(err)
	}

	cliRT := app.NewRuntime()
	t.Cleanup(func() { _ = cliRT.Close() })

	// 3. Seed local SQLite via local-node profile.
	runCLI(t, cliRT, "project", "create", "SYNC", "--name", "Sync Project")
	runCLI(t, cliRT, "--project", "SYNC", "task", "create", "Remote Sync Task 1", "--priority", "1")
	runCLI(t, cliRT, "--project", "SYNC", "task", "doc", "SYNC-1", "--set", "# SYNC-1\n\nOver ConnectRPC!")
	runCLI(t, cliRT, "--project", "SYNC", "question", "ask", "Is remote sync atomic?", "--task", "SYNC-1")

	// 4. Verify `config show` and `doctor` resolve live instance_id on both local and remote profiles.
	localCfgJSON := runCLI(t, cliRT, "--profile", "local-node", "--format", "json", "config", "show")
	var localCfg cli.ConfigShowView
	if err := json.Unmarshal([]byte(localCfgJSON), &localCfg); err != nil {
		t.Fatalf("unmarshal local config show: %v", err)
	}
	remoteCfgJSON := runCLI(t, cliRT, "--profile", "remote-node", "--format", "json", "config", "show")
	var remoteCfg cli.ConfigShowView
	if err := json.Unmarshal([]byte(remoteCfgJSON), &remoteCfg); err != nil {
		t.Fatalf("unmarshal remote config show: %v", err)
	}
	if localCfg.InstanceID == "" || remoteCfg.InstanceID == "" || localCfg.InstanceID == remoteCfg.InstanceID {
		t.Fatalf("expected distinct non-empty instance IDs for local (%q) and remote (%q)", localCfg.InstanceID, remoteCfg.InstanceID)
	}

	docRemoteJSON := runCLI(t, cliRT, "--profile", "remote-node", "--format", "json", "doctor")
	var docRemote cli.DoctorReportView
	if err := json.Unmarshal([]byte(docRemoteJSON), &docRemote); err != nil {
		t.Fatalf("unmarshal remote doctor: %v", err)
	}
	if docRemote.InstanceID != remoteCfg.InstanceID {
		t.Fatalf("expected remote doctor instance_id %q, got %q", remoteCfg.InstanceID, docRemote.InstanceID)
	}

	// 5. Verify `sync status` local-node -> remote-node reports DRIFTED, then `sync import` makes it IDENTICAL.
	st1JSON := runCLI(t, cliRT, "--format", "json", "sync", "status", "--from", "local-node", "--to", "remote-node")
	var st1 cli.SyncStatusView
	if err := json.Unmarshal([]byte(st1JSON), &st1); err != nil {
		t.Fatalf("unmarshal status 1: %v", err)
	}
	if st1.Status != "DRIFTED" {
		t.Fatalf("expected DRIFTED before import, got %+v", st1)
	}

	imp1JSON := runCLI(t, cliRT, "--format", "json", "sync", "import", "--from", "local-node", "--to", "remote-node", "--yes")
	var imp1 cli.SyncImportView
	if err := json.Unmarshal([]byte(imp1JSON), &imp1); err != nil {
		t.Fatalf("unmarshal import 1: %v", err)
	}
	if !imp1.Applied || imp1.TargetInstanceID != remoteCfg.InstanceID || imp1.SourceInstanceID != localCfg.InstanceID {
		t.Fatalf("unexpected local->remote import result: %+v", imp1)
	}

	st2JSON := runCLI(t, cliRT, "--format", "json", "sync", "status", "--from", "local-node", "--to", "remote-node")
	var st2 cli.SyncStatusView
	if err := json.Unmarshal([]byte(st2JSON), &st2); err != nil {
		t.Fatalf("unmarshal status 2: %v", err)
	}
	if st2.Status != "IDENTICAL" {
		t.Fatalf("expected IDENTICAL after local->remote import, got %+v", st2)
	}

	// Verify task doc and question exist on remote server via normal CLI commands.
	remoteDocOut := runCLI(t, cliRT, "--profile", "remote-node", "--project", "SYNC", "task", "doc", "SYNC-1")
	if !strings.Contains(remoteDocOut, "Over ConnectRPC!") {
		t.Fatalf("expected synced task doc on remote server, got:\n%s", remoteDocOut)
	}

	// 6. Mutate on remote server, then sync remote-node -> local-node (default --to) and verify pre-sync snapshot + parity.
	runCLI(t, cliRT, "--profile", "remote-node", "--project", "SYNC", "task", "update", "SYNC-1", "--title", "Updated on Remote Server")
	runCLI(t, cliRT, "--profile", "remote-node", "--project", "SYNC", "task", "create", "Created on Remote Server", "--priority", "2")

	imp2JSON := runCLI(t, cliRT, "--format", "json", "sync", "import", "--from", "remote-node", "--yes")
	var imp2 cli.SyncImportView
	if err := json.Unmarshal([]byte(imp2JSON), &imp2); err != nil {
		t.Fatalf("unmarshal import 2: %v", err)
	}
	if !imp2.Applied || imp2.PreSyncSnapshotID == "" || imp2.TargetInstanceID != localCfg.InstanceID {
		t.Fatalf("unexpected remote->local import result: %+v", imp2)
	}

	localTasks := runCLI(t, cliRT, "--project", "SYNC", "--format", "compact", "task", "list")
	if !strings.Contains(localTasks, "Updated on Remote Server") || !strings.Contains(localTasks, "Created on Remote Server") {
		t.Fatalf("expected remote edits mirrored onto local SQLite, got:\n%s", localTasks)
	}

	// 7. Self-sync against raw serverDB path from remote-node URL pointing to the SAME serverDB MUST be rejected!
	if _, _, err := execAppCLIWithStatus(t, cliRT, "sync", "import", "--from", serverDB, "--to", serverURL, "--to-token", serverToken, "--yes"); err == nil {
		t.Fatal("expected self-sync between serverDB file and live server serving the same DB to be rejected")
	}
}
