// File service.go defines the pure domain persistence/mdstore ports and
// application Service coordinating peer inspection, canonical fingerprinting,
// snapshot export, and atomic full-mirror import with dry-run rollback safety.
package sync

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

var errDryRunRollback = errors.New("sync dry-run rollback sentinel")

// RepoImportOutcome captures the pre- and post-import SQL snapshots observed
// inside the atomic target transaction.
type RepoImportOutcome struct {
	// TargetInstanceID is the target node's permanent immutable UUID.
	TargetInstanceID uuid.UUID

	// TargetBefore is the target scope's SQL state immediately prior to replacement.
	TargetBefore InstanceSnapshot

	// TargetAfter is the target scope's SQL state immediately after replacement.
	TargetAfter InstanceSnapshot

	// ScopeWorkspaceIDs lists every workspace UUID touched inside target/source scope
	// so mdstore mirror cleanup accurately prunes replaced workspaces in scoped syncs.
	ScopeWorkspaceIDs []uuid.UUID
}

// Repository defines relational database operations required for peer sync
// inspection, export, and atomic full-mirror replacement across SQLite and PostgreSQL.
type Repository interface {
	// GetInstanceInfo ensures and retrieves the node's permanent instance_metadata
	// alongside SQL entity counts (optionally scoped to workspaceSlug).
	GetInstanceInfo(ctx context.Context, workspaceSlug string) (InstanceInfo, error)

	// ExportSnapshot exports a consistent snapshot of all 12 mirrored SQL tables
	// (optionally restricted to workspaceSlug when non-empty).
	ExportSnapshot(ctx context.Context, workspaceSlug string) (InstanceSnapshot, error)

	// ImportSnapshot atomically mirrors source's 12 relational tables onto the target
	// inside the caller's enclosing transaction scope, updates peer sync provenance
	// without modifying target instance_id, and records one local audit log entry.
	ImportSnapshot(ctx context.Context, scope tx.Scope, source InstanceSnapshot, opts ImportOptions) (RepoImportOutcome, error)
}

// MarkdownSyncStore abstracts host-local extended Markdown storage (`$FLOWSK_HOME`)
// for listing and atomically mirroring project and task `.md` documents.
type MarkdownSyncStore interface {
	// ListAllWorkspaceDocs reads all valid `<workspace_id>/<entity_id>.md` files
	// from `projects/` and `tasks/`, optionally filtered to workspaceFilter.
	ListAllWorkspaceDocs(ctx context.Context, workspaceFilter *uuid.UUID) (projectDocs []DocRecord, taskDocs []DocRecord, err error)

	// MirrorWorkspaceDocs writes/updates desired Markdown files and removes stale
	// `.md` files inside the mirrored workspace scope.
	MirrorWorkspaceDocs(ctx context.Context, fullMirror bool, scopeWorkspaceIDs []uuid.UUID, projectDocs []DocRecord, taskDocs []DocRecord) error
}

// Service defines peer-to-peer sync operations exposed to CLI and ConnectRPC handlers.
type Service interface {
	// GetInstanceInfo returns permanent node identity, sync provenance, and counts.
	GetInstanceInfo(ctx context.Context, workspaceSlug string) (InstanceInfo, error)

	// GetSyncFingerprint computes a deterministic cross-dialect SHA-256 fingerprint
	// and entity count summary for the full instance or requested workspaceSlug.
	GetSyncFingerprint(ctx context.Context, workspaceSlug string) (SyncFingerprint, error)

	// ExportSnapshot exports a canonicalized, fingerprinted snapshot across all 12
	// relational tables and mdstore Markdown documents.
	ExportSnapshot(ctx context.Context, workspaceSlug string) (InstanceSnapshot, error)

	// ImportSnapshot validates source, rejects self-sync, atomically mirrors SQL
	// inside one transaction (rolling back cleanly when opts.DryRun is true),
	// mirrors mdstore files strictly after SQL commit, and returns diff/fingerprint metrics.
	ImportSnapshot(ctx context.Context, source InstanceSnapshot, opts ImportOptions) (ImportResult, error)
}

// ServiceImpl implements Service over a dialect Repository, tx.Manager, and
// optional MarkdownSyncStore.
type ServiceImpl struct {
	repo          Repository
	txMgr         tx.Manager
	mdStore       MarkdownSyncStore
	serverVersion string
}

