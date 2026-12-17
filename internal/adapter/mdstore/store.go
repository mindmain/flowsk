// Package mdstore implements the host-local Markdown document store rooted inside
// the global Flowsk home directory ($FLOWSK_HOME, defaulting to ~/.flowsk).
//
// Directory Layout & Security Invariants:
//   - Sibling Collections: Project and Task Markdown documents live at the same
//     level under `<rootDir>/projects/<workspace_id>/<project_id>.md` and
//     `<rootDir>/tasks/<workspace_id>/<task_id>.md`.
//   - Multi-Tenant Isolation: Every read, write, delete, and orphan scan is
//     strictly namespaced by `workspace_id` so tenants sharing a Flowsk home
//     never read, overwrite, or prune one another's Markdown resources.
//   - Zero Path Traversal & Zero Host Path Exposure: Callers supply strictly
//     validated `uuid.UUID` identifiers (or confined relative orphan keys during
//     pruning); absolute host filesystem paths are never returned across domain
//     or network transport boundaries.
package mdstore

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/errs"
)

const (
	// ProjectsSubdir is the top-level subdirectory under $FLOWSK_HOME storing project Markdown documents.
	ProjectsSubdir = "projects"

	// TasksSubdir is the top-level subdirectory under $FLOWSK_HOME storing task Markdown documents.
	TasksSubdir = "tasks"

	markdownExt = ".md"
)

// WorkspaceScan describes the on-disk Markdown files discovered inside one
// collection (`tasks` or `projects`) for a specific workspace.
type WorkspaceScan struct {
	// ValidIDs lists canonical entity UUIDs corresponding to `<uuid>.md` files in the workspace folder.
	ValidIDs []uuid.UUID

	// MalformedRelKeys lists logical relative filenames (within the collection) of `.md` files
	// whose stems are not valid UUIDs and are therefore unindexed orphans.
	MalformedRelKeys []string
}

// DocRecord captures one workspace-scoped extended Markdown document stored on disk
// alongside its lowercase hex SHA-256 content digest.
type DocRecord struct {
	// WorkspaceID is the owning tenant workspace UUID.
	WorkspaceID uuid.UUID

	// EntityID is the owning project or task UUID matching the `<entity_id>.md` stem.
	EntityID uuid.UUID

	// Content is the UTF-8 Markdown document text.
	Content string

	// SHA256 is the lowercase hex SHA-256 digest of Content.
	SHA256 string
}

// FileStore persists optional extended Markdown documents for Tasks and Projects
// inside `<rootDir>/tasks` and `<rootDir>/projects`.
type FileStore struct {
	rootDir     string
	projectsDir string
	tasksDir    string
}

// NewFileStore initializes a FileStore rooted at rootDir (typically `~/.flowsk`),
// ensuring both sibling `projects/` and `tasks/` directories exist with 0700 permissions.
func NewFileStore(rootDir string) (*FileStore, error) {
	const op = "mdstore.NewFileStore"
	trimmed := strings.TrimSpace(rootDir)
	if trimmed == "" {
		return nil, errs.Validation(op, "markdown store root directory must not be empty", errs.FieldViolation{
			Field:       "root_dir",
			Description: "root_dir must be a non-empty directory path",
		})
	}
	absRoot, err := filepath.Abs(filepath.Clean(trimmed))
	if err != nil {
		return nil, fmt.Errorf("%s: resolve root dir: %w", op, err)
	}

	projectsDir := filepath.Join(absRoot, ProjectsSubdir)
	tasksDir := filepath.Join(absRoot, TasksSubdir)
	for _, dir := range []string{absRoot, projectsDir, tasksDir} {
		if mkErr := os.MkdirAll(dir, 0o700); mkErr != nil {
			return nil, fmt.Errorf("%s: create directory: %w", op, mkErr)
		}
	}

	return &FileStore{
		rootDir:     absRoot,
		projectsDir: projectsDir,
		tasksDir:    tasksDir,
	}, nil
}

