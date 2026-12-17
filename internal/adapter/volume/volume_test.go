// Package volume_test verifies directory layout provisioning, POSIX flock advisory
// locking, and online SQLite VACUUM INTO snapshot management for SharedVolumeAdapter.
package volume_test

import (
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mindmain/flowsk/internal/adapter/volume"
	"github.com/mindmain/flowsk/internal/domain/errs"
	_ "modernc.org/sqlite"
)

// TestNewSharedVolumeAdapterValidation verifies input validation on volume root paths.
func TestNewSharedVolumeAdapterValidation(t *testing.T) {
	t.Parallel()

	if _, err := volume.NewSharedVolumeAdapter(""); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("NewSharedVolumeAdapter(\"\") error = %v, want errs.ErrValidation", err)
	}
}

// TestEnsureLayoutCreatesDirectoriesWithSecurePermissions verifies that EnsureLayout
// creates RootDir, db/, locks/, snapshots/, and tmp/ with restrictive POSIX permissions.
func TestEnsureLayoutCreatesDirectoriesWithSecurePermissions(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "nested", "flowsk-volume")

	adapter, err := volume.NewSharedVolumeAdapter(rootDir)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapter(%q): %v", rootDir, err)
	}

	layout, err := adapter.EnsureLayout(ctx)
	if err != nil {
		t.Fatalf("EnsureLayout: %v", err)
	}

	dirs := []string{
		layout.RootDir,
		layout.DatabaseDir,
		layout.LocksDir,
		layout.SnapshotsDir,
		layout.TempDir,
	}
	for _, dir := range dirs {
		info, statErr := os.Stat(dir)
		if statErr != nil {
			t.Fatalf("expected directory %q to exist: %v", dir, statErr)
		}
		if !info.IsDir() {
			t.Fatalf("expected %q to be a directory", dir)
		}
		// Ensure group-write and world-rwx bits are never set (0750 or 0700).
		if perm := info.Mode().Perm(); perm&0o027 != 0 {
			t.Fatalf("directory %q has overly permissive mode %04o", dir, perm)
		}
	}
}

// TestAdvisoryLocksContentionAndCancellation verifies POSIX flock mutual exclusion,
// non-blocking errs.ErrConflict detection, release handoff, and context cancellation.
func TestAdvisoryLocksContentionAndCancellation(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "flowsk-locks")

	adapterA, err := volume.NewSharedVolumeAdapter(rootDir)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapter A: %v", err)
	}
	adapterB, err := volume.NewSharedVolumeAdapter(rootDir)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapter B: %v", err)
	}

	if _, err := adapterA.EnsureLayout(ctx); err != nil {
		t.Fatalf("EnsureLayout: %v", err)
	}

	releaseA, err := adapterA.Locker().AcquireExclusive(ctx, "schema-migration")
	if err != nil {
		t.Fatalf("AcquireExclusive A: %v", err)
	}
	released := false
	defer func() {
		if !released {
			_ = releaseA()
		}
	}()

	// Non-blocking TryAcquireExclusive on a second descriptor must fail with ErrConflict.
	if _, err := adapterB.Locker().TryAcquireExclusive(ctx, "schema-migration"); !errors.Is(err, errs.ErrConflict) {
		t.Fatalf("TryAcquireExclusive while held = %v, want errs.ErrConflict", err)
	}

	// Blocking AcquireExclusive with a short timeout must respect context deadline.
	shortCtx, cancel := context.WithTimeout(ctx, 60*time.Millisecond)
	defer cancel()
	if _, err := adapterB.Locker().AcquireExclusive(shortCtx, "schema-migration"); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("AcquireExclusive with expiring context = %v, want context.DeadlineExceeded", err)
	}

	// Releasing lock A allows adapter B to acquire and release cleanly.
	released = true
	if err := releaseA(); err != nil {
		t.Fatalf("releaseA: %v", err)
	}

	releaseB, err := adapterB.Locker().TryAcquireExclusive(ctx, "schema-migration")
	if err != nil {
		t.Fatalf("TryAcquireExclusive after release: %v", err)
	}
	if err := releaseB(); err != nil {
		t.Fatalf("releaseB: %v", err)
	}
}

