// File local.go implements the in-process local SQLite/PostgreSQL engine and
// wires all domain services, the Cloudflare Code Mode JavaScript sandbox, and
// automatic first-run workspace/actor bootstrap for standalone CLI & server use.
package app

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/clickup"
	"github.com/mindmain/flowsk/internal/adapter/codemode"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/db/postgres"
	"github.com/mindmain/flowsk/internal/adapter/db/sqlite"
	"github.com/mindmain/flowsk/internal/adapter/mdstore"
	"github.com/mindmain/flowsk/internal/adapter/volume"
	"github.com/mindmain/flowsk/internal/adapter/webhookhttp"
	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/domain/audit"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/gitref"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/webhook"
	"github.com/mindmain/flowsk/internal/domain/workspace"
	"github.com/mindmain/flowsk/internal/language"
	"github.com/mindmain/flowsk/internal/transport/connectrpc/languagehandler"
)

// localEngine bundles an initialized DatabaseAdapter together with all resolved
// pure domain services and the Cloudflare Code Mode JavaScript engine.
type localEngine struct {
	adapter       db.DatabaseAdapter
	instanceID    uuid.UUID
	workspaceRepo workspace.Repository
	projectRepo   project.Repository
	objectiveRepo objective.Repository
	taskRepo      task.Repository
	questionRepo  question.Repository
	trackerRepo   tracker.Repository
	webhookRepo   webhook.Repository
	auditRepo     audit.Repository

	workspaceSvc      workspace.Service
	projectSvc        project.Service
	objectiveSvc      objective.Service
	taskSvc           task.Service
	questionSvc       question.Service
	trackerRegistry   *tracker.Registry
	trackerSvc        tracker.Service
	webhookSvc        webhook.Service
	webhookDispatcher *webhook.Dispatcher
	webhookOutboxHook *webhook.OutboxHook
	auditSvc          audit.Service
	codeMode     *codemode.Engine
	guideProv    language.GuideProvider
	mdStore      *mdstore.FileStore

	customMu     sync.RWMutex
	customStates map[uuid.UUID][]cli.WorkflowStateView
	customLabels map[uuid.UUID][]cli.LabelView
}

type projectDocBridge struct {
	repo project.Repository
}

func (b *projectDocBridge) ListProjectDocs(ctx context.Context, workspaceID uuid.UUID) ([]task.ProjectDocEntry, error) {
	items, err := b.repo.List(ctx, project.ListProjectsFilter{
		WorkspaceID: workspaceID,
		Limit:       1000,
	})
	if err != nil {
		return nil, err
	}
	out := make([]task.ProjectDocEntry, 0, len(items))
	for _, p := range items {
		out = append(out, task.ProjectDocEntry{
			ID:             p.ID,
			KeyPrefix:      p.KeyPrefix,
			HasMarkdownDoc: p.HasMarkdownDoc,
		})
	}
	return out, nil
}

func (b *projectDocBridge) ClearProjectMarkdownFlag(ctx context.Context, scope tx.Scope, workspaceID, projectID uuid.UUID) error {
	_, err := b.repo.WithScope(scope).SetHasMarkdownDoc(ctx, workspaceID, projectID, false)
	return err
}

type localSnapshotManager struct {
	vol           *volume.Adapter
	adapter       db.DatabaseAdapter
	beforeRestore func() error
}

func (m *localSnapshotManager) CreateSnapshot(ctx context.Context, label string) (volume.SnapshotMetadata, error) {
	return m.vol.Snapshots().CreateSnapshot(ctx, label)
}

func (m *localSnapshotManager) ListSnapshots(ctx context.Context) ([]volume.SnapshotMetadata, error) {
	return m.vol.Snapshots().ListSnapshots(ctx)
}

func (m *localSnapshotManager) VerifySnapshot(ctx context.Context, snapshotID string) (volume.SnapshotVerification, error) {
	return m.vol.Snapshots().VerifySnapshot(ctx, snapshotID)
}

func (m *localSnapshotManager) RestoreSnapshot(ctx context.Context, snapshotID string) (volume.SnapshotRestoreResult, error) {
	return m.vol.Snapshots().RestoreSnapshot(ctx, snapshotID)
}

func (m *localSnapshotManager) PruneSnapshots(ctx context.Context, keepLatest int) (int, error) {
	return m.vol.Snapshots().PruneSnapshots(ctx, keepLatest)
}

func (m *localSnapshotManager) BeforeRestore(_ context.Context) error {
	var errsOut []error
	if m.beforeRestore != nil {
		if err := m.beforeRestore(); err != nil {
			errsOut = append(errsOut, err)
		}
	}
	if m.adapter != nil {
		if err := m.adapter.Close(); err != nil {
			errsOut = append(errsOut, err)
		}
	}
	return errors.Join(errsOut...)
}

func newSQLiteEngine(ctx context.Context, filePath string, autoMigrate bool) (*localEngine, error) {
	return newSQLiteEngineWithEvict(ctx, filePath, autoMigrate, nil)
}

func newSQLiteEngineWithEvict(ctx context.Context, filePath string, autoMigrate bool, onBeforeRestore func() error) (*localEngine, error) {
	mdRoot := ""
	if filePath != ":memory:" && !strings.HasPrefix(filePath, "file::memory:") && !strings.Contains(filePath, "mode=memory") {
		mdRoot = filepath.Dir(filePath)
		if err := os.MkdirAll(mdRoot, 0o750); err != nil {
			return nil, fmt.Errorf("create flowsk data directory: %w", err)
		}
	}
	adapter, err := sqlite.NewAdapter(sqlite.Config{
		FilePath:         filePath,
		EnableWAL:        true,
		ForeignKeys:      true,
		BusyTimeout:      5 * time.Second,
		Synchronous:      sqlite.SynchronousNormal,
		MaxReadOpenConns: 8,
	})
	if err != nil {
		return nil, err
	}
	var snapMgr codemode.SnapshotManager
	if mdRoot != "" {
		if vol, volErr := volume.NewSharedVolumeAdapterWithDB(mdRoot, filePath); volErr == nil {
			_, _ = vol.EnsureLayout(ctx)
			snapMgr = &localSnapshotManager{
				vol:           vol,
				adapter:       adapter,
				beforeRestore: onBeforeRestore,
			}
		}
	}
	return buildEngineFromAdapter(ctx, adapter, autoMigrate, mdRoot, snapMgr)
}

func newPostgresEngine(ctx context.Context, dsn string, autoMigrate bool) (*localEngine, error) {
	adapter, err := postgres.NewAdapter(postgres.Config{
		DSN: dsn,
	})
	if err != nil {
		return nil, err
	}
	mdRoot := strings.TrimSpace(os.Getenv("FLOWSK_VOLUME_DIR"))
	if mdRoot == "" {
		mdRoot, _ = cli.DefaultDataDir()
	}
	return buildEngineFromAdapter(ctx, adapter, autoMigrate, mdRoot, nil)
}

func buildEngineFromAdapter(ctx context.Context, adapter db.DatabaseAdapter, autoMigrate bool, mdRoot string, snapMgr codemode.SnapshotManager) (*localEngine, error) {
	if autoMigrate {
		if _, err := adapter.Migrations().Up(ctx); err != nil {
			_ = adapter.Close()
			return nil, fmt.Errorf("apply embedded database migrations: %w", err)
		}
	}

	var instanceID uuid.UUID
	if instRepo := adapter.InstanceRepository(); instRepo != nil {
		if autoMigrate {
			meta, instErr := instRepo.EnsureInstanceID(ctx)
			if instErr != nil {
				_ = adapter.Close()
				return nil, fmt.Errorf("ensure instance metadata: %w", instErr)
			}
			instanceID = meta.InstanceID
		} else if meta, instErr := instRepo.GetInstanceMetadata(ctx); instErr == nil {
			instanceID = meta.InstanceID
		}
	}

	txMgr := adapter.TxManager()
	wsRepo := adapter.WorkspaceRepository()
	projRepo := adapter.ProjectRepository()
	objRepo := adapter.ObjectiveRepository()
	taskRepo := adapter.TaskRepository()
	qRepo := adapter.QuestionRepository()
	trkRepo := adapter.TrackerRepository()
	whRepo := adapter.WebhookRepository()
	auditRepo := adapter.AuditRepository()

	keyAlloc := task.KeyAllocatorFunc(func(allocCtx context.Context, scope tx.Scope, wsID, projID uuid.UUID) (string, error) {
		prefix, seq, seqErr := projRepo.WithScope(scope).NextTaskSequence(allocCtx, wsID, projID)
		if seqErr != nil {
			return "", seqErr
		}
		return fmt.Sprintf("%s-%d", prefix, seq), nil
	})

	var mdFileStore *mdstore.FileStore
	if strings.TrimSpace(mdRoot) != "" {
		if fsStore, fsErr := mdstore.NewFileStore(mdRoot); fsErr == nil {
			mdFileStore = fsStore
		}
	}

	projSvc := project.NewService(projRepo, txMgr)
	taskSvc := task.NewServiceWithKeyAllocator(taskRepo, txMgr, keyAlloc)
	if mdFileStore != nil {
		projSvc = projSvc.WithMarkdownStore(mdFileStore)
		taskSvc = taskSvc.WithMarkdownResources(mdFileStore, &projectDocBridge{repo: projRepo})
	}
	qSvc := question.NewService(qRepo, txMgr)
	trkLocks := tracker.NewBindingLocks()
	trkRegistry := tracker.NewRegistry(clickup.NewClient(clickup.Config{}))
	trkSvc := tracker.NewService(trkRepo, taskSvc, projSvc, txMgr, trkRegistry).WithBindingLocks(trkLocks).WithQuestionService(qSvc)
	whPoster := webhookhttp.NewPoster(nil)
	whSvc := webhook.NewService(whRepo, txMgr, whPoster, instanceID)
	whDispatcher := webhook.NewDispatcher(whRepo, whPoster, webhook.DispatcherConfig{})
	// Standalone CLI / stdio MCP processes do not run a long-lived background loop,
	// so drain newly enqueued deliveries within a bounded 5s post-commit window.
	// Server mode (`flowsk serve` / `flowsk ui`) swaps this to non-blocking Wake().
	whOutboxHook := webhook.NewOutboxHook(whRepo, instanceID, func(_ int) {
		drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = whDispatcher.DispatchOnce(drainCtx)
	})
	whSvc.SetWakeCallback(func() {
		drainCtx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_, _ = whDispatcher.DispatchOnce(drainCtx)
	})
	if setter, ok := adapter.(db.CommitHookSetter); ok {
		setter.SetCommitHook(whOutboxHook)
	}

	eng := &localEngine{
		adapter:           adapter,
		instanceID:        instanceID,
		workspaceRepo:     wsRepo,
		projectRepo:       projRepo,
		objectiveRepo:     objRepo,
		taskRepo:          taskRepo,
		questionRepo:      qRepo,
		trackerRepo:       trkRepo,
		webhookRepo:       whRepo,
		auditRepo:         auditRepo,
		workspaceSvc:      workspace.NewService(wsRepo, txMgr),
		projectSvc:        projSvc,
		objectiveSvc:      objective.NewService(objRepo, txMgr),
		taskSvc:           taskSvc,
		questionSvc:       qSvc,
		trackerRegistry:   trkRegistry,
		trackerSvc:        trkSvc,
		webhookSvc:        whSvc,
		webhookDispatcher: whDispatcher,
		webhookOutboxHook: whOutboxHook,
		auditSvc:          audit.NewService(auditRepo, txMgr),
		codeMode: codemode.NewEngine(codemode.Dependencies{
			TxManager:       txMgr,
			ProjectRepo:     projRepo,
			ObjectiveRepo:   objRepo,
			TaskRepo:        taskRepo,
			QuestionRepo:    qRepo,
			TrackerRepo:     trkRepo,
			WebhookRepo:     whRepo,
			TrackerRegistry: trkRegistry,
			TrackerLocks:    trkLocks,
			KeyAllocator:    keyAlloc,
			MarkdownStore:   mdFileStore,
			SnapshotManager: snapMgr,
		}),
		guideProv:    language.NewGuideProvider(),
		mdStore:      mdFileStore,
		customStates: make(map[uuid.UUID][]cli.WorkflowStateView),
		customLabels: make(map[uuid.UUID][]cli.LabelView),
	}

	// Ensure default workspace exists out-of-the-box so first-time users never
	// need manual workspace creation commands before creating projects/tasks.
	if autoMigrate {
		_, _, _ = eng.ensureWorkspaceAndActor(ctx, "default", "", "")
	}

	return eng, nil
}

// WorkspaceService satisfies connectrpc handler ServicesDependencies.
func (e *localEngine) WorkspaceService() workspace.Service { return e.workspaceSvc }

// ProjectService satisfies connectrpc handler ServicesDependencies.
func (e *localEngine) ProjectService() project.Service { return e.projectSvc }

// ObjectiveService satisfies connectrpc handler ServicesDependencies.
func (e *localEngine) ObjectiveService() objective.Service { return e.objectiveSvc }

// TaskService satisfies connectrpc handler ServicesDependencies.
func (e *localEngine) TaskService() task.Service { return e.taskSvc }

// QuestionService satisfies connectrpc handler ServicesDependencies.
func (e *localEngine) QuestionService() question.Service { return e.questionSvc }

// TrackerService satisfies trackerhandler ServicesDependencies.
func (e *localEngine) TrackerService() tracker.Service { return e.trackerSvc }

// WebhookService satisfies webhookhandler ServicesDependencies.
func (e *localEngine) WebhookService() webhook.Service { return e.webhookSvc }

func (e *localEngine) resolveTrackerPollerActor(ctx context.Context, workspaceID uuid.UUID) (authctx.Identity, error) {
	if e == nil || e.workspaceRepo == nil || e.adapter == nil {
		return authctx.Identity{}, errs.New(errs.ErrNotImplemented, "app.localEngine.resolveTrackerPollerActor", "workspace repository is not configured")
	}
	actorID := deterministicUUID("actor", workspaceID.String(), "tracker-sync")
	ident := authctx.Identity{
		WorkspaceID: workspaceID,
		ActorID:     actorID,
		Kind:        authctx.ActorKindAgent,
		Handle:      "tracker-sync",
	}
	if err := e.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		return e.workspaceRepo.WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
			WorkspaceID: workspaceID,
			ActorID:     actorID,
			Kind:        authctx.ActorKindAgent,
			Handle:      "tracker-sync",
			DisplayName: "External Tracker Sync",
			Role:        workspace.MemberRoleContributor,
			CreatedAt:   time.Now().UTC(),
		})
	}); err != nil {
		return authctx.Identity{}, err
	}
	return ident, nil
}

// AuditService satisfies connectrpc handler ServicesDependencies.
func (e *localEngine) AuditService() audit.Service { return e.auditSvc }

// CodeExecutor satisfies languagehandler ServicesDependencies.
func (e *localEngine) CodeExecutor() languagehandler.CodeExecutor { return e.codeMode }

// GuideProvider satisfies languagehandler ServicesDependencies.
func (e *localEngine) GuideProvider() language.GuideProvider { return e.guideProv }

// InstanceID returns the permanent immutable UUID of this Flowsk database instance.
func (e *localEngine) InstanceID() uuid.UUID {
	if e == nil {
		return uuid.Nil
	}
	return e.instanceID
}

// ensureWorkspaceAndActor resolves a workspace by UUID or slug (auto-creating
// "default" when absent) and ensures the caller's actor handle is enrolled in
// that workspace, returning an authenticated context ready for domain calls.
func (e *localEngine) ensureWorkspaceAndActor(
	ctx context.Context,
	workspaceRef, rawHandle, rawKind string,
) (context.Context, workspace.Workspace, authctx.Identity) {
	wsRef := strings.TrimSpace(workspaceRef)
	if wsRef == "" {
		wsRef = "default"
	}

	handle := sanitizeActorHandle(rawHandle)
	kind := classifyActorKind(rawKind, handle)

	var ws workspace.Workspace
	var err error
	if parsedWS, parseErr := uuid.Parse(wsRef); parseErr == nil && parsedWS != uuid.Nil {
		ws, err = e.workspaceRepo.GetByID(ctx, parsedWS)
	} else {
		ws, err = e.workspaceRepo.GetBySlug(ctx, strings.ToLower(wsRef))
	}

	if err != nil && errors.Is(err, errs.ErrNotFound) && strings.EqualFold(wsRef, "default") {
		defaultWSID := deterministicUUID("workspace", "default")
		bootActorID := deterministicUUID("actor", defaultWSID.String(), handle)
		_ = e.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
			wsCandidate := workspace.Workspace{
				ID:                     defaultWSID,
				Slug:                   "default",
				Name:                   "Default Workspace",
				Description:            "Auto-provisioned local Flowsk workspace",
				DefaultLeaseTTLSeconds: 1800,
			}
			if createErr := e.workspaceRepo.WithScope(scope).Create(txCtx, wsCandidate); createErr != nil && !errors.Is(createErr, errs.ErrConflict) {
				return createErr
			}
			return e.workspaceRepo.WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
				WorkspaceID: defaultWSID,
				ActorID:     bootActorID,
				Kind:        kind,
				Handle:      handle,
				DisplayName: handle,
				Role:        workspace.MemberRoleOwner,
				CreatedAt:   time.Now().UTC(),
			})
		})
		ws, _ = e.workspaceRepo.GetBySlug(ctx, "default")
	}

	if ws.ID == uuid.Nil {
		return ctx, workspace.Workspace{}, authctx.Identity{}
	}

	actorID := deterministicUUID("actor", ws.ID.String(), handle)
	if members, listErr := e.workspaceRepo.ListMembers(ctx, ws.ID); listErr == nil {
		found := false
		for _, m := range members {
			if strings.EqualFold(m.Handle, handle) {
				actorID = m.ActorID
				if m.Kind.Valid() && rawKind == "" {
					kind = m.Kind
				}
				found = true
				break
			}
		}
		if !found {
			_ = e.adapter.TxManager().WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
				return e.workspaceRepo.WithScope(scope).UpsertMember(txCtx, workspace.WorkspaceMember{
					WorkspaceID: ws.ID,
					ActorID:     actorID,
					Kind:        kind,
					Handle:      handle,
					DisplayName: handle,
					Role:        workspace.MemberRoleOwner,
					CreatedAt:   time.Now().UTC(),
				})
			})
		}
	}

	id := authctx.Identity{
		WorkspaceID: ws.ID,
		ActorID:     actorID,
		Kind:        kind,
		Handle:      handle,
	}
	return authctx.WithIdentity(ctx, id), ws, id
}

// resolveReadOnlyStreamIdentity resolves an existing workspace by UUID or slug
// and constructs an authenticated Identity for read-only SSE streams without
// enrolling unknown query-string handles as Workspace Owners in the database.
func (e *localEngine) resolveReadOnlyStreamIdentity(
	ctx context.Context,
	workspaceRef, rawHandle, rawKind string,
) (workspace.Workspace, authctx.Identity, error) {
	wsRef := strings.TrimSpace(workspaceRef)
	if wsRef == "" {
		wsRef = "default"
	}

	var (
		ws  workspace.Workspace
		err error
	)
	if parsedWS, parseErr := uuid.Parse(wsRef); parseErr == nil && parsedWS != uuid.Nil {
		ws, err = e.workspaceRepo.GetByID(ctx, parsedWS)
	} else {
		ws, err = e.workspaceRepo.GetBySlug(ctx, strings.ToLower(wsRef))
	}
	if err != nil || ws.ID == uuid.Nil {
		return workspace.Workspace{}, authctx.Identity{}, errs.New(errs.ErrUnauthenticated, "app.StreamAuth", "workspace could not be resolved")
	}

	handle := sanitizeActorHandle(rawHandle)
	kind := classifyActorKind(rawKind, handle)
	actorID := deterministicUUID("actor", ws.ID.String(), handle)
	if members, listErr := e.workspaceRepo.ListMembers(ctx, ws.ID); listErr == nil {
		for _, m := range members {
			if strings.EqualFold(m.Handle, handle) {
				actorID = m.ActorID
				if m.Kind.Valid() && rawKind == "" {
					kind = m.Kind
				}
				break
			}
		}
	}

	return ws, authctx.Identity{
		WorkspaceID: ws.ID,
		ActorID:     actorID,
		Kind:        kind,
		Handle:      handle,
	}, nil
}

func (e *localEngine) resolveProject(ctx context.Context, workspaceID uuid.UUID, projectRef string) (project.Project, error) {
	ref := strings.TrimSpace(projectRef)
	if ref == "" {
		return project.Project{}, errs.Validation("app.resolveProject", "project identifier is required")
	}
	if id, err := uuid.Parse(ref); err == nil && id != uuid.Nil {
		return e.projectSvc.GetProject(ctx, workspaceID, id)
	}
	if p, err := e.projectSvc.GetProjectBySlug(ctx, workspaceID, strings.ToLower(ref)); err == nil {
		return p, nil
	}
	projects, err := e.projectSvc.ListProjects(ctx, project.ListProjectsFilter{
		WorkspaceID: workspaceID,
		Limit:       200,
	})
	if err != nil {
		return project.Project{}, err
	}
	for _, p := range projects {
		if strings.EqualFold(p.KeyPrefix, ref) || strings.EqualFold(p.Slug, ref) {
			return p, nil
		}
	}
	return project.Project{}, errs.New(errs.ErrNotFound, "app.resolveProject", fmt.Sprintf("project %q not found in workspace", ref))
}