// RootDir returns the cleaned root directory managed by this store (for local diagnostics only).
func (s *FileStore) RootDir() string {
	if s == nil {
		return ""
	}
	return s.rootDir
}

// ReadTaskMarkdown reads the Markdown document for (workspaceID, taskID).
// Returns errs.ErrNotFound if no `.md` resource exists on disk for the task.
func (s *FileStore) ReadTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID) (string, error) {
	return s.readEntityMarkdown(ctx, "mdstore.ReadTaskMarkdown", s.tasksDir, workspaceID, taskID)
}

// WriteTaskMarkdown atomically writes markdown to `<rootDir>/tasks/<workspaceID>/<taskID>.md`
// with 0600 permissions.
func (s *FileStore) WriteTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID, markdown string) error {
	return s.writeEntityMarkdown(ctx, "mdstore.WriteTaskMarkdown", s.tasksDir, workspaceID, taskID, markdown)
}

// DeleteTaskMarkdown deletes `<rootDir>/tasks/<workspaceID>/<taskID>.md` if present
// (idempotent when already absent).
func (s *FileStore) DeleteTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID) error {
	return s.deleteEntityMarkdown(ctx, "mdstore.DeleteTaskMarkdown", s.tasksDir, workspaceID, taskID)
}

// HasTaskMarkdown reports whether `<rootDir>/tasks/<workspaceID>/<taskID>.md` exists on disk.
func (s *FileStore) HasTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID) (bool, error) {
	return s.hasEntityMarkdown(ctx, "mdstore.HasTaskMarkdown", s.tasksDir, workspaceID, taskID)
}

// ScanTaskMarkdown inspects `<rootDir>/tasks/<workspaceID>` and returns
// discovered UUIDs and malformed relative filenames strictly scoped to workspaceID.
func (s *FileStore) ScanTaskMarkdown(ctx context.Context, workspaceID uuid.UUID) (WorkspaceScan, error) {
	return s.scanWorkspaceCollection(ctx, "mdstore.ScanTaskMarkdown", s.tasksDir, workspaceID)
}

// RemoveMalformedTaskMarkdown removes a malformed relative `.md` file discovered by ScanTaskMarkdown,
// strictly confined within `<rootDir>/tasks`.
func (s *FileStore) RemoveMalformedTaskMarkdown(ctx context.Context, relKey string) error {
	return s.removeConfinedRelativeFile(ctx, "mdstore.RemoveMalformedTaskMarkdown", s.tasksDir, relKey)
}

// ReadProjectMarkdown reads the Markdown document for (workspaceID, projectID).
// Returns errs.ErrNotFound if no `.md` resource exists on disk for the project.
func (s *FileStore) ReadProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID) (string, error) {
	return s.readEntityMarkdown(ctx, "mdstore.ReadProjectMarkdown", s.projectsDir, workspaceID, projectID)
}

// WriteProjectMarkdown atomically writes markdown to `<rootDir>/projects/<workspaceID>/<projectID>.md`
// with 0600 permissions.
func (s *FileStore) WriteProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID, markdown string) error {
	return s.writeEntityMarkdown(ctx, "mdstore.WriteProjectMarkdown", s.projectsDir, workspaceID, projectID, markdown)
}

// DeleteProjectMarkdown deletes `<rootDir>/projects/<workspaceID>/<projectID>.md` if present.
func (s *FileStore) DeleteProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID) error {
	return s.deleteEntityMarkdown(ctx, "mdstore.DeleteProjectMarkdown", s.projectsDir, workspaceID, projectID)
}

// HasProjectMarkdown reports whether `<rootDir>/projects/<workspaceID>/<projectID>.md` exists on disk.
func (s *FileStore) HasProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID) (bool, error) {
	return s.hasEntityMarkdown(ctx, "mdstore.HasProjectMarkdown", s.projectsDir, workspaceID, projectID)
}

// ScanProjectMarkdown inspects `<rootDir>/projects/<workspaceID>` and returns
// discovered UUIDs and malformed relative filenames strictly scoped to workspaceID.
func (s *FileStore) ScanProjectMarkdown(ctx context.Context, workspaceID uuid.UUID) (WorkspaceScan, error) {
	return s.scanWorkspaceCollection(ctx, "mdstore.ScanProjectMarkdown", s.projectsDir, workspaceID)
}