// Compile-time check ensuring *ServiceImpl satisfies Service.
var _ Service = (*ServiceImpl)(nil)

// NewService constructs a sync ServiceImpl. mdStore may be nil when Markdown
// resource storage is disabled in isolated DB-only tests.
func NewService(repo Repository, txMgr tx.Manager, mdStore MarkdownSyncStore, serverVersion string) *ServiceImpl {
	return &ServiceImpl{
		repo:          repo,
		txMgr:         txMgr,
		mdStore:       mdStore,
		serverVersion: strings.TrimSpace(serverVersion),
	}
}

// GetInstanceInfo retrieves permanent instance identity, latest sync provenance,
// and combined SQL + mdstore entity counts.
func (s *ServiceImpl) GetInstanceInfo(ctx context.Context, workspaceSlug string) (InstanceInfo, error) {
	const op = "sync.Service.GetInstanceInfo"
	if err := checkContext(ctx, op); err != nil {
		return InstanceInfo{}, err
	}
	if s == nil || s.repo == nil {
		return InstanceInfo{}, errs.New(errs.ErrPreconditionFailed, op, "sync repository is not initialized")
	}
	slug, err := sanitizeWorkspaceSlug(op, workspaceSlug)
	if err != nil {
		return InstanceInfo{}, err
	}

	info, err := s.repo.GetInstanceInfo(ctx, slug)
	if err != nil {
		return InstanceInfo{}, err
	}
	if info.ServerVersion == "" {
		info.ServerVersion = s.serverVersion
	}
	if s.mdStore != nil {
		pDocs, tDocs, docErr := s.mdStore.ListAllWorkspaceDocs(ctx, info.ScopedWorkspaceID)
		if docErr != nil {
			return InstanceInfo{}, docErr
		}
		info.Counts.ProjectDocs = int64(len(pDocs))
		info.Counts.TaskDocs = int64(len(tDocs))
	}
	return info, nil
}

// GetSyncFingerprint exports the requested scope and computes its deterministic
// cross-dialect SHA-256 fingerprint and entity counts.
func (s *ServiceImpl) GetSyncFingerprint(ctx context.Context, workspaceSlug string) (SyncFingerprint, error) {
	const op = "sync.Service.GetSyncFingerprint"
	snap, err := s.exportNormalized(ctx, op, workspaceSlug)
	if err != nil {
		return SyncFingerprint{}, err
	}
	return SyncFingerprint{
		InstanceID:        snap.InstanceID,
		WorkspaceSlug:     snap.WorkspaceSlug,
		FingerprintSHA256: snap.FingerprintSHA256,
		Counts:            snap.Counts,
		GeneratedAt:       time.Now().UTC(),
	}, nil
}

// ExportSnapshot exports a normalized, fingerprinted InstanceSnapshot across all
// 12 SQL tables and mdstore Markdown files.
func (s *ServiceImpl) ExportSnapshot(ctx context.Context, workspaceSlug string) (InstanceSnapshot, error) {
	const op = "sync.Service.ExportSnapshot"
	return s.exportNormalized(ctx, op, workspaceSlug)
}

func (s *ServiceImpl) exportNormalized(ctx context.Context, op, workspaceSlug string) (InstanceSnapshot, error) {
	if err := checkContext(ctx, op); err != nil {
		return InstanceSnapshot{}, err
	}
	if s == nil || s.repo == nil {
		return InstanceSnapshot{}, errs.New(errs.ErrPreconditionFailed, op, "sync repository is not initialized")
	}
	slug, err := sanitizeWorkspaceSlug(op, workspaceSlug)
	if err != nil {
		return InstanceSnapshot{}, err
	}

	snap, err := s.repo.ExportSnapshot(ctx, slug)
	if err != nil {
		return InstanceSnapshot{}, err
	}
	if s.mdStore != nil {
		var wsFilter *uuid.UUID
		if slug != "" {
			if len(snap.Workspaces) == 0 {
				return InstanceSnapshot{}, errs.New(errs.ErrNotFound, op, "workspace not found")
			}
			wsID := snap.Workspaces[0].ID
			wsFilter = &wsID
		}
		pDocs, tDocs, docErr := s.mdStore.ListAllWorkspaceDocs(ctx, wsFilter)
		if docErr != nil {
			return InstanceSnapshot{}, docErr
		}
		snap.ProjectDocs = pDocs
		snap.TaskDocs = tDocs
	}
	if snap.ExportedAt.IsZero() {
		snap.ExportedAt = time.Now().UTC()
	}
	snap.WorkspaceSlug = slug
	return NormalizeSnapshot(snap), nil
}

