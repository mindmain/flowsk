// File store_test.go verifies sibling projects/tasks directory creation,
// cross-tenant workspace isolation, atomic CRUD, and orphan Markdown scanning/pruning.
package mdstore_test

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/mdstore"
	"github.com/mindmain/flowsk/internal/domain/errs"
)

func TestFileStore_SiblingLayoutAndTenantIsolation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()

	store, err := mdstore.NewFileStore(root)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	// Verify sibling projects/ and tasks/ directories exist at the same level under root.
	for _, sub := range []string{mdstore.ProjectsSubdir, mdstore.TasksSubdir} {
		info, statErr := os.Stat(filepath.Join(root, sub))
		if statErr != nil || !info.IsDir() {
			t.Fatalf("expected sibling directory %q to exist under root, err=%v", sub, statErr)
		}
	}

	wsA := uuid.New()
	wsB := uuid.New()
	taskID := uuid.New()
	projID := uuid.New()

	if err := store.WriteTaskMarkdown(ctx, wsA, taskID, "# Task Spec A\nDetails"); err != nil {
		t.Fatalf("WriteTaskMarkdown: %v", err)
	}
	if err := store.WriteProjectMarkdown(ctx, wsA, projID, "# Project Charter A"); err != nil {
		t.Fatalf("WriteProjectMarkdown: %v", err)
	}

	// Workspace B MUST NOT be able to read or delete Workspace A's task/project Markdown.
	if _, err := store.ReadTaskMarkdown(ctx, wsB, taskID); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected cross-workspace ReadTaskMarkdown to fail with ErrNotFound, got %v", err)
	}
	if err := store.DeleteTaskMarkdown(ctx, wsB, taskID); err != nil {
		t.Fatalf("DeleteTaskMarkdown in foreign workspace: %v", err)
	}
	gotTaskMD, err := store.ReadTaskMarkdown(ctx, wsA, taskID)
	if err != nil || gotTaskMD != "# Task Spec A\nDetails" {
		t.Fatalf("Workspace A task markdown corrupted or missing: %q, err=%v", gotTaskMD, err)
	}

	gotProjMD, err := store.ReadProjectMarkdown(ctx, wsA, projID)
	if err != nil || gotProjMD != "# Project Charter A" {
		t.Fatalf("Workspace A project markdown mismatch: %q, err=%v", gotProjMD, err)
	}

	// Drop an unindexed stray file and an orphan UUID file inside tasks/.
	orphanUUID := uuid.New()
	if err := store.WriteTaskMarkdown(ctx, wsA, orphanUUID, "orphan"); err != nil {
		t.Fatalf("WriteTaskMarkdown orphan: %v", err)
	}
	strayPath := filepath.Join(root, mdstore.TasksSubdir, wsA.String(), "not-a-uuid.md")
	if err := os.WriteFile(strayPath, []byte("stray"), 0o600); err != nil {
		t.Fatalf("write stray file: %v", err)
	}

	scanA, err := store.ScanTaskMarkdown(ctx, wsA)
	if err != nil {
		t.Fatalf("ScanTaskMarkdown wsA: %v", err)
	}
	if len(scanA.ValidIDs) != 2 {
		t.Fatalf("expected 2 valid UUIDs in wsA scan, got %d", len(scanA.ValidIDs))
	}
	if len(scanA.MalformedRelKeys) != 1 {
		t.Fatalf("expected 1 malformed file in wsA scan, got %v", scanA.MalformedRelKeys)
	}

	// Workspace B scan must not include Workspace A's UUID files.
	scanB, err := store.ScanTaskMarkdown(ctx, wsB)
	if err != nil {
		t.Fatalf("ScanTaskMarkdown wsB: %v", err)
	}
	if len(scanB.ValidIDs) != 0 {
		t.Fatalf("expected 0 valid UUIDs in wsB scan, got %d", len(scanB.ValidIDs))
	}

	// Reject path traversal attempts on RemoveMalformedTaskMarkdown.
	if err := store.RemoveMalformedTaskMarkdown(ctx, "../outside.md"); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected path traversal rejection, got %v", err)
	}
	if err := store.RemoveMalformedTaskMarkdown(ctx, scanA.MalformedRelKeys[0]); err != nil {
		t.Fatalf("RemoveMalformedTaskMarkdown: %v", err)
	}
	if _, statErr := os.Stat(strayPath); !os.IsNotExist(statErr) {
		t.Fatalf("expected malformed file to be removed, statErr=%v", statErr)
	}

	// Shared parent <baseDir>/ files must NEVER be scanned or deleted by any workspace.
	sharedParentTaskFile := filepath.Join(root, mdstore.TasksSubdir, "shared-parent.md")
	if err := os.WriteFile(sharedParentTaskFile, []byte("shared"), 0o600); err != nil {
		t.Fatalf("write shared parent file: %v", err)
	}
	scanBAfterParent, err := store.ScanTaskMarkdown(ctx, wsB)
	if err != nil {
		t.Fatalf("ScanTaskMarkdown wsB with shared parent file: %v", err)
	}
	if len(scanBAfterParent.MalformedRelKeys) != 0 {
		t.Fatalf("expected shared parent file excluded from workspace scan, got %v", scanBAfterParent.MalformedRelKeys)
	}
	if err := store.RemoveMalformedTaskMarkdown(ctx, "shared-parent.md"); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected shared parent deletion attempt to fail with ErrValidation, got %v", err)
	}
	if _, statErr := os.Stat(sharedParentTaskFile); statErr != nil {
		t.Fatalf("shared parent file must remain untouched on disk, statErr=%v", statErr)
	}
}