// RemoveMalformedProjectMarkdown removes a malformed relative `.md` file discovered by ScanProjectMarkdown,
// strictly confined within `<rootDir>/projects`.
func (s *FileStore) RemoveMalformedProjectMarkdown(ctx context.Context, relKey string) error {
	return s.removeConfinedRelativeFile(ctx, "mdstore.RemoveMalformedProjectMarkdown", s.projectsDir, relKey)
}

// ScanTaskFiles exposes ScanTaskMarkdown results using primitive slices so pure
// domain ports satisfy structural typing without importing adapter types.
func (s *FileStore) ScanTaskFiles(ctx context.Context, workspaceID uuid.UUID) ([]uuid.UUID, []string, error) {
	scan, err := s.ScanTaskMarkdown(ctx, workspaceID)
	if err != nil {
		return nil, nil, err
	}
	return scan.ValidIDs, scan.MalformedRelKeys, nil
}

// ScanProjectFiles exposes ScanProjectMarkdown results using primitive slices so
// pure domain ports satisfy structural typing without importing adapter types.
func (s *FileStore) ScanProjectFiles(ctx context.Context, workspaceID uuid.UUID) ([]uuid.UUID, []string, error) {
	scan, err := s.ScanProjectMarkdown(ctx, workspaceID)
	if err != nil {
		return nil, nil, err
	}
	return scan.ValidIDs, scan.MalformedRelKeys, nil
}

// ListAllWorkspaceDocs walks `<rootDir>/projects` and `<rootDir>/tasks`, reading
// valid `<workspace_id>/<entity_id>.md` files (optionally restricted to workspaceFilter),
// computing SHA-256 content digests, and returning both slices sorted deterministically
// by `(WorkspaceID, EntityID)`.
func (s *FileStore) ListAllWorkspaceDocs(ctx context.Context, workspaceFilter *uuid.UUID) (projectDocs []DocRecord, taskDocs []DocRecord, err error) {
	const op = "mdstore.ListAllWorkspaceDocs"
	if err := ctx.Err(); err != nil {
		return nil, nil, fmt.Errorf("%s: %w", op, err)
	}
	if s == nil || s.rootDir == "" {
		return nil, nil, errs.New(errs.ErrPreconditionFailed, op, "markdown file store is not initialized")
	}
	if workspaceFilter != nil && *workspaceFilter == uuid.Nil {
		return nil, nil, errs.Validation(op, "workspace_filter must be a non-nil UUID", errs.FieldViolation{
			Field:       "workspace_filter",
			Description: "workspace_filter must not be uuid.Nil",
		})
	}

	projectDocs, err = s.listCollectionDocs(ctx, op, s.projectsDir, workspaceFilter)
	if err != nil {
		return nil, nil, err
	}
	taskDocs, err = s.listCollectionDocs(ctx, op, s.tasksDir, workspaceFilter)
	if err != nil {
		return nil, nil, err
	}
	return projectDocs, taskDocs, nil
}