// TestSnapshotsCreateListAndPrune verifies consistent online SQLite VACUUM INTO
// backups, SHA-256 digest calculation, newest-first ordering, and retention pruning.
func TestSnapshotsCreateListAndPrune(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "flowsk-snapshots")

	adapter, err := volume.NewSharedVolumeAdapter(rootDir)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapter: %v", err)
	}
	layout, err := adapter.EnsureLayout(ctx)
	if err != nil {
		t.Fatalf("EnsureLayout: %v", err)
	}

	// Seed a live WAL-mode SQLite database inside Layout.DatabaseDir/flowsk.db.
	dbPath := filepath.Join(layout.DatabaseDir, "flowsk.db")
	rawDB, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open seed db: %v", err)
	}
	defer func() { _ = rawDB.Close() }()

	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE sample_items (id INTEGER PRIMARY KEY, name TEXT NOT NULL);`); err != nil {
		t.Fatalf("create sample_items: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO sample_items (name) VALUES ('alpha'), ('beta');`); err != nil {
		t.Fatalf("insert sample_items: %v", err)
	}

	var created []volume.SnapshotMetadata
	for i, label := range []string{"pre-migrate", "hourly", "release"} {
		if i > 0 {
			time.Sleep(5 * time.Millisecond)
		}
		meta, snapErr := adapter.Snapshots().CreateSnapshot(ctx, label)
		if snapErr != nil {
			t.Fatalf("CreateSnapshot(%q): %v", label, snapErr)
		}
		if meta.ID == "" || meta.FilePath == "" || meta.SizeBytes <= 0 || meta.ChecksumSHA256 == "" || meta.CreatedAt.IsZero() {
			t.Fatalf("incomplete SnapshotMetadata: %+v", meta)
		}

		// Verify the SHA-256 checksum matches the finalized file on disk.
		rawBytes, readErr := os.ReadFile(meta.FilePath)
		if readErr != nil {
			t.Fatalf("ReadFile(%q): %v", meta.FilePath, readErr)
		}
		sum := sha256.Sum256(rawBytes)
		if gotHex := hex.EncodeToString(sum[:]); gotHex != meta.ChecksumSHA256 {
			t.Fatalf("checksum mismatch: got %s, meta has %s", gotHex, meta.ChecksumSHA256)
		}
		created = append(created, meta)
	}

	// Verify the latest snapshot is a valid standalone SQLite database containing our rows.
	snapDB, err := sql.Open("sqlite", created[len(created)-1].FilePath)
	if err != nil {
		t.Fatalf("open snapshot sqlite db: %v", err)
	}
	defer func() { _ = snapDB.Close() }()

	var rowCount int
	if err := snapDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM sample_items`).Scan(&rowCount); err != nil {
		t.Fatalf("query snapshot sample_items: %v", err)
	}
	if rowCount != 2 {
		t.Fatalf("snapshot rowCount = %d, want 2", rowCount)
	}

	// ListSnapshots must return all 3 finalized snapshots ordered newest-first.
	listed, err := adapter.Snapshots().ListSnapshots(ctx)
	if err != nil {
		t.Fatalf("ListSnapshots: %v", err)
	}
	if len(listed) != 3 {
		t.Fatalf("len(ListSnapshots) = %d, want 3", len(listed))
	}
	if listed[0].ID != created[2].ID || listed[2].ID != created[0].ID {
		t.Fatalf("ListSnapshots order = [%s, %s, %s], want newest-first [%s, ..., %s]",
			listed[0].ID, listed[1].ID, listed[2].ID, created[2].ID, created[0].ID)
	}

	// PruneSnapshots(keepLatest=1) must remove the 2 older snapshots and preserve the newest.
	removed, err := adapter.Snapshots().PruneSnapshots(ctx, 1)
	if err != nil {
		t.Fatalf("PruneSnapshots(1): %v", err)
	}
	if removed != 2 {
		t.Fatalf("PruneSnapshots(1) removed = %d, want 2", removed)
	}

	remaining, err := adapter.Snapshots().ListSnapshots(ctx)
	if err != nil {
		t.Fatalf("ListSnapshots after prune: %v", err)
	}
	if len(remaining) != 1 || remaining[0].ID != created[2].ID {
		t.Fatalf("remaining snapshots = %+v, want only %s", remaining, created[2].ID)
	}

	// Verify NewSharedVolumeAdapterWithDB supports an explicit external SQLite file path.
	customAdapter, err := volume.NewSharedVolumeAdapterWithDB(filepath.Join(t.TempDir(), "custom-vol"), dbPath)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapterWithDB: %v", err)
	}
	if _, err := customAdapter.EnsureLayout(ctx); err != nil {
		t.Fatalf("customAdapter.EnsureLayout: %v", err)
	}
	if customMeta, err := customAdapter.Snapshots().CreateSnapshot(ctx, "custom-db"); err != nil || customMeta.SizeBytes <= 0 {
		t.Fatalf("customAdapter.CreateSnapshot = %+v, err=%v", customMeta, err)
	}

	// Verify ListSnapshots computes fallback SHA-256 read-only (0400 file without .meta.json)
	// and CreateSnapshot serializes via the volume "snapshots" advisory lock.
	onlySnap := remaining[0]
	metaSidecar := filepath.Join(layout.SnapshotsDir, onlySnap.ID+".meta.json")
	if err := os.Remove(metaSidecar); err != nil {
		t.Fatalf("remove sidecar: %v", err)
	}
	if err := os.Chmod(onlySnap.FilePath, 0o400); err != nil {
		t.Fatalf("chmod 0400 snapshot: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(onlySnap.FilePath, 0o600) })

	roListed, err := adapter.Snapshots().ListSnapshots(ctx)
	if err != nil {
		t.Fatalf("ListSnapshots read-only fallback: %v", err)
	}
	if len(roListed) != 1 || roListed[0].ChecksumSHA256 != onlySnap.ChecksumSHA256 {
		t.Fatalf("expected read-only fallback SHA-256 %s, got %+v", onlySnap.ChecksumSHA256, roListed)
	}

	// Holding the "snapshots" advisory lock on another adapter must block CreateSnapshot until released.
	otherAdapter, err := volume.NewSharedVolumeAdapter(rootDir)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapter other: %v", err)
	}
	heldRel, err := otherAdapter.Locker().AcquireExclusive(ctx, "snapshots")
	if err != nil {
		t.Fatalf("AcquireExclusive(snapshots): %v", err)
	}
	shortSnapCtx, cancelSnap := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancelSnap()
	if _, err := adapter.Snapshots().CreateSnapshot(shortSnapCtx, "contended"); !errors.Is(err, context.DeadlineExceeded) {
		_ = heldRel()
		t.Fatalf("expected CreateSnapshot to block on advisory lock until DeadlineExceeded, got %v", err)
	}
	if err := heldRel(); err != nil {
		t.Fatalf("release held snapshots lock: %v", err)
	}
}

// TestVerifySnapshotValidationTamperingAndCorruption verifies snapshot ID
// path-traversal checks, missing snapshot errors, read-only SHA-256 + SQLite
// integrity verification, byte-tampering detection, corrupt-header detection,
// and RestoreSnapshot rejection of invalid snapshots.
func TestVerifySnapshotValidationTamperingAndCorruption(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "flowsk-verify")
	adapter, err := volume.NewSharedVolumeAdapter(rootDir)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapter: %v", err)
	}
	layout, err := adapter.EnsureLayout(ctx)
	if err != nil {
		t.Fatalf("EnsureLayout: %v", err)
	}

	// Reject empty and traversal IDs.
	for _, badID := range []string{"", "   ", "../evil", "sub/snap", `sub\snap`, ".."} {
		if _, err := adapter.Snapshots().VerifySnapshot(ctx, badID); !errors.Is(err, errs.ErrValidation) {
			t.Fatalf("VerifySnapshot(%q) = %v, want errs.ErrValidation", badID, err)
		}
		if _, err := adapter.Snapshots().RestoreSnapshot(ctx, badID); !errors.Is(err, errs.ErrValidation) {
			t.Fatalf("RestoreSnapshot(%q) = %v, want errs.ErrValidation", badID, err)
		}
	}

	// Missing snapshot returns errs.ErrNotFound.
	if _, err := adapter.Snapshots().VerifySnapshot(ctx, "nonexistent-snap"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("VerifySnapshot missing = %v, want errs.ErrNotFound", err)
	}

	// Seed a real SQLite DB and create a valid snapshot.
	dbPath := filepath.Join(layout.DatabaseDir, "flowsk.db")
	rawDB, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL&_busy_timeout=5000")
	if err != nil {
		t.Fatalf("sql.Open: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE verify_items (id INTEGER PRIMARY KEY, val TEXT NOT NULL); INSERT INTO verify_items (val) VALUES ('ok');`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("seed db: %v", err)
	}
	_ = rawDB.Close()

	meta, err := adapter.Snapshots().CreateSnapshot(ctx, "good")
	if err != nil {
		t.Fatalf("CreateSnapshot: %v", err)
	}

	// Verify succeeds on both raw ID and `.db` suffix, even on chmod 0400 read-only files.
	if err := os.Chmod(meta.FilePath, 0o400); err != nil {
		t.Fatalf("chmod 0400: %v", err)
	}
	t.Cleanup(func() { _ = os.Chmod(meta.FilePath, 0o600) })

	ver, err := adapter.Snapshots().VerifySnapshot(ctx, meta.ID+".db")
	if err != nil {
		t.Fatalf("VerifySnapshot valid: %v", err)
	}
	if !ver.Valid || !ver.ChecksumMatch || !ver.IntegrityOK || ver.ActualSHA256 != meta.ChecksumSHA256 {
		t.Fatalf("unexpected valid verification: %+v", ver)
	}

	// Tamper a byte inside the snapshot without updating `.meta.json` -> ChecksumMatch=false, Valid=false.
	if err := os.Chmod(meta.FilePath, 0o600); err != nil {
		t.Fatalf("chmod 0600: %v", err)
	}
	data, err := os.ReadFile(meta.FilePath)
	if err != nil {
		t.Fatalf("read snapshot: %v", err)
	}
	tampered := append([]byte(nil), data...)
	tampered[len(tampered)-1] ^= 0xff
	if err := os.WriteFile(meta.FilePath, tampered, 0o600); err != nil {
		t.Fatalf("write tampered snapshot: %v", err)
	}

	tamperVer, err := adapter.Snapshots().VerifySnapshot(ctx, meta.ID)
	if err != nil {
		t.Fatalf("VerifySnapshot tampered: %v", err)
	}
	if tamperVer.Valid || tamperVer.ChecksumMatch {
		t.Fatalf("expected Valid=false and ChecksumMatch=false on tampered snapshot, got: %+v", tamperVer)
	}
	if _, err := adapter.Snapshots().RestoreSnapshot(ctx, meta.ID); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected RestoreSnapshot to reject tampered snapshot with ErrValidation, got %v", err)
	}

	// Write a corrupt SQLite file without a sidecar -> ChecksumMatch=true, IntegrityOK=false, Valid=false.
	corruptID := "20261216T000000.000000000Z-corrupt-deadbeef"
	corruptPath := filepath.Join(layout.SnapshotsDir, corruptID+".db")
	if err := os.WriteFile(corruptPath, []byte("not-a-valid-sqlite-header-at-all"), 0o600); err != nil {
		t.Fatalf("write corrupt file: %v", err)
	}
	corruptVer, err := adapter.Snapshots().VerifySnapshot(ctx, corruptID)
	if err != nil {
		t.Fatalf("VerifySnapshot corrupt: %v", err)
	}
	if corruptVer.Valid || !corruptVer.ChecksumMatch || corruptVer.IntegrityOK {
		t.Fatalf("expected Valid=false, ChecksumMatch=true, IntegrityOK=false on corrupt DB, got: %+v", corruptVer)
	}
	if _, err := adapter.Snapshots().RestoreSnapshot(ctx, corruptID); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected RestoreSnapshot to reject corrupt DB with ErrValidation, got %v", err)
	}
}