func TestFileStore_ListAndMirrorWorkspaceDocs(t *testing.T) {
	t.Parallel()
	ctx := context.Background()
	root := t.TempDir()

	store, err := mdstore.NewFileStore(root)
	if err != nil {
		t.Fatalf("NewFileStore: %v", err)
	}

	wsA := uuid.MustParse("00000000-0000-7000-8000-00000000000a")
	wsB := uuid.MustParse("00000000-0000-7000-8000-00000000000b")
	projA := uuid.MustParse("00000000-0000-7000-8000-00000000001a")
	taskA1 := uuid.MustParse("00000000-0000-7000-8000-00000000010a")
	taskA2 := uuid.MustParse("00000000-0000-7000-8000-00000000020a")
	taskB1 := uuid.MustParse("00000000-0000-7000-8000-00000000010b")

	if err := store.WriteProjectMarkdown(ctx, wsA, projA, "# Project A v1"); err != nil {
		t.Fatalf("WriteProjectMarkdown wsA: %v", err)
	}
	if err := store.WriteTaskMarkdown(ctx, wsA, taskA1, "# Task A1 v1"); err != nil {
		t.Fatalf("WriteTaskMarkdown taskA1: %v", err)
	}
	if err := store.WriteTaskMarkdown(ctx, wsA, taskA2, "# Task A2 old"); err != nil {
		t.Fatalf("WriteTaskMarkdown taskA2: %v", err)
	}
	if err := store.WriteTaskMarkdown(ctx, wsB, taskB1, "# Task B1 untouched"); err != nil {
		t.Fatalf("WriteTaskMarkdown taskB1: %v", err)
	}

	// Non-UUID stray files should be ignored cleanly during listing and mirroring.
	stray := filepath.Join(root, mdstore.TasksSubdir, wsA.String(), "stray.md")
	if err := os.WriteFile(stray, []byte("keep-stray"), 0o600); err != nil {
		t.Fatalf("write stray: %v", err)
	}

	// 1. Full list returns all 2 workspaces sorted deterministically.
	pDocs, tDocs, err := store.ListAllWorkspaceDocs(ctx, nil)
	if err != nil {
		t.Fatalf("ListAllWorkspaceDocs(nil): %v", err)
	}
	if len(pDocs) != 1 || pDocs[0].EntityID != projA || pDocs[0].SHA256 == "" {
		t.Fatalf("unexpected project docs: %+v", pDocs)
	}
	if len(tDocs) != 3 {
		t.Fatalf("expected 3 task docs across wsA/wsB, got %d (%+v)", len(tDocs), tDocs)
	}

	// 2. Filtered list returns strictly wsB.
	pDocsB, tDocsB, err := store.ListAllWorkspaceDocs(ctx, &wsB)
	if err != nil {
		t.Fatalf("ListAllWorkspaceDocs(wsB): %v", err)
	}
	if len(pDocsB) != 0 || len(tDocsB) != 1 || tDocsB[0].EntityID != taskB1 {
		t.Fatalf("unexpected wsB filtered docs: projects=%+v tasks=%+v", pDocsB, tDocsB)
	}

	// 3. Scoped mirror (fullMirror=false) updates wsA and deletes taskA2 without touching wsB.
	taskA3 := uuid.MustParse("00000000-0000-7000-8000-00000000030a")
	if err := store.MirrorWorkspaceDocs(
		ctx,
		false,
		[]uuid.UUID{wsA},
		[]mdstore.DocRecord{{WorkspaceID: wsA, EntityID: projA, Content: "# Project A v2"}},
		[]mdstore.DocRecord{
			{WorkspaceID: wsA, EntityID: taskA1, Content: "# Task A1 v1"},
			{WorkspaceID: wsA, EntityID: taskA3, Content: "# Task A3 new"},
		},
	); err != nil {
		t.Fatalf("MirrorWorkspaceDocs(scoped wsA): %v", err)
	}

	if hasA2, _ := store.HasTaskMarkdown(ctx, wsA, taskA2); hasA2 {
		t.Fatal("expected taskA2 deleted in scoped wsA mirror")
	}
	if gotA3, err := store.ReadTaskMarkdown(ctx, wsA, taskA3); err != nil || gotA3 != "# Task A3 new" {
		t.Fatalf("expected taskA3 created, got %q (err=%v)", gotA3, err)
	}
	if gotProjA, err := store.ReadProjectMarkdown(ctx, wsA, projA); err != nil || gotProjA != "# Project A v2" {
		t.Fatalf("expected projA updated, got %q (err=%v)", gotProjA, err)
	}
	if gotB1, err := store.ReadTaskMarkdown(ctx, wsB, taskB1); err != nil || gotB1 != "# Task B1 untouched" {
		t.Fatalf("scoped mirror modified foreign wsB doc: %q (err=%v)", gotB1, err)
	}

	// Reject out-of-scope doc in non-full mirror mode.
	if err := store.MirrorWorkspaceDocs(
		ctx,
		false,
		[]uuid.UUID{wsA},
		nil,
		[]mdstore.DocRecord{{WorkspaceID: wsB, EntityID: taskB1, Content: "illegal"}},
	); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for out-of-scope doc, got %v", err)
	}

	// Reject bad SHA256 checksum.
	if err := store.MirrorWorkspaceDocs(
		ctx,
		false,
		[]uuid.UUID{wsA},
		nil,
		[]mdstore.DocRecord{{WorkspaceID: wsA, EntityID: taskA1, Content: "hello", SHA256: "deadbeef"}},
	); !errors.Is(err, errs.ErrValidation) {
		t.Fatalf("expected ErrValidation for sha256 mismatch, got %v", err)
	}

	// 4. Full mirror (fullMirror=true) replaces entire store including removing wsB docs.
	if err := store.MirrorWorkspaceDocs(
		ctx,
		true,
		nil,
		nil,
		[]mdstore.DocRecord{{WorkspaceID: wsA, EntityID: taskA1, Content: "# Task A1 final"}},
	); err != nil {
		t.Fatalf("MirrorWorkspaceDocs(fullMirror): %v", err)
	}
	if hasB1, _ := store.HasTaskMarkdown(ctx, wsB, taskB1); hasB1 {
		t.Fatal("expected wsB taskB1 deleted in full mirror")
	}
	if hasProjA, _ := store.HasProjectMarkdown(ctx, wsA, projA); hasProjA {
		t.Fatal("expected wsA projA deleted in full mirror")
	}
	if gotA1, err := store.ReadTaskMarkdown(ctx, wsA, taskA1); err != nil || gotA1 != "# Task A1 final" {
		t.Fatalf("expected taskA1 final content, got %q (err=%v)", gotA1, err)
	}
}