// MirrorWorkspaceDocs atomically writes or updates desired `<entity_id>.md` files
// (`0600`) and prunes any extra `<uuid>.md` files inside the mirrored scope.
//
// Scope Rules:
//   - When fullMirror is true, all UUID workspace subdirectories under `projects/`
//     and `tasks/` (plus any IDs in scopeWorkspaceIDs) are reconciled, including
//     pruning docs belonging to deleted workspaces.
//   - When fullMirror is false, ONLY workspace subdirectories listed in
//     scopeWorkspaceIDs are written or pruned; all other tenants remain untouched.
func (s *FileStore) MirrorWorkspaceDocs(
	ctx context.Context,
	fullMirror bool,
	scopeWorkspaceIDs []uuid.UUID,
	projectDocs []DocRecord,
	taskDocs []DocRecord,
) error {
	const op = "mdstore.MirrorWorkspaceDocs"
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if s == nil || s.rootDir == "" {
		return errs.New(errs.ErrPreconditionFailed, op, "markdown file store is not initialized")
	}

	scopeSet := make(map[uuid.UUID]struct{}, len(scopeWorkspaceIDs))
	for _, wsID := range scopeWorkspaceIDs {
		if wsID == uuid.Nil {
			return errs.Validation(op, "scope_workspace_ids must not contain uuid.Nil", errs.FieldViolation{
				Field:       "scope_workspace_ids",
				Description: "every scoped workspace UUID must be non-nil",
			})
		}
		scopeSet[wsID] = struct{}{}
	}

	desiredProjects, err := validateMirrorDocs(op, "project_docs", fullMirror, scopeSet, projectDocs)
	if err != nil {
		return err
	}
	desiredTasks, err := validateMirrorDocs(op, "task_docs", fullMirror, scopeSet, taskDocs)
	if err != nil {
		return err
	}

	if err := s.mirrorCollection(ctx, op, s.projectsDir, fullMirror, scopeSet, desiredProjects); err != nil {
		return err
	}
	return s.mirrorCollection(ctx, op, s.tasksDir, fullMirror, scopeSet, desiredTasks)
}

func (s *FileStore) listCollectionDocs(ctx context.Context, op, baseDir string, workspaceFilter *uuid.UUID) ([]DocRecord, error) {
	var workspaceIDs []uuid.UUID
	if workspaceFilter != nil {
		workspaceIDs = []uuid.UUID{*workspaceFilter}
	} else {
		var err error
		workspaceIDs, err = listUUIDSubdirs(op, baseDir)
		if err != nil {
			return nil, err
		}
	}

	var out []DocRecord
	for _, wsID := range workspaceIDs {
		scan, err := s.scanWorkspaceCollection(ctx, op, baseDir, wsID)
		if err != nil {
			return nil, err
		}
		for _, entityID := range scan.ValidIDs {
			content, readErr := s.readEntityMarkdown(ctx, op, baseDir, wsID, entityID)
			if readErr != nil {
				if errors.Is(readErr, errs.ErrNotFound) {
					continue
				}
				return nil, readErr
			}
			out = append(out, DocRecord{
				WorkspaceID: wsID,
				EntityID:    entityID,
				Content:     content,
				SHA256:      computeSHA256Hex(content),
			})
		}
	}

	slices.SortFunc(out, func(a, b DocRecord) int {
		if c := cmp.Compare(a.WorkspaceID.String(), b.WorkspaceID.String()); c != 0 {
			return c
		}
		return cmp.Compare(a.EntityID.String(), b.EntityID.String())
	})
	return out, nil
}

func validateMirrorDocs(
	op, field string,
	fullMirror bool,
	scopeSet map[uuid.UUID]struct{},
	docs []DocRecord,
) (map[uuid.UUID]map[uuid.UUID]DocRecord, error) {
	desired := make(map[uuid.UUID]map[uuid.UUID]DocRecord)
	for i, doc := range docs {
		if doc.WorkspaceID == uuid.Nil {
			return nil, errs.Validation(op, "invalid workspace_id in markdown document", errs.FieldViolation{
				Field:       fmt.Sprintf("%s[%d].workspace_id", field, i),
				Description: "workspace_id must be a non-nil UUID",
			})
		}
		if doc.EntityID == uuid.Nil {
			return nil, errs.Validation(op, "invalid entity_id in markdown document", errs.FieldViolation{
				Field:       fmt.Sprintf("%s[%d].entity_id", field, i),
				Description: "entity_id must be a non-nil UUID",
			})
		}
		if !fullMirror {
			if _, ok := scopeSet[doc.WorkspaceID]; !ok {
				return nil, errs.Validation(op, "markdown document falls outside workspace sync scope", errs.FieldViolation{
					Field:       fmt.Sprintf("%s[%d].workspace_id", field, i),
					Description: "document workspace_id is outside the scoped workspace filter",
				})
			}
		}
		digest := computeSHA256Hex(doc.Content)
		if trimmed := strings.ToLower(strings.TrimSpace(doc.SHA256)); trimmed != "" && trimmed != digest {
			return nil, errs.Validation(op, "markdown document sha256 checksum mismatch", errs.FieldViolation{
				Field:       fmt.Sprintf("%s[%d].sha256", field, i),
				Description: "sha256 digest does not match UTF-8 content",
			})
		}
		doc.SHA256 = digest

		perWS := desired[doc.WorkspaceID]
		if perWS == nil {
			perWS = make(map[uuid.UUID]DocRecord)
			desired[doc.WorkspaceID] = perWS
		}
		if _, dup := perWS[doc.EntityID]; dup {
			return nil, errs.Validation(op, "duplicate markdown document key in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("%s[%d]", field, i),
				Description: "duplicate (workspace_id, entity_id) entry",
			})
		}
		perWS[doc.EntityID] = doc
	}
	return desired, nil
}