// ImportSnapshot validates source, rejects self-sync, executes atomic SQL mirror
// replacement inside one transaction (rolling back cleanly on DryRun), mirrors
// mdstore files strictly after SQL commit, and returns diff + fingerprint metrics.
func (s *ServiceImpl) ImportSnapshot(ctx context.Context, source InstanceSnapshot, opts ImportOptions) (ImportResult, error) {
	const op = "sync.Service.ImportSnapshot"
	if err := checkContext(ctx, op); err != nil {
		return ImportResult{}, err
	}
	if s == nil || s.repo == nil || s.txMgr == nil {
		return ImportResult{}, errs.New(errs.ErrPreconditionFailed, op, "sync service is not initialized")
	}

	slug, err := sanitizeWorkspaceSlug(op, opts.WorkspaceSlug)
	if err != nil {
		return ImportResult{}, err
	}
	opts.WorkspaceSlug = slug

	if err := validateSourceSnapshot(op, source); err != nil {
		return ImportResult{}, err
	}

	// Ensure permanent target instance_id exists BEFORE opening a write transaction
	// so SQLite never re-acquires its single-writer semaphore inside WithTransaction.
	targetInfo, err := s.repo.GetInstanceInfo(ctx, "")
	if err != nil {
		return ImportResult{}, err
	}
	if targetInfo.InstanceID == uuid.Nil {
		return ImportResult{}, errs.New(errs.ErrPreconditionFailed, op, "target instance_id is not initialized")
	}
	if source.InstanceID == targetInfo.InstanceID {
		return ImportResult{}, errs.Validation(op, "cannot sync an instance with itself", errs.FieldViolation{
			Field:       "snapshot.instance_id",
			Description: "source instance_id matches target instance_id",
		})
	}

	filtered := source.Clone()
	if slug != "" {
		var filterErr error
		filtered, filterErr = filterSnapshotByWorkspaceSlug(op, filtered, slug)
		if filterErr != nil {
			return ImportResult{}, filterErr
		}
	}

	normalizedSource := NormalizeSnapshot(filtered)
	if strings.TrimSpace(source.FingerprintSHA256) != "" && strings.TrimSpace(source.WorkspaceSlug) == slug {
		if !strings.EqualFold(strings.TrimSpace(source.FingerprintSHA256), normalizedSource.FingerprintSHA256) {
			return ImportResult{}, errs.Validation(op, "source snapshot fingerprint_sha256 mismatch", errs.FieldViolation{
				Field:       "snapshot.fingerprint_sha256",
				Description: "provided fingerprint_sha256 does not match canonical snapshot digest",
			})
		}
	}

	var (
		outcome      RepoImportOutcome
		beforeSnap   InstanceSnapshot
		afterSnap    InstanceSnapshot
		diff         SyncDiffSummary
		applied      bool
		rolledBackDR bool
	)

	txErr := s.txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		var impErr error
		outcome, impErr = s.repo.ImportSnapshot(txCtx, scope, normalizedSource, opts)
		if impErr != nil {
			return impErr
		}

		beforeWithDocs := outcome.TargetBefore.Clone()
		if s.mdStore != nil {
			pDocs, tDocs, docErr := s.loadBeforeDocs(txCtx, slug, outcome.TargetBefore.Workspaces)
			if docErr != nil {
				return docErr
			}
			beforeWithDocs.ProjectDocs = pDocs
			beforeWithDocs.TaskDocs = tDocs
		}
		beforeSnap = NormalizeSnapshot(beforeWithDocs)
		diff = ComputeDiff(normalizedSource, beforeSnap)

		afterWithDocs := outcome.TargetAfter.Clone()
		afterWithDocs.ProjectDocs = normalizedSource.ProjectDocs
		afterWithDocs.TaskDocs = normalizedSource.TaskDocs
		afterSnap = NormalizeSnapshot(afterWithDocs)

		if opts.DryRun {
			rolledBackDR = true
			return errDryRunRollback
		}
		return nil
	})
	if txErr != nil {
		if !errors.Is(txErr, errDryRunRollback) || !rolledBackDR {
			return ImportResult{}, txErr
		}
	} else {
		applied = true
		if s.mdStore != nil {
			if err := s.mdStore.MirrorWorkspaceDocs(
				ctx,
				slug == "",
				outcome.ScopeWorkspaceIDs,
				normalizedSource.ProjectDocs,
				normalizedSource.TaskDocs,
			); err != nil {
				return ImportResult{}, err
			}
		}
	}

	return ImportResult{
		TargetInstanceID:              targetInfo.InstanceID,
		SourceInstanceID:              normalizedSource.InstanceID,
		SourceFingerprintSHA256:       normalizedSource.FingerprintSHA256,
		TargetFingerprintBeforeSHA256: beforeSnap.FingerprintSHA256,
		TargetFingerprintAfterSHA256:  afterSnap.FingerprintSHA256,
		Diff:                          diff,
		DryRun:                        opts.DryRun,
		Applied:                       applied,
		ImportedAt:                    time.Now().UTC(),
	}, nil
}