func (e *localEngine) resolveObjective(ctx context.Context, workspaceID, projectID uuid.UUID, objRef string) (objective.Objective, error) {
	ref := strings.TrimSpace(objRef)
	if ref == "" {
		return objective.Objective{}, errs.Validation("app.resolveObjective", "objective identifier is required")
	}
	if id, err := uuid.Parse(ref); err == nil && id != uuid.Nil {
		return e.objectiveSvc.GetObjective(ctx, workspaceID, id)
	}
	if projectID != uuid.Nil {
		if o, err := e.objectiveSvc.GetObjectiveBySlug(ctx, workspaceID, projectID, strings.ToLower(ref)); err == nil {
			return o, nil
		}
	}
	items, err := e.objectiveSvc.ListObjectives(ctx, objective.ListObjectivesFilter{
		WorkspaceID: workspaceID,
		ProjectID:   projectID,
		Limit:       200,
	})
	if err != nil {
		return objective.Objective{}, err
	}
	for _, o := range items {
		if strings.EqualFold(o.Slug, ref) || strings.EqualFold(o.Title, ref) {
			return o, nil
		}
	}
	return objective.Objective{}, errs.New(errs.ErrNotFound, "app.resolveObjective", fmt.Sprintf("objective %q not found", ref))
}

func (e *localEngine) resolveTask(ctx context.Context, workspaceID uuid.UUID, taskRef string) (task.Task, error) {
	return e.resolveTaskInProject(ctx, workspaceID, uuid.Nil, taskRef)
}

func (e *localEngine) resolveTaskInProject(ctx context.Context, workspaceID, projectID uuid.UUID, taskRef string) (task.Task, error) {
	ref := strings.TrimSpace(taskRef)
	if ref == "" {
		return task.Task{}, errs.Validation("app.resolveTask", "task identifier is required")
	}
	if id, err := uuid.Parse(ref); err == nil && id != uuid.Nil {
		return e.taskSvc.GetTask(ctx, workspaceID, id)
	}
	if t, err := e.taskSvc.GetTaskByKey(ctx, workspaceID, strings.ToUpper(ref)); err == nil {
		return t, nil
	}
	if projectID != uuid.Nil {
		if t, extErr := e.taskSvc.GetTaskByExternalID(ctx, workspaceID, projectID, ref); extErr == nil {
			return t, nil
		}
	}
	return e.taskSvc.GetTaskByKey(ctx, workspaceID, strings.ToUpper(ref))
}

func slugifyIdentifier(raw string) string {
	lower := strings.ToLower(strings.TrimSpace(raw))
	var b strings.Builder
	prevDash := false
	for _, r := range lower {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
			prevDash = false
		} else if b.Len() > 0 && !prevDash {
			b.WriteByte('-')
			prevDash = true
		}
		if b.Len() >= 60 {
			break
		}
	}
	res := strings.Trim(b.String(), "-")
	if len(res) < 2 {
		return "item-" + uuid.NewString()[:6]
	}
	return res
}

func normalizeKeyPrefix(raw string) string {
	var b strings.Builder
	for _, r := range strings.ToUpper(strings.TrimSpace(raw)) {
		if (r >= 'A' && r <= 'Z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		}
		if b.Len() >= 10 {
			break
		}
	}
	res := b.String()
	if len(res) > 0 && res[0] >= '0' && res[0] <= '9' {
		res = "P" + res
	}
	if len(res) < 2 {
		return "PRJ"
	}
	return res
}

func resolveCLIBranchFilter(branch string, allBranches, unbranchedOnly bool) (effBranch string, effUnbranched bool) {
	if allBranches {
		return "", false
	}
	if unbranchedOnly {
		return "", true
	}
	switch strings.ToLower(strings.TrimSpace(branch)) {
	case "", "all", "*":
		return "", false
	case "none", "unassigned", "empty", "unbranched":
		return "", true
	default:
		return gitref.EffectiveFilter(branch), false
	}
}

func resolveCLIBranchFilterWithQuery(branch string, allBranches, unbranchedOnly bool, parsedQ language.SearchQuery) (effBranch string, effUnbranched bool) {
	if parsedQ.AllBranches {
		return "", false
	}
	if parsedQ.UnbranchedOnly {
		return "", true
	}
	if parsedQ.Branch != "" {
		return gitref.EffectiveFilter(parsedQ.Branch), false
	}
	return resolveCLIBranchFilter(branch, allBranches, unbranchedOnly)
}

func resolveCLIUpdateBranch(op string, branch *string, clearBranch bool) (*string, error) {
	if clearBranch {
		if branch != nil && strings.TrimSpace(*branch) != "" {
			return nil, errs.Validation(op, "cannot specify both git_branch and clear_git_branch", errs.FieldViolation{
				Field:       "clear_git_branch",
				Description: "clear_git_branch cannot be combined with a non-empty git_branch",
			})
		}
		empty := ""
		return &empty, nil
	}
	if branch != nil {
		trimmed := strings.TrimSpace(*branch)
		return &trimmed, nil
	}
	return nil, nil
}

func remoteBranchFilterPtr(branch string, allBranches, unbranchedOnly bool) *string {
	effBranch, effUnbranched := resolveCLIBranchFilter(branch, allBranches, unbranchedOnly)
	if effUnbranched {
		none := "none"
		return &none
	}
	if effBranch != "" {
		return &effBranch
	}
	return nil
}

func applyRemoteBranchUpdate(op string, branch *string, clearBranch bool, dstBranch **string, dstClear *bool) error {
	if clearBranch {
		if branch != nil && strings.TrimSpace(*branch) != "" {
			return errs.Validation(op, "cannot specify both git_branch and clear_git_branch", errs.FieldViolation{
				Field:       "clear_git_branch",
				Description: "clear_git_branch cannot be combined with a non-empty git_branch",
			})
		}
		*dstClear = true
		return nil
	}
	if branch != nil {
		trimmed := strings.TrimSpace(*branch)
		if trimmed == "" {
			*dstClear = true
		} else {
			*dstBranch = &trimmed
		}
	}
	return nil
}

func mapCLIPriorityToDomain(cliPrio int) task.Priority {
	switch cliPrio {
	case 0:
		return task.PriorityNone
	case 1:
		return task.PriorityUrgent
	case 2:
		return task.PriorityHigh
	case 3:
		return task.PriorityMedium
	case 4:
		return task.PriorityLow
	default:
		return task.PriorityMedium
	}
}

func mapDomainPriorityToCLI(p task.Priority) int {
	if p >= task.PriorityNone && p <= task.PriorityLow {
		return int(p)
	}
	return int(task.PriorityMedium)
}

func parseCLIWorkflowStatus(raw string) task.Status {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "backlog", "triage":
		return task.StatusBacklog
	case "ready", "todo", "unstarted", "":
		return task.StatusReady
	case "in_progress", "in progress", "started", "doing":
		return task.StatusInProgress
	case "in_review", "in review", "review", "qa":
		return task.StatusInReview
	case "blocked":
		return task.StatusBlocked
	case "done", "completed", "complete":
		return task.StatusDone
	case "canceled", "cancelled":
		return task.StatusCancelled
	case "archived", "archive":
		return task.StatusArchived
	default:
		return task.StatusReady
	}
}

func displayWorkflowStateName(st task.Status) string {
	switch st {
	case task.StatusBacklog:
		return "Backlog"
	case task.StatusReady:
		return "Todo"
	case task.StatusInProgress:
		return "In Progress"
	case task.StatusInReview:
		return "In Review"
	case task.StatusBlocked:
		return "Blocked"
	case task.StatusDone:
		return "Done"
	case task.StatusCancelled:
		return "Canceled"
	case task.StatusArchived:
		return "Archived"
	default:
		return string(st)
	}
}

func canonicalCategoryForStatus(st task.Status) string {
	switch st {
	case task.StatusBacklog:
		return "backlog"
	case task.StatusReady:
		return "todo"
	case task.StatusInProgress:
		return "in_progress"
	case task.StatusInReview:
		return "review"
	case task.StatusBlocked:
		return "blocked"
	case task.StatusDone:
		return "done"
	case task.StatusCancelled:
		return "canceled"
	case task.StatusArchived:
		return "archived"
	default:
		return "todo"
	}
}

// =============================================================================
// Dual-Mode Dispatch & Local Implementations (`cli.*Client`)
// =============================================================================

func (c *dualModeClient) CreateWorkspace(ctx context.Context, in cli.CreateWorkspaceInput) (cli.WorkspaceView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCreateWorkspace(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WorkspaceView{}, err
	}
	handle := sanitizeActorHandle(firstNonEmpty(in.Actor, opts.Actor))
	bootID := deterministicUUID("actor", "create-ws", handle)
	authCtx := authctx.WithIdentity(ctx, authctx.Identity{
		WorkspaceID: uuid.New(),
		ActorID:     bootID,
		Kind:        classifyActorKind("", handle),
		Handle:      handle,
	})
	name := strings.TrimSpace(in.Name)
	if name == "" {
		name = in.Slug
	}
	ws, err := eng.workspaceSvc.CreateWorkspace(authCtx, workspace.CreateWorkspaceInput{
		Slug:        strings.ToLower(strings.TrimSpace(in.Slug)),
		Name:        name,
		Description: in.Description,
	})
	if err != nil {
		return cli.WorkspaceView{}, err
	}
	return toWorkspaceView(ws), nil
}

func (c *dualModeClient) ListWorkspaces(ctx context.Context, in cli.ListWorkspacesInput) (cli.WorkspaceListResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListWorkspaces(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WorkspaceListResult{}, err
	}
	authCtx, _, _ := eng.ensureWorkspaceAndActor(ctx, opts.Workspace, opts.Actor, "")
	items, err := eng.workspaceSvc.ListWorkspaces(authCtx)
	if err != nil {
		return cli.WorkspaceListResult{}, err
	}
	views := make([]cli.WorkspaceView, 0, len(items))
	for _, ws := range items {
		views = append(views, toWorkspaceView(ws))
	}
	return cli.WorkspaceListResult{Items: views}, nil
}

func (c *dualModeClient) GetWorkspace(ctx context.Context, workspaceRef string) (cli.WorkspaceView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteGetWorkspace(ctx, opts, workspaceRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WorkspaceView{}, err
	}
	ref := firstNonEmpty(workspaceRef, opts.Workspace, "default")
	_, ws, _ := eng.ensureWorkspaceAndActor(ctx, ref, opts.Actor, "")
	if ws.ID == uuid.Nil {
		return cli.WorkspaceView{}, errs.New(errs.ErrNotFound, "app.GetWorkspace", fmt.Sprintf("workspace %q not found", ref))
	}
	return toWorkspaceView(ws), nil
}