func (s *FileStore) mirrorCollection(
	ctx context.Context,
	op, baseDir string,
	fullMirror bool,
	scopeSet map[uuid.UUID]struct{},
	desired map[uuid.UUID]map[uuid.UUID]DocRecord,
) error {
	// Write or update desired files first in deterministic order.
	wsIDs := make([]uuid.UUID, 0, len(desired))
	for wsID := range desired {
		wsIDs = append(wsIDs, wsID)
	}
	slices.SortFunc(wsIDs, func(a, b uuid.UUID) int {
		return strings.Compare(a.String(), b.String())
	})

	for _, wsID := range wsIDs {
		perWS := desired[wsID]
		entityIDs := make([]uuid.UUID, 0, len(perWS))
		for eid := range perWS {
			entityIDs = append(entityIDs, eid)
		}
		slices.SortFunc(entityIDs, func(a, b uuid.UUID) int {
			return strings.Compare(a.String(), b.String())
		})
		for _, eid := range entityIDs {
			doc := perWS[eid]
			existing, err := s.readEntityMarkdown(ctx, op, baseDir, wsID, eid)
			if err == nil && computeSHA256Hex(existing) == doc.SHA256 {
				continue
			}
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				return err
			}
			if writeErr := s.writeEntityMarkdown(ctx, op, baseDir, wsID, eid, doc.Content); writeErr != nil {
				return writeErr
			}
		}
	}

	// Build candidate directories to prune extraneous `<uuid>.md` files.
	pruneSet := make(map[uuid.UUID]struct{}, len(scopeSet)+len(desired))
	for wsID := range scopeSet {
		pruneSet[wsID] = struct{}{}
	}
	for wsID := range desired {
		pruneSet[wsID] = struct{}{}
	}
	if fullMirror {
		onDisk, err := listUUIDSubdirs(op, baseDir)
		if err != nil {
			return err
		}
		for _, wsID := range onDisk {
			pruneSet[wsID] = struct{}{}
		}
	}

	pruneIDs := make([]uuid.UUID, 0, len(pruneSet))
	for wsID := range pruneSet {
		pruneIDs = append(pruneIDs, wsID)
	}
	slices.SortFunc(pruneIDs, func(a, b uuid.UUID) int {
		return strings.Compare(a.String(), b.String())
	})

	for _, wsID := range pruneIDs {
		scan, err := s.scanWorkspaceCollection(ctx, op, baseDir, wsID)
		if err != nil {
			return err
		}
		perWS := desired[wsID]
		for _, existingEntityID := range scan.ValidIDs {
			if perWS != nil {
				if _, keep := perWS[existingEntityID]; keep {
					continue
				}
			}
			if delErr := s.deleteEntityMarkdown(ctx, op, baseDir, wsID, existingEntityID); delErr != nil {
				return delErr
			}
		}
		if len(perWS) == 0 {
			wsDir := filepath.Join(baseDir, wsID.String())
			if isStrictDescendant(baseDir, wsDir) {
				if entries, readErr := os.ReadDir(wsDir); readErr == nil && len(entries) == 0 {
					_ = os.Remove(wsDir)
				}
			}
		}
	}
	return nil
}