func (s *ServiceImpl) loadBeforeDocs(ctx context.Context, slug string, targetWorkspaces []WorkspaceRow) ([]DocRecord, []DocRecord, error) {
	if slug == "" {
		return s.mdStore.ListAllWorkspaceDocs(ctx, nil)
	}
	var allP, allT []DocRecord
	for _, ws := range targetWorkspaces {
		wsID := ws.ID
		pDocs, tDocs, err := s.mdStore.ListAllWorkspaceDocs(ctx, &wsID)
		if err != nil {
			return nil, nil, err
		}
		allP = append(allP, pDocs...)
		allT = append(allT, tDocs...)
	}
	return allP, allT, nil
}

func checkContext(ctx context.Context, op string) error {
	if ctx == nil {
		return errs.Validation(op, "request context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

func sanitizeWorkspaceSlug(op, raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	if len(trimmed) > 64 || strings.ContainsAny(trimmed, `/\`) || strings.Contains(trimmed, "..") {
		return "", errs.Validation(op, "invalid workspace_slug", errs.FieldViolation{
			Field:       "workspace_slug",
			Description: "workspace_slug must be a valid slug up to 64 characters without path separators",
		})
	}
	return trimmed, nil
}

func filterSnapshotByWorkspaceSlug(op string, snap InstanceSnapshot, slug string) (InstanceSnapshot, error) {
	var matched *WorkspaceRow
	for i := range snap.Workspaces {
		ws := snap.Workspaces[i]
		if ws.Slug == slug && ws.DeletedAt == nil {
			copyWS := ws
			matched = &copyWS
			break
		}
	}
	if matched == nil {
		for i := range snap.Workspaces {
			ws := snap.Workspaces[i]
			if ws.Slug == slug {
				copyWS := ws
				matched = &copyWS
				break
			}
		}
	}
	if matched == nil {
		return InstanceSnapshot{}, errs.New(errs.ErrNotFound, op, fmt.Sprintf("workspace %q not found in source snapshot", slug))
	}

	wsID := matched.ID
	out := InstanceSnapshot{
		InstanceID:    snap.InstanceID,
		WorkspaceSlug: slug,
		ExportedAt:    snap.ExportedAt,
		Workspaces:    []WorkspaceRow{*matched},
	}
	for _, r := range snap.Actors {
		if r.WorkspaceID == wsID {
			out.Actors = append(out.Actors, r)
		}
	}
	for _, r := range snap.Projects {
		if r.WorkspaceID == wsID {
			out.Projects = append(out.Projects, r)
		}
	}
	for _, r := range snap.ProjectBindings {
		if r.WorkspaceID == wsID {
			out.ProjectBindings = append(out.ProjectBindings, r)
		}
	}
	for _, r := range snap.WorkflowStates {
		if r.WorkspaceID == wsID {
			out.WorkflowStates = append(out.WorkflowStates, r)
		}
	}
	for _, r := range snap.Labels {
		if r.WorkspaceID == wsID {
			out.Labels = append(out.Labels, r)
		}
	}
	for _, r := range snap.Objectives {
		if r.WorkspaceID == wsID {
			out.Objectives = append(out.Objectives, r)
		}
	}
	for _, r := range snap.Tasks {
		if r.WorkspaceID == wsID {
			out.Tasks = append(out.Tasks, r)
		}
	}
	for _, r := range snap.TaskLabels {
		if r.WorkspaceID == wsID {
			out.TaskLabels = append(out.TaskLabels, r)
		}
	}
	for _, r := range snap.TaskRelations {
		if r.WorkspaceID == wsID {
			out.TaskRelations = append(out.TaskRelations, r)
		}
	}
	for _, r := range snap.TaskComments {
		if r.WorkspaceID == wsID {
			out.TaskComments = append(out.TaskComments, r)
		}
	}
	for _, r := range snap.Questions {
		if r.WorkspaceID == wsID {
			out.Questions = append(out.Questions, r)
		}
	}
	for _, r := range snap.QuestionTasks {
		if r.WorkspaceID == wsID {
			out.QuestionTasks = append(out.QuestionTasks, r)
		}
	}
	for _, d := range snap.ProjectDocs {
		if d.WorkspaceID == wsID {
			out.ProjectDocs = append(out.ProjectDocs, d)
		}
	}
	for _, d := range snap.TaskDocs {
		if d.WorkspaceID == wsID {
			out.TaskDocs = append(out.TaskDocs, d)
		}
	}
	return out, nil
}

func validateSourceSnapshot(op string, source InstanceSnapshot) error {
	if source.InstanceID == uuid.Nil {
		return errs.Validation(op, "source instance_id is required", errs.FieldViolation{
			Field:       "snapshot.instance_id",
			Description: "instance_id must be a non-nil UUID",
		})
	}

	totalEntities := source.ComputeCounts().TotalSQL()
	if totalEntities > MaxSnapshotEntities {
		return errs.Validation(op, "snapshot exceeds maximum entity limit", errs.FieldViolation{
			Field:       "snapshot",
			Description: fmt.Sprintf("total relational entities (%d) exceeds limit (%d)", totalEntities, MaxSnapshotEntities),
		})
	}

	var totalDocBytes int64
	for i, d := range source.ProjectDocs {
		totalDocBytes += int64(len(d.Content))
		if err := validateDocRecord(op, "project_docs", i, d); err != nil {
			return err
		}
	}
	for i, d := range source.TaskDocs {
		totalDocBytes += int64(len(d.Content))
		if err := validateDocRecord(op, "task_docs", i, d); err != nil {
			return err
		}
	}
	if totalDocBytes > MaxSnapshotMarkdownBytes {
		return errs.Validation(op, "snapshot markdown payload exceeds size limit", errs.FieldViolation{
			Field:       "snapshot",
			Description: fmt.Sprintf("total markdown bytes (%d) exceeds limit (%d)", totalDocBytes, MaxSnapshotMarkdownBytes),
		})
	}

	if err := validateDocDuplicates(op, "project_docs", source.ProjectDocs); err != nil {
		return err
	}
	if err := validateDocDuplicates(op, "task_docs", source.TaskDocs); err != nil {
		return err
	}

	return validateRelationalRows(op, source)
}

func validateDocRecord(op, field string, idx int, d DocRecord) error {
	if d.WorkspaceID == uuid.Nil {
		return errs.Validation(op, "invalid workspace_id in markdown document", errs.FieldViolation{
			Field:       fmt.Sprintf("%s[%d].workspace_id", field, idx),
			Description: "workspace_id must be a non-nil UUID",
		})
	}
	if d.EntityID == uuid.Nil {
		return errs.Validation(op, "invalid entity_id in markdown document", errs.FieldViolation{
			Field:       fmt.Sprintf("%s[%d].entity_id", field, idx),
			Description: "entity_id must be a non-nil UUID",
		})
	}
	if trimmed := strings.ToLower(strings.TrimSpace(d.SHA256)); trimmed != "" && trimmed != ComputeSHA256Hex(d.Content) {
		return errs.Validation(op, "markdown document sha256 checksum mismatch", errs.FieldViolation{
			Field:       fmt.Sprintf("%s[%d].sha256", field, idx),
			Description: "sha256 does not match UTF-8 content",
		})
	}
	return nil
}

func validateDocDuplicates(op, field string, docs []DocRecord) error {
	type docKey struct{ ws, entity uuid.UUID }
	seen := make(map[docKey]struct{}, len(docs))
	for i, d := range docs {
		k := docKey{ws: d.WorkspaceID, entity: d.EntityID}
		if _, exists := seen[k]; exists {
			return errs.Validation(op, "duplicate markdown document key in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("%s[%d]", field, i),
				Description: "duplicate (workspace_id, entity_id)",
			})
		}
		seen[k] = struct{}{}
	}
	return nil
}

func validateRelationalRows(op string, s InstanceSnapshot) error {
	wsSeen := make(map[uuid.UUID]struct{}, len(s.Workspaces))
	for i, r := range s.Workspaces {
		if r.ID == uuid.Nil || strings.TrimSpace(r.Slug) == "" || strings.TrimSpace(r.Name) == "" {
			return errs.Validation(op, "invalid workspace row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("workspaces[%d]", i),
				Description: "id, slug, and name must be non-empty",
			})
		}
		if _, dup := wsSeen[r.ID]; dup {
			return errs.Validation(op, "duplicate workspace id in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("workspaces[%d].id", i),
				Description: "duplicate primary key",
			})
		}
		wsSeen[r.ID] = struct{}{}
	}

	actorSeen := make(map[uuid.UUID]struct{}, len(s.Actors))
	for i, r := range s.Actors {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || strings.TrimSpace(r.Handle) == "" || strings.TrimSpace(r.DisplayName) == "" {
			return errs.Validation(op, "invalid actor row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("actors[%d]", i),
				Description: "id, workspace_id, handle, and display_name are required",
			})
		}
		if r.Kind != "human" && r.Kind != "agent" {
			return errs.Validation(op, "invalid actor kind in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("actors[%d].kind", i),
				Description: "kind must be human or agent",
			})
		}
		if _, dup := actorSeen[r.ID]; dup {
			return errs.Validation(op, "duplicate actor id in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("actors[%d].id", i),
				Description: "duplicate primary key",
			})
		}
		actorSeen[r.ID] = struct{}{}
	}

	projSeen := make(map[uuid.UUID]struct{}, len(s.Projects))
	for i, r := range s.Projects {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || strings.TrimSpace(r.KeyPrefix) == "" ||
			strings.TrimSpace(r.Slug) == "" || strings.TrimSpace(r.Name) == "" || strings.TrimSpace(r.Status) == "" || r.IssueCounter < 0 {
			return errs.Validation(op, "invalid project row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("projects[%d]", i),
				Description: "id, workspace_id, key_prefix, slug, name, status, and non-negative issue_counter are required",
			})
		}
		if _, dup := projSeen[r.ID]; dup {
			return errs.Validation(op, "duplicate project id in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("projects[%d].id", i),
				Description: "duplicate primary key",
			})
		}
		projSeen[r.ID] = struct{}{}
	}

	for i, r := range s.ProjectBindings {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || r.ParentProjectID == uuid.Nil || r.ChildProjectID == uuid.Nil || r.ParentProjectID == r.ChildProjectID {
			return errs.Validation(op, "invalid project_binding row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("project_bindings[%d]", i),
				Description: "valid distinct parent_project_id and child_project_id are required",
			})
		}
	}

	for i, r := range s.WorkflowStates {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || r.ProjectID == uuid.Nil || strings.TrimSpace(r.Name) == "" {
			return errs.Validation(op, "invalid workflow_state row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("workflow_states[%d]", i),
				Description: "id, workspace_id, project_id, and name are required",
			})
		}
		switch r.Category {
		case "triage", "backlog", "unstarted", "started", "completed", "canceled":
		default:
			return errs.Validation(op, "invalid workflow_state category in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("workflow_states[%d].category", i),
				Description: "unsupported workflow state category",
			})
		}
	}

	for i, r := range s.Labels {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || strings.TrimSpace(r.Name) == "" {
			return errs.Validation(op, "invalid label row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("labels[%d]", i),
				Description: "id, workspace_id, and name are required",
			})
		}
	}

	for i, r := range s.Objectives {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || r.ProjectID == uuid.Nil || strings.TrimSpace(r.Title) == "" || strings.TrimSpace(r.Status) == "" {
			return errs.Validation(op, "invalid objective row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("objectives[%d]", i),
				Description: "id, workspace_id, project_id, title, and status are required",
			})
		}
		if r.ParentObjectiveID != nil && *r.ParentObjectiveID == r.ID {
			return errs.Validation(op, "self-parenting objective in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("objectives[%d].parent_objective_id", i),
				Description: "parent_objective_id must differ from id",
			})
		}
		switch r.Kind {
		case "milestone", "cycle", "goal":
		default:
			return errs.Validation(op, "invalid objective kind in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("objectives[%d].kind", i),
				Description: "kind must be milestone, cycle, or goal",
			})
		}
	}

	for i, r := range s.Tasks {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || r.ProjectID == uuid.Nil || r.StateID == uuid.Nil ||
			r.SequenceNumber < 1 || strings.TrimSpace(r.Identifier) == "" || strings.TrimSpace(r.Title) == "" ||
			r.Priority < 0 || r.Priority > 4 || (r.EstimatePoints != nil && *r.EstimatePoints < 0) {
			return errs.Validation(op, "invalid task row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("tasks[%d]", i),
				Description: "required task fields or bounds failed validation",
			})
		}
		if r.ParentTaskID != nil && *r.ParentTaskID == r.ID {
			return errs.Validation(op, "self-parenting task in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("tasks[%d].parent_task_id", i),
				Description: "parent_task_id must differ from id",
			})
		}
		switch r.Kind {
		case "task", "bug", "feature", "issue", "epic":
		default:
			return errs.Validation(op, "invalid task kind in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("tasks[%d].kind", i),
				Description: "kind must be task, bug, feature, issue, or epic",
			})
		}
		if r.ExternalURL != nil {
			if _, v := task.NormalizeExternalURL(*r.ExternalURL); v != nil {
				return errs.Validation(op, "invalid task external_url in snapshot", errs.FieldViolation{
					Field:       fmt.Sprintf("tasks[%d].external_url", i),
					Description: v.Description,
				})
			}
		}
		if r.ExternalProvider != nil {
			if _, v := task.NormalizeExternalProvider(*r.ExternalProvider); v != nil {
				return errs.Validation(op, "invalid task external_provider in snapshot", errs.FieldViolation{
					Field:       fmt.Sprintf("tasks[%d].external_provider", i),
					Description: v.Description,
				})
			}
		}
	}

	for i, r := range s.TaskLabels {
		if r.WorkspaceID == uuid.Nil || r.TaskID == uuid.Nil || r.LabelID == uuid.Nil {
			return errs.Validation(op, "invalid task_label row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("task_labels[%d]", i),
				Description: "workspace_id, task_id, and label_id are required",
			})
		}
	}

	for i, r := range s.TaskRelations {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || r.SourceTaskID == uuid.Nil || r.TargetTaskID == uuid.Nil || r.SourceTaskID == r.TargetTaskID {
			return errs.Validation(op, "invalid task_relation row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("task_relations[%d]", i),
				Description: "distinct non-nil source_task_id and target_task_id are required",
			})
		}
		switch r.RelationType {
		case "blocks", "duplicates", "relates_to":
		default:
			return errs.Validation(op, "invalid task_relation type in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("task_relations[%d].relation_type", i),
				Description: "relation_type must be blocks, duplicates, or relates_to",
			})
		}
	}

	for i, r := range s.TaskComments {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || r.TaskID == uuid.Nil || r.AuthorActorID == uuid.Nil || strings.TrimSpace(r.Body) == "" {
			return errs.Validation(op, "invalid task_comment row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("task_comments[%d]", i),
				Description: "id, workspace_id, task_id, author_actor_id, and body are required",
			})
		}
		switch r.Kind {
		case "comment", "blocker_report", "handoff", "resolution":
		default:
			return errs.Validation(op, "invalid task_comment kind in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("task_comments[%d].kind", i),
				Description: "kind must be comment, blocker_report, handoff, or resolution",
			})
		}
	}

	for i, r := range s.Questions {
		if r.ID == uuid.Nil || r.WorkspaceID == uuid.Nil || r.ProjectID == uuid.Nil || r.SequenceNumber < 1 ||
			strings.TrimSpace(r.Identifier) == "" || strings.TrimSpace(r.Title) == "" || r.PriorityRank < 0 || r.PriorityRank > 4 {
			return errs.Validation(op, "invalid question row in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("questions[%d]", i),
				Description: "required question fields or bounds failed validation",
			})
		}
		switch r.Status {
		case "open", "submitted", "answered", "dismissed":
		default:
			return errs.Validation(op, "invalid question status in snapshot", errs.FieldViolation{
				Field:       fmt.Sprintf("questions[%d].status", i),
				Description: "status must be open, submitted, answered, or dismissed",
			})
		}
	}
	return nil
}