func (c *dualModeClient) RegisterActor(ctx context.Context, in cli.RegisterActorInput) (cli.ActorView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteRegisterActor(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ActorView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	if ws.ID == uuid.Nil {
		return cli.ActorView{}, errs.New(errs.ErrNotFound, "app.RegisterActor", "workspace not found")
	}
	handle := sanitizeActorHandle(in.Handle)
	kind := classifyActorKind(in.Kind, handle)
	display := firstNonEmpty(in.DisplayName, handle)
	role := workspace.MemberRoleContributor
	switch strings.ToLower(strings.TrimSpace(in.Role)) {
	case "owner", "lead":
		role = workspace.MemberRoleOwner
	case "maintainer":
		role = workspace.MemberRoleMaintainer
	case "reader":
		role = workspace.MemberRoleReader
	}
	member, err := eng.workspaceSvc.UpsertMember(authCtx, workspace.UpsertMemberInput{
		WorkspaceID: ws.ID,
		ActorID:     deterministicUUID("actor", ws.ID.String(), handle),
		Kind:        kind,
		Handle:      handle,
		DisplayName: display,
		Role:        role,
	})
	if err != nil {
		return cli.ActorView{}, err
	}
	return cli.ActorView{
		ID:          member.ActorID.String(),
		WorkspaceID: ws.ID.String(),
		Handle:      member.Handle,
		DisplayName: member.DisplayName,
		Kind:        string(member.Kind),
		Model:       in.Model,
		Role:        string(member.Role),
		CreatedAt:   member.CreatedAt,
	}, nil
}

func (c *dualModeClient) ListActors(ctx context.Context, in cli.ListActorsInput) (cli.ActorListResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListActors(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ActorListResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	if ws.ID == uuid.Nil {
		return cli.ActorListResult{}, errs.New(errs.ErrNotFound, "app.ListActors", "workspace not found")
	}
	members, err := eng.workspaceSvc.ListMembers(authCtx, ws.ID)
	if err != nil {
		return cli.ActorListResult{}, err
	}
	kindFilter := strings.ToLower(strings.TrimSpace(in.Kind))
	var out []cli.ActorView
	for _, m := range members {
		if kindFilter != "" && string(m.Kind) != kindFilter {
			continue
		}
		out = append(out, cli.ActorView{
			ID:          m.ActorID.String(),
			WorkspaceID: ws.ID.String(),
			Handle:      m.Handle,
			DisplayName: m.DisplayName,
			Kind:        string(m.Kind),
			Role:        string(m.Role),
			CreatedAt:   m.CreatedAt,
		})
	}
	return cli.ActorListResult{Items: out}, nil
}

func (c *dualModeClient) CreateProject(ctx context.Context, in cli.CreateProjectInput) (cli.ProjectView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCreateProject(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ProjectView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	if ws.ID == uuid.Nil {
		return cli.ProjectView{}, errs.New(errs.ErrNotFound, "app.CreateProject", "workspace not found")
	}
	keyPrefix := normalizeKeyPrefix(in.Key)
	slug := slugifyIdentifier(in.Key)
	name := firstNonEmpty(in.Name, keyPrefix)
	p, err := eng.projectSvc.CreateProject(authCtx, project.CreateProjectInput{
		WorkspaceID: ws.ID,
		Slug:        slug,
		KeyPrefix:   keyPrefix,
		Name:        name,
		Description: in.Description,
	})
	if err != nil {
		return cli.ProjectView{}, err
	}
	return toProjectView(p), nil
}

func (c *dualModeClient) ListProjects(ctx context.Context, in cli.ListProjectsInput) (cli.ProjectListResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListProjects(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ProjectListResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	if ws.ID == uuid.Nil {
		return cli.ProjectListResult{}, errs.New(errs.ErrNotFound, "app.ListProjects", "workspace not found")
	}
	items, err := eng.projectSvc.ListProjects(authCtx, project.ListProjectsFilter{
		WorkspaceID: ws.ID,
		Limit:       int32(max(1, in.Limit)),
	})
	if err != nil {
		return cli.ProjectListResult{}, err
	}
	var out []cli.ProjectView
	for _, p := range items {
		if !in.IncludeArchived && p.Status == project.StatusArchived {
			continue
		}
		out = append(out, toProjectView(p))
	}
	return cli.ProjectListResult{Items: out}, nil
}

func (c *dualModeClient) GetProject(ctx context.Context, workspaceRef, projectRef string) (cli.ProjectView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteGetProject(ctx, opts, workspaceRef, projectRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ProjectView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	p, err := eng.resolveProject(authCtx, ws.ID, projectRef)
	if err != nil {
		return cli.ProjectView{}, err
	}
	return toProjectView(p), nil
}

func (c *dualModeClient) UpdateProject(ctx context.Context, in cli.UpdateProjectInput) (cli.ProjectView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteUpdateProject(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ProjectView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.ProjectView{}, err
	}
	updated, err := eng.projectSvc.UpdateProject(authCtx, project.UpdateProjectInput{
		WorkspaceID: ws.ID,
		ProjectID:   target.ID,
		Name:        in.Name,
		Description: in.Description,
	})
	if err != nil {
		return cli.ProjectView{}, err
	}
	return toProjectView(updated), nil
}

func (c *dualModeClient) ArchiveProject(ctx context.Context, in cli.ArchiveProjectInput) (cli.ProjectView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteArchiveProject(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ProjectView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.ProjectView{}, err
	}
	st := project.StatusArchived
	updated, err := eng.projectSvc.UpdateProject(authCtx, project.UpdateProjectInput{
		WorkspaceID: ws.ID,
		ProjectID:   target.ID,
		Status:      &st,
	})
	if err != nil {
		return cli.ProjectView{}, err
	}
	return toProjectView(updated), nil
}

func (c *dualModeClient) DeleteProject(ctx context.Context, in cli.DeleteProjectInput) (cli.DeleteProjectResultView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteDeleteProject(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.DeleteProjectResultView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.DeleteProjectResultView{}, err
	}
	if err := eng.projectSvc.DeleteProject(authCtx, ws.ID, target.ID); err != nil {
		return cli.DeleteProjectResultView{}, err
	}
	return cli.DeleteProjectResultView{
		WorkspaceID:      ws.ID.String(),
		DeletedProjectID: target.ID.String(),
		DeletedKey:       target.KeyPrefix,
	}, nil
}

func (c *dualModeClient) BindSubproject(ctx context.Context, in cli.BindSubprojectInput) (cli.ProjectBindingView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteBindSubproject(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ProjectBindingView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	parent, err := eng.resolveProject(authCtx, ws.ID, in.ParentProject)
	if err != nil {
		return cli.ProjectBindingView{}, err
	}
	child, err := eng.resolveProject(authCtx, ws.ID, in.ChildProject)
	if err != nil {
		return cli.ProjectBindingView{}, err
	}
	bound, err := eng.projectSvc.BindSubproject(authCtx, project.BindSubprojectInput{
		WorkspaceID:     ws.ID,
		ParentProjectID: parent.ID,
		ChildProjectID:  child.ID,
		ScopeSubpath:    in.ScopeSubpath,
	})
	if err != nil {
		return cli.ProjectBindingView{}, err
	}
	return cli.ProjectBindingView{
		ID:              bound.ID.String(),
		WorkspaceID:     bound.WorkspaceID.String(),
		ParentProjectID: bound.ParentProjectID.String(),
		ParentKey:       parent.KeyPrefix,
		ChildProjectID:  bound.ChildProjectID.String(),
		ChildKey:        child.KeyPrefix,
		ScopeSubpath:    bound.ScopeSubpath,
		CreatedAt:       bound.CreatedAt,
	}, nil
}

func (c *dualModeClient) UnbindSubproject(ctx context.Context, in cli.UnbindSubprojectInput) (cli.UnbindSubprojectResultView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteUnbindSubproject(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.UnbindSubprojectResultView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	parent, err := eng.resolveProject(authCtx, ws.ID, in.ParentProject)
	if err != nil {
		return cli.UnbindSubprojectResultView{}, err
	}
	child, err := eng.resolveProject(authCtx, ws.ID, in.ChildProject)
	if err != nil {
		return cli.UnbindSubprojectResultView{}, err
	}
	removed, err := eng.projectSvc.UnbindSubproject(authCtx, project.UnbindSubprojectInput{
		WorkspaceID:     ws.ID,
		ParentProjectID: parent.ID,
		ChildProjectID:  child.ID,
	})
	if err != nil {
		return cli.UnbindSubprojectResultView{}, err
	}
	return cli.UnbindSubprojectResultView{
		ParentProject: parent.KeyPrefix,
		ChildProject:  child.KeyPrefix,
		Removed:       removed,
	}, nil
}

func (c *dualModeClient) ListProjectBindings(ctx context.Context, in cli.ListProjectBindingsInput) ([]cli.ProjectBindingView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListProjectBindings(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return nil, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	if ws.ID == uuid.Nil {
		return nil, nil
	}
	filter := project.ListBindingsFilter{WorkspaceID: ws.ID}
	if strings.TrimSpace(in.ParentProject) != "" {
		p, pErr := eng.resolveProject(authCtx, ws.ID, in.ParentProject)
		if pErr != nil {
			return nil, pErr
		}
		filter.ParentProjectID = &p.ID
	}
	if strings.TrimSpace(in.ChildProject) != "" {
		ch, cErr := eng.resolveProject(authCtx, ws.ID, in.ChildProject)
		if cErr != nil {
			return nil, cErr
		}
		filter.ChildProjectID = &ch.ID
	}
	bindings, err := eng.projectSvc.ListBindings(authCtx, filter)
	if err != nil {
		return nil, err
	}
	allProjects, _ := eng.projectSvc.ListProjects(authCtx, project.ListProjectsFilter{
		WorkspaceID: ws.ID,
		Limit:       200,
	})
	keyByID := make(map[uuid.UUID]string, len(allProjects))
	for _, p := range allProjects {
		keyByID[p.ID] = p.KeyPrefix
	}
	out := make([]cli.ProjectBindingView, 0, len(bindings))
	for _, b := range bindings {
		out = append(out, cli.ProjectBindingView{
			ID:              b.ID.String(),
			WorkspaceID:     b.WorkspaceID.String(),
			ParentProjectID: b.ParentProjectID.String(),
			ParentKey:       keyByID[b.ParentProjectID],
			ChildProjectID:  b.ChildProjectID.String(),
			ChildKey:        keyByID[b.ChildProjectID],
			ScopeSubpath:    b.ScopeSubpath,
			CreatedAt:       b.CreatedAt,
		})
	}
	return out, nil
}

func (c *dualModeClient) ListStates(ctx context.Context, workspaceRef, projectRef string) ([]cli.WorkflowStateView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListStates(ctx, opts, workspaceRef, projectRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return nil, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	proj, err := eng.resolveProject(authCtx, ws.ID, projectRef)
	if err != nil {
		return nil, err
	}
	if boardSvc, ok := eng.projectSvc.(project.BoardMetadataService); ok {
		persisted, listErr := boardSvc.ListWorkflowStates(authCtx, ws.ID, proj.ID)
		if listErr != nil {
			return nil, listErr
		}
		if len(persisted) > 0 {
			out := make([]cli.WorkflowStateView, 0, len(persisted))
			for _, st := range persisted {
				out = append(out, cli.WorkflowStateView{
					ID:        st.ID.String(),
					ProjectID: proj.ID.String(),
					Name:      st.Name,
					Category:  st.Category,
					Position:  int(st.Position),
					Color:     st.ColorHex,
				})
			}
			sort.Slice(out, func(i, j int) bool { return out[i].Position < out[j].Position })
			return out, nil
		}
	}
	base := defaultCLIWorkflowStates(proj.ID.String())
	eng.customMu.RLock()
	extra := append([]cli.WorkflowStateView(nil), eng.customStates[proj.ID]...)
	eng.customMu.RUnlock()
	out := append(base, extra...)
	sort.Slice(out, func(i, j int) bool { return out[i].Position < out[j].Position })
	return out, nil
}

func normalizeCLIStateCategory(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "todo", "ready":
		return "unstarted"
	case "in_progress", "in-progress", "review", "in_review", "in-review", "blocked":
		return "started"
	case "done":
		return "completed"
	case "cancelled":
		return "canceled"
	default:
		return strings.TrimSpace(raw)
	}
}

func (c *dualModeClient) CreateState(ctx context.Context, in cli.CreateStateInput) (cli.WorkflowStateView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCreateState(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WorkflowStateView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.WorkflowStateView{}, err
	}
	if boardSvc, ok := eng.projectSvc.(project.BoardMetadataService); ok {
		saved, createErr := boardSvc.CreateWorkflowState(authCtx, project.CreateWorkflowStateInput{
			WorkspaceID: ws.ID,
			ProjectID:   proj.ID,
			Name:        in.Name,
			Category:    normalizeCLIStateCategory(in.Category),
			ColorHex:    in.Color,
			Position:    int32(in.Position),
		})
		if createErr != nil {
			return cli.WorkflowStateView{}, createErr
		}
		return cli.WorkflowStateView{
			ID:        saved.ID.String(),
			ProjectID: proj.ID.String(),
			Name:      saved.Name,
			Category:  saved.Category,
			Position:  int(saved.Position),
			Color:     saved.ColorHex,
		}, nil
	}
	st := cli.WorkflowStateView{
		ID:        uuid.NewString(),
		ProjectID: proj.ID.String(),
		Name:      in.Name,
		Category:  in.Category,
		Position:  in.Position,
		Color:     in.Color,
	}
	eng.customMu.Lock()
	eng.customStates[proj.ID] = append(eng.customStates[proj.ID], st)
	eng.customMu.Unlock()
	return st, nil
}

func (c *dualModeClient) ListLabels(ctx context.Context, workspaceRef, projectRef string) ([]cli.LabelView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListLabels(ctx, opts, workspaceRef, projectRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return nil, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	proj, err := eng.resolveProject(authCtx, ws.ID, projectRef)
	if err != nil {
		return nil, err
	}
	if boardSvc, ok := eng.projectSvc.(project.BoardMetadataService); ok {
		labels, listErr := boardSvc.ListLabels(authCtx, ws.ID, proj.ID)
		if listErr != nil {
			return nil, listErr
		}
		out := make([]cli.LabelView, 0, len(labels))
		for _, lbl := range labels {
			out = append(out, cli.LabelView{
				ID:          lbl.ID.String(),
				ProjectID:   proj.ID.String(),
				Name:        lbl.Name,
				Color:       lbl.ColorHex,
				Description: lbl.Description,
			})
		}
		sort.Slice(out, func(i, j int) bool {
			return strings.ToLower(out[i].Name) < strings.ToLower(out[j].Name)
		})
		return out, nil
	}
	eng.customMu.RLock()
	out := append([]cli.LabelView(nil), eng.customLabels[proj.ID]...)
	eng.customMu.RUnlock()
	return out, nil
}

func (c *dualModeClient) CreateLabel(ctx context.Context, in cli.CreateLabelInput) (cli.LabelView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCreateLabel(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.LabelView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.LabelView{}, err
	}
	if boardSvc, ok := eng.projectSvc.(project.BoardMetadataService); ok {
		saved, createErr := boardSvc.CreateLabel(authCtx, project.CreateProjectLabelInput{
			WorkspaceID: ws.ID,
			ProjectID:   proj.ID,
			Name:        in.Name,
			ColorHex:    in.Color,
			Description: in.Description,
		})
		if createErr != nil {
			return cli.LabelView{}, createErr
		}
		return cli.LabelView{
			ID:          saved.ID.String(),
			ProjectID:   proj.ID.String(),
			Name:        saved.Name,
			Color:       saved.ColorHex,
			Description: saved.Description,
		}, nil
	}
	lbl := cli.LabelView{
		ID:          uuid.NewString(),
		ProjectID:   proj.ID.String(),
		Name:        in.Name,
		Color:       in.Color,
		Description: in.Description,
	}
	eng.customMu.Lock()
	eng.customLabels[proj.ID] = append(eng.customLabels[proj.ID], lbl)
	eng.customMu.Unlock()
	return lbl, nil
}

func (c *dualModeClient) CreateObjective(ctx context.Context, in cli.CreateObjectiveInput) (cli.ObjectiveView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCreateObjective(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	var targetDate *time.Time
	if strings.TrimSpace(in.TargetDate) != "" {
		parsed, parseErr := time.Parse("2006-01-02", strings.TrimSpace(in.TargetDate))
		if parseErr != nil {
			return cli.ObjectiveView{}, errs.Validation("app.CreateObjective", fmt.Sprintf("invalid --target-date %q: expected YYYY-MM-DD", in.TargetDate))
		}
		utc := parsed.UTC()
		targetDate = &utc
	}
	var criteria []string
	if len(in.SuccessCriteria) > 0 {
		criteria = append([]string(nil), in.SuccessCriteria...)
	}
	slug := slugifyIdentifier(in.Title)
	if strings.TrimSpace(in.Slug) != "" {
		slug = slugifyIdentifier(in.Slug)
	}
	objKind := mapCLIObjectiveKind(in.Kind)
	obj, err := eng.objectiveSvc.CreateObjective(authCtx, objective.CreateObjectiveInput{
		WorkspaceID:     ws.ID,
		ProjectID:       proj.ID,
		Kind:            objKind,
		Slug:            slug,
		Title:           in.Title,
		Summary:         in.Summary,
		SuccessCriteria: criteria,
		Status:          objective.StatusActive,
		PriorityRank:    int32(max(0, in.Priority)),
		TargetDate:      targetDate,
		GitBranch:       in.GitBranch,
	})
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	view := toObjectiveView(obj, string(obj.Kind), in.Owner)
	eng.populateObjectiveTaskCounts(authCtx, ws.ID, proj.ID, &view, obj.ID)
	return view, nil
}

func (c *dualModeClient) ListObjectives(ctx context.Context, in cli.ListObjectivesInput) (cli.ObjectiveListResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListObjectives(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ObjectiveListResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	var projID uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		proj, projErr := eng.resolveProject(authCtx, ws.ID, in.Project)
		if projErr != nil {
			return cli.ObjectiveListResult{}, projErr
		}
		projID = proj.ID
	}
	effBranch, effUnbranched := resolveCLIBranchFilter(in.GitBranch, in.AllBranches, in.UnbranchedOnly)
	filter := objective.ListObjectivesFilter{
		WorkspaceID:    ws.ID,
		ProjectID:      projID,
		GitBranch:      effBranch,
		UnbranchedOnly: effUnbranched,
		Limit:          int32(max(1, in.Limit)),
	}
	kindFilter := strings.ToLower(strings.TrimSpace(in.Kind))
	if kindFilter != "" {
		k := mapCLIObjectiveKind(kindFilter)
		filter.Kind = &k
	}
	items, err := eng.objectiveSvc.ListObjectives(authCtx, filter)
	if err != nil {
		return cli.ObjectiveListResult{}, err
	}
	var out []cli.ObjectiveView
	statusFilter := strings.ToLower(strings.TrimSpace(in.Status))
	for _, item := range items {
		v := toObjectiveView(item, string(item.Kind), "")
		if kindFilter != "" && !strings.EqualFold(v.Kind, kindFilter) {
			continue
		}
		if statusFilter != "" && !matchesObjectiveStatusFilter(item.Status, v.Status, statusFilter) {
			continue
		}
		eng.populateObjectiveTaskCounts(authCtx, ws.ID, item.ProjectID, &v, item.ID)
		out = append(out, v)
	}
	return cli.ObjectiveListResult{Items: out}, nil
}

func (c *dualModeClient) GetObjective(ctx context.Context, workspaceRef, projectRef, objectiveRef string) (cli.ObjectiveView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteGetObjective(ctx, opts, workspaceRef, projectRef, objectiveRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	var projID uuid.UUID
	if strings.TrimSpace(projectRef) != "" {
		if p, pErr := eng.resolveProject(authCtx, ws.ID, projectRef); pErr == nil {
			projID = p.ID
		}
	}
	obj, err := eng.resolveObjective(authCtx, ws.ID, projID, objectiveRef)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	v := toObjectiveView(obj, string(obj.Kind), "")
	eng.populateObjectiveTaskCounts(authCtx, ws.ID, obj.ProjectID, &v, obj.ID)
	return v, nil
}

func (c *dualModeClient) UpdateObjective(ctx context.Context, in cli.UpdateObjectiveInput) (cli.ObjectiveView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteUpdateObjective(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	var projID uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		if p, pErr := eng.resolveProject(authCtx, ws.ID, in.Project); pErr == nil {
			projID = p.ID
		}
	}
	target, err := eng.resolveObjective(authCtx, ws.ID, projID, in.Objective)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	var stPtr *objective.Status
	if in.Status != nil {
		st := mapCLIObjectiveStatus(*in.Status)
		stPtr = &st
	}
	var prioPtr *int32
	if in.Priority != nil {
		p := int32(*in.Priority)
		prioPtr = &p
	}
	var targetDate *time.Time
	if in.TargetDate != nil {
		trimmedTD := strings.TrimSpace(*in.TargetDate)
		if trimmedTD == "" {
			zeroTime := time.Time{}
			targetDate = &zeroTime
		} else {
			parsed, parseErr := time.Parse("2006-01-02", trimmedTD)
			if parseErr != nil {
				return cli.ObjectiveView{}, errs.Validation("app.UpdateObjective", "invalid --target-date: expected YYYY-MM-DD")
			}
			utc := parsed.UTC()
			targetDate = &utc
		}
	}
	var criteria []string
	if in.SuccessCriteria != nil {
		criteria = append([]string(nil), (*in.SuccessCriteria)...)
		if criteria == nil {
			criteria = []string{}
		}
	}
	updBranch, err := resolveCLIUpdateBranch("app.UpdateObjective", in.GitBranch, in.ClearGitBranch)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	updated, err := eng.objectiveSvc.UpdateObjective(authCtx, objective.UpdateObjectiveInput{
		WorkspaceID:     ws.ID,
		ObjectiveID:     target.ID,
		Title:           in.Title,
		Summary:         in.Summary,
		SuccessCriteria: criteria,
		Status:          stPtr,
		PriorityRank:    prioPtr,
		TargetDate:      targetDate,
		GitBranch:       updBranch,
	})
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	v := toObjectiveView(updated, string(updated.Kind), "")
	eng.populateObjectiveTaskCounts(authCtx, ws.ID, updated.ProjectID, &v, updated.ID)
	return v, nil
}

func (c *dualModeClient) CloseObjective(ctx context.Context, in cli.CloseObjectiveInput) (cli.ObjectiveView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCloseObjective(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	var projID uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		if p, pErr := eng.resolveProject(authCtx, ws.ID, in.Project); pErr == nil {
			projID = p.ID
		}
	}
	target, err := eng.resolveObjective(authCtx, ws.ID, projID, in.Objective)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	st := objective.StatusAchieved
	if strings.EqualFold(in.Resolution, "canceled") || strings.EqualFold(in.Resolution, "superseded") || strings.EqualFold(in.Resolution, "dropped") {
		st = objective.StatusDropped
	}
	updated, err := eng.objectiveSvc.UpdateObjective(authCtx, objective.UpdateObjectiveInput{
		WorkspaceID: ws.ID,
		ObjectiveID: target.ID,
		Status:      &st,
	})
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	v := toObjectiveView(updated, string(updated.Kind), "")
	v.Resolution = in.Resolution
	eng.populateObjectiveTaskCounts(authCtx, ws.ID, updated.ProjectID, &v, updated.ID)
	return v, nil
}

// CompletePlan marks planning complete on a draft or active objective (`plan.completed`).
func (c *dualModeClient) CompletePlan(ctx context.Context, in cli.CompletePlanInput) (cli.ObjectiveView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCompletePlan(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	var projID uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		if p, pErr := eng.resolveProject(authCtx, ws.ID, in.Project); pErr == nil {
			projID = p.ID
		}
	}
	target, err := eng.resolveObjective(authCtx, ws.ID, projID, in.Objective)
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	updated, err := eng.objectiveSvc.CompletePlan(authCtx, objective.CompletePlanInput{
		WorkspaceID: ws.ID,
		ObjectiveID: target.ID,
		Note:        in.Note,
	})
	if err != nil {
		return cli.ObjectiveView{}, err
	}
	v := toObjectiveView(updated, string(updated.Kind), "")
	eng.populateObjectiveTaskCounts(authCtx, ws.ID, updated.ProjectID, &v, updated.ID)
	return v, nil
}

func (c *dualModeClient) CreateTask(ctx context.Context, in cli.CreateTaskInput) (cli.TaskView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCreateTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.TaskView{}, err
	}

	var objID *uuid.UUID
	if strings.TrimSpace(in.Objective) != "" {
		obj, objErr := eng.resolveObjective(authCtx, ws.ID, proj.ID, in.Objective)
		if objErr != nil {
			return cli.TaskView{}, objErr
		}
		idCopy := obj.ID
		objID = &idCopy
	}

	quietCtx := authctx.WithSuppressTaskSignal(authCtx)

	var parentID *uuid.UUID
	if strings.TrimSpace(in.Parent) != "" {
		pt, ptErr := eng.resolveTask(quietCtx, ws.ID, in.Parent)
		if ptErr != nil {
			return cli.TaskView{}, ptErr
		}
		idCopy := pt.ID
		parentID = &idCopy
	}

	// Validate all DependsOn blocker references BEFORE creating the task so an
	// unknown dependency never leaves behind an orphaned half-wired task.
	var blockerIDs []uuid.UUID
	seenBlockers := make(map[uuid.UUID]bool, len(in.DependsOn))
	for _, depRef := range in.DependsOn {
		if strings.TrimSpace(depRef) == "" {
			continue
		}
		blockerTask, depErr := eng.resolveTask(quietCtx, ws.ID, depRef)
		if depErr != nil {
			return cli.TaskView{}, depErr
		}
		if !seenBlockers[blockerTask.ID] {
			seenBlockers[blockerTask.ID] = true
			blockerIDs = append(blockerIDs, blockerTask.ID)
		}
	}

	var assigneeID *uuid.UUID
	if strings.TrimSpace(in.Assignee) != "" {
		_, _, assigneeIdent := eng.ensureWorkspaceAndActor(ctx, ws.ID.String(), in.Assignee, "")
		if assigneeIdent.ActorID != uuid.Nil {
			idCopy := assigneeIdent.ActorID
			assigneeID = &idCopy
		}
	}

	var criteria []string
	if strings.TrimSpace(in.Acceptance) != "" {
		criteria = strings.Split(in.Acceptance, "\n")
	}

	created, err := eng.taskSvc.CreateTask(authCtx, task.CreateTaskInput{
		WorkspaceID:        ws.ID,
		ProjectID:          proj.ID,
		ObjectiveID:        objID,
		ParentTaskID:       parentID,
		ExternalID:         strings.TrimSpace(in.ExternalID),
		Kind:               mapCLITaskKind(in.Kind),
		Title:              in.Title,
		Description:        in.Description,
		AcceptanceCriteria: criteria,
		Status:             parseCLIWorkflowStatus(in.State),
		Priority:           mapCLIPriorityToDomain(in.Priority),
		AssigneeActorID:    assigneeID,
		Tags:               in.Labels,
		GitBranch:          in.GitBranch,
	})
	if err != nil {
		return cli.TaskView{}, err
	}

	for _, blockerID := range blockerIDs {
		if _, relErr := eng.taskSvc.AddRelation(authCtx, task.AddRelationInput{
			WorkspaceID:  ws.ID,
			SourceTaskID: blockerID,
			TargetTaskID: created.ID,
			Type:         task.RelationBlocks,
		}); relErr != nil && !errors.Is(relErr, errs.ErrConflict) {
			return cli.TaskView{}, relErr
		}
	}

	reloaded, err := eng.taskSvc.GetTask(quietCtx, ws.ID, created.ID)
	if err != nil {
		reloaded = created
	}
	return eng.buildTaskView(quietCtx, ws.ID, reloaded, true, true, true), nil
}

func (c *dualModeClient) ListTasks(ctx context.Context, in cli.ListTasksInput) (cli.TaskListResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListTasks(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskListResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	var projID uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		proj, projErr := eng.resolveProject(authCtx, ws.ID, in.Project)
		if projErr != nil {
			return cli.TaskListResult{}, projErr
		}
		projID = proj.ID
	}

	var objID *uuid.UUID
	if strings.TrimSpace(in.Objective) != "" {
		obj, objErr := eng.resolveObjective(authCtx, ws.ID, projID, in.Objective)
		if objErr != nil {
			return cli.TaskListResult{}, objErr
		}
		idCopy := obj.ID
		objID = &idCopy
	}

	var parentID *uuid.UUID
	if strings.TrimSpace(in.Parent) != "" {
		pt, ptErr := eng.resolveTask(authctx.WithSuppressTaskSignal(authCtx), ws.ID, in.Parent)
		if ptErr != nil {
			return cli.TaskListResult{}, ptErr
		}
		idCopy := pt.ID
		parentID = &idCopy
	}

	parsedQ := language.ParseSearchQuery(in.Query)

	var statuses []task.Status
	if strings.TrimSpace(in.State) != "" {
		statuses = []task.Status{parseCLIWorkflowStatus(in.State)}
	} else if len(parsedQ.Statuses) > 0 {
		statuses = parsedQ.Statuses
	} else {
		statuses = []task.Status{
			task.StatusBacklog,
			task.StatusReady,
			task.StatusInProgress,
			task.StatusInReview,
			task.StatusBlocked,
			task.StatusDone,
			task.StatusCancelled,
		}
		if in.IncludeArchived {
			statuses = append(statuses, task.StatusArchived)
		}
	}

	reqTags := append([]string(nil), in.Labels...)
	reqTags = append(reqTags, parsedQ.Tags...)
	unclaimedOnly := in.Unclaimed || (parsedQ.Claimed != nil && !*parsedQ.Claimed)
	extFilter := firstNonEmpty(in.ExternalID, parsedQ.ExternalID)

	pollLimit := int32(max(100, min(max(1, in.Limit)*5, 1000)))
	if len(parsedQ.Terms) > 0 {
		pollLimit = 1000
	}
	effBranch, effUnbranched := resolveCLIBranchFilterWithQuery(in.GitBranch, in.AllBranches, in.UnbranchedOnly, parsedQ)
	rows, err := eng.taskSvc.PollWorkQueue(authCtx, task.AgentWorkQueueFilter{
		WorkspaceID:    ws.ID,
		ProjectID:      projID,
		ObjectiveID:    objID,
		ParentTaskID:   parentID,
		ExternalID:     extFilter,
		GitBranch:      effBranch,
		UnbranchedOnly: effUnbranched,
		Statuses:       statuses,
		RequiredTags:   reqTags,
		OnlyUnclaimed:  unclaimedOnly,
		Limit:          pollLimit,
	})
	if err != nil {
		return cli.TaskListResult{}, err
	}

	effActor := firstNonEmpty(in.Assignee, parsedQ.Actor)
	effActorNorm := ""
	var effActorID uuid.UUID
	if effActor != "" {
		effActorNorm = sanitizeActorHandle(effActor)
		if parsedActorUUID, pErr := uuid.Parse(effActor); pErr == nil && parsedActorUUID != uuid.Nil {
			effActorID = parsedActorUUID
		} else if members, mErr := eng.workspaceRepo.ListMembers(authCtx, ws.ID); mErr == nil {
			for _, m := range members {
				if strings.EqualFold(m.Handle, effActor) || strings.EqualFold(m.Handle, effActorNorm) {
					effActorID = m.ActorID
					break
				}
			}
			if effActorID == uuid.Nil {
				effActorID = deterministicUUID("actor", ws.ID.String(), effActorNorm)
			}
		}
	}

	var (
		ftsRank   map[uuid.UUID]int
		useFTSHit bool
	)
	if len(parsedQ.Terms) > 0 {
		if ftsSearcher, ok := eng.taskRepo.(db.TaskFullTextSearcher); ok {
			var ftsProjID *uuid.UUID
			if projID != uuid.Nil {
				pid := projID
				ftsProjID = &pid
			}
			if matches, ftsErr := ftsSearcher.SearchTasksFullText(authCtx, ws.ID, ftsProjID, parsedQ.Terms, int(pollLimit)); ftsErr == nil && len(matches) > 0 {
				ftsRank = make(map[uuid.UUID]int, len(matches))
				for idx, m := range matches {
					if _, exists := ftsRank[m.TaskID]; !exists {
						ftsRank[m.TaskID] = idx
					}
				}
				useFTSHit = true
			}
		}
	}

	var out []cli.TaskSummaryView
	for _, r := range rows {
		if extFilter != "" && r.ExternalID != extFilter {
			continue
		}
		isBlocked := r.UnresolvedBlockerCount > 0 || r.Status == task.StatusBlocked
		if in.Blocked && !isBlocked {
			continue
		}
		if parsedQ.Blocked != nil && isBlocked != *parsedQ.Blocked {
			continue
		}
		if parsedQ.Claimed != nil && *parsedQ.Claimed && strings.TrimSpace(r.HolderHandle) == "" {
			continue
		}
		if in.Priority >= 0 && mapDomainPriorityToCLI(r.Priority) != in.Priority {
			continue
		}
		if parsedQ.Priority != nil && r.Priority != *parsedQ.Priority {
			continue
		}

		var fullCached *task.Task
		loadFull := func() (*task.Task, error) {
			if fullCached != nil {
				return fullCached, nil
			}
			ft, gErr := eng.taskSvc.GetTask(authctx.WithSuppressTaskSignal(authCtx), ws.ID, r.ID)
			if gErr != nil {
				return nil, gErr
			}
			fullCached = &ft
			return fullCached, nil
		}

		if effActor != "" {
			matchedHolder := strings.EqualFold(r.HolderHandle, effActor) || (effActorNorm != "" && strings.EqualFold(r.HolderHandle, effActorNorm))
			if !matchedHolder {
				ft, gErr := loadFull()
				if gErr != nil || ft.AssigneeActorID == nil || *ft.AssigneeActorID != effActorID {
					continue
				}
			}
		}
		if parsedQ.Objective != "" && !strings.EqualFold(r.ObjectiveSlug, parsedQ.Objective) {
			continue
		}
		if parsedQ.Parent != "" && !strings.EqualFold(r.ParentKey, parsedQ.Parent) {
			continue
		}
		if len(parsedQ.Terms) > 0 {
			if useFTSHit {
				if _, matched := ftsRank[r.ID]; !matched {
					continue
				}
			} else {
				full, gErr := loadFull()
				var commentText string
				if cms, cErr := eng.taskSvc.ListComments(authCtx, ws.ID, r.ID, 20); cErr == nil {
					var cb strings.Builder
					for _, cm := range cms {
						cb.WriteString(cm.Body)
						cb.WriteByte('\n')
					}
					commentText = cb.String()
				}
				if gErr == nil {
					if !parsedQ.MatchesText(r.Key, r.ExternalID, r.Title, full.Description, strings.Join(full.AcceptanceCriteriaCopy(), " "), strings.Join(r.Tags, " "), commentText) {
						continue
					}
				} else if !parsedQ.MatchesText(r.Key, r.ExternalID, r.Title, strings.Join(r.Tags, " ")) {
					continue
				}
			}
		}
		out = append(out, toTaskSummaryView(r))
		if !useFTSHit && in.Limit > 0 && len(out) >= in.Limit {
			break
		}
	}
	if useFTSHit && len(out) > 1 {
		sort.SliceStable(out, func(i, j int) bool {
			idI, errI := uuid.Parse(out[i].ID)
			idJ, errJ := uuid.Parse(out[j].ID)
			if errI != nil || errJ != nil {
				return false
			}
			return ftsRank[idI] < ftsRank[idJ]
		})
	}
	if useFTSHit && in.Limit > 0 && len(out) > in.Limit {
		out = out[:in.Limit]
	}
	return cli.TaskListResult{Items: out}, nil
}

func (c *dualModeClient) GetTask(ctx context.Context, in cli.GetTaskInput) (cli.TaskView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteGetTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	var projID uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		if p, pErr := eng.resolveProject(authCtx, ws.ID, in.Project); pErr == nil {
			projID = p.ID
		}
	}
	t, err := eng.resolveTaskInProject(authCtx, ws.ID, projID, in.Task)
	if err != nil {
		return cli.TaskView{}, err
	}
	return eng.buildTaskView(authCtx, ws.ID, t, in.IncludeDeps, in.IncludeSubtasks, in.IncludeComments), nil
}

func (c *dualModeClient) UpdateTask(ctx context.Context, in cli.UpdateTaskInput) (cli.TaskView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteUpdateTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	quietCtx := authctx.WithSuppressTaskSignal(authCtx)
	var projID uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		if p, pErr := eng.resolveProject(quietCtx, ws.ID, in.Project); pErr == nil {
			projID = p.ID
		}
	}
	target, err := eng.resolveTaskInProject(quietCtx, ws.ID, projID, in.Task)
	if err != nil {
		return cli.TaskView{}, err
	}

	updBranch, err := resolveCLIUpdateBranch("app.UpdateTask", in.GitBranch, in.ClearGitBranch)
	if err != nil {
		return cli.TaskView{}, err
	}
	upd := task.UpdateTaskInput{
		WorkspaceID: ws.ID,
		TaskID:      target.ID,
		ExternalID:  in.ExternalID,
		Title:       in.Title,
		Description: in.Description,
		GitBranch:   updBranch,
	}
	if in.Priority != nil {
		p := mapCLIPriorityToDomain(*in.Priority)
		upd.Priority = &p
	}
	if in.Objective != nil {
		if strings.TrimSpace(*in.Objective) == "" {
			nilID := uuid.Nil
			upd.ObjectiveID = &nilID
		} else {
			obj, oErr := eng.resolveObjective(quietCtx, ws.ID, target.ProjectID, *in.Objective)
			if oErr != nil {
				return cli.TaskView{}, oErr
			}
			idCopy := obj.ID
			upd.ObjectiveID = &idCopy
		}
	}
	if in.Parent != nil {
		if strings.TrimSpace(*in.Parent) == "" {
			nilID := uuid.Nil
			upd.ParentTaskID = &nilID
		} else {
			pt, ptErr := eng.resolveTask(quietCtx, ws.ID, *in.Parent)
			if ptErr != nil {
				return cli.TaskView{}, ptErr
			}
			idCopy := pt.ID
			upd.ParentTaskID = &idCopy
		}
	}
	if in.Assignee != nil {
		if strings.TrimSpace(*in.Assignee) == "" {
			nilID := uuid.Nil
			upd.AssigneeActorID = &nilID
		} else {
			_, _, assigneeIdent := eng.ensureWorkspaceAndActor(ctx, ws.ID.String(), *in.Assignee, "")
			if assigneeIdent.ActorID != uuid.Nil {
				idCopy := assigneeIdent.ActorID
				upd.AssigneeActorID = &idCopy
			}
		}
	}
	if in.Acceptance != nil {
		upd.AcceptanceCriteria = strings.Split(*in.Acceptance, "\n")
	}
	if len(in.AddLabels) > 0 || len(in.RemoveLabels) > 0 {
		tagSet := make(map[string]bool)
		for _, tg := range target.Tags {
			tagSet[tg] = true
		}
		for _, tg := range in.AddLabels {
			tagSet[tg] = true
		}
		for _, tg := range in.RemoveLabels {
			delete(tagSet, tg)
		}
		merged := make([]string, 0, len(tagSet))
		for tg := range tagSet {
			merged = append(merged, tg)
		}
		sort.Strings(merged)
		upd.Tags = merged
	}

	updated, err := eng.taskSvc.UpdateTask(authCtx, upd)
	if err != nil {
		return cli.TaskView{}, err
	}
	return eng.buildTaskView(authCtx, ws.ID, updated, true, true, true), nil
}

func (c *dualModeClient) MoveTask(ctx context.Context, in cli.MoveTaskInput) (cli.TaskView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteMoveTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	quietCtx := authctx.WithSuppressTaskSignal(authCtx)
	target, err := eng.resolveTask(quietCtx, ws.ID, in.Task)
	if err != nil {
		return cli.TaskView{}, err
	}
	dest := parseCLIWorkflowStatus(in.State)
	moved, err := eng.taskSvc.TransitionTask(authCtx, task.TransitionTaskInput{
		WorkspaceID:        ws.ID,
		TaskID:             target.ID,
		TargetStatus:       dest,
		ResolutionComment:  in.Note,
		ReleaseActiveLease: dest.IsTerminal(),
	})
	if err != nil {
		return cli.TaskView{}, err
	}
	return eng.buildTaskView(quietCtx, ws.ID, moved, true, true, true), nil
}

func (c *dualModeClient) ClaimTask(ctx context.Context, in cli.ClaimTaskInput) (cli.TaskView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteClaimTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	quietCtx := authctx.WithSuppressTaskSignal(authCtx)
	target, err := eng.resolveTask(quietCtx, ws.ID, in.Task)
	if err != nil {
		return cli.TaskView{}, err
	}
	ttl := int64(in.LeaseTTL.Seconds())
	if ttl <= 0 {
		ttl = 1800
	}
	if _, err := eng.taskSvc.ClaimTask(authCtx, task.ClaimTaskInput{
		WorkspaceID:              ws.ID,
		TaskID:                   target.ID,
		TTLSeconds:               ttl,
		AutoTransitionInProgress: true,
	}); err != nil {
		return cli.TaskView{}, err
	}
	if strings.TrimSpace(in.Note) != "" {
		_, _ = eng.taskSvc.AddComment(authCtx, task.AddCommentInput{
			WorkspaceID: ws.ID,
			TaskID:      target.ID,
			Kind:        task.CommentKindProgress,
			Body:        in.Note,
		})
	}
	reloaded, err := eng.taskSvc.GetTask(quietCtx, ws.ID, target.ID)
	if err != nil {
		return cli.TaskView{}, err
	}
	return eng.buildTaskView(quietCtx, ws.ID, reloaded, true, true, true), nil
}

func (c *dualModeClient) ReleaseTask(ctx context.Context, in cli.ReleaseTaskInput) (cli.TaskView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteReleaseTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	quietCtx := authctx.WithSuppressTaskSignal(authCtx)
	target, err := eng.resolveTask(quietCtx, ws.ID, in.Task)
	if err != nil {
		return cli.TaskView{}, err
	}
	token := ""
	if target.ActiveLease != nil {
		token = target.ActiveLease.LeaseToken
	}
	if strings.TrimSpace(in.TargetState) != "" {
		dest := parseCLIWorkflowStatus(in.TargetState)
		moved, moveErr := eng.taskSvc.TransitionTask(authCtx, task.TransitionTaskInput{
			WorkspaceID:        ws.ID,
			TaskID:             target.ID,
			TargetStatus:       dest,
			ResolutionComment:  in.Note,
			ReleaseActiveLease: true,
		})
		if moveErr != nil {
			return cli.TaskView{}, moveErr
		}
		return eng.buildTaskView(quietCtx, ws.ID, moved, true, true, true), nil
	}
	if err := eng.taskSvc.ReleaseTask(authCtx, task.ReleaseTaskInput{
		WorkspaceID:    ws.ID,
		TaskID:         target.ID,
		LeaseToken:     token,
		Force:          token == "",
		HandoffComment: in.Note,
	}); err != nil {
		return cli.TaskView{}, err
	}
	reloaded, err := eng.taskSvc.GetTask(quietCtx, ws.ID, target.ID)
	if err != nil {
		return cli.TaskView{}, err
	}
	return eng.buildTaskView(quietCtx, ws.ID, reloaded, true, true, true), nil
}

func (c *dualModeClient) BlockTask(ctx context.Context, in cli.BlockTaskInput) (cli.TaskView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteBlockTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	quietCtx := authctx.WithSuppressTaskSignal(authCtx)
	target, err := eng.resolveTask(quietCtx, ws.ID, in.Task)
	if err != nil {
		return cli.TaskView{}, err
	}
	for _, upRef := range in.BlockedBy {
		if strings.TrimSpace(upRef) == "" {
			continue
		}
		upstream, upErr := eng.resolveTask(quietCtx, ws.ID, upRef)
		if upErr != nil {
			return cli.TaskView{}, upErr
		}
		if _, relErr := eng.taskSvc.AddRelation(authCtx, task.AddRelationInput{
			WorkspaceID:  ws.ID,
			SourceTaskID: upstream.ID,
			TargetTaskID: target.ID,
			Type:         task.RelationBlocks,
			Note:         in.Reason,
		}); relErr != nil && !errors.Is(relErr, errs.ErrConflict) {
			return cli.TaskView{}, relErr
		}
	}
	if len(in.BlockedBy) == 0 {
		_, err = eng.taskSvc.TransitionTask(authCtx, task.TransitionTaskInput{
			WorkspaceID:       ws.ID,
			TaskID:            target.ID,
			TargetStatus:      task.StatusBlocked,
			ResolutionComment: in.Reason,
		})
		if err != nil {
			return cli.TaskView{}, err
		}
	} else if strings.TrimSpace(in.Reason) != "" {
		_, _ = eng.taskSvc.AddComment(quietCtx, task.AddCommentInput{
			WorkspaceID: ws.ID,
			TaskID:      target.ID,
			Kind:        task.CommentKindBlocker,
			Body:        in.Reason,
		})
	}
	reloaded, err := eng.taskSvc.GetTask(quietCtx, ws.ID, target.ID)
	if err != nil {
		return cli.TaskView{}, err
	}
	return eng.buildTaskView(quietCtx, ws.ID, reloaded, true, true, true), nil
}

func (c *dualModeClient) UnblockTask(ctx context.Context, in cli.UnblockTaskInput) (cli.TaskView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteUnblockTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.TaskView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	quietCtx := authctx.WithSuppressTaskSignal(authCtx)
	target, err := eng.resolveTask(quietCtx, ws.ID, in.Task)
	if err != nil {
		return cli.TaskView{}, err
	}
	rels, _ := eng.taskSvc.ListRelations(quietCtx, ws.ID, target.ID)
	clearFilter := make(map[uuid.UUID]bool)
	for _, ref := range in.ClearedBy {
		if up, upErr := eng.resolveTask(quietCtx, ws.ID, ref); upErr == nil {
			clearFilter[up.ID] = true
		}
	}
	for _, rel := range rels {
		if rel.TargetTaskID == target.ID && rel.Type == task.RelationBlocks {
			if len(clearFilter) == 0 || clearFilter[rel.SourceTaskID] {
				_ = eng.taskSvc.RemoveRelation(authCtx, ws.ID, rel.ID)
			}
		}
	}
	reloaded, err := eng.taskSvc.GetTask(quietCtx, ws.ID, target.ID)
	if err != nil {
		return cli.TaskView{}, err
	}
	if reloaded.Status == task.StatusBlocked && reloaded.UnresolvedBlockerCount == 0 {
		reloaded, _ = eng.taskSvc.TransitionTask(authCtx, task.TransitionTaskInput{
			WorkspaceID:       ws.ID,
			TaskID:            target.ID,
			TargetStatus:      task.StatusReady,
			ResolutionComment: in.Note,
		})
	}
	return eng.buildTaskView(quietCtx, ws.ID, reloaded, true, true, true), nil
}

func (c *dualModeClient) AddComment(ctx context.Context, in cli.AddCommentInput) (cli.CommentView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteAddComment(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.CommentView{}, err
	}
	authCtx, ws, ident := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveTask(authctx.WithSuppressTaskSignal(authCtx), ws.ID, in.Task)
	if err != nil {
		return cli.CommentView{}, err
	}
	ck := mapCLICommentKind(in.Kind)
	cm, err := eng.taskSvc.AddComment(authCtx, task.AddCommentInput{
		WorkspaceID: ws.ID,
		TaskID:      target.ID,
		Kind:        ck,
		Body:        in.Body,
	})
	if err != nil {
		return cli.CommentView{}, err
	}
	return cli.CommentView{
		ID:        cm.ID.String(),
		TaskID:    target.ID.String(),
		TaskKey:   target.Key,
		Author:    firstNonEmpty(cm.AuthorHandle, ident.Handle),
		Kind:      string(cm.Kind),
		Body:      cm.Body,
		CreatedAt: cm.CreatedAt,
	}, nil
}

func (c *dualModeClient) ListComments(ctx context.Context, in cli.ListCommentsInput) (cli.CommentListResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListComments(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.CommentListResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	quietCtx := authctx.WithSuppressTaskSignal(authCtx)
	target, err := eng.resolveTask(quietCtx, ws.ID, in.Task)
	if err != nil {
		return cli.CommentListResult{}, err
	}
	items, err := eng.taskSvc.ListComments(authCtx, ws.ID, target.ID, int32(max(1, in.Limit)))
	if err != nil {
		return cli.CommentListResult{}, err
	}
	out := make([]cli.CommentView, 0, len(items))
	for _, cm := range items {
		out = append(out, cli.CommentView{
			ID:        cm.ID.String(),
			TaskID:    target.ID.String(),
			TaskKey:   target.Key,
			Author:    firstNonEmpty(cm.AuthorHandle, cm.AuthorActorID.String()),
			Kind:      string(cm.Kind),
			Body:      cm.Body,
			CreatedAt: cm.CreatedAt,
		})
	}
	return cli.CommentListResult{Items: out}, nil
}

func (c *dualModeClient) NextTask(ctx context.Context, in cli.NextTaskInput) (cli.NextTaskResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteNextTask(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.NextTaskResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.NextTaskResult{}, err
	}
	var objID *uuid.UUID
	if strings.TrimSpace(in.Objective) != "" {
		obj, objErr := eng.resolveObjective(authCtx, ws.ID, proj.ID, in.Objective)
		if objErr != nil {
			return cli.NextTaskResult{}, objErr
		}
		idCopy := obj.ID
		objID = &idCopy
	}
	effBranch, effUnbranched := resolveCLIBranchFilter(in.GitBranch, in.AllBranches, in.UnbranchedOnly)
	queue, err := eng.taskSvc.PollWorkQueue(authCtx, task.AgentWorkQueueFilter{
		WorkspaceID:    ws.ID,
		ProjectID:      proj.ID,
		ObjectiveID:    objID,
		GitBranch:      effBranch,
		UnbranchedOnly: effUnbranched,
		Statuses:       []task.Status{task.StatusReady, task.StatusBacklog},
		RequiredTags:   in.Labels,
		OnlyUnblocked:  true,
		OnlyUnclaimed:  true,
		Limit:          5,
	})
	if err != nil {
		return cli.NextTaskResult{}, err
	}
	if len(queue) == 0 {
		return cli.NextTaskResult{Task: nil, Claimed: false}, nil
	}
	bestID := queue[0].ID
	claimed := false
	if in.Claim {
		ttl := int64(in.LeaseTTL.Seconds())
		if ttl <= 0 {
			ttl = 1800
		}
		if _, claimErr := eng.taskSvc.ClaimTask(authCtx, task.ClaimTaskInput{
			WorkspaceID:              ws.ID,
			TaskID:                   bestID,
			TTLSeconds:               ttl,
			AutoTransitionInProgress: true,
		}); claimErr != nil {
			return cli.NextTaskResult{}, claimErr
		}
		claimed = true
	}
	fetchCtx := authCtx
	if claimed {
		fetchCtx = authctx.WithSuppressTaskSignal(authCtx)
	}
	full, err := eng.taskSvc.GetTask(fetchCtx, ws.ID, bestID)
	if err != nil {
		return cli.NextTaskResult{}, err
	}
	view := eng.buildTaskView(authctx.WithSuppressTaskSignal(authCtx), ws.ID, full, true, true, true)
	return cli.NextTaskResult{Task: &view, Claimed: claimed}, nil
}

func (c *dualModeClient) Digest(ctx context.Context, in cli.TaskDigestInput) (cli.ProjectDigestView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteDigest(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ProjectDigestView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	proj, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.ProjectDigestView{}, err
	}
	effBranch, effUnbranched := resolveCLIBranchFilter(in.GitBranch, in.AllBranches, in.UnbranchedOnly)
	lim := int32(max(5, in.Limit))
	dig, err := eng.taskSvc.GetProjectDigest(authCtx, ws.ID, proj.ID, task.DigestOptions{
		MaxReadyTasks:   lim,
		MaxBlockedTasks: lim,
		GitBranch:       effBranch,
	})
	if err != nil {
		return cli.ProjectDigestView{}, err
	}
	counts := make(map[string]int, len(dig.CountsByStatus))
	for st, cnt := range dig.CountsByStatus {
		counts[string(st)] = int(cnt)
	}
	kindByObjID := make(map[uuid.UUID]string)
	if allObjs, listErr := eng.objectiveSvc.ListObjectives(authCtx, objective.ListObjectivesFilter{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Limit:       200,
	}); listErr == nil {
		for _, item := range allObjs {
			kindByObjID[item.ID] = string(item.Kind)
		}
	}
	var objViews []cli.ObjectiveView
	for _, o := range dig.ActiveObjectives {
		objViews = append(objViews, cli.ObjectiveView{
			ID:             o.ID.String(),
			WorkspaceID:    ws.ID.String(),
			ProjectID:      proj.ID.String(),
			Key:            o.Slug,
			Kind:           firstNonEmpty(kindByObjID[o.ID], "goal"),
			Title:          o.Title,
			Status:         "active",
			Priority:       int(o.PriorityRank),
			CompletedTasks: int(o.DoneTaskCount),
			TotalTasks:     int(o.OpenTaskCount + o.DoneTaskCount),
		})
	}
	var leases, ready, blocked []cli.TaskSummaryView
	for _, it := range dig.ActiveLeases {
		leases = append(leases, toTaskSummaryView(it))
	}
	for _, it := range dig.ReadyQueue {
		ready = append(ready, toTaskSummaryView(it))
	}
	if in.IncludeBlocked {
		for _, it := range dig.BlockedTasks {
			blocked = append(blocked, toTaskSummaryView(it))
		}
	}
	openStatus := question.StatusOpen
	var objFilterID *uuid.UUID
	if strings.TrimSpace(in.Objective) != "" {
		if obj, objErr := eng.resolveObjective(authCtx, ws.ID, proj.ID, in.Objective); objErr == nil {
			objFilterID = &obj.ID
		}
	}
	qLimit := int32(min(max(5, int(lim)), 200))
	openQs, qErr := eng.questionSvc.ListQuestions(authCtx, question.ListQuestionsFilter{
		WorkspaceID:    ws.ID,
		ProjectID:      proj.ID,
		ObjectiveID:    objFilterID,
		Status:         &openStatus,
		GitBranch:      effBranch,
		UnbranchedOnly: effUnbranched,
		Limit:          qLimit,
	})
	var openQCount int
	var openQViews []cli.QuestionView
	if qErr == nil {
		openQViews = eng.buildQuestionViews(authCtx, ws.ID, openQs)
		openQCount = len(openQViews)
		if objFilterID == nil && effBranch == "" && !effUnbranched {
			if cnt, cntErr := eng.questionSvc.CountOpenByProject(authCtx, ws.ID, proj.ID); cntErr == nil && int(cnt) > openQCount {
				openQCount = int(cnt)
			}
		} else if int32(len(openQViews)) == qLimit && qLimit < 200 {
			if allOpen, aErr := eng.questionSvc.ListQuestions(authCtx, question.ListQuestionsFilter{
				WorkspaceID:    ws.ID,
				ProjectID:      proj.ID,
				ObjectiveID:    objFilterID,
				Status:         &openStatus,
				GitBranch:      effBranch,
				UnbranchedOnly: effUnbranched,
				Limit:          200,
			}); aErr == nil && len(allOpen) > openQCount {
				openQCount = len(allOpen)
			}
		}
	}
	return cli.ProjectDigestView{
		WorkspaceID:        ws.ID.String(),
		ProjectID:          proj.ID.String(),
		ProjectKey:         proj.KeyPrefix,
		ProjectName:        proj.Name,
		GitBranch:          dig.GitBranch,
		GeneratedAt:        dig.GeneratedAt,
		CountsByState:      counts,
		Objectives:         objViews,
		ActiveLeases:       leases,
		ReadyQueue:         ready,
		BlockedTasks:       blocked,
		OpenQuestionsCount: openQCount,
		OpenQuestions:      openQViews,
	}, nil
}

func (c *dualModeClient) ExecuteScript(ctx context.Context, in cli.ExecuteScriptInput) (cli.ExecuteScriptResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteExecuteScript(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.ExecuteScriptResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	var ambientProj *uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		if p, pErr := eng.resolveProject(authCtx, ws.ID, in.Project); pErr == nil {
			idCopy := p.ID
			ambientProj = &idCopy
		}
	}
	defBranch := ""
	if !in.AllBranches {
		defBranch = gitref.EffectiveFilter(in.GitBranch)
	}
	jsRes, jsErr := eng.codeMode.Execute(authCtx, codemode.ExecuteInput{
		WorkspaceID:      ws.ID,
		DefaultProjectID: ambientProj,
		DefaultBranch:    defBranch,
		Script:           in.Script,
		DryRun:           in.DryRun,
	})
	if jsErr != nil {
		return cli.ExecuteScriptResult{}, jsErr
	}
	return cli.ExecuteScriptResult{
		DryRun:           in.DryRun,
		Density:          in.Density,
		AppliedCount:     jsRes.Mutations,
		FormattedSummary: jsRes.Summary,
	}, nil
}

func (c *dualModeClient) GetGuide(ctx context.Context, section string) (cli.LanguageGuideView, error) {
	prov := language.NewGuideProvider()
	spec, err := prov.MarkdownSpec(ctx)
	if err != nil {
		return cli.LanguageGuideView{}, err
	}
	effSection := firstNonEmpty(section, "all")
	return cli.LanguageGuideView{
		Section:  effSection,
		Version:  "2.0.0",
		Markdown: sliceGuideMarkdown(spec, effSection),
	}, nil
}

func (c *dualModeClient) ListAuditEvents(ctx context.Context, in cli.ListAuditEventsInput) (cli.AuditEventListResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListAuditEvents(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.AuditEventListResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	records, err := eng.auditSvc.QueryRecords(authCtx, audit.QueryFilter{
		WorkspaceID:  ws.ID,
		Action:       mapCLIAuditAction(in.Action),
		ResourceType: strings.TrimSpace(in.EntityType),
		ResourceID:   strings.TrimSpace(in.EntityID),
		Since:        in.Since,
		Limit:        int32(max(1, in.Limit)),
	})
	if err != nil {
		return cli.AuditEventListResult{}, err
	}
	out := make([]cli.AuditEventView, 0, len(records))
	for _, r := range records {
		out = append(out, toAuditEventView(r))
	}
	return cli.AuditEventListResult{Items: out}, nil
}

func (c *dualModeClient) GetAuditEvent(ctx context.Context, workspaceRef, eventID string) (cli.AuditEventView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteGetAuditEvent(ctx, opts, workspaceRef, eventID)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.AuditEventView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	aid, err := uuid.Parse(strings.TrimSpace(eventID))
	if err != nil {
		return cli.AuditEventView{}, errs.Validation("app.GetAuditEvent", "audit event ID must be a valid UUID")
	}
	rec, err := eng.auditSvc.GetRecord(authCtx, ws.ID, aid)
	if err != nil {
		return cli.AuditEventView{}, err
	}
	return toAuditEventView(rec), nil
}

func (c *dualModeClient) GetProjectMarkdown(ctx context.Context, workspaceRef, projectRef string) (cli.MarkdownDocView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteGetProjectMarkdown(ctx, opts, workspaceRef, projectRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	p, err := eng.resolveProject(authCtx, ws.ID, projectRef)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	md, exists, err := eng.projectSvc.GetProjectMarkdown(authCtx, ws.ID, p.ID)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	return cli.MarkdownDocView{
		EntityKind:     "project",
		EntityKey:      p.KeyPrefix,
		EntityID:       p.ID.String(),
		WorkspaceID:    ws.ID.String(),
		HasMarkdownDoc: exists,
		Markdown:       md,
		Action:         "get",
	}, nil
}

func (c *dualModeClient) PutProjectMarkdown(ctx context.Context, workspaceRef, projectRef, actor, markdown string) (cli.MarkdownDocView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remotePutProjectMarkdown(ctx, opts, workspaceRef, projectRef, actor, markdown)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actor, opts.Actor), "")
	p, err := eng.resolveProject(authCtx, ws.ID, projectRef)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	updated, err := eng.projectSvc.PutProjectMarkdown(authCtx, ws.ID, p.ID, markdown)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	return cli.MarkdownDocView{
		EntityKind:     "project",
		EntityKey:      updated.KeyPrefix,
		EntityID:       updated.ID.String(),
		WorkspaceID:    ws.ID.String(),
		HasMarkdownDoc: updated.HasMarkdownDoc,
		Markdown:       markdown,
		Action:         "put",
	}, nil
}

func (c *dualModeClient) DeleteProjectMarkdown(ctx context.Context, workspaceRef, projectRef, actor string) (cli.MarkdownDocView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteDeleteProjectMarkdown(ctx, opts, workspaceRef, projectRef, actor)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actor, opts.Actor), "")
	p, err := eng.resolveProject(authCtx, ws.ID, projectRef)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	updated, err := eng.projectSvc.DeleteProjectMarkdown(authCtx, ws.ID, p.ID)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	return cli.MarkdownDocView{
		EntityKind:     "project",
		EntityKey:      updated.KeyPrefix,
		EntityID:       updated.ID.String(),
		WorkspaceID:    ws.ID.String(),
		HasMarkdownDoc: false,
		Action:         "delete",
	}, nil
}

func (c *dualModeClient) GetTaskMarkdown(ctx context.Context, workspaceRef, taskRef string) (cli.MarkdownDocView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteGetTaskMarkdown(ctx, opts, workspaceRef, taskRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	t, err := eng.resolveTask(authctx.WithSuppressTaskSignal(authCtx), ws.ID, taskRef)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	md, exists, err := eng.taskSvc.GetTaskMarkdown(authCtx, ws.ID, t.ID)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	return cli.MarkdownDocView{
		EntityKind:     "task",
		EntityKey:      t.Key,
		EntityID:       t.ID.String(),
		WorkspaceID:    ws.ID.String(),
		HasMarkdownDoc: exists,
		Markdown:       md,
		Action:         "get",
	}, nil
}

func (c *dualModeClient) PutTaskMarkdown(ctx context.Context, workspaceRef, taskRef, actor, markdown string) (cli.MarkdownDocView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remotePutTaskMarkdown(ctx, opts, workspaceRef, taskRef, actor, markdown)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actor, opts.Actor), "")
	t, err := eng.resolveTask(authctx.WithSuppressTaskSignal(authCtx), ws.ID, taskRef)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	updated, err := eng.taskSvc.PutTaskMarkdown(authCtx, ws.ID, t.ID, markdown)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	return cli.MarkdownDocView{
		EntityKind:     "task",
		EntityKey:      updated.Key,
		EntityID:       updated.ID.String(),
		WorkspaceID:    ws.ID.String(),
		HasMarkdownDoc: updated.HasMarkdownDoc,
		Markdown:       markdown,
		Action:         "put",
	}, nil
}

func (c *dualModeClient) DeleteTaskMarkdown(ctx context.Context, workspaceRef, taskRef, actor string) (cli.MarkdownDocView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteDeleteTaskMarkdown(ctx, opts, workspaceRef, taskRef, actor)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actor, opts.Actor), "")
	t, err := eng.resolveTask(authctx.WithSuppressTaskSignal(authCtx), ws.ID, taskRef)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	updated, err := eng.taskSvc.DeleteTaskMarkdown(authCtx, ws.ID, t.ID)
	if err != nil {
		return cli.MarkdownDocView{}, err
	}
	return cli.MarkdownDocView{
		EntityKind:     "task",
		EntityKey:      updated.Key,
		EntityID:       updated.ID.String(),
		WorkspaceID:    ws.ID.String(),
		HasMarkdownDoc: false,
		Action:         "delete",
	}, nil
}

func (c *dualModeClient) PurgeArchivedTasks(ctx context.Context, workspaceRef, actor string) (cli.PurgeArchivedView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remotePurgeArchivedTasks(ctx, opts, workspaceRef, actor)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.PurgeArchivedView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actor, opts.Actor), "")
	res, err := eng.taskSvc.PurgeArchivedTasks(authCtx, ws.ID)
	if err != nil {
		return cli.PurgeArchivedView{}, err
	}
	return cli.PurgeArchivedView{
		WorkspaceID:          ws.ID.String(),
		DeletedTaskCount:     int(res.DeletedTaskCount),
		DeletedMarkdownCount: int(res.DeletedMarkdownCount),
		DeletedTaskKeys:      append([]string(nil), res.DeletedTaskKeys...),
	}, nil
}

func (c *dualModeClient) InspectOrphans(ctx context.Context, workspaceRef string) (cli.OrphanReportView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteInspectOrphans(ctx, opts, workspaceRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.OrphanReportView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	if ws.ID == uuid.Nil {
		return cli.OrphanReportView{}, nil
	}
	rep, err := eng.taskSvc.InspectOrphans(authCtx, ws.ID)
	if err != nil {
		return cli.OrphanReportView{}, err
	}
	return cli.OrphanReportView{
		WorkspaceID:              ws.Slug,
		OrphanTaskFilesCount:     int(rep.OrphanTaskFilesCount),
		MissingTaskFilesCount:    int(rep.MissingTaskFilesCount),
		OrphanProjectFilesCount:  int(rep.OrphanProjectFilesCount),
		MissingProjectFilesCount: int(rep.MissingProjectFilesCount),
		TotalIssues:              int(rep.TotalIssues),
		IssueSummaries:           append([]string(nil), rep.IssueSummaries...),
	}, nil
}

func (c *dualModeClient) PruneOrphans(ctx context.Context, workspaceRef, actor string, dryRun bool) (cli.PruneResultView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remotePruneOrphans(ctx, opts, workspaceRef, actor, dryRun)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.PruneResultView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actor, opts.Actor), "")
	res, err := eng.taskSvc.PruneOrphans(authCtx, ws.ID, dryRun)
	if err != nil {
		return cli.PruneResultView{}, err
	}
	return cli.PruneResultView{
		WorkspaceID:              ws.Slug,
		DryRun:                   res.DryRun,
		RemovedTaskFilesCount:    int(res.RemovedTaskFilesCount),
		ClearedTaskRefsCount:     int(res.ClearedTaskRefsCount),
		RemovedProjectFilesCount: int(res.RemovedProjectFilesCount),
		ClearedProjectRefsCount:  int(res.ClearedProjectRefsCount),
		TotalCleaned:             int(res.TotalCleaned),
		CleanedSummaries:         append([]string(nil), res.CleanedSummaries...),
	}, nil
}

// =============================================================================
// QuestionClient Implementation (Local Mode)
// =============================================================================

func (e *localEngine) resolveQuestionInProjectRef(
	ctx context.Context,
	workspaceID uuid.UUID,
	projectRef, questionRef string,
) (question.Question, error) {
	var scopeProjID uuid.UUID
	if strings.TrimSpace(projectRef) != "" {
		proj, err := e.resolveProject(ctx, workspaceID, projectRef)
		if err != nil {
			return question.Question{}, err
		}
		scopeProjID = proj.ID
	}
	return e.resolveQuestionInProject(ctx, workspaceID, scopeProjID, questionRef)
}

func (e *localEngine) resolveQuestionInProject(
	ctx context.Context,
	workspaceID, projectID uuid.UUID,
	questionRef string,
) (question.Question, error) {
	ref := strings.TrimSpace(questionRef)
	if ref == "" {
		return question.Question{}, errs.Validation("app.resolveQuestion", "question identifier is required")
	}
	var (
		q   question.Question
		err error
	)
	if id, parseErr := uuid.Parse(ref); parseErr == nil && id != uuid.Nil {
		q, err = e.questionSvc.GetQuestion(ctx, workspaceID, id)
	} else {
		q, err = e.questionSvc.GetQuestionByIdentifier(ctx, workspaceID, strings.ToUpper(ref))
	}
	if err != nil {
		return question.Question{}, err
	}
	if projectID != uuid.Nil && q.ProjectID != projectID {
		return question.Question{}, errs.New(errs.ErrNotFound, "app.resolveQuestion", fmt.Sprintf("question %q not found in project", ref))
	}
	return q, nil
}

func parseCLIQuestionStatus(raw string) (*question.Status, error) {
	trimmed := strings.ToLower(strings.TrimSpace(raw))
	if trimmed == "" {
		return nil, nil
	}
	switch question.Status(trimmed) {
	case question.StatusOpen:
		st := question.StatusOpen
		return &st, nil
	case question.StatusSubmitted:
		st := question.StatusSubmitted
		return &st, nil
	case question.StatusAnswered:
		st := question.StatusAnswered
		return &st, nil
	case question.StatusDismissed:
		st := question.StatusDismissed
		return &st, nil
	default:
		return nil, errs.Validation("app.ListQuestions", fmt.Sprintf("invalid question status %q: expected open, submitted, answered, or dismissed", raw))
	}
}

func decodeQuestionOffsetCursor(raw string) (int32, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, nil
	}
	n, err := strconv.Atoi(trimmed)
	if err != nil || n < 0 {
		return 0, errs.Validation("app.ListQuestions", fmt.Sprintf("invalid pagination cursor %q", raw))
	}
	return int32(n), nil
}