func listUUIDSubdirs(op, baseDir string) ([]uuid.UUID, error) {
	entries, err := os.ReadDir(baseDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return nil, nil
		}
		return nil, fmt.Errorf("%s: read collection directory: %w", op, err)
	}
	var ids []uuid.UUID
	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		parsed, parseErr := uuid.Parse(entry.Name())
		if parseErr != nil || parsed == uuid.Nil {
			continue
		}
		ids = append(ids, parsed)
	}
	slices.SortFunc(ids, func(a, b uuid.UUID) int {
		return strings.Compare(a.String(), b.String())
	})
	return ids, nil
}

func computeSHA256Hex(content string) string {
	sum := sha256.Sum256([]byte(content))
	return hex.EncodeToString(sum[:])
}

func (s *FileStore) entityFilePath(op, baseDir string, workspaceID, entityID uuid.UUID) (string, error) {
	if s == nil || baseDir == "" {
		return "", errs.New(errs.ErrPreconditionFailed, op, "markdown file store is not initialized")
	}
	if workspaceID == uuid.Nil {
		return "", errs.Validation(op, "workspace_id is required", errs.FieldViolation{
			Field:       "workspace_id",
			Description: "workspace_id must be a non-nil UUID",
		})
	}
	if entityID == uuid.Nil {
		return "", errs.Validation(op, "entity_id is required", errs.FieldViolation{
			Field:       "entity_id",
			Description: "entity_id must be a non-nil UUID",
		})
	}
	target := filepath.Join(baseDir, workspaceID.String(), entityID.String()+markdownExt)
	if !isStrictDescendant(baseDir, target) {
		return "", errs.Validation(op, "resolved markdown path escaped collection root")
	}
	return target, nil
}

func (s *FileStore) readEntityMarkdown(ctx context.Context, op, baseDir string, workspaceID, entityID uuid.UUID) (string, error) {
	if err := ctx.Err(); err != nil {
		return "", fmt.Errorf("%s: %w", op, err)
	}
	target, err := s.entityFilePath(op, baseDir, workspaceID, entityID)
	if err != nil {
		return "", err
	}
	raw, err := os.ReadFile(target) // #nosec G304 -- strictly constructed from validated non-nil UUIDs inside baseDir
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "", errs.New(errs.ErrNotFound, op, "markdown document does not exist")
		}
		return "", fmt.Errorf("%s: read markdown resource: %w", op, err)
	}
	return string(raw), nil
}

func (s *FileStore) writeEntityMarkdown(ctx context.Context, op, baseDir string, workspaceID, entityID uuid.UUID, markdown string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	target, err := s.entityFilePath(op, baseDir, workspaceID, entityID)
	if err != nil {
		return err
	}
	wsDir := filepath.Dir(target)
	if err := os.MkdirAll(wsDir, 0o700); err != nil {
		return fmt.Errorf("%s: ensure workspace markdown dir: %w", op, err)
	}

	tmp, err := os.CreateTemp(wsDir, ".flowsk-md-*")
	if err != nil {
		return fmt.Errorf("%s: create temp markdown file: %w", op, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("%s: chmod temp markdown file: %w", op, err)
	}
	if _, err := tmp.WriteString(markdown); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("%s: write temp markdown file: %w", op, err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("%s: sync temp markdown file: %w", op, err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("%s: close temp markdown file: %w", op, err)
	}
	if err := os.Rename(tmpName, target); err != nil {
		return fmt.Errorf("%s: rename temp markdown file: %w", op, err)
	}
	cleanup = false
	return nil
}

func (s *FileStore) deleteEntityMarkdown(ctx context.Context, op, baseDir string, workspaceID, entityID uuid.UUID) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	target, err := s.entityFilePath(op, baseDir, workspaceID, entityID)
	if err != nil {
		return err
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: remove markdown resource: %w", op, err)
	}
	return nil
}

func (s *FileStore) hasEntityMarkdown(ctx context.Context, op, baseDir string, workspaceID, entityID uuid.UUID) (bool, error) {
	if err := ctx.Err(); err != nil {
		return false, fmt.Errorf("%s: %w", op, err)
	}
	target, err := s.entityFilePath(op, baseDir, workspaceID, entityID)
	if err != nil {
		return false, err
	}
	info, err := os.Stat(target)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return false, nil
		}
		return false, fmt.Errorf("%s: stat markdown resource: %w", op, err)
	}
	return !info.IsDir(), nil
}