// TestRestoreSnapshotUnderConcurrentWALWrites verifies that creating an online
// `VACUUM INTO` snapshot while a background goroutine is actively committing WAL
// writes produces an intact point-in-time snapshot, and that RestoreSnapshot
// atomically replaces the live database (removing stale WAL/SHM state, creating an
// automatic pre-restore backup, and verifying `PRAGMA integrity_check == ok`).
func TestRestoreSnapshotUnderConcurrentWALWrites(t *testing.T) {
	t.Parallel()

	ctx := context.Background()
	rootDir := filepath.Join(t.TempDir(), "flowsk-concurrent-wal")
	adapter, err := volume.NewSharedVolumeAdapter(rootDir)
	if err != nil {
		t.Fatalf("NewSharedVolumeAdapter: %v", err)
	}
	layout, err := adapter.EnsureLayout(ctx)
	if err != nil {
		t.Fatalf("EnsureLayout: %v", err)
	}

	dbPath := filepath.Join(layout.DatabaseDir, "flowsk.db")
	rawDB, err := sql.Open("sqlite", dbPath+"?_journal_mode=WAL&_busy_timeout=10000&_synchronous=NORMAL")
	if err != nil {
		t.Fatalf("sql.Open seed db: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `CREATE TABLE wal_events (id INTEGER PRIMARY KEY AUTOINCREMENT, tag TEXT NOT NULL);`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("create table: %v", err)
	}
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO wal_events (tag) VALUES ('baseline-1'), ('baseline-2');`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert baseline: %v", err)
	}

	// Start concurrent WAL writer goroutine while CreateSnapshot executes online.
	var stopWriters atomic.Bool
	var writerErr atomic.Value
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		seq := 0
		for !stopWriters.Load() {
			seq++
			if _, execErr := rawDB.ExecContext(ctx, `INSERT INTO wal_events (tag) VALUES (?)`, fmt.Sprintf("live-wal-%d", seq)); execErr != nil {
				writerErr.Store(execErr)
				return
			}
			time.Sleep(2 * time.Millisecond)
		}
	}()

	// Allow several WAL writes before taking the online snapshot mid-stream.
	time.Sleep(25 * time.Millisecond)
	snapMeta, snapErr := adapter.Snapshots().CreateSnapshot(ctx, "live-wal")
	time.Sleep(25 * time.Millisecond)
	stopWriters.Store(true)
	wg.Wait()

	if snapErr != nil {
		_ = rawDB.Close()
		t.Fatalf("CreateSnapshot under concurrent WAL writes failed: %v", snapErr)
	}
	if v := writerErr.Load(); v != nil {
		_ = rawDB.Close()
		t.Fatalf("concurrent WAL writer failed: %v", v)
	}

	// Write explicit post-snapshot rows into WAL without closing/checkpointing yet.
	if _, err := rawDB.ExecContext(ctx, `INSERT INTO wal_events (tag) VALUES ('post-snapshot-only-A'), ('post-snapshot-only-B');`); err != nil {
		_ = rawDB.Close()
		t.Fatalf("insert post-snapshot rows: %v", err)
	}
	if err := rawDB.Close(); err != nil {
		t.Fatalf("close rawDB before restore: %v", err)
	}

	// Determine exact row count captured in snapMeta.FilePath.
	snapInspect, err := sql.Open("sqlite", snapMeta.FilePath)
	if err != nil {
		t.Fatalf("open snapshot for row count: %v", err)
	}
	var expectedSnapRows int
	if err := snapInspect.QueryRowContext(ctx, `SELECT COUNT(*) FROM wal_events`).Scan(&expectedSnapRows); err != nil {
		_ = snapInspect.Close()
		t.Fatalf("count snapshot rows: %v", err)
	}
	var postInSnap int
	if err := snapInspect.QueryRowContext(ctx, `SELECT COUNT(*) FROM wal_events WHERE tag LIKE 'post-snapshot-only-%'`).Scan(&postInSnap); err != nil {
		_ = snapInspect.Close()
		t.Fatalf("check post-snapshot exclusion: %v", err)
	}
	_ = snapInspect.Close()
	if expectedSnapRows < 2 || postInSnap != 0 {
		t.Fatalf("unexpected snapshot contents: expectedSnapRows=%d postInSnap=%d", expectedSnapRows, postInSnap)
	}

	// RestoreSnapshot must verify, take a pre-restore backup, clean WAL/SHM, and restore atomically.
	restoreRes, err := adapter.Snapshots().RestoreSnapshot(ctx, snapMeta.ID)
	if err != nil {
		t.Fatalf("RestoreSnapshot: %v", err)
	}
	if restoreRes.RestoredID != snapMeta.ID || restoreRes.PreRestoreBackupID == "" || restoreRes.TargetPath != dbPath || restoreRes.SizeBytes <= 0 || restoreRes.ChecksumSHA256 == "" {
		t.Fatalf("unexpected RestoreSnapshot result: %+v", restoreRes)
	}

	// Verify restored database integrity and exact point-in-time rows.
	restoredDB, err := sql.Open("sqlite", dbPath+"?_busy_timeout=5000")
	if err != nil {
		t.Fatalf("reopen restored db: %v", err)
	}
	defer func() { _ = restoredDB.Close() }()

	var integrity string
	if err := restoredDB.QueryRowContext(ctx, `PRAGMA integrity_check`).Scan(&integrity); err != nil || integrity != "ok" {
		t.Fatalf("restored DB integrity_check = %q, err=%v", integrity, err)
	}
	var restoredRows int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM wal_events`).Scan(&restoredRows); err != nil {
		t.Fatalf("count restored rows: %v", err)
	}
	var restoredPost int
	if err := restoredDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM wal_events WHERE tag LIKE 'post-snapshot-only-%'`).Scan(&restoredPost); err != nil {
		t.Fatalf("count post-snapshot rows after restore: %v", err)
	}
	if restoredRows != expectedSnapRows || restoredPost != 0 {
		t.Fatalf("restored row mismatch: got=%d want=%d, postRows=%d", restoredRows, expectedSnapRows, restoredPost)
	}

	// Pre-restore backup must still contain the post-snapshot rows!
	preVer, err := adapter.Snapshots().VerifySnapshot(ctx, restoreRes.PreRestoreBackupID)
	if err != nil || !preVer.Valid {
		t.Fatalf("VerifySnapshot pre-restore backup failed: ver=%+v err=%v", preVer, err)
	}
	preDB, err := sql.Open("sqlite", preVer.FilePath)
	if err != nil {
		t.Fatalf("open pre-restore backup: %v", err)
	}
	defer func() { _ = preDB.Close() }()
	var prePostCount int
	if err := preDB.QueryRowContext(ctx, `SELECT COUNT(*) FROM wal_events WHERE tag LIKE 'post-snapshot-only-%'`).Scan(&prePostCount); err != nil {
		t.Fatalf("query pre-restore backup: %v", err)
	}
	if prePostCount != 2 {
		t.Fatalf("expected pre-restore backup to preserve 2 post-snapshot rows, got %d", prePostCount)
	}
}