// CreateQuestion mints a sequential question key and opens a new Question.
func (c *dualModeClient) CreateQuestion(ctx context.Context, in cli.CreateQuestionInput) (cli.QuestionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteCreateQuestion(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.QuestionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, firstNonEmpty(in.Project, opts.Project))
	if err != nil {
		return cli.QuestionView{}, err
	}
	var objID *uuid.UUID
	if strings.TrimSpace(in.Objective) != "" {
		obj, oErr := eng.resolveObjective(authCtx, ws.ID, proj.ID, in.Objective)
		if oErr != nil {
			return cli.QuestionView{}, oErr
		}
		objID = &obj.ID
	}
	suppressCtx := authctx.WithSuppressTaskSignal(authCtx)
	seenTasks := make(map[uuid.UUID]struct{})
	var taskIDs []uuid.UUID
	appendTaskRef := func(ref string) error {
		trimmed := strings.TrimSpace(ref)
		if trimmed == "" {
			return nil
		}
		t, tErr := eng.resolveTaskInProject(suppressCtx, ws.ID, proj.ID, trimmed)
		if tErr != nil {
			return tErr
		}
		if _, dup := seenTasks[t.ID]; !dup {
			seenTasks[t.ID] = struct{}{}
			taskIDs = append(taskIDs, t.ID)
		}
		return nil
	}
	if err := appendTaskRef(in.Task); err != nil {
		return cli.QuestionView{}, err
	}
	for _, ref := range in.Tasks {
		if err := appendTaskRef(ref); err != nil {
			return cli.QuestionView{}, err
		}
	}
	var primaryTaskID *uuid.UUID
	if len(taskIDs) > 0 {
		id := taskIDs[0]
		primaryTaskID = &id
	}
	prio := int32(in.Priority)
	created, err := eng.questionSvc.CreateQuestion(authCtx, question.CreateQuestionInput{
		WorkspaceID:       ws.ID,
		ProjectID:         proj.ID,
		ObjectiveID:       objID,
		TaskID:            primaryTaskID,
		TaskIDs:           taskIDs,
		Title:             in.Title,
		Context:           in.Context,
		PriorityRank:      &prio,
		AnswerMode:        question.AnswerMode(strings.ToLower(strings.TrimSpace(in.AnswerMode))),
		Options:           cliQuestionOptionsToDomain(in.Options),
		AllowCustomAnswer: in.AllowCustomAnswer,
		GitBranch:         in.GitBranch,
		Force:             in.Force,
	})
	if err != nil {
		return cli.QuestionView{}, err
	}
	return eng.buildQuestionView(authCtx, ws.ID, created), nil
}