func (s *FileStore) scanWorkspaceCollection(ctx context.Context, op, baseDir string, workspaceID uuid.UUID) (WorkspaceScan, error) {
	if err := ctx.Err(); err != nil {
		return WorkspaceScan{}, fmt.Errorf("%s: %w", op, err)
	}
	if s == nil || baseDir == "" {
		return WorkspaceScan{}, errs.New(errs.ErrPreconditionFailed, op, "markdown file store is not initialized")
	}
	if workspaceID == uuid.Nil {
		return WorkspaceScan{}, errs.Validation(op, "workspace_id is required", errs.FieldViolation{
			Field:       "workspace_id",
			Description: "workspace_id must be a non-nil UUID",
		})
	}

	var out WorkspaceScan

	// Scan strictly within `<rootDir>/{tasks,projects}/<workspaceID>/*.md`
	// so shared parent directories are never scanned or deleted across tenants.
	wsSubdir := workspaceID.String()
	wsDir := filepath.Join(baseDir, wsSubdir)
	entries, err := os.ReadDir(wsDir)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return out, nil
		}
		return WorkspaceScan{}, fmt.Errorf("%s: read workspace markdown dir: %w", op, err)
	}

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		name := entry.Name()
		if strings.HasPrefix(name, ".flowsk-") || !strings.HasSuffix(strings.ToLower(name), markdownExt) {
			continue
		}
		stem := name[:len(name)-len(markdownExt)]
		parsed, parseErr := uuid.Parse(stem)
		if parseErr != nil || parsed == uuid.Nil {
			out.MalformedRelKeys = append(out.MalformedRelKeys, wsSubdir+"/"+name)
			continue
		}
		out.ValidIDs = append(out.ValidIDs, parsed)
	}

	slices.SortFunc(out.ValidIDs, func(a, b uuid.UUID) int {
		return strings.Compare(a.String(), b.String())
	})
	slices.Sort(out.MalformedRelKeys)
	return out, nil
}

func (s *FileStore) removeConfinedRelativeFile(ctx context.Context, op, baseDir, relKey string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	if s == nil || baseDir == "" {
		return errs.New(errs.ErrPreconditionFailed, op, "markdown file store is not initialized")
	}
	trimmed := strings.TrimSpace(relKey)
	if trimmed == "" || !strings.HasSuffix(strings.ToLower(trimmed), markdownExt) {
		return errs.Validation(op, "relative markdown key must end with .md")
	}
	if filepath.IsAbs(trimmed) || strings.Contains(trimmed, `\`) || strings.Contains(trimmed, "..") {
		return errs.Validation(op, "relative markdown key must not contain path traversal segments")
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 || strings.TrimSpace(parts[1]) == "" {
		return errs.Validation(op, "relative markdown key must be scoped to <workspace_id>/<file>.md")
	}
	wsID, parseErr := uuid.Parse(parts[0])
	if parseErr != nil || wsID == uuid.Nil {
		return errs.Validation(op, "relative markdown key must begin with a valid workspace UUID")
	}
	wsDir := filepath.Join(baseDir, wsID.String())
	target := filepath.Join(wsDir, parts[1])
	if !isStrictDescendant(wsDir, target) {
		return errs.Validation(op, "relative markdown key escaped workspace collection directory")
	}
	if err := os.Remove(target); err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("%s: remove orphan markdown file: %w", op, err)
	}
	return nil
}

func isStrictDescendant(baseDir, candidate string) bool {
	rel, err := filepath.Rel(filepath.Clean(baseDir), filepath.Clean(candidate))
	if err != nil {
		return false
	}
	return rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}