// ListQuestions queries questions matching filters across a workspace or project.
func (c *dualModeClient) ListQuestions(ctx context.Context, in cli.ListQuestionsInput) (cli.QuestionListResult, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteListQuestions(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.QuestionListResult{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), opts.Actor, "")
	var projID uuid.UUID
	if strings.TrimSpace(in.Project) != "" {
		proj, pErr := eng.resolveProject(authCtx, ws.ID, in.Project)
		if pErr != nil {
			return cli.QuestionListResult{}, pErr
		}
		projID = proj.ID
	}
	var objID *uuid.UUID
	if strings.TrimSpace(in.Objective) != "" {
		obj, oErr := eng.resolveObjective(authCtx, ws.ID, projID, in.Objective)
		if oErr != nil {
			return cli.QuestionListResult{}, oErr
		}
		objID = &obj.ID
	}
	var taskID *uuid.UUID
	if strings.TrimSpace(in.Task) != "" {
		t, tErr := eng.resolveTaskInProject(authctx.WithSuppressTaskSignal(authCtx), ws.ID, projID, in.Task)
		if tErr != nil {
			return cli.QuestionListResult{}, tErr
		}
		taskID = &t.ID
	}
	statusPtr, err := parseCLIQuestionStatus(in.Status)
	if err != nil {
		return cli.QuestionListResult{}, err
	}
	offset, err := decodeQuestionOffsetCursor(in.Cursor)
	if err != nil {
		return cli.QuestionListResult{}, err
	}
	effectiveLimit := int32(in.Limit)
	if effectiveLimit <= 0 {
		effectiveLimit = 50
	} else if effectiveLimit > 200 {
		effectiveLimit = 200
	}
	fetchLimit := effectiveLimit + 1
	if fetchLimit > 200 {
		fetchLimit = 200
	}
	effBranch, effUnbranched := resolveCLIBranchFilter(in.GitBranch, in.AllBranches, in.UnbranchedOnly)
	filter := question.ListQuestionsFilter{
		WorkspaceID:    ws.ID,
		ProjectID:      projID,
		ObjectiveID:    objID,
		TaskID:         taskID,
		Status:         statusPtr,
		GitBranch:      effBranch,
		UnbranchedOnly: effUnbranched,
		SearchQuery:    strings.TrimSpace(in.Query),
		Limit:          fetchLimit,
		Offset:         offset,
	}
	items, err := eng.questionSvc.ListQuestions(authCtx, filter)
	if err != nil {
		return cli.QuestionListResult{}, err
	}
	var nextCursor string
	if len(items) > int(effectiveLimit) {
		items = items[:effectiveLimit]
		nextCursor = strconv.Itoa(int(offset + effectiveLimit))
	} else if effectiveLimit == 200 && len(items) == int(effectiveLimit) {
		probeFilter := filter
		probeFilter.Limit = 1
		probeFilter.Offset = offset + effectiveLimit
		if more, probeErr := eng.questionSvc.ListQuestions(authCtx, probeFilter); probeErr == nil && len(more) > 0 {
			nextCursor = strconv.Itoa(int(offset + effectiveLimit))
		}
	}
	return cli.QuestionListResult{
		Items:      eng.buildQuestionViews(authCtx, ws.ID, items),
		NextCursor: nextCursor,
	}, nil
}

// GetQuestion retrieves a single question by UUID or compact key.
func (c *dualModeClient) GetQuestion(ctx context.Context, workspaceRef, questionRef string) (cli.QuestionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteGetQuestion(ctx, opts, workspaceRef, questionRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.QuestionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	q, err := eng.resolveQuestionInProject(authCtx, ws.ID, uuid.Nil, questionRef)
	if err != nil {
		return cli.QuestionView{}, err
	}
	return eng.buildQuestionView(authCtx, ws.ID, q), nil
}

// UpdateQuestion updates mutable question metadata and optional objective/task links.
func (c *dualModeClient) UpdateQuestion(ctx context.Context, in cli.UpdateQuestionInput) (cli.QuestionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteUpdateQuestion(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.QuestionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveQuestionInProjectRef(authCtx, ws.ID, in.Project, in.Question)
	if err != nil {
		return cli.QuestionView{}, err
	}
	updBranch, err := resolveCLIUpdateBranch("app.UpdateQuestion", in.GitBranch, in.ClearGitBranch)
	if err != nil {
		return cli.QuestionView{}, err
	}
	upd := question.UpdateQuestionInput{
		WorkspaceID:       ws.ID,
		QuestionID:        target.ID,
		Title:             in.Title,
		Context:           in.Context,
		AllowCustomAnswer: in.AllowCustomAnswer,
		GitBranch:         updBranch,
	}
	if in.Priority != nil {
		pr := int32(*in.Priority)
		upd.PriorityRank = &pr
	}
	if in.Objective != nil {
		if strings.TrimSpace(*in.Objective) == "" {
			upd.ClearObjective = true
		} else {
			obj, oErr := eng.resolveObjective(authCtx, ws.ID, target.ProjectID, *in.Objective)
			if oErr != nil {
				return cli.QuestionView{}, oErr
			}
			upd.ObjectiveID = &obj.ID
		}
	}
	suppressCtx := authctx.WithSuppressTaskSignal(authCtx)
	resolveTaskList := func(refs []string) ([]uuid.UUID, error) {
		out := make([]uuid.UUID, 0, len(refs))
		for _, ref := range refs {
			trimmed := strings.TrimSpace(ref)
			if trimmed == "" {
				continue
			}
			t, tErr := eng.resolveTaskInProject(suppressCtx, ws.ID, target.ProjectID, trimmed)
			if tErr != nil {
				return nil, tErr
			}
			out = append(out, t.ID)
		}
		return out, nil
	}
	if in.Task != nil {
		if strings.TrimSpace(*in.Task) == "" {
			upd.ClearTask = true
		} else {
			t, tErr := eng.resolveTaskInProject(suppressCtx, ws.ID, target.ProjectID, *in.Task)
			if tErr != nil {
				return cli.QuestionView{}, tErr
			}
			upd.TaskID = &t.ID
		}
	}
	if in.ReplaceTasks {
		ids, tErr := resolveTaskList(in.Tasks)
		if tErr != nil {
			return cli.QuestionView{}, tErr
		}
		upd.ReplaceTaskIDs = true
		upd.TaskIDs = ids
	}
	if len(in.AddTasks) > 0 {
		ids, tErr := resolveTaskList(in.AddTasks)
		if tErr != nil {
			return cli.QuestionView{}, tErr
		}
		upd.AddTaskIDs = ids
	}
	if len(in.RemoveTasks) > 0 {
		ids, tErr := resolveTaskList(in.RemoveTasks)
		if tErr != nil {
			return cli.QuestionView{}, tErr
		}
		upd.RemoveTaskIDs = ids
	}
	if in.AnswerMode != nil {
		am := question.AnswerMode(strings.ToLower(strings.TrimSpace(*in.AnswerMode)))
		upd.AnswerMode = &am
	}
	if in.ReplaceOptions {
		upd.ReplaceOptions = true
		upd.Options = cliQuestionOptionsToDomain(in.Options)
	}
	updated, err := eng.questionSvc.UpdateQuestion(authCtx, upd)
	if err != nil {
		return cli.QuestionView{}, err
	}
	return eng.buildQuestionView(authCtx, ws.ID, updated), nil
}

// AnswerQuestion records an authoritative answer and marks the question answered.
func (c *dualModeClient) AnswerQuestion(ctx context.Context, in cli.AnswerQuestionInput) (cli.QuestionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteAnswerQuestion(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.QuestionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveQuestionInProjectRef(authCtx, ws.ID, in.Project, in.Question)
	if err != nil {
		return cli.QuestionView{}, err
	}
	answered, err := eng.questionSvc.AnswerQuestion(authCtx, question.AnswerQuestionInput{
		WorkspaceID:       ws.ID,
		QuestionID:        target.ID,
		Answer:            in.Answer,
		SelectedOptionIDs: in.SelectedOptionIDs,
	})
	if err != nil {
		return cli.QuestionView{}, err
	}
	return eng.buildQuestionView(authCtx, ws.ID, answered), nil
}

// SubmitQuestion marks a question as externally submitted (awaiting client reply).
func (c *dualModeClient) SubmitQuestion(ctx context.Context, in cli.SubmitQuestionInput) (cli.QuestionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteSubmitQuestion(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.QuestionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveQuestionInProjectRef(authCtx, ws.ID, in.Project, in.Question)
	if err != nil {
		return cli.QuestionView{}, err
	}
	if in.PushClickUp {
		var connIDPtr *uuid.UUID
		if ref := strings.TrimSpace(in.Connection); ref != "" {
			cid, cErr := eng.resolveTrackerConnectionID(authCtx, ws.ID, tracker.ProviderClickUp, ref)
			if cErr != nil {
				return cli.QuestionView{}, cErr
			}
			connIDPtr = &cid
		}
		res, pErr := eng.trackerSvc.PublishQuestionComment(authCtx, tracker.PublishQuestionCommentInput{
			WorkspaceID:  ws.ID,
			QuestionID:   target.ID,
			ConnectionID: connIDPtr,
			CommentBody:  in.CommentBody,
			NotifyAll:    in.NotifyAll,
		})
		if pErr != nil {
			return cli.QuestionView{}, pErr
		}
		return eng.buildQuestionView(authCtx, ws.ID, res.Question), nil
	}
	submitted, err := eng.questionSvc.SubmitQuestion(authCtx, question.SubmitQuestionInput{
		WorkspaceID: ws.ID,
		QuestionID:  target.ID,
		Note:        in.Note,
	})
	if err != nil {
		return cli.QuestionView{}, err
	}
	return eng.buildQuestionView(authCtx, ws.ID, submitted), nil
}

// ReopenQuestion transitions a submitted, resolved, or dismissed question back to open status.
func (c *dualModeClient) ReopenQuestion(ctx context.Context, in cli.ReopenQuestionInput) (cli.QuestionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteReopenQuestion(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.QuestionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveQuestionInProjectRef(authCtx, ws.ID, in.Project, in.Question)
	if err != nil {
		return cli.QuestionView{}, err
	}
	reopened, err := eng.questionSvc.ReopenQuestion(authCtx, question.ReopenQuestionInput{
		WorkspaceID: ws.ID,
		QuestionID:  target.ID,
		Note:        in.Note,
	})
	if err != nil {
		return cli.QuestionView{}, err
	}
	return eng.buildQuestionView(authCtx, ws.ID, reopened), nil
}

// DismissQuestion closes a question as dismissed with an optional rationale.
func (c *dualModeClient) DismissQuestion(ctx context.Context, in cli.DismissQuestionInput) (cli.QuestionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteDismissQuestion(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.QuestionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveQuestionInProjectRef(authCtx, ws.ID, in.Project, in.Question)
	if err != nil {
		return cli.QuestionView{}, err
	}
	dismissed, err := eng.questionSvc.DismissQuestion(authCtx, question.DismissQuestionInput{
		WorkspaceID: ws.ID,
		QuestionID:  target.ID,
		Reason:      in.Reason,
	})
	if err != nil {
		return cli.QuestionView{}, err
	}
	return eng.buildQuestionView(authCtx, ws.ID, dismissed), nil
}

// DeleteQuestion soft-deletes a question within a workspace.
func (c *dualModeClient) DeleteQuestion(ctx context.Context, in cli.DeleteQuestionInput) (cli.DeleteQuestionResultView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteDeleteQuestion(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.DeleteQuestionResultView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	target, err := eng.resolveQuestionInProjectRef(authCtx, ws.ID, in.Project, in.Question)
	if err != nil {
		return cli.DeleteQuestionResultView{}, err
	}
	if err := eng.questionSvc.DeleteQuestion(authCtx, ws.ID, target.ID); err != nil {
		return cli.DeleteQuestionResultView{}, err
	}
	return cli.DeleteQuestionResultView{
		WorkspaceID:       ws.ID.String(),
		DeletedQuestionID: target.ID.String(),
		DeletedKey:        target.Identifier,
	}, nil
}

func (e *localEngine) buildQuestionView(ctx context.Context, wsID uuid.UUID, q question.Question) cli.QuestionView {
	views := e.buildQuestionViews(ctx, wsID, []question.Question{q})
	if len(views) == 0 {
		return cli.QuestionView{}
	}
	return views[0]
}

func (e *localEngine) buildQuestionViews(ctx context.Context, wsID uuid.UUID, items []question.Question) []cli.QuestionView {
	if len(items) == 0 {
		return nil
	}
	suppressCtx := authctx.WithSuppressTaskSignal(ctx)
	actorHandles := make(map[uuid.UUID]string)
	if members, err := e.workspaceRepo.ListMembers(suppressCtx, wsID); err == nil {
		for _, m := range members {
			actorHandles[m.ActorID] = firstNonEmpty(m.Handle, m.ActorID.String())
		}
	}
	objSlugs := make(map[uuid.UUID]string)
	taskKeys := make(map[uuid.UUID]string)

	out := make([]cli.QuestionView, 0, len(items))
	for _, q := range items {
		askedBy := q.AskedByActorID.String()
		if h, ok := actorHandles[q.AskedByActorID]; ok && h != "" {
			askedBy = h
		}
		var answeredBy string
		if q.AnsweredByActorID != nil && *q.AnsweredByActorID != uuid.Nil {
			answeredBy = q.AnsweredByActorID.String()
			if h, ok := actorHandles[*q.AnsweredByActorID]; ok && h != "" {
				answeredBy = h
			}
		}
		var objKey string
		if q.ObjectiveID != nil && *q.ObjectiveID != uuid.Nil {
			oid := *q.ObjectiveID
			if cached, ok := objSlugs[oid]; ok {
				objKey = cached
			} else if obj, err := e.objectiveSvc.GetObjective(suppressCtx, wsID, oid); err == nil {
				objKey = firstNonEmpty(obj.Slug, oid.String())
				objSlugs[oid] = objKey
			} else {
				objKey = oid.String()
				objSlugs[oid] = objKey
			}
		}
		rawTaskIDs := q.TaskIDs
		if len(rawTaskIDs) == 0 && q.TaskID != nil && *q.TaskID != uuid.Nil {
			rawTaskIDs = []uuid.UUID{*q.TaskID}
		}
		var (
			resolvedTaskIDs  []string
			resolvedTaskKeys []string
			taskKey          string
		)
		if len(rawTaskIDs) > 0 {
			resolvedTaskIDs = make([]string, 0, len(rawTaskIDs))
			resolvedTaskKeys = make([]string, 0, len(rawTaskIDs))
			for _, tid := range rawTaskIDs {
				if tid == uuid.Nil {
					continue
				}
				var key string
				if cached, ok := taskKeys[tid]; ok {
					key = cached
				} else if t, err := e.taskSvc.GetTask(suppressCtx, wsID, tid); err == nil {
					key = firstNonEmpty(t.Key, tid.String())
					taskKeys[tid] = key
				} else {
					key = tid.String()
					taskKeys[tid] = key
				}
				resolvedTaskIDs = append(resolvedTaskIDs, tid.String())
				resolvedTaskKeys = append(resolvedTaskKeys, key)
			}
			if len(resolvedTaskKeys) > 0 {
				taskKey = resolvedTaskKeys[0]
			}
		}
		answerMode := string(q.AnswerMode)
		if answerMode == "" {
			answerMode = string(question.AnswerModeText)
		}
		var selectedIDs []string
		if len(q.SelectedOptionIDs) > 0 {
			selectedIDs = append([]string(nil), q.SelectedOptionIDs...)
		}
		var submittedAtCopy *time.Time
		if q.SubmittedAt != nil && !q.SubmittedAt.IsZero() {
			ts := q.SubmittedAt.UTC()
			submittedAtCopy = &ts
		}
		var extLastSyncedCopy *time.Time
		if q.ExternalLastSyncedAt != nil && !q.ExternalLastSyncedAt.IsZero() {
			ts := q.ExternalLastSyncedAt.UTC()
			extLastSyncedCopy = &ts
		}
		var extReplies []cli.QuestionExternalReplyView
		if len(q.ExternalReplies) > 0 {
			extReplies = make([]cli.QuestionExternalReplyView, 0, len(q.ExternalReplies))
			for _, r := range q.ExternalReplies {
				extReplies = append(extReplies, cli.QuestionExternalReplyView{
					ID:         r.ID,
					AuthorID:   r.AuthorID,
					AuthorName: r.AuthorName,
					Body:       r.Body,
					CreatedAt:  r.CreatedAt.UTC(),
					IsSelf:     r.IsSelf,
				})
			}
		}
		var answeredAtCopy *time.Time
		if q.AnsweredAt != nil && !q.AnsweredAt.IsZero() {
			ts := q.AnsweredAt.UTC()
			answeredAtCopy = &ts
		}
		out = append(out, cli.QuestionView{
			ID:                   q.ID.String(),
			WorkspaceID:          q.WorkspaceID.String(),
			ProjectID:            q.ProjectID.String(),
			Key:                  q.Identifier,
			ObjectiveKey:         objKey,
			TaskKey:              taskKey,
			TaskKeys:             resolvedTaskKeys,
			TaskIDs:              resolvedTaskIDs,
			Title:                q.Title,
			Context:              q.Context,
			Status:               string(q.Status),
			Priority:             int(q.PriorityRank),
			AnswerMode:           answerMode,
			Options:              domainQuestionOptionsToCLI(q.Options),
			AllowCustomAnswer:    q.AllowCustomAnswer,
			SelectedOptionIDs:    selectedIDs,
			Answer:               q.Answer,
			SubmittedAt:          submittedAtCopy,
			SubmittedNote:        q.SubmittedNote,
			ExternalProvider:     q.ExternalProvider,
			ExternalTaskID:       q.ExternalTaskID,
			ExternalCommentID:    q.ExternalCommentID,
			ExternalCommentURL:   q.ExternalCommentURL,
			ExternalReplies:      extReplies,
			ExternalLastSyncedAt: extLastSyncedCopy,
			GitBranch:            q.GitBranch,
			AskedBy:              askedBy,
			AnsweredBy:           answeredBy,
			AnsweredAt:           answeredAtCopy,
			CreatedAt:            q.CreatedAt,
			UpdatedAt:            q.UpdatedAt,
		})
	}
	return out
}

func cliQuestionOptionsToDomain(opts []cli.QuestionOptionView) []question.Option {
	if len(opts) == 0 {
		return nil
	}
	out := make([]question.Option, 0, len(opts))
	for _, o := range opts {
		out = append(out, question.Option{
			ID:          o.ID,
			Label:       o.Label,
			Description: o.Description,
			Recommended: o.Recommended,
		})
	}
	return out
}

func domainQuestionOptionsToCLI(opts []question.Option) []cli.QuestionOptionView {
	if len(opts) == 0 {
		return nil
	}
	out := make([]cli.QuestionOptionView, 0, len(opts))
	for _, o := range opts {
		out = append(out, cli.QuestionOptionView{
			ID:          o.ID,
			Label:       o.Label,
			Description: o.Description,
			Recommended: o.Recommended,
		})
	}
	return out
}

// =============================================================================
// Projection & Rollup Helpers
// =============================================================================

func (e *localEngine) populateObjectiveTaskCounts(ctx context.Context, wsID, projID uuid.UUID, view *cli.ObjectiveView, objID uuid.UUID) {
	rows, err := e.taskSvc.PollWorkQueue(ctx, task.AgentWorkQueueFilter{
		WorkspaceID: wsID,
		ProjectID:   projID,
		ObjectiveID: &objID,
		Statuses: []task.Status{
			task.StatusBacklog,
			task.StatusReady,
			task.StatusInProgress,
			task.StatusInReview,
			task.StatusBlocked,
			task.StatusDone,
		},
		Limit: 100,
	})
	if err != nil {
		return
	}
	total, done, blocked := 0, 0, 0
	for _, r := range rows {
		total++
		if r.Status == task.StatusDone {
			done++
		}
		if r.UnresolvedBlockerCount > 0 || r.Status == task.StatusBlocked {
			blocked++
		}
	}
	view.TotalTasks = total
	view.CompletedTasks = done
	view.BlockedTasks = blocked
}

func (e *localEngine) buildTaskView(
	ctx context.Context,
	wsID uuid.UUID,
	t task.Task,
	includeDeps, includeSubtasks, includeComments bool,
) cli.TaskView {
	ctx = authctx.WithSuppressTaskSignal(ctx)
	var lastSignalCopy *time.Time
	if t.LastSignalAt != nil && !t.LastSignalAt.IsZero() {
		sig := t.LastSignalAt.UTC()
		lastSignalCopy = &sig
	}
	v := cli.TaskView{
		ID:          t.ID.String(),
		WorkspaceID: t.WorkspaceID.String(),
		ProjectID:   t.ProjectID.String(),
		Key:         t.Key,
		ExternalID:  t.ExternalID,
		Title:       t.Title,
		Description: t.Description,
		State:       displayWorkflowStateName(t.Status),
		Category:    canonicalCategoryForStatus(t.Status),
		Priority:    mapDomainPriorityToCLI(t.Priority),
		Labels:      t.TagsCopy(),
		Acceptance:     strings.Join(t.AcceptanceCriteriaCopy(), "\n"),
		Blocked:        t.UnresolvedBlockerCount > 0 || t.Status == task.StatusBlocked,
		HasMarkdownDoc: t.HasMarkdownDoc,
		LastSignalAt:   lastSignalCopy,
		GitBranch:      t.GitBranch,
		CreatedAt:      t.CreatedAt,
		UpdatedAt:      t.UpdatedAt,
	}
	if t.ObjectiveID != nil {
		if obj, err := e.objectiveSvc.GetObjective(ctx, wsID, *t.ObjectiveID); err == nil {
			v.ObjectiveKey = obj.Slug
		}
	}
	if t.ParentTaskID != nil {
		if pt, err := e.taskSvc.GetTask(ctx, wsID, *t.ParentTaskID); err == nil {
			v.ParentKey = pt.Key
		}
	}
	if t.AssigneeActorID != nil && *t.AssigneeActorID != uuid.Nil {
		v.Assignee = t.AssigneeActorID.String()
		if members, err := e.workspaceRepo.ListMembers(ctx, wsID); err == nil {
			for _, m := range members {
				if m.ActorID == *t.AssigneeActorID {
					v.Assignee = firstNonEmpty(m.Handle, m.ActorID.String())
					break
				}
			}
		}
	}
	if t.ActiveLease != nil {
		v.Lease = &cli.ClaimLeaseView{
			Holder:     firstNonEmpty(t.ActiveLease.HolderHandle, t.ActiveLease.HolderActorID.String()),
			LeaseToken: t.ActiveLease.LeaseToken,
			AcquiredAt: t.ActiveLease.AcquiredAt,
			ExpiresAt:  t.ActiveLease.ExpiresAt,
		}
	}
	if includeDeps {
		if rels, err := e.taskSvc.ListRelations(ctx, wsID, t.ID); err == nil {
			for _, rel := range rels {
				if rel.Type != task.RelationBlocks {
					continue
				}
				if rel.TargetTaskID == t.ID {
					if up, upErr := e.taskSvc.GetTask(ctx, wsID, rel.SourceTaskID); upErr == nil && !up.Status.IsTerminal() {
						v.BlockedBy = append(v.BlockedBy, up.Key)
					}
				} else if rel.SourceTaskID == t.ID {
					if down, downErr := e.taskSvc.GetTask(ctx, wsID, rel.TargetTaskID); downErr == nil {
						v.Blocks = append(v.Blocks, down.Key)
					}
				}
			}
		}
	}
	if includeSubtasks {
		parentCopy := t.ID
		if subs, err := e.taskSvc.PollWorkQueue(ctx, task.AgentWorkQueueFilter{
			WorkspaceID:  wsID,
			ProjectID:    t.ProjectID,
			ParentTaskID: &parentCopy,
			Statuses: []task.Status{
				task.StatusBacklog, task.StatusReady, task.StatusInProgress,
				task.StatusInReview, task.StatusBlocked, task.StatusDone,
			},
			Limit: 50,
		}); err == nil {
			for _, s := range subs {
				v.Subtasks = append(v.Subtasks, toTaskSummaryView(s))
			}
		}
	}
	if includeComments {
		if cms, err := e.taskSvc.ListComments(ctx, wsID, t.ID, 25); err == nil {
			for _, cm := range cms {
				v.Comments = append(v.Comments, cli.CommentView{
					ID:        cm.ID.String(),
					TaskID:    t.ID.String(),
					TaskKey:   t.Key,
					Author:    firstNonEmpty(cm.AuthorHandle, cm.AuthorActorID.String()),
					Kind:      string(cm.Kind),
					Body:      cm.Body,
					CreatedAt: cm.CreatedAt,
				})
			}
		}
	}
	if e.questionSvc != nil {
		taskIDCopy := t.ID
		if linked, err := e.questionSvc.ListQuestions(ctx, question.ListQuestionsFilter{
			WorkspaceID: wsID,
			ProjectID:   t.ProjectID,
			TaskID:      &taskIDCopy,
			Limit:       100,
		}); err == nil && len(linked) > 0 {
			active := make([]question.Question, 0, len(linked))
			for _, q := range linked {
				if q.Status == question.StatusDismissed {
					continue
				}
				active = append(active, q)
			}
			if len(active) > 0 {
				v.Questions = e.buildQuestionViews(ctx, wsID, active)
			}
		}
	}
	return v
}

func defaultCLIWorkflowStates(projID string) []cli.WorkflowStateView {
	return []cli.WorkflowStateView{
		{ID: deterministicUUID("state", projID, "backlog").String(), ProjectID: projID, Name: "Backlog", Category: "backlog", Position: 10},
		{ID: deterministicUUID("state", projID, "todo").String(), ProjectID: projID, Name: "Todo", Category: "todo", Position: 20},
		{ID: deterministicUUID("state", projID, "in_progress").String(), ProjectID: projID, Name: "In Progress", Category: "in_progress", Position: 30},
		{ID: deterministicUUID("state", projID, "in_review").String(), ProjectID: projID, Name: "In Review", Category: "review", Position: 40},
		{ID: deterministicUUID("state", projID, "blocked").String(), ProjectID: projID, Name: "Blocked", Category: "blocked", Position: 50},
		{ID: deterministicUUID("state", projID, "done").String(), ProjectID: projID, Name: "Done", Category: "done", Position: 60},
		{ID: deterministicUUID("state", projID, "canceled").String(), ProjectID: projID, Name: "Canceled", Category: "canceled", Position: 70},
		{ID: deterministicUUID("state", projID, "archived").String(), ProjectID: projID, Name: "Archived", Category: "archived", Position: 80},
	}
}

func toWorkspaceView(ws workspace.Workspace) cli.WorkspaceView {
	return cli.WorkspaceView{
		ID:                     ws.ID.String(),
		Slug:                   ws.Slug,
		Name:                   ws.Name,
		Description:            ws.Description,
		DefaultLeaseTTLSeconds: ws.DefaultLeaseTTLSeconds,
		CreatedAt:              ws.CreatedAt,
		UpdatedAt:              ws.UpdatedAt,
	}
}

func toProjectView(p project.Project) cli.ProjectView {
	return cli.ProjectView{
		ID:             p.ID.String(),
		WorkspaceID:    p.WorkspaceID.String(),
		Slug:           p.Slug,
		Key:            p.KeyPrefix,
		Name:           p.Name,
		Description:    p.Description,
		Status:         string(p.Status),
		HasMarkdownDoc: p.HasMarkdownDoc,
		CreatedAt:      p.CreatedAt,
		UpdatedAt:      p.UpdatedAt,
	}
}

func toObjectiveView(o objective.Objective, kind, owner string) cli.ObjectiveView {
	td := ""
	if o.TargetDate != nil && !o.TargetDate.IsZero() {
		td = o.TargetDate.UTC().Format("2006-01-02")
	}
	return cli.ObjectiveView{
		ID:              o.ID.String(),
		WorkspaceID:     o.WorkspaceID.String(),
		ProjectID:       o.ProjectID.String(),
		Key:             o.Slug,
		Kind:            firstNonEmpty(kind, "goal"),
		Title:           o.Title,
		Summary:         o.Summary,
		SuccessCriteria: o.SuccessCriteriaCopy(),
		Status:          string(o.Status),
		Priority:        int(o.PriorityRank),
		TargetDate:      td,
		GitBranch:       o.GitBranch,
		Owner:           owner,
		CreatedAt:       o.CreatedAt,
		UpdatedAt:       o.UpdatedAt,
	}
}

func toTaskSummaryView(s task.CompactTaskSummary) cli.TaskSummaryView {
	var lastSignalCopy *time.Time
	if s.LastSignalAt != nil && !s.LastSignalAt.IsZero() {
		sig := s.LastSignalAt.UTC()
		lastSignalCopy = &sig
	}
	var leaseExpCopy *time.Time
	if s.LeaseExpiresAt != nil && !s.LeaseExpiresAt.IsZero() {
		exp := s.LeaseExpiresAt.UTC()
		leaseExpCopy = &exp
	}
	return cli.TaskSummaryView{
		ID:             s.ID.String(),
		Key:            s.Key,
		ExternalID:     s.ExternalID,
		Title:          s.Title,
		State:          displayWorkflowStateName(s.Status),
		Category:       canonicalCategoryForStatus(s.Status),
		Priority:       mapDomainPriorityToCLI(s.Priority),
		ObjectiveKey:   s.ObjectiveSlug,
		ParentKey:      s.ParentKey,
		Holder:         s.HolderHandle,
		LeaseExpiresAt: leaseExpCopy,
		Labels:         append([]string(nil), s.Tags...),
		Blocked:        s.UnresolvedBlockerCount > 0 || s.Status == task.StatusBlocked,
		HasMarkdownDoc: s.HasMarkdownDoc,
		LastSignalAt:   lastSignalCopy,
		GitBranch:      s.GitBranch,
		UpdatedAt:      s.UpdatedAt,
	}
}

func toAuditEventView(r audit.Record) cli.AuditEventView {
	oldRaw := string(r.OldValuesCopy())
	newRaw := string(r.NewValuesCopy())
	return cli.AuditEventView{
		ID:          r.ID.String(),
		WorkspaceID: r.WorkspaceID.String(),
		Actor:       firstNonEmpty(r.ActorHandle, r.ActorID.String()),
		ActorKind:   string(r.ActorKind),
		Action:      string(r.Action),
		EntityType:  r.ResourceType,
		EntityID:    r.ResourceID,
		Summary:     summarizeAuditPayload(string(r.Action), r.ResourceType, newRaw, oldRaw),
		OldValues:   oldRaw,
		NewValues:   newRaw,
		OccurredAt:  r.OccurredAt,
	}
}

func summarizeAuditPayload(action, entityType, newRaw, oldRaw string) string {
	for _, raw := range []string{newRaw, oldRaw} {
		if strings.TrimSpace(raw) == "" {
			continue
		}
		var m map[string]any
		if err := json.Unmarshal([]byte(raw), &m); err == nil {
			key, _ := m["key"].(string)
			slug, _ := m["slug"].(string)
			title, _ := m["title"].(string)
			name, _ := m["name"].(string)
			status, _ := m["status"].(string)
			label := firstNonEmpty(key, slug)
			desc := firstNonEmpty(title, name)
			if label != "" && desc != "" {
				if status != "" {
					return fmt.Sprintf("%s: %s [%s]", label, desc, status)
				}
				return fmt.Sprintf("%s: %s", label, desc)
			}
			if desc != "" {
				return desc
			}
			if label != "" {
				return label
			}
		}
	}
	return fmt.Sprintf("%s %s", action, entityType)
}

func mapCLIObjectiveKind(raw string) objective.Kind {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "milestone":
		return objective.KindMilestone
	case "cycle":
		return objective.KindCycle
	default:
		return objective.KindGoal
	}
}

func mapCLIObjectiveStatus(raw string) objective.Status {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "planned", "draft":
		return objective.StatusDraft
	case "at_risk", "at-risk":
		return objective.StatusAtRisk
	case "achieved", "completed", "done":
		return objective.StatusAchieved
	case "dropped", "canceled", "cancelled", "superseded":
		return objective.StatusDropped
	default:
		return objective.StatusActive
	}
}

func matchesObjectiveStatusFilter(domainSt objective.Status, viewSt, filter string) bool {
	if strings.EqualFold(viewSt, filter) {
		return true
	}
	switch strings.ToLower(strings.TrimSpace(filter)) {
	case "planned", "draft":
		return domainSt == objective.StatusDraft
	case "active":
		return domainSt == objective.StatusActive
	case "at_risk", "at-risk":
		return domainSt == objective.StatusAtRisk
	case "achieved", "completed", "done":
		return domainSt == objective.StatusAchieved
	case "dropped", "canceled", "cancelled", "superseded":
		return domainSt == objective.StatusDropped
	default:
		return false
	}
}

func mapCLITaskKind(raw string) task.Kind {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "epic":
		return task.KindEpic
	case "bug":
		return task.KindBug
	case "chore", "task":
		return task.KindChore
	case "research", "issue":
		return task.KindResearch
	default:
		return task.KindFeature
	}
}

func mapCLIAuditAction(raw string) tx.AuditAction {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	lower := strings.ToLower(trimmed)
	lower = strings.TrimPrefix(lower, "audit_action_")
	if dotIdx := strings.LastIndexByte(lower, '.'); dotIdx >= 0 {
		lower = lower[dotIdx+1:]
	}
	switch lower {
	case "create", "created":
		return tx.AuditActionCreate
	case "update", "updated":
		return tx.AuditActionUpdate
	case "delete", "deleted", "archived", "purged":
		return tx.AuditActionDelete
	case "transition", "transitioned", "move", "moved":
		return tx.AuditActionTransition
	case "claim", "claimed":
		return tx.AuditActionClaim
	case "release", "released":
		return tx.AuditActionRelease
	case "batchexec", "batch_exec", "exec", "executed":
		return tx.AuditActionBatchExec
	default:
		return tx.AuditAction(trimmed)
	}
}

func sliceGuideMarkdown(md, section string) string {
	norm := strings.ToLower(strings.TrimSpace(section))
	if norm == "" || norm == "all" {
		return md
	}
	parts := strings.Split(md, "\n---\n")
	if len(parts) < 4 {
		return md
	}
	switch norm {
	case "overview":
		return strings.TrimSpace(parts[0]) + "\n"
	case "filters", "queries", "search":
		return strings.TrimSpace(parts[1]) + "\n"
	case "syntax", "verbs", "mutations", "sdk":
		return strings.TrimSpace(parts[2]) + "\n"
	case "examples", "recipes":
		return strings.TrimSpace(parts[3]) + "\n"
	default:
		return md
	}
}

func mapCLICommentKind(raw string) task.CommentKind {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "handoff":
		return task.CommentKindHandoff
	case "decision", "resolution":
		return task.CommentKindDecision
	case "blocker", "blocker_report":
		return task.CommentKindBlocker
	case "progress", "verification":
		return task.CommentKindProgress
	default:
		return task.CommentKindNote
	}
}

// IntegrationClient Local Implementation
// =============================================================================

// Configure creates or updates a workspace external tracker connection with write-only credentials.
func (c *dualModeClient) Configure(ctx context.Context, in cli.IntegrationConfigureInput) (cli.IntegrationConnectionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationConfigure(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationConnectionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	prov, err := tracker.ParseProviderKind(in.Provider)
	if err != nil {
		return cli.IntegrationConnectionView{}, err
	}

	req := tracker.UpsertConnectionInput{
		WorkspaceID:   ws.ID,
		CreateNew:     in.CreateNew,
		Provider:      prov,
		APIToken:      in.APIToken,
		ClearAPIToken: in.ClearAPIToken,
		Enabled:       true,
	}
	if !in.CreateNew {
		var (
			existing tracker.ConnectionSummary
			getErr   error
		)
		if ref := strings.TrimSpace(in.Connection); ref != "" {
			cid, rErr := eng.resolveTrackerConnectionID(authCtx, ws.ID, prov, ref)
			if rErr != nil {
				return cli.IntegrationConnectionView{}, rErr
			}
			req.ConnectionID = &cid
			existing, getErr = eng.trackerSvc.GetConnectionByID(authCtx, ws.ID, cid)
		} else {
			existing, getErr = eng.trackerSvc.GetConnection(authCtx, ws.ID, prov)
		}
		if getErr == nil {
			req.DisplayName = existing.DisplayName
			req.APIBaseURL = existing.APIBaseURL
			req.DefaultTeamID = existing.DefaultTeamID
			req.DefaultTeamName = existing.DefaultTeamName
			req.Enabled = existing.Enabled
			req.PollIntervalSeconds = existing.PollIntervalSeconds
		} else if !errors.Is(getErr, errs.ErrNotFound) {
			return cli.IntegrationConnectionView{}, getErr
		}
	}

	if in.DisplayName != nil {
		req.DisplayName = *in.DisplayName
	}
	if in.APIBaseURL != nil {
		req.APIBaseURL = *in.APIBaseURL
	}
	if in.DefaultTeamID != nil {
		req.DefaultTeamID = *in.DefaultTeamID
	}
	if in.DefaultTeamName != nil {
		req.DefaultTeamName = *in.DefaultTeamName
	}
	if in.Enabled != nil {
		req.Enabled = *in.Enabled
	}
	if in.PollIntervalSeconds != nil {
		req.PollIntervalSeconds = *in.PollIntervalSeconds
	}

	conn, err := eng.trackerSvc.UpsertConnection(authCtx, req)
	if err != nil {
		return cli.IntegrationConnectionView{}, err
	}
	return trackerConnToCLI(conn), nil
}

// ListConnections lists all active redacted tracker connections for the requested provider.
func (c *dualModeClient) ListConnections(ctx context.Context, workspaceRef, provider string) (cli.IntegrationConnectionsListView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationListConnections(ctx, opts, workspaceRef, provider)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationConnectionsListView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	prov, err := tracker.ParseProviderKind(provider)
	if err != nil {
		return cli.IntegrationConnectionsListView{}, err
	}
	items, err := eng.trackerSvc.ListConnections(authCtx, ws.ID)
	if err != nil {
		return cli.IntegrationConnectionsListView{}, err
	}
	out := cli.IntegrationConnectionsListView{
		WorkspaceID: ws.ID.String(),
		Provider:    string(prov),
		Connections: make([]cli.IntegrationConnectionView, 0, len(items)),
	}
	for _, item := range items {
		if item.Provider == prov {
			out.Connections = append(out.Connections, trackerConnToCLI(item))
		}
	}
	return out, nil
}

// DeleteConnection soft-deletes a specific tracker connection and cascades removal to its bindings.
func (c *dualModeClient) DeleteConnection(ctx context.Context, in cli.IntegrationDeleteConnectionInput) (cli.IntegrationDeleteConnectionView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationDeleteConnection(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationDeleteConnectionView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	prov, err := tracker.ParseProviderKind(in.Provider)
	if err != nil {
		return cli.IntegrationDeleteConnectionView{}, err
	}
	cid, err := eng.resolveTrackerConnectionID(authCtx, ws.ID, prov, in.Connection)
	if err != nil {
		return cli.IntegrationDeleteConnectionView{}, err
	}
	deleted, err := eng.trackerSvc.DeleteConnectionByID(authCtx, ws.ID, cid)
	if err != nil {
		return cli.IntegrationDeleteConnectionView{}, err
	}
	return cli.IntegrationDeleteConnectionView{
		WorkspaceID:  ws.ID.String(),
		Provider:     string(prov),
		ConnectionID: cid.String(),
		Deleted:      deleted,
	}, nil
}

// Test verifies saved upstream credentials for the requested workspace provider.
func (c *dualModeClient) Test(ctx context.Context, in cli.IntegrationTestInput) (cli.IntegrationTestView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationTest(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationTestView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	prov, err := tracker.ParseProviderKind(in.Provider)
	if err != nil {
		return cli.IntegrationTestView{}, err
	}
	var connIDPtr *uuid.UUID
	if ref := strings.TrimSpace(in.Connection); ref != "" {
		cid, rErr := eng.resolveTrackerConnectionID(authCtx, ws.ID, prov, ref)
		if rErr != nil {
			return cli.IntegrationTestView{}, rErr
		}
		connIDPtr = &cid
	}
	res, err := eng.trackerSvc.TestConnection(authCtx, tracker.TestConnectionInput{
		WorkspaceID:  ws.ID,
		ConnectionID: connIDPtr,
		Provider:     prov,
	})
	if err != nil {
		return cli.IntegrationTestView{}, err
	}
	out := cli.IntegrationTestView{
		Provider: string(prov),
		OK:       res.OK,
		User:     trackerUserToCLI(res.User),
		Teams:    trackerTeamsToCLI(res.Teams),
	}
	if res.Connection != nil {
		v := trackerConnToCLI(*res.Connection)
		out.Connection = &v
	}
	return out, nil
}

// Discover inspects accessible upstream teams, spaces, folders, lists, and statuses.
func (c *dualModeClient) Discover(ctx context.Context, in cli.IntegrationDiscoverInput) (cli.IntegrationHierarchyView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationDiscover(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationHierarchyView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	prov, err := tracker.ParseProviderKind(in.Provider)
	if err != nil {
		return cli.IntegrationHierarchyView{}, err
	}
	var connIDPtr *uuid.UUID
	if ref := strings.TrimSpace(in.Connection); ref != "" {
		cid, rErr := eng.resolveTrackerConnectionID(authCtx, ws.ID, prov, ref)
		if rErr != nil {
			return cli.IntegrationHierarchyView{}, rErr
		}
		connIDPtr = &cid
	}
	h, err := eng.trackerSvc.DiscoverHierarchy(authCtx, tracker.DiscoverHierarchyInput{
		WorkspaceID:  ws.ID,
		ConnectionID: connIDPtr,
		Provider:     prov,
		TeamID:       in.TeamID,
	})
	if err != nil {
		return cli.IntegrationHierarchyView{}, err
	}
	return cli.IntegrationHierarchyView{
		Provider: string(prov),
		User:     trackerUserToCLI(h.User),
		Teams:    trackerTeamsToCLI(h.Teams),
	}, nil
}

// Bind creates or updates a Flowsk project to external tracker list binding.
func (c *dualModeClient) Bind(ctx context.Context, in cli.IntegrationBindInput) (cli.IntegrationBindingView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationBind(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationBindingView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, firstNonEmpty(in.Project, opts.Project))
	if err != nil {
		return cli.IntegrationBindingView{}, err
	}
	prov, err := tracker.ParseProviderKind(in.Provider)
	if err != nil {
		return cli.IntegrationBindingView{}, err
	}
	dir, err := tracker.ParseSyncDirection(in.SyncDirection)
	if err != nil {
		return cli.IntegrationBindingView{}, err
	}
	scopeKind, err := tracker.ParseBindingScope(in.ScopeKind)
	if err != nil {
		return cli.IntegrationBindingView{}, err
	}
	var connIDPtr *uuid.UUID
	if ref := strings.TrimSpace(in.Connection); ref != "" {
		cid, rErr := eng.resolveTrackerConnectionID(authCtx, ws.ID, prov, ref)
		if rErr != nil {
			return cli.IntegrationBindingView{}, rErr
		}
		connIDPtr = &cid
	}
	b, err := eng.trackerSvc.UpsertProjectBinding(authCtx, tracker.UpsertProjectBindingInput{
		WorkspaceID:         ws.ID,
		ConnectionID:        connIDPtr,
		ProjectID:           proj.ID,
		Provider:            prov,
		ScopeKind:           scopeKind,
		ExternalTeamID:      in.ExternalTeamID,
		ExternalSpaceID:     in.ExternalSpaceID,
		ExternalSpaceName:   in.ExternalSpaceName,
		ExternalFolderID:    in.ExternalFolderID,
		ExternalFolderName:  in.ExternalFolderName,
		ExternalListID:      in.ExternalListID,
		ExternalListName:    in.ExternalListName,
		SyncDirection:       dir,
		OnlyAssignedToMe:    in.OnlyAssignedToMe,
		IncludeClosed:       in.IncludeClosed,
		AutoArchiveUpstream: in.AutoArchiveUpstream,
		StatusMapping: tracker.StatusMapping{
			PullMap: in.StatusMapping.PullMap,
			PushMap: in.StatusMapping.PushMap,
		}.Clone(),
		Enabled: in.Enabled,
	})
	if err != nil {
		return cli.IntegrationBindingView{}, err
	}
	return trackerBindingToCLI(b), nil
}

// Unbind detaches a project binding by UUID or by (project, external list ID).
func (c *dualModeClient) Unbind(ctx context.Context, in cli.IntegrationUnbindInput) (cli.IntegrationUnbindView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationUnbind(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationUnbindView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	prov, err := tracker.ParseProviderKind(in.Provider)
	if err != nil {
		return cli.IntegrationUnbindView{}, err
	}

	var targetID uuid.UUID
	projOut := ""
	listOut := strings.TrimSpace(in.ExternalListID)
	folderOut := strings.TrimSpace(in.ExternalFolderID)

	if bidRaw := strings.TrimSpace(in.BindingID); bidRaw != "" {
		parsed, pErr := uuid.Parse(bidRaw)
		if pErr != nil || parsed == uuid.Nil {
			return cli.IntegrationUnbindView{}, errs.Validation("app.IntegrationClient.Unbind", fmt.Sprintf("invalid binding-id %q: expected UUID", bidRaw))
		}
		targetID = parsed
	} else {
		proj, pErr := eng.resolveProject(authCtx, ws.ID, firstNonEmpty(in.Project, opts.Project))
		if pErr != nil {
			return cli.IntegrationUnbindView{}, pErr
		}
		projOut = proj.ID.String()
		bindings, lErr := eng.trackerSvc.ListProjectBindings(authCtx, ws.ID, &proj.ID)
		if lErr != nil {
			return cli.IntegrationUnbindView{}, lErr
		}
		matched := false
		for _, b := range bindings {
			if b.Provider != prov {
				continue
			}
			if listOut != "" && b.ScopeKind != tracker.BindingScopeFolder && b.ExternalListID == listOut {
				targetID = b.ID
				matched = true
				break
			}
			if folderOut != "" && b.ScopeKind == tracker.BindingScopeFolder && b.ExternalFolderID == folderOut {
				targetID = b.ID
				matched = true
				break
			}
		}
		if !matched {
			if folderOut != "" && listOut == "" {
				return cli.IntegrationUnbindView{}, errs.New(errs.ErrNotFound, "app.IntegrationClient.Unbind", fmt.Sprintf("no %s folder binding found for project %q folder %q", prov, proj.KeyPrefix, folderOut))
			}
			return cli.IntegrationUnbindView{}, errs.New(errs.ErrNotFound, "app.IntegrationClient.Unbind", fmt.Sprintf("no %s binding found for project %q list %q", prov, proj.KeyPrefix, listOut))
		}
	}

	deleted, err := eng.trackerSvc.DeleteProjectBinding(authCtx, ws.ID, targetID)
	if err != nil {
		return cli.IntegrationUnbindView{}, err
	}
	return cli.IntegrationUnbindView{
		WorkspaceID:      ws.ID.String(),
		Provider:         string(prov),
		ProjectID:        projOut,
		BindingID:        targetID.String(),
		ExternalListID:   listOut,
		ExternalFolderID: folderOut,
		Removed:          deleted,
	}, nil
}

// Status returns the redacted connection health and active bindings for a workspace or project.
func (c *dualModeClient) Status(ctx context.Context, workspaceRef, projectRef, provider string) (cli.IntegrationStatusView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationStatus(ctx, opts, workspaceRef, projectRef, provider)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationStatusView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), opts.Actor, "")
	prov, err := tracker.ParseProviderKind(provider)
	if err != nil {
		return cli.IntegrationStatusView{}, err
	}

	var projIDPtr *uuid.UUID
	if pRef := strings.TrimSpace(projectRef); pRef != "" {
		proj, pErr := eng.resolveProject(authCtx, ws.ID, pRef)
		if pErr != nil {
			return cli.IntegrationStatusView{}, pErr
		}
		pid := proj.ID
		projIDPtr = &pid
	}

	out := cli.IntegrationStatusView{
		WorkspaceID: ws.ID.String(),
		Provider:    string(prov),
		Bindings:    []cli.IntegrationBindingView{},
	}
	conns, lcErr := eng.trackerSvc.ListConnections(authCtx, ws.ID)
	if lcErr != nil {
		return cli.IntegrationStatusView{}, lcErr
	}
	for _, conn := range conns {
		if conn.Provider == prov {
			v := trackerConnToCLI(conn)
			out.Connections = append(out.Connections, v)
			if out.Connection == nil {
				vc := v
				out.Connection = &vc
			}
		}
	}

	bindings, bErr := eng.trackerSvc.ListProjectBindings(authCtx, ws.ID, projIDPtr)
	if bErr != nil {
		return cli.IntegrationStatusView{}, bErr
	}
	for _, b := range bindings {
		if b.Provider == prov {
			out.Bindings = append(out.Bindings, trackerBindingToCLI(b))
		}
	}
	return out, nil
}

// Sync triggers immediate live or dry-run synchronization for the matching bindings.
func (c *dualModeClient) Sync(ctx context.Context, in cli.IntegrationSyncInput) (cli.IntegrationTriggerSyncView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationSync(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationTriggerSyncView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	prov, err := tracker.ParseProviderKind(in.Provider)
	if err != nil {
		return cli.IntegrationTriggerSyncView{}, err
	}

	var projIDPtr *uuid.UUID
	if pRef := strings.TrimSpace(in.Project); pRef != "" {
		proj, pErr := eng.resolveProject(authCtx, ws.ID, pRef)
		if pErr != nil {
			return cli.IntegrationTriggerSyncView{}, pErr
		}
		pid := proj.ID
		projIDPtr = &pid
	}
	var bindingIDPtr *uuid.UUID
	if bidRaw := strings.TrimSpace(in.BindingID); bidRaw != "" {
		parsed, pErr := uuid.Parse(bidRaw)
		if pErr != nil || parsed == uuid.Nil {
			return cli.IntegrationTriggerSyncView{}, errs.Validation("app.IntegrationClient.Sync", fmt.Sprintf("invalid binding-id %q: expected UUID", bidRaw))
		}
		bindingIDPtr = &parsed
	}

	var connIDPtr *uuid.UUID
	if ref := strings.TrimSpace(in.Connection); ref != "" {
		cid, rErr := eng.resolveTrackerConnectionID(authCtx, ws.ID, prov, ref)
		if rErr != nil {
			return cli.IntegrationTriggerSyncView{}, rErr
		}
		connIDPtr = &cid
	}
	res, err := eng.trackerSvc.TriggerSync(authCtx, tracker.TriggerSyncInput{
		WorkspaceID:  ws.ID,
		Provider:     prov,
		ProjectID:    projIDPtr,
		BindingID:    bindingIDPtr,
		ConnectionID: connIDPtr,
		DryRun:       in.DryRun,
	})
	if err != nil {
		return cli.IntegrationTriggerSyncView{}, err
	}
	bindingViews := make([]cli.IntegrationSyncSummaryView, 0, len(res.Bindings))
	for _, b := range res.Bindings {
		bindingViews = append(bindingViews, trackerSyncSummaryToCLI(b))
	}
	return cli.IntegrationTriggerSyncView{
		Provider: string(prov),
		Summary:  trackerSyncSummaryToCLI(res.Summary),
		Bindings: bindingViews,
	}, nil
}

// SyncReplies pulls threaded ClickUp replies for submitted externally-linked questions.
func (c *dualModeClient) SyncReplies(ctx context.Context, in cli.IntegrationSyncRepliesInput) (cli.IntegrationSyncRepliesView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteIntegrationSyncReplies(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.IntegrationSyncRepliesView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	prov, err := tracker.ParseProviderKind(in.Provider)
	if err != nil {
		return cli.IntegrationSyncRepliesView{}, err
	}
	var projIDPtr *uuid.UUID
	if pRef := strings.TrimSpace(in.Project); pRef != "" {
		proj, pErr := eng.resolveProject(authCtx, ws.ID, pRef)
		if pErr != nil {
			return cli.IntegrationSyncRepliesView{}, pErr
		}
		pid := proj.ID
		projIDPtr = &pid
	}
	var qIDPtr *uuid.UUID
	if qRef := strings.TrimSpace(in.Question); qRef != "" {
		qTarget, qErr := eng.resolveQuestionInProjectRef(authCtx, ws.ID, in.Project, qRef)
		if qErr != nil {
			return cli.IntegrationSyncRepliesView{}, qErr
		}
		qid := qTarget.ID
		qIDPtr = &qid
	}
	res, err := eng.trackerSvc.SyncQuestionReplies(authCtx, tracker.SyncQuestionRepliesInput{
		WorkspaceID: ws.ID,
		ProjectID:   projIDPtr,
		QuestionID:  qIDPtr,
		Provider:    prov,
	})
	if err != nil {
		return cli.IntegrationSyncRepliesView{}, err
	}
	return cli.IntegrationSyncRepliesView{
		WorkspaceID:     ws.ID.String(),
		Provider:        string(prov),
		CheckedCount:    res.CheckedCount,
		UpdatedCount:    res.UpdatedCount,
		NewRepliesCount: res.NewRepliesCount,
		Questions:       eng.buildQuestionViews(authCtx, ws.ID, res.Questions),
	}, nil
}

func (e *localEngine) resolveTrackerConnectionID(ctx context.Context, wsID uuid.UUID, prov tracker.ProviderKind, ref string) (uuid.UUID, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed == "" {
		return uuid.Nil, errs.Validation("app.resolveTrackerConnectionID", "connection reference must not be empty")
	}
	if parsed, err := uuid.Parse(trimmed); err == nil && parsed != uuid.Nil {
		conn, gErr := e.trackerSvc.GetConnectionByID(ctx, wsID, parsed)
		if gErr != nil {
			return uuid.Nil, gErr
		}
		return conn.ID, nil
	}
	conns, err := e.trackerSvc.ListConnections(ctx, wsID)
	if err != nil {
		return uuid.Nil, err
	}
	var matches []uuid.UUID
	for _, c := range conns {
		if c.Provider == prov && strings.EqualFold(strings.TrimSpace(c.DisplayName), trimmed) {
			matches = append(matches, c.ID)
		}
	}
	if len(matches) == 1 {
		return matches[0], nil
	}
	if len(matches) > 1 {
		return uuid.Nil, errs.Validation("app.resolveTrackerConnectionID", fmt.Sprintf("multiple %s connections named %q; pass connection UUID instead", prov, trimmed))
	}
	return uuid.Nil, errs.New(errs.ErrNotFound, "app.resolveTrackerConnectionID", fmt.Sprintf("no %s connection matching %q", prov, trimmed))
}

func trackerConnToCLI(c tracker.ConnectionSummary) cli.IntegrationConnectionView {
	return cli.IntegrationConnectionView{
		ID:                  c.ID.String(),
		WorkspaceID:         c.WorkspaceID.String(),
		Provider:            string(c.Provider),
		DisplayName:         c.DisplayName,
		HasAPIToken:         c.HasAPIToken,
		APITokenHint:        c.APITokenHint,
		APIBaseURL:          c.APIBaseURL,
		DefaultTeamID:       c.DefaultTeamID,
		DefaultTeamName:     c.DefaultTeamName,
		Enabled:             c.Enabled,
		PollIntervalSeconds: c.PollIntervalSeconds,
		LastTestedAt:        c.LastTestedAt,
		LastError:           c.LastError,
		CreatedAt:           c.CreatedAt,
		UpdatedAt:           c.UpdatedAt,
	}
}

func trackerUserToCLI(u tracker.ExternalUser) cli.IntegrationUserView {
	return cli.IntegrationUserView{
		ID:       u.ID,
		Username: u.Username,
		Email:    u.Email,
		Color:    u.Color,
	}
}

func trackerTeamsToCLI(teams []tracker.ExternalTeam) []cli.IntegrationTeamView {
	out := make([]cli.IntegrationTeamView, 0, len(teams))
	for _, tm := range teams {
		spaces := make([]cli.IntegrationSpaceView, 0, len(tm.Spaces))
		for _, sp := range tm.Spaces {
			folders := make([]cli.IntegrationFolderView, 0, len(sp.Folders))
			for _, fl := range sp.Folders {
				folders = append(folders, cli.IntegrationFolderView{
					ID:    fl.ID,
					Name:  fl.Name,
					Lists: trackerListsToCLI(fl.Lists),
				})
			}
			spaces = append(spaces, cli.IntegrationSpaceView{
				ID:              sp.ID,
				Name:            sp.Name,
				Folders:         folders,
				FolderlessLists: trackerListsToCLI(sp.FolderlessLists),
			})
		}
		out = append(out, cli.IntegrationTeamView{
			ID:     tm.ID,
			Name:   tm.Name,
			Color:  tm.Color,
			Spaces: spaces,
		})
	}
	return out
}

func trackerListsToCLI(lists []tracker.ExternalList) []cli.IntegrationListView {
	out := make([]cli.IntegrationListView, 0, len(lists))
	for _, l := range lists {
		statuses := make([]cli.IntegrationStatusOptionView, 0, len(l.Statuses))
		for _, s := range l.Statuses {
			statuses = append(statuses, cli.IntegrationStatusOptionView{
				Name:       s.Name,
				Type:       s.Type,
				Color:      s.Color,
				OrderIndex: s.OrderIndex,
			})
		}
		out = append(out, cli.IntegrationListView{
			ID:       l.ID,
			Name:     l.Name,
			Statuses: statuses,
		})
	}
	return out
}

func trackerBindingToCLI(b tracker.ProjectBinding) cli.IntegrationBindingView {
	var sumView *cli.IntegrationSyncSummaryView
	if b.LastSyncSummary != nil {
		sv := trackerSyncSummaryToCLI(*b.LastSyncSummary)
		sumView = &sv
	}
	sm := b.StatusMapping.Clone()
	return cli.IntegrationBindingView{
		ID:                 b.ID.String(),
		WorkspaceID:        b.WorkspaceID.String(),
		ProjectID:          b.ProjectID.String(),
		ConnectionID:       b.ConnectionID.String(),
		Provider:            string(b.Provider),
		ScopeKind:           string(b.ScopeKind),
		ExternalTeamID:      b.ExternalTeamID,
		ExternalSpaceID:     b.ExternalSpaceID,
		ExternalSpaceName:   b.ExternalSpaceName,
		ExternalFolderID:    b.ExternalFolderID,
		ExternalFolderName:  b.ExternalFolderName,
		ExternalListID:      b.ExternalListID,
		ExternalListName:    b.ExternalListName,
		SyncDirection:       string(b.SyncDirection),
		OnlyAssignedToMe:    b.OnlyAssignedToMe,
		IncludeClosed:       b.IncludeClosed,
		AutoArchiveUpstream: b.AutoArchiveUpstream,
		StatusMapping: cli.IntegrationStatusMappingView{
			PullMap: sm.PullMap,
			PushMap: sm.PushMap,
		},
		LastCursorMS:    b.LastCursorMS,
		LastSyncedAt:    b.LastSyncedAt,
		LastSyncStatus:  string(b.LastSyncStatus),
		LastSyncSummary: sumView,
		LastSyncError:   b.LastSyncError,
		Enabled:         b.Enabled,
		CreatedAt:       b.CreatedAt,
		UpdatedAt:       b.UpdatedAt,
	}
}

func trackerSyncSummaryToCLI(s tracker.SyncRunSummary) cli.IntegrationSyncSummaryView {
	items := make([]cli.IntegrationSyncItemView, 0, len(s.Items))
	for _, it := range s.Items {
		items = append(items, cli.IntegrationSyncItemView{
			TaskKey:     it.TaskKey,
			ExternalID:  it.ExternalID,
			ExternalURL: it.ExternalURL,
			Title:       it.Title,
			Action:      it.Action,
			Reason:      it.Reason,
		})
	}
	bindingID := ""
	if s.BindingID != uuid.Nil {
		bindingID = s.BindingID.String()
	}
	projID := ""
	if s.ProjectID != uuid.Nil {
		projID = s.ProjectID.String()
	}
	return cli.IntegrationSyncSummaryView{
		BindingID:   bindingID,
		ProjectID:   projID,
		Provider:    string(s.Provider),
		DryRun:      s.DryRun,
		Fetched:     s.Fetched,
		Created:     s.Created,
		Updated:     s.Updated,
		Pushed:      s.Pushed,
		Drifted:     s.Drifted,
		Skipped:               s.Skipped,
		Errors:                s.Errors,
		QuestionRepliesSynced: s.QuestionRepliesSynced,
		Archived:              s.Archived,
		StartedAt:             s.StartedAt,
		CompletedAt: s.CompletedAt,
		Items:       items,
	}
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}

// webhookModeClient bridges `cli.WebhookClient` cleanly across local SQLite/PG
// engines and remote ConnectRPC servers without colliding with `IntegrationClient`
// method names on `dualModeClient`.
type webhookModeClient struct {
	rt *Runtime
}

func toWebhookConfigView(c webhook.ProjectConfig) cli.WebhookConfigView {
	return cli.WebhookConfigView{
		ProjectID:    c.ProjectID.String(),
		WorkspaceID:  c.WorkspaceID.String(),
		SigningToken: c.SigningToken,
		CreatedAt:    c.CreatedAt,
		UpdatedAt:    c.UpdatedAt,
	}
}

func toWebhookView(w webhook.Webhook) cli.WebhookView {
	events := make([]string, len(w.Events))
	copy(events, w.Events)
	return cli.WebhookView{
		ID:                 w.ID.String(),
		WorkspaceID:        w.WorkspaceID.String(),
		ProjectID:          w.ProjectID.String(),
		Name:               w.Name,
		TargetURL:          w.TargetURL,
		Events:             events,
		Enabled:            w.Enabled,
		LastDeliveryStatus: w.LastDeliveryStatus,
		LastHTTPStatus:     w.LastHTTPStatus,
		LastDeliveredAt:    w.LastDeliveredAt,
		LastError:          w.LastError,
		CreatedAt:          w.CreatedAt,
		UpdatedAt:          w.UpdatedAt,
	}
}

func toWebhookDeliveryView(d webhook.Delivery) cli.WebhookDeliveryView {
	return cli.WebhookDeliveryView{
		ID:              d.ID.String(),
		WorkspaceID:     d.WorkspaceID.String(),
		ProjectID:       d.ProjectID.String(),
		WebhookID:       d.WebhookID.String(),
		EventType:       d.EventType,
		ResourceType:    d.ResourceType,
		ResourceID:      d.ResourceID,
		TargetURL:       d.TargetURL,
		PayloadJSON:     d.PayloadJSON,
		Status:          string(d.Status),
		AttemptCount:    d.AttemptCount,
		MaxAttempts:     d.MaxAttempts,
		HTTPStatus:      d.HTTPStatus,
		ResponseExcerpt: d.ResponseExcerpt,
		ErrorMessage:    d.ErrorMessage,
		DurationMS:      d.DurationMS,
		CreatedAt:       d.CreatedAt,
		DeliveredAt:     d.DeliveredAt,
	}
}

// GetToken retrieves (creating lazily if absent) a project's shared webhook security token.
func (c *webhookModeClient) GetToken(ctx context.Context, workspaceRef, projectRef, actorRef string) (cli.WebhookConfigView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookGetToken(ctx, opts, workspaceRef, projectRef, actorRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WebhookConfigView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actorRef, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, projectRef)
	if err != nil {
		return cli.WebhookConfigView{}, err
	}
	cfg, err := eng.webhookSvc.GetProjectConfig(authCtx, ws.ID, proj.ID)
	if err != nil {
		return cli.WebhookConfigView{}, err
	}
	return toWebhookConfigView(cfg), nil
}

// RotateToken replaces a project's shared webhook security token.
func (c *webhookModeClient) RotateToken(ctx context.Context, workspaceRef, projectRef, actorRef string) (cli.WebhookConfigView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookRotateToken(ctx, opts, workspaceRef, projectRef, actorRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WebhookConfigView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actorRef, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, projectRef)
	if err != nil {
		return cli.WebhookConfigView{}, err
	}
	cfg, err := eng.webhookSvc.RotateProjectToken(authCtx, ws.ID, proj.ID)
	if err != nil {
		return cli.WebhookConfigView{}, err
	}
	return toWebhookConfigView(cfg), nil
}

// ListEvents lists the ordered catalog of supported outbound webhook event types.
func (c *webhookModeClient) ListEvents(ctx context.Context, workspaceRef, actorRef string) ([]cli.WebhookEventView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookListEvents(ctx, opts, workspaceRef, actorRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return nil, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actorRef, opts.Actor), "")
	items, err := eng.webhookSvc.ListEventCatalog(authCtx, ws.ID)
	if err != nil {
		return nil, err
	}
	out := make([]cli.WebhookEventView, len(items))
	for i, d := range items {
		out[i] = cli.WebhookEventView{
			EventType:   string(d.EventType),
			Category:    d.Category,
			Label:       d.Label,
			Description: d.Description,
			Featured:    d.Featured,
		}
	}
	return out, nil
}

// List returns active webhook subscriptions scoped to a workspace or one project.
func (c *webhookModeClient) List(ctx context.Context, workspaceRef, projectRef, actorRef string) ([]cli.WebhookView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookList(ctx, opts, workspaceRef, projectRef, actorRef)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return nil, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actorRef, opts.Actor), "")
	var projID *uuid.UUID
	if strings.TrimSpace(projectRef) != "" {
		p, pErr := eng.resolveProject(authCtx, ws.ID, projectRef)
		if pErr != nil {
			return nil, pErr
		}
		id := p.ID
		projID = &id
	}
	items, err := eng.webhookSvc.ListWebhooks(authCtx, ws.ID, projID)
	if err != nil {
		return nil, err
	}
	out := make([]cli.WebhookView, len(items))
	for i, w := range items {
		out[i] = toWebhookView(w)
	}
	return out, nil
}

// Create registers a new project webhook subscription.
func (c *webhookModeClient) Create(ctx context.Context, in cli.WebhookCreateInput) (cli.WebhookView, cli.WebhookConfigView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookCreate(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WebhookView{}, cli.WebhookConfigView{}, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return cli.WebhookView{}, cli.WebhookConfigView{}, err
	}
	wh, cfg, err := eng.webhookSvc.CreateWebhook(authCtx, webhook.CreateWebhookInput{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		Name:        in.Name,
		TargetURL:   in.TargetURL,
		Events:      in.Events,
		Enabled:     in.Enabled,
	})
	if err != nil {
		return cli.WebhookView{}, cli.WebhookConfigView{}, err
	}
	return toWebhookView(wh), toWebhookConfigView(cfg), nil
}

// Update applies partial updates to an existing webhook subscription.
func (c *webhookModeClient) Update(ctx context.Context, in cli.WebhookUpdateInput) (cli.WebhookView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookUpdate(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WebhookView{}, err
	}
	whID, err := uuid.Parse(strings.TrimSpace(in.WebhookID))
	if err != nil || whID == uuid.Nil {
		return cli.WebhookView{}, errs.Validation("app.Webhook.Update", "webhook ID must be a valid UUID")
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	wh, err := eng.webhookSvc.UpdateWebhook(authCtx, webhook.UpdateWebhookInput{
		WorkspaceID:   ws.ID,
		WebhookID:     whID,
		Name:          in.Name,
		TargetURL:     in.TargetURL,
		Events:        in.Events,
		ReplaceEvents: in.ReplaceEvents,
		Enabled:       in.Enabled,
	})
	if err != nil {
		return cli.WebhookView{}, err
	}
	return toWebhookView(wh), nil
}

// Delete soft-deletes an active webhook subscription.
func (c *webhookModeClient) Delete(ctx context.Context, workspaceRef, actorRef, webhookID string) error {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookDelete(ctx, opts, workspaceRef, actorRef, webhookID)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return err
	}
	whID, err := uuid.Parse(strings.TrimSpace(webhookID))
	if err != nil || whID == uuid.Nil {
		return errs.Validation("app.Webhook.Delete", "webhook ID must be a valid UUID")
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actorRef, opts.Actor), "")
	return eng.webhookSvc.DeleteWebhook(authCtx, ws.ID, whID)
}

// Test sends a synthetic webhook.test delivery immediately.
func (c *webhookModeClient) Test(ctx context.Context, workspaceRef, actorRef, webhookID string) (cli.WebhookTestResultView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookTest(ctx, opts, workspaceRef, actorRef, webhookID)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WebhookTestResultView{}, err
	}
	whID, err := uuid.Parse(strings.TrimSpace(webhookID))
	if err != nil || whID == uuid.Nil {
		return cli.WebhookTestResultView{}, errs.Validation("app.Webhook.Test", "webhook ID must be a valid UUID")
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actorRef, opts.Actor), "")
	del, wh, err := eng.webhookSvc.TestWebhook(authCtx, ws.ID, whID)
	if err != nil {
		return cli.WebhookTestResultView{}, err
	}
	return cli.WebhookTestResultView{
		Delivery: toWebhookDeliveryView(del),
		Webhook:  toWebhookView(wh),
	}, nil
}

// Deliveries lists recent outbound delivery records for a project.
func (c *webhookModeClient) Deliveries(ctx context.Context, in cli.WebhookListDeliveriesInput) ([]cli.WebhookDeliveryView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookDeliveries(ctx, opts, in)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return nil, err
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(in.Workspace, opts.Workspace), firstNonEmpty(in.Actor, opts.Actor), "")
	proj, err := eng.resolveProject(authCtx, ws.ID, in.Project)
	if err != nil {
		return nil, err
	}
	var whID *uuid.UUID
	if trimmed := strings.TrimSpace(in.WebhookID); trimmed != "" {
		parsed, pErr := uuid.Parse(trimmed)
		if pErr != nil || parsed == uuid.Nil {
			return nil, errs.Validation("app.Webhook.Deliveries", "webhook ID must be a valid UUID")
		}
		whID = &parsed
	}
	items, err := eng.webhookSvc.ListDeliveries(authCtx, webhook.ListDeliveriesFilter{
		WorkspaceID: ws.ID,
		ProjectID:   proj.ID,
		WebhookID:   whID,
		Limit:       in.Limit,
	})
	if err != nil {
		return nil, err
	}
	out := make([]cli.WebhookDeliveryView, len(items))
	for i, d := range items {
		out[i] = toWebhookDeliveryView(d)
	}
	return out, nil
}

// Retry resets a failed webhook delivery back to pending and dispatches it.
func (c *webhookModeClient) Retry(ctx context.Context, workspaceRef, actorRef, deliveryID string) (cli.WebhookDeliveryView, error) {
	opts := c.rt.optionsFromCtx(ctx)
	if opts.IsRemoteMode() {
		return c.remoteWebhookRetry(ctx, opts, workspaceRef, actorRef, deliveryID)
	}
	eng, err := c.rt.openOrGetLocalEngine(ctx, opts.DBPath)
	if err != nil {
		return cli.WebhookDeliveryView{}, err
	}
	delID, err := uuid.Parse(strings.TrimSpace(deliveryID))
	if err != nil || delID == uuid.Nil {
		return cli.WebhookDeliveryView{}, errs.Validation("app.Webhook.Retry", "delivery ID must be a valid UUID")
	}
	authCtx, ws, _ := eng.ensureWorkspaceAndActor(ctx, firstNonEmpty(workspaceRef, opts.Workspace), firstNonEmpty(actorRef, opts.Actor), "")
	retried, err := eng.webhookSvc.RetryDelivery(authCtx, ws.ID, delID)
	if err != nil {
		return cli.WebhookDeliveryView{}, err
	}
	return toWebhookDeliveryView(retried), nil
}
