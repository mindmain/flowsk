// Package codemode implements Cloudflare-style Code Mode (`flowsk_execute`)
// using the pure-Go `dop251/goja` ECMAScript 6 virtual machine (`CGO_ENABLED=0`).
//
// Security & Transactional Invariants:
//   - Hermetic Sandbox: Every script runs in a fresh `goja.Runtime` with zero
//     filesystem, network, environment variable, or OS process globals.
//   - Preemptive Cancellation & Timeout: A background watchdog interrupts the
//     VM (`vm.Interrupt`) immediately upon `ctx.Done()` or `Timeout` expiry so
//     runaway `while (true) {}` loops cannot stall the server or CLI.
//   - Single-Transaction ACID Execution: All `flowsk.*` SDK reads and mutations
//     execute inside one outer `tx.Manager.WithTransaction` scope via a
//     re-entrant `scopedTxManager`. Any runtime JavaScript error or domain
//     violation rolls back every earlier write in the script atomically, and
//     `DryRun: true` simulates the full script before rolling back cleanly.
package codemode

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/dop251/goja"
	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/db"
	"github.com/mindmain/flowsk/internal/adapter/volume"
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
	"github.com/mindmain/flowsk/internal/language"
)

const (
	// DefaultTimeout bounds individual JavaScript sandbox executions when
	// ExecuteInput.Timeout is <= 0.
	DefaultTimeout = 5 * time.Second

	maxConsoleLines = 64
)

var (
	errDryRunRollback = errors.New("codemode dry_run intentional rollback")
	slugNonAlnum      = regexp.MustCompile(`[^a-z0-9]+`)
	nonUpperAlnum     = regexp.MustCompile(`[^A-Z0-9]+`)
)

// MarkdownStore abstracts tenant-isolated persistence of optional Task and Project
// Markdown documents (`~/.flowsk/{tasks,projects}/<workspace_id>/<id>.md`) without
// importing filesystem packages. `*mdstore.FileStore` satisfies this interface directly.
type MarkdownStore interface {
	task.MarkdownStore
	project.MarkdownStore
}

// SnapshotManager abstracts SQLite volume snapshot backup, listing, verification,
// atomic restore, and retention pruning exposed to Code Mode scripts via `flowsk.snapshots.*`.
type SnapshotManager interface {
	// CreateSnapshot exports a consistent online SQLite backup artifact.
	CreateSnapshot(ctx context.Context, label string) (volume.SnapshotMetadata, error)

	// ListSnapshots lists finalized snapshots ordered newest-first.
	ListSnapshots(ctx context.Context) ([]volume.SnapshotMetadata, error)

	// VerifySnapshot checks SHA-256 checksum and read-only SQLite `PRAGMA integrity_check`.
	VerifySnapshot(ctx context.Context, snapshotID string) (volume.SnapshotVerification, error)

	// RestoreSnapshot verifies snapshotID, creates a pre-restore backup, and restores atomically.
	RestoreSnapshot(ctx context.Context, snapshotID string) (volume.SnapshotRestoreResult, error)

	// PruneSnapshots deletes older snapshots exceeding keepLatest and returns the removed count.
	PruneSnapshots(ctx context.Context, keepLatest int) (int, error)
}

// SnapshotRestoreLifecycle is an optional lifecycle hook implemented by SnapshotManager
// providers that must close and evict open SQLite database handles immediately
// before RestoreSnapshot replaces the database file on disk.
type SnapshotRestoreLifecycle interface {
	// BeforeRestore closes open database pools and evicts cached runtime handles.
	BeforeRestore(ctx context.Context) error
}

// Dependencies groups the persistence repositories and transaction manager
// required to construct a Code Mode JavaScript Engine.
type Dependencies struct {
	// TxManager coordinates the single outer ACID transaction wrapping script execution.
	TxManager tx.Manager

	// ProjectRepo provides project reads and writes inside the active transaction scope.
	ProjectRepo project.Repository

	// ObjectiveRepo provides objective/goal reads and writes inside the active transaction scope.
	ObjectiveRepo objective.Repository

	// TaskRepo provides task, relation, lease, and comment persistence inside the active transaction scope.
	TaskRepo task.Repository

	// QuestionRepo optionally provides clarification question persistence inside the active transaction scope.
	QuestionRepo question.Repository

	// TrackerRepo optionally provides external tracker persistence inside the active transaction scope.
	TrackerRepo tracker.Repository

	// WebhookRepo optionally provides read-only webhook metadata and delivery inspection for `flowsk.webhooks.*`.
	WebhookRepo webhook.Repository

	// TrackerRegistry optionally provides external tracker client adapters (such as ClickUp) for `flowsk.integrations.*`.
	TrackerRegistry *tracker.Registry

	// TrackerLocks optionally shares per-binding synchronization locks across ConnectRPC,
	// background pollers, and Code Mode executions so concurrent syncs return ErrConflict without blocking.
	TrackerLocks *tracker.BindingLocks

	// KeyAllocator optionally allocates monotonic per-project task keys (`PROJ-N`) inside the active transaction scope.
	KeyAllocator task.KeyAllocator

	// MarkdownStore optionally persists extended `.md` documents for tasks and projects on commit.
	MarkdownStore MarkdownStore

	// SnapshotManager optionally provides file-backed SQLite snapshot operations for `flowsk.snapshots.*`.
	SnapshotManager SnapshotManager
}

// ExecuteInput carries parameters for evaluating a JavaScript Code Mode script.
type ExecuteInput struct {
	// WorkspaceID is the mandatory tenant workspace UUID verified against authctx.Identity.
	WorkspaceID uuid.UUID

	// DefaultProjectID optionally specifies the active logical project UUID when JS calls omit `project`.
	DefaultProjectID *uuid.UUID

	// DefaultBranch optionally specifies the caller's active logical Git branch.
	// Base branches (main, master, dev, develop, HEAD, detached) normalize to ""
	// so reads show all project items by default.
	DefaultBranch string

	// Script is the ECMAScript 6 source code evaluated inside an IIFE `(function() { ... })()`
	// so top-level `return ...` statements work naturally as in Cloudflare Code Mode.
	Script string

	// DryRun executes the full script inside a real transaction and captures its return value,
	// then rolls back all database writes cleanly.
	DryRun bool

	// Timeout bounds wall-clock script execution duration (defaults to DefaultTimeout when <= 0).
	Timeout time.Duration
}

// ExecuteOutput captures the return value, console output, mutation count, and
// token-compact summary produced by a Code Mode JavaScript execution.
type ExecuteOutput struct {
	// Committed reports whether mutations were durably committed (`false` on DryRun).
	Committed bool

	// DryRun reports whether the run executed in rolled-back simulation mode.
	DryRun bool

	// Mutations counts the domain write operations performed by the script.
	Mutations int

	// Value holds the JSON-compatible Go representation returned by the script.
	Value any

	// Console holds lines emitted via `console.log` / `console.warn` / `console.error`.
	Console []string

	// Summary is a compact human- and LLM-ready textual rendering of Console + Value.
	Summary string
}

// Engine evaluates sandboxed JavaScript scripts against Flowsk domain services
// inside a single ACID transaction.
type Engine struct {
	deps Dependencies
}

// NewEngine constructs a thread-safe Code Mode JavaScript Engine.
func NewEngine(deps Dependencies) *Engine {
	return &Engine{deps: deps}
}

// ValidateSyntax compiles script as ECMAScript 6 inside the Code Mode IIFE
// wrapper without executing any statements or touching persistence, returning a
// structured domain validation error if JavaScript parsing fails.
func ValidateSyntax(script string) error {
	const op = "codemode.ValidateSyntax"
	trimmed := strings.TrimSpace(script)
	if trimmed == "" {
		return errs.Validation(op, "JavaScript code must not be empty", errs.FieldViolation{
			Field:       "script",
			Description: "script must not be empty",
		})
	}
	wrapped := "(function(){\n" + script + "\n})()"
	if _, err := goja.Compile("codemode.js", wrapped, false); err != nil {
		return errs.Validation(op, "JavaScript syntax error", errs.FieldViolation{
			Field:       "script",
			Description: err.Error(),
		})
	}
	return nil
}

// Execute runs in.Script inside an isolated `goja` VM wrapped in a single ACID
// database transaction (rolling back automatically on error or when in.DryRun is true).
func (e *Engine) Execute(ctx context.Context, in ExecuteInput) (ExecuteOutput, error) {
	const op = "codemode.Engine.Execute"
	if err := ctx.Err(); err != nil {
		return ExecuteOutput{}, fmt.Errorf("%s: %w", op, err)
	}
	if strings.TrimSpace(in.Script) == "" {
		return ExecuteOutput{}, errs.Validation(op, "JavaScript code must not be empty")
	}
	ident, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return ExecuteOutput{}, err
	}

	timeout := in.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}
	execCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	stagedMD := newStagedMarkdownStore(e.deps.MarkdownStore)
	pendingRestoreID := ""
	var out ExecuteOutput
	txErr := e.deps.TxManager.WithTransaction(execCtx, func(txCtx context.Context, scope tx.Scope) error {
		reentrantTx := &scopedTxManager{scope: scope}
		scopedProjRepo := e.deps.ProjectRepo.WithScope(scope)
		scopedObjRepo := e.deps.ObjectiveRepo.WithScope(scope)
		scopedTaskRepo := e.deps.TaskRepo.WithScope(scope)

		projSvc := project.NewService(scopedProjRepo, reentrantTx).WithMarkdownStore(stagedMD)
		objSvc := objective.NewService(scopedObjRepo, reentrantTx)
		keyAlloc := e.deps.KeyAllocator
		if keyAlloc == nil {
			keyAlloc = task.KeyAllocatorFunc(func(allocCtx context.Context, innerScope tx.Scope, wsID, projID uuid.UUID) (string, error) {
				prefix, seq, seqErr := e.deps.ProjectRepo.WithScope(innerScope).NextTaskSequence(allocCtx, wsID, projID)
				if seqErr != nil {
					return "", seqErr
				}
				return fmt.Sprintf("%s-%d", prefix, seq), nil
			})
		}
		taskSvc := task.NewServiceWithKeyAllocator(scopedTaskRepo, reentrantTx, keyAlloc).WithMarkdownResources(stagedMD, nil)
		var questionSvc question.Service
		if e.deps.QuestionRepo != nil {
			scopedQuestionRepo := e.deps.QuestionRepo.WithScope(scope)
			questionSvc = question.NewService(scopedQuestionRepo, reentrantTx)
		}
		var trackerSvc tracker.Service
		if e.deps.TrackerRepo != nil && e.deps.TrackerRegistry != nil {
			scopedTrackerRepo := e.deps.TrackerRepo.WithScope(scope)
			trkSvc := tracker.NewService(scopedTrackerRepo, taskSvc, projSvc, reentrantTx, e.deps.TrackerRegistry).WithTryLockOnly()
			if questionSvc != nil {
				trkSvc = trkSvc.WithQuestionService(questionSvc)
			}
			if e.deps.TrackerLocks != nil {
				trkSvc = trkSvc.WithBindingLocks(e.deps.TrackerLocks)
			}
			trackerSvc = trkSvc
		}

		var webhookSvc webhook.Service
		if e.deps.WebhookRepo != nil {
			webhookSvc = webhook.NewService(e.deps.WebhookRepo.WithScope(scope), reentrantTx, nil, uuid.Nil)
		}

		rt := &scriptSession{
			ctx:           txCtx,
			ident:         ident,
			wsID:          in.WorkspaceID,
			defaultProj:   in.DefaultProjectID,
			defaultBranch: gitref.EffectiveFilter(in.DefaultBranch),
			projSvc:       projSvc,
			objSvc:      objSvc,
			taskSvc:     taskSvc,
			taskRepo:    scopedTaskRepo,
			questionSvc: questionSvc,
			trackerSvc:  trackerSvc,
			webhookSvc:  webhookSvc,
			snapshotMgr: e.deps.SnapshotManager,
			dryRun:      in.DryRun,
		}

		vm := goja.New()
		stopDone := make(chan struct{})
		defer close(stopDone)
		go func() {
			select {
			case <-execCtx.Done():
				vm.Interrupt(execCtx.Err())
			case <-stopDone:
			}
		}()

		if err := rt.bindGlobals(vm); err != nil {
			return err
		}

		wrapped := "(function(){\n" + in.Script + "\n})()"
		val, runErr := vm.RunString(wrapped)
		if runErr != nil {
			var intr *goja.InterruptedError
			if errors.As(runErr, &intr) {
				return errs.Wrap(errs.ErrValidation, op, "JavaScript execution timed out or was canceled", execCtx.Err())
			}
			var jsExc *goja.Exception
			if errors.As(runErr, &jsExc) {
				if unwrapped := jsExc.Unwrap(); unwrapped != nil {
					return unwrapped
				}
				if excVal := jsExc.Value(); excVal != nil && !goja.IsUndefined(excVal) && !goja.IsNull(excVal) {
					if goErr, ok := excVal.Export().(error); ok && goErr != nil {
						return goErr
					}
				}
				return errs.Validation(op, fmt.Sprintf("JavaScript runtime error: %s", jsExc.Value().String()))
			}
			return errs.Validation(op, fmt.Sprintf("JavaScript error: %v", runErr))
		}

		exported := exportJSValue(val)
		if exported != nil {
			if _, marshalErr := json.Marshal(exported); marshalErr != nil {
				return errs.Validation(op, fmt.Sprintf("JavaScript return value is not JSON-serializable: %v", marshalErr), errs.FieldViolation{
					Field:       "return_value",
					Description: marshalErr.Error(),
				})
			}
		}
		if rt.mutations > 0 && !in.DryRun {
			meta, _ := json.Marshal(map[string]any{
				"engine":    "codemode_js",
				"mutations": rt.mutations,
			})
			if recErr := scope.Audit().Record(txCtx, tx.AuditEntry{
				WorkspaceID:  in.WorkspaceID,
				ActorID:      ident.ActorID,
				Action:       tx.AuditActionBatchExec,
				ResourceType: "codemode_script",
				ResourceID:   in.WorkspaceID.String(),
				NewValues:    meta,
			}); recErr != nil {
				return recErr
			}
		}

		out = ExecuteOutput{
			Committed: !in.DryRun,
			DryRun:    in.DryRun,
			Mutations: rt.mutations,
			Value:     exported,
			Console:   append([]string(nil), rt.console...),
			Summary:   formatExecutionSummary(exported, rt.console, rt.mutations, in.DryRun),
		}
		if in.DryRun {
			return errDryRunRollback
		}
		pendingRestoreID = rt.pendingRestoreID
		return nil
	})

	if txErr != nil && !errors.Is(txErr, errDryRunRollback) {
		return ExecuteOutput{}, txErr
	}
	if !in.DryRun {
		flushCtx, flushCancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
		defer flushCancel()
		if flushErr := stagedMD.flush(flushCtx, in.WorkspaceID); flushErr != nil {
			return ExecuteOutput{}, flushErr
		}
		if pendingRestoreID != "" {
			restoreCtx, restoreCancel := context.WithTimeout(context.WithoutCancel(ctx), 30*time.Second)
			defer restoreCancel()
			if lc, ok := e.deps.SnapshotManager.(SnapshotRestoreLifecycle); ok {
				if preErr := lc.BeforeRestore(restoreCtx); preErr != nil {
					return ExecuteOutput{}, preErr
				}
			}
			if _, restoreErr := e.deps.SnapshotManager.RestoreSnapshot(restoreCtx, pendingRestoreID); restoreErr != nil {
				return ExecuteOutput{}, restoreErr
			}
		}
	}
	return out, nil
}

// stagedMarkdownStore buffers task and project `.md` writes and deletions in memory
// while the Code Mode SQL transaction executes, flushing to the underlying store only
// after commit so DryRun simulations and mid-script rollbacks never leave orphan files.
type stagedMarkdownStore struct {
	base        MarkdownStore
	taskWrites  map[uuid.UUID]string
	taskDeleted map[uuid.UUID]bool
	projWrites  map[uuid.UUID]string
	projDeleted map[uuid.UUID]bool
}

func newStagedMarkdownStore(base MarkdownStore) *stagedMarkdownStore {
	return &stagedMarkdownStore{
		base:        base,
		taskWrites:  make(map[uuid.UUID]string),
		taskDeleted: make(map[uuid.UUID]bool),
		projWrites:  make(map[uuid.UUID]string),
		projDeleted: make(map[uuid.UUID]bool),
	}
}

func (m *stagedMarkdownStore) ReadTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID) (string, error) {
	if m.taskDeleted[taskID] {
		return "", errs.New(errs.ErrNotFound, "codemode.ReadTaskMarkdown", "markdown document does not exist")
	}
	if md, ok := m.taskWrites[taskID]; ok {
		return md, nil
	}
	if m.base != nil {
		return m.base.ReadTaskMarkdown(ctx, workspaceID, taskID)
	}
	return "", errs.New(errs.ErrNotFound, "codemode.ReadTaskMarkdown", "markdown document does not exist")
}

func (m *stagedMarkdownStore) WriteTaskMarkdown(_ context.Context, _, taskID uuid.UUID, markdown string) error {
	delete(m.taskDeleted, taskID)
	m.taskWrites[taskID] = markdown
	return nil
}

func (m *stagedMarkdownStore) DeleteTaskMarkdown(_ context.Context, _, taskID uuid.UUID) error {
	delete(m.taskWrites, taskID)
	m.taskDeleted[taskID] = true
	return nil
}

func (m *stagedMarkdownStore) HasTaskMarkdown(ctx context.Context, workspaceID, taskID uuid.UUID) (bool, error) {
	if m.taskDeleted[taskID] {
		return false, nil
	}
	if _, ok := m.taskWrites[taskID]; ok {
		return true, nil
	}
	if m.base != nil {
		return m.base.HasTaskMarkdown(ctx, workspaceID, taskID)
	}
	return false, nil
}

func (m *stagedMarkdownStore) ScanTaskFiles(ctx context.Context, workspaceID uuid.UUID) ([]uuid.UUID, []string, error) {
	if m.base != nil {
		return m.base.ScanTaskFiles(ctx, workspaceID)
	}
	return nil, nil, nil
}

func (m *stagedMarkdownStore) RemoveMalformedTaskMarkdown(ctx context.Context, relKey string) error {
	if m.base != nil {
		return m.base.RemoveMalformedTaskMarkdown(ctx, relKey)
	}
	return nil
}

func (m *stagedMarkdownStore) ReadProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID) (string, error) {
	if m.projDeleted[projectID] {
		return "", errs.New(errs.ErrNotFound, "codemode.ReadProjectMarkdown", "markdown document does not exist")
	}
	if md, ok := m.projWrites[projectID]; ok {
		return md, nil
	}
	if m.base != nil {
		return m.base.ReadProjectMarkdown(ctx, workspaceID, projectID)
	}
	return "", errs.New(errs.ErrNotFound, "codemode.ReadProjectMarkdown", "markdown document does not exist")
}

func (m *stagedMarkdownStore) WriteProjectMarkdown(_ context.Context, _, projectID uuid.UUID, markdown string) error {
	delete(m.projDeleted, projectID)
	m.projWrites[projectID] = markdown
	return nil
}

func (m *stagedMarkdownStore) DeleteProjectMarkdown(_ context.Context, _, projectID uuid.UUID) error {
	delete(m.projWrites, projectID)
	m.projDeleted[projectID] = true
	return nil
}

func (m *stagedMarkdownStore) HasProjectMarkdown(ctx context.Context, workspaceID, projectID uuid.UUID) (bool, error) {
	if m.projDeleted[projectID] {
		return false, nil
	}
	if _, ok := m.projWrites[projectID]; ok {
		return true, nil
	}
	if m.base != nil {
		return m.base.HasProjectMarkdown(ctx, workspaceID, projectID)
	}
	return false, nil
}

func (m *stagedMarkdownStore) ScanProjectFiles(ctx context.Context, workspaceID uuid.UUID) ([]uuid.UUID, []string, error) {
	if m.base != nil {
		return m.base.ScanProjectFiles(ctx, workspaceID)
	}
	return nil, nil, nil
}

func (m *stagedMarkdownStore) RemoveMalformedProjectMarkdown(ctx context.Context, relKey string) error {
	if m.base != nil {
		return m.base.RemoveMalformedProjectMarkdown(ctx, relKey)
	}
	return nil
}

func (m *stagedMarkdownStore) flush(ctx context.Context, workspaceID uuid.UUID) error {
	if m == nil || m.base == nil {
		return nil
	}
	for id := range m.taskDeleted {
		if err := m.base.DeleteTaskMarkdown(ctx, workspaceID, id); err != nil {
			return err
		}
	}
	for id, md := range m.taskWrites {
		if err := m.base.WriteTaskMarkdown(ctx, workspaceID, id, md); err != nil {
			return err
		}
	}
	for id := range m.projDeleted {
		if err := m.base.DeleteProjectMarkdown(ctx, workspaceID, id); err != nil {
			return err
		}
	}
	for id, md := range m.projWrites {
		if err := m.base.WriteProjectMarkdown(ctx, workspaceID, id, md); err != nil {
			return err
		}
	}
	return nil
}

// scopedTxManager executes nested domain service WithTransaction calls inline
// on the already-active outer tx.Scope so an entire JS script commits or
// rolls back as one atomic unit without deadlocking single-writer semaphores.
type scopedTxManager struct {
	scope tx.Scope
}

func (s *scopedTxManager) WithTransaction(ctx context.Context, fn tx.TxFunc) error {
	return fn(ctx, s.scope)
}

func (s *scopedTxManager) WithNoAuditTransaction(ctx context.Context, fn tx.TxFunc) error {
	return fn(ctx, s.scope)
}

type scriptSession struct {
	ctx              context.Context
	ident            authctx.Identity
	wsID             uuid.UUID
	defaultProj      *uuid.UUID
	defaultBranch    string
	projSvc          project.Service
	objSvc           objective.Service
	taskSvc          task.Service
	taskRepo         task.Repository
	questionSvc      question.Service
	trackerSvc       tracker.Service
	webhookSvc       webhook.Service
	snapshotMgr      SnapshotManager
	dryRun           bool
	pendingRestoreID string
	mutations        int
	console          []string
	lastDomainErr    error
}

func (s *scriptSession) hostFn(fn func(goja.FunctionCall) goja.Value) func(goja.FunctionCall) goja.Value {
	return func(call goja.FunctionCall) goja.Value {
		s.lastDomainErr = nil
		return fn(call)
	}
}

func (s *scriptSession) throwErr(vm *goja.Runtime, err error) {
	s.lastDomainErr = err
	panic(vm.NewGoError(err))
}

func (s *scriptSession) bindGlobals(vm *goja.Runtime) error {
	consoleObj := vm.NewObject()
	logFn := func(call goja.FunctionCall) goja.Value {
		if len(s.console) >= maxConsoleLines {
			return goja.Undefined()
		}
		parts := make([]string, 0, len(call.Arguments))
		for _, arg := range call.Arguments {
			exp := exportJSValue(arg)
			switch v := exp.(type) {
			case string:
				parts = append(parts, v)
			default:
				b, _ := json.Marshal(v)
				parts = append(parts, string(b))
			}
		}
		s.console = append(s.console, strings.Join(parts, " "))
		return goja.Undefined()
	}
	_ = consoleObj.Set("log", logFn)
	_ = consoleObj.Set("info", logFn)
	_ = consoleObj.Set("warn", logFn)
	_ = consoleObj.Set("error", logFn)
	if err := vm.Set("console", consoleObj); err != nil {
		return err
	}

	projectsObj := vm.NewObject()
	_ = projectsObj.Set("list", s.hostFn(func(_ goja.FunctionCall) goja.Value {
		items, err := s.projSvc.ListProjects(s.ctx, project.ListProjectsFilter{WorkspaceID: s.wsID, Limit: 500})
		if err != nil {
			s.throwErr(vm, err)
		}
		out := make([]map[string]any, 0, len(items))
		for _, p := range items {
			out = append(out, projectMap(p))
		}
		return vm.ToValue(out)
	}))
	_ = projectsObj.Set("get", s.hostFn(func(call goja.FunctionCall) goja.Value {
		ref := optArgString(call, 0)
		p, err := s.resolveProject(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(projectMap(p))
	}))
	_ = projectsObj.Set("create", s.hostFn(func(call goja.FunctionCall) goja.Value {
		m := argMap(vm, call, 0)
		key := strings.ToUpper(strings.TrimSpace(strField(m, "key", "keyPrefix")))
		name := strings.TrimSpace(strField(m, "name", "title"))
		rawSlug := strings.ToLower(strings.TrimSpace(strField(m, "slug")))
		slug := rawSlug
		if slug == "" {
			slug = slugify(firstNonEmpty(key, name))
		}
		if key == "" {
			key = deriveProjectKeyPrefix(firstNonEmpty(rawSlug, name))
		}
		created, err := s.projSvc.CreateProject(s.ctx, project.CreateProjectInput{
			WorkspaceID: s.wsID,
			Slug:        slug,
			KeyPrefix:   key,
			Name:        firstNonEmpty(name, key),
			Description: strField(m, "description", "summary"),
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		if s.defaultProj == nil {
			idCopy := created.ID
			s.defaultProj = &idCopy
		}
		return vm.ToValue(projectMap(created))
	}))
	_ = projectsObj.Set("bind", s.hostFn(func(call goja.FunctionCall) goja.Value {
		parent, err := s.resolveProject(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		child, err := s.resolveProject(optArgString(call, 1))
		if err != nil {
			s.throwErr(vm, err)
		}
		bound, err := s.projSvc.BindSubproject(s.ctx, project.BindSubprojectInput{
			WorkspaceID:     s.wsID,
			ParentProjectID: parent.ID,
			ChildProjectID:  child.ID,
			ScopeSubpath:    optArgString(call, 2),
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(map[string]any{
			"id":            bound.ID.String(),
			"parentKey":     parent.KeyPrefix,
			"childKey":      child.KeyPrefix,
			"scopeSubpath":  bound.ScopeSubpath,
			"parentProject": parent.ID.String(),
			"childProject":  child.ID.String(),
		})
	}))
	_ = projectsObj.Set("unbind", s.hostFn(func(call goja.FunctionCall) goja.Value {
		parent, err := s.resolveProject(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		child, err := s.resolveProject(optArgString(call, 1))
		if err != nil {
			s.throwErr(vm, err)
		}
		removed, err := s.projSvc.UnbindSubproject(s.ctx, project.UnbindSubprojectInput{
			WorkspaceID:     s.wsID,
			ParentProjectID: parent.ID,
			ChildProjectID:  child.ID,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		if removed {
			s.mutations++
		}
		return vm.ToValue(map[string]any{
			"parentKey": parent.KeyPrefix,
			"childKey":  child.KeyPrefix,
			"removed":   removed,
		})
	}))
	_ = projectsObj.Set("bindings", s.hostFn(func(_ goja.FunctionCall) goja.Value {
		items, err := s.projSvc.ListBindings(s.ctx, project.ListBindingsFilter{WorkspaceID: s.wsID})
		if err != nil {
			s.throwErr(vm, err)
		}
		projs, err := s.projSvc.ListProjects(s.ctx, project.ListProjectsFilter{WorkspaceID: s.wsID, Limit: 500})
		if err != nil {
			s.throwErr(vm, err)
		}
		keys := make(map[uuid.UUID]string, len(projs))
		for _, p := range projs {
			keys[p.ID] = p.KeyPrefix
		}
		out := make([]map[string]any, 0, len(items))
		for _, b := range items {
			out = append(out, map[string]any{
				"id":           b.ID.String(),
				"parentKey":    keys[b.ParentProjectID],
				"childKey":     keys[b.ChildProjectID],
				"scopeSubpath": b.ScopeSubpath,
			})
		}
		return vm.ToValue(out)
	}))
	_ = projectsObj.Set("getDoc", s.hostFn(func(call goja.FunctionCall) goja.Value {
		p, err := s.resolveProject(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		md, hasDoc, err := s.projSvc.GetProjectMarkdown(s.ctx, s.wsID, p.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(map[string]any{
			"id":             p.ID.String(),
			"key":            p.KeyPrefix,
			"slug":           p.Slug,
			"markdown":       md,
			"hasMarkdownDoc": hasDoc,
		})
	}))
	_ = projectsObj.Set("setDoc", s.hostFn(func(call goja.FunctionCall) goja.Value {
		var projRef, md string
		switch len(call.Arguments) {
		case 1:
			md = requireJSStringArg(vm, call, 0, "flowsk.projects.setDoc", "markdown")
		case 2:
			projRef = strings.TrimSpace(requireJSStringArg(vm, call, 0, "flowsk.projects.setDoc", "slugOrKey"))
			md = requireJSStringArg(vm, call, 1, "flowsk.projects.setDoc", "markdown")
		default:
			panic(vm.NewTypeError("flowsk.projects.setDoc expects (markdown: string) or (slugOrKey: string, markdown: string)"))
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		var updated project.Project
		if strings.TrimSpace(md) == "" {
			updated, err = s.projSvc.DeleteProjectMarkdown(s.ctx, s.wsID, p.ID)
		} else {
			updated, err = s.projSvc.PutProjectMarkdown(s.ctx, s.wsID, p.ID, md)
		}
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(projectMap(updated))
	}))
	_ = projectsObj.Set("deleteDoc", s.hostFn(func(call goja.FunctionCall) goja.Value {
		p, err := s.resolveProject(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		updated, err := s.projSvc.DeleteProjectMarkdown(s.ctx, s.wsID, p.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(projectMap(updated))
	}))
	_ = projectsObj.Set("bundle", s.hostFn(func(call goja.FunctionCall) goja.Value {
		opts := parseProjectBundleArgs(vm, call)
		bundle, err := s.buildProjectBundle(opts)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(bundle)
	}))

	goalsObj := vm.NewObject()
	_ = goalsObj.Set("get", s.hostFn(func(call goja.FunctionCall) goja.Value {
		ref := strings.TrimSpace(requireJSStringArg(vm, call, 0, "flowsk.goals.get", "slugOrId"))
		var projRef string
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			if m, ok := exportJSValue(call.Arguments[1]).(map[string]any); ok {
				projRef = strField(m, "project")
			} else if raw, okS := exportJSValue(call.Arguments[1]).(string); okS {
				projRef = strings.TrimSpace(raw)
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		obj, err := s.resolveObjective(p.ID, ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		tasks, err := s.listAllProjectTasks(p.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(objectiveMap(obj, tasks))
	}))
	goalBundleFn := s.hostFn(func(call goja.FunctionCall) goja.Value {
		ref, opts := parseGoalBundleArgs(vm, call, "flowsk.goals.bundle")
		bundle, err := s.buildGoalBundle(ref, opts)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(bundle)
	})
	_ = goalsObj.Set("bundle", goalBundleFn)
	_ = goalsObj.Set("getDoc", goalBundleFn)
	_ = goalsObj.Set("list", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.goals.list"
		var (
			q          language.SearchQuery
			projRef    string
			statusFilt objective.Status
			kindFilt   objective.Kind
			hasStatus  bool
			hasKind    bool
		)
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			switch v := exportJSValue(call.Arguments[0]).(type) {
			case string:
				q = language.ParseSearchQuery(strings.TrimSpace(v))
			case map[string]any:
				obj := call.Arguments[0].ToObject(vm)
				if rawQ, ok := optFirstObjStringProp(vm, obj, v, op, "q", "query"); ok {
					q = language.ParseSearchQuery(strings.TrimSpace(rawQ))
				}
				if pr, ok := optObjStringProp(vm, obj, v, op, "project"); ok {
					projRef = pr
				}
				if stRaw, ok := optFirstObjStringProp(vm, obj, v, op, "status", "state"); ok && strings.TrimSpace(stRaw) != "" {
					statusFilt = parseJSObjectiveStatus(stRaw, "")
					hasStatus = statusFilt != ""
				}
				if kRaw, ok := optObjStringProp(vm, obj, v, op, "kind"); ok && strings.TrimSpace(kRaw) != "" {
					kindFilt = parseJSObjectiveKind(kRaw)
					hasKind = true
				}
				applyBranchOptionsToQuery(vm, obj, v, op, &q)
			default:
				panic(vm.NewTypeError(op + ": filter must be a string or plain object"))
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		branchFilter, unbranchedOnly := s.effectiveQueryBranch(q)
		objFilter := objective.ListObjectivesFilter{
			WorkspaceID:    s.wsID,
			ProjectID:      p.ID,
			GitBranch:      branchFilter,
			UnbranchedOnly: unbranchedOnly,
			Limit:          500,
		}
		if hasStatus {
			objFilter.Status = &statusFilt
		}
		if hasKind {
			objFilter.Kind = &kindFilt
		}
		objs, err := s.objSvc.ListObjectives(s.ctx, objFilter)
		if err != nil {
			s.throwErr(vm, err)
		}
		tasks, err := s.listAllProjectTasks(p.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		out := make([]map[string]any, 0, len(objs))
		for _, o := range objs {
			if !q.MatchesText(o.Slug, o.Title, o.Summary, string(o.Status), o.GitBranch) {
				continue
			}
			out = append(out, objectiveMap(o, tasks))
		}
		return vm.ToValue(out)
	}))
	_ = goalsObj.Set("create", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.goals.create"
		obj, m := argPlainObject(vm, call, 0, op)
		p, err := s.resolveProject(strField(m, "project"))
		if err != nil {
			s.throwErr(vm, err)
		}
		title := strings.TrimSpace(strField(m, "title", "name"))
		slug := strings.TrimSpace(strField(m, "slug", "key"))
		if slug == "" {
			slug = slugify(title)
		}
		prio := parseJSPriorityRank(m["priority"])
		td, tdHas, tdErr := parseOptionalTargetDate(op, m, "targetDate", "target_date", "due")
		if tdErr != nil {
			s.throwErr(vm, tdErr)
		}
		if tdHas && td != nil && td.IsZero() {
			td = nil
		}
		branch := s.defaultBranch
		if b, hasB := optWriteBranchProp(vm, obj, m, op); hasB {
			branch = b
		}
		criteria, _ := optStrSliceField(m, "successCriteria", "criteria")
		kind := parseJSObjectiveKind(strField(m, "kind"))
		status := parseJSObjectiveStatus(strField(m, "status", "state"), objective.StatusActive)
		created, err := s.objSvc.CreateObjective(s.ctx, objective.CreateObjectiveInput{
			WorkspaceID:     s.wsID,
			ProjectID:       p.ID,
			Kind:            kind,
			Slug:            slug,
			Title:           title,
			Summary:         strField(m, "summary", "description"),
			SuccessCriteria: criteria,
			Status:          status,
			PriorityRank:    prio,
			TargetDate:      td,
			GitBranch:       branch,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(objectiveMap(created, nil))
	}))
	_ = goalsObj.Set("update", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.goals.update"
		ref := optArgString(call, 0)
		jsObj, m := argPlainObject(vm, call, 1, op)
		p, err := s.resolveProject(strField(m, "project"))
		if err != nil {
			s.throwErr(vm, err)
		}
		obj, err := s.resolveObjective(p.ID, ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		upd := objective.UpdateObjectiveInput{
			WorkspaceID: s.wsID,
			ObjectiveID: obj.ID,
		}
		if v := strField(m, "title", "name"); v != "" {
			upd.Title = &v
		}
		if _, hasSum := m["summary"]; hasSum {
			v := strField(m, "summary")
			upd.Summary = &v
		} else if _, hasDesc := m["description"]; hasDesc {
			v := strField(m, "description")
			upd.Summary = &v
		}
		if rawKind := strField(m, "kind"); rawKind != "" {
			k := parseJSObjectiveKind(rawKind)
			upd.Kind = &k
		}
		if rawStatus := strField(m, "status", "state"); rawStatus != "" {
			st := parseJSObjectiveStatus(rawStatus, obj.Status)
			upd.Status = &st
		}
		if _, hasPrio := m["priority"]; hasPrio {
			pr := parseJSPriorityRank(m["priority"])
			upd.PriorityRank = &pr
		}
		td, tdHas, tdErr := parseOptionalTargetDate(op, m, "targetDate", "target_date", "due")
		if tdErr != nil {
			s.throwErr(vm, tdErr)
		}
		if tdHas {
			upd.TargetDate = td
		}
		if criteria, hasCriteria := optStrSliceField(m, "successCriteria", "criteria"); hasCriteria {
			upd.SuccessCriteria = criteria
		}
		if b, hasB := optWriteBranchProp(vm, jsObj, m, op); hasB {
			upd.GitBranch = &b
		}
		updated, err := s.objSvc.UpdateObjective(s.ctx, upd)
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		tasks, err := s.listAllProjectTasks(p.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(objectiveMap(updated, tasks))
	}))
	_ = goalsObj.Set("close", s.hostFn(func(call goja.FunctionCall) goja.Value {
		ref := optArgString(call, 0)
		var note, projRef string
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			switch v := exportJSValue(call.Arguments[1]).(type) {
			case string:
				note = strings.TrimSpace(v)
			case map[string]any:
				note = strField(v, "note", "reason", "summary")
				projRef = strField(v, "project")
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		obj, err := s.resolveObjective(p.ID, ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		st := objective.StatusAchieved
		upd := objective.UpdateObjectiveInput{
			WorkspaceID: s.wsID,
			ObjectiveID: obj.ID,
			Status:      &st,
		}
		if note != "" {
			merged := note
			if existing := strings.TrimSpace(obj.Summary); existing != "" {
				merged = existing + "\n\n" + note
			}
			upd.Summary = &merged
		}
		updated, err := s.objSvc.UpdateObjective(s.ctx, upd)
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		tasks, err := s.listAllProjectTasks(p.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(objectiveMap(updated, tasks))
	}))
	markPlanCompletedFn := s.hostFn(func(call goja.FunctionCall) goja.Value {
		ref := optArgString(call, 0)
		var note, projRef string
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			switch v := exportJSValue(call.Arguments[1]).(type) {
			case string:
				note = strings.TrimSpace(v)
			case map[string]any:
				note = strField(v, "note", "reason", "summary")
				projRef = strField(v, "project")
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		obj, err := s.resolveObjective(p.ID, ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		updated, err := s.objSvc.CompletePlan(s.ctx, objective.CompletePlanInput{
			WorkspaceID: s.wsID,
			ObjectiveID: obj.ID,
			Note:        note,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		tasks, err := s.listAllProjectTasks(p.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(objectiveMap(updated, tasks))
	})
	_ = goalsObj.Set("markPlanCompleted", markPlanCompletedFn)
	_ = goalsObj.Set("completePlan", markPlanCompletedFn)

	tasksObj := vm.NewObject()
	searchTasksFn := s.hostFn(func(call goja.FunctionCall) goja.Value {
		var (
			q                language.SearchQuery
			projRef          string
			limit            int
			includeCompleted = true
			hasIncCompleted  bool
		)
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			exp := exportJSValue(call.Arguments[0])
			switch v := exp.(type) {
			case string:
				q = language.ParseSearchQuery(v)
			case map[string]any:
				obj := call.Arguments[0].ToObject(vm)
				q = mapToSearchQuery(vm, obj, v, "flowsk.tasks.list")
				projRef = strField(v, "project")
				limit = intField(v, "limit", "max")
				if inc, ok := v["includeCompleted"].(bool); ok {
					includeCompleted = inc
					hasIncCompleted = true
				}
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		if hasIncCompleted && !includeCompleted && len(q.Statuses) == 0 {
			q.Statuses = []task.Status{
				task.StatusBacklog, task.StatusReady, task.StatusInProgress,
				task.StatusInReview, task.StatusBlocked,
			}
		}
		matched, err := s.searchProjectTasks(p.ID, q)
		if err != nil {
			s.throwErr(vm, err)
		}
		if limit > 0 && len(matched) > limit {
			matched = matched[:limit]
		}
		return vm.ToValue(matched)
	})
	_ = tasksObj.Set("list", searchTasksFn)
	_ = tasksObj.Set("search", searchTasksFn)
	_ = tasksObj.Set("ready", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.tasks.ready"
		limit := int32(50)
		var projRef, objRef, branchOpt string
		var allBranches bool
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			if m, ok := exportJSValue(call.Arguments[0]).(map[string]any); ok {
				obj := call.Arguments[0].ToObject(vm)
				if n := intField(m, "limit", "max"); n > 0 {
					limit = int32(n)
				}
				projRef = strField(m, "project")
				objRef = strField(m, "objective", "goal")
				branchOpt, _ = optFirstObjStringProp(vm, obj, m, op, "branch", "gitBranch")
				allBranches, _ = optFirstObjBoolProp(vm, obj, m, op, "allBranches")
			} else if n := call.Arguments[0].ToInteger(); n > 0 {
				limit = int32(n)
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		branchFilter, unbranchedOnly := s.effectiveReadBranch(branchOpt, allBranches)
		filter := task.AgentWorkQueueFilter{
			WorkspaceID:    s.wsID,
			ProjectID:      p.ID,
			GitBranch:      branchFilter,
			UnbranchedOnly: unbranchedOnly,
			Statuses:       []task.Status{task.StatusReady, task.StatusBacklog},
			OnlyUnblocked:  true,
			OnlyUnclaimed:  true,
			Limit:          limit,
		}
		if objRef != "" {
			o, oErr := s.resolveObjective(p.ID, objRef)
			if oErr != nil {
				s.throwErr(vm, oErr)
			}
			filter.ObjectiveID = &o.ID
		}
		items, err := s.taskSvc.PollWorkQueue(s.ctx, filter)
		if err != nil {
			s.throwErr(vm, err)
		}
		if int32(len(items)) > limit {
			items = items[:limit]
		}
		out := make([]map[string]any, 0, len(items))
		for _, it := range items {
			out = append(out, summaryMap(it))
		}
		return vm.ToValue(out)
	}))
	_ = tasksObj.Set("get", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTask(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(s.fullTaskMap(t))
	}))
	_ = tasksObj.Set("getByExternal", s.hostFn(func(call goja.FunctionCall) goja.Value {
		extID := optArgString(call, 0)
		projRef := optArgString(call, 1)
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		t, err := s.taskSvc.GetTaskByExternalID(s.ctx, s.wsID, p.ID, extID)
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				return goja.Null()
			}
			s.throwErr(vm, err)
		}
		return vm.ToValue(s.fullTaskMap(t))
	}))
	_ = tasksObj.Set("next", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.tasks.next"
		p, err := s.resolveProject("")
		if err != nil {
			s.throwErr(vm, err)
		}
		claim := false
		ttl := int64(1800)
		var branchOpt string
		var allBranches bool
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			if m, ok := exportJSValue(call.Arguments[0]).(map[string]any); ok {
				obj := call.Arguments[0].ToObject(vm)
				if b, okB := m["claim"].(bool); okB {
					claim = b
				}
				if v := intField(m, "ttlSeconds", "ttl_seconds", "ttl"); v > 0 {
					ttl = int64(v)
				}
				branchOpt, _ = optFirstObjStringProp(vm, obj, m, op, "branch", "gitBranch")
				allBranches, _ = optFirstObjBoolProp(vm, obj, m, op, "allBranches")
			}
		}
		branchFilter, unbranchedOnly := s.effectiveReadBranch(branchOpt, allBranches)
		ready, err := s.taskSvc.PollWorkQueue(s.ctx, task.AgentWorkQueueFilter{
			WorkspaceID:    s.wsID,
			ProjectID:      p.ID,
			GitBranch:      branchFilter,
			UnbranchedOnly: unbranchedOnly,
			Statuses:       []task.Status{task.StatusReady, task.StatusBacklog},
			OnlyUnblocked:  true,
			OnlyUnclaimed:  true,
			Limit:          5,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		if len(ready) == 0 {
			return goja.Null()
		}
		bestID := ready[0].ID
		fetchCtx := s.ctx
		if claim {
			if _, err := s.taskSvc.ClaimTask(s.ctx, task.ClaimTaskInput{
				WorkspaceID: s.wsID,
				TaskID:      bestID,
				TTLSeconds:  ttl,
			}); err != nil {
				s.throwErr(vm, err)
			}
			if _, err := s.taskSvc.TransitionTask(s.ctx, task.TransitionTaskInput{
				WorkspaceID:  s.wsID,
				TaskID:       bestID,
				TargetStatus: task.StatusInProgress,
			}); err != nil {
				s.throwErr(vm, err)
			}
			s.mutations++
			fetchCtx = authctx.WithSuppressTaskSignal(s.ctx)
		}
		full, err := s.taskSvc.GetTask(fetchCtx, s.wsID, bestID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(s.fullTaskMap(full))
	}))
	_ = tasksObj.Set("create", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.tasks.create"
		obj, m := argPlainObject(vm, call, 0, op)
		p, err := s.resolveProject(strField(m, "project"))
		if err != nil {
			s.throwErr(vm, err)
		}
		var objID *uuid.UUID
		if objRef := strField(m, "objective", "goal"); objRef != "" {
			o, oErr := s.resolveObjective(p.ID, objRef)
			if oErr != nil {
				s.throwErr(vm, oErr)
			}
			objID = &o.ID
		}
		var parentID *uuid.UUID
		if parRef := strField(m, "parent"); parRef != "" {
			pt, pErr := s.resolveTaskQuiet(parRef)
			if pErr != nil {
				s.throwErr(vm, pErr)
			}
			parentID = &pt.ID
		}
		st := task.StatusReady
		if rawSt := strField(m, "state", "status"); rawSt != "" {
			if mapped, ok := language.NormalizeStatusToken(rawSt); ok {
				st = mapped
			}
		}
		kind := task.KindFeature
		if parsedKind, ok := parseJSTaskKind(strField(m, "kind")); ok {
			kind = parsedKind
		}
		branch := s.defaultBranch
		if b, hasB := optWriteBranchProp(vm, obj, m, op); hasB {
			branch = b
		}
		assigneeID := s.resolveAssigneeInput(strField(m, "assignee", "assigneeActorId"))
		created, err := s.taskSvc.CreateTask(s.ctx, task.CreateTaskInput{
			WorkspaceID:        s.wsID,
			ProjectID:          p.ID,
			ObjectiveID:        objID,
			ParentTaskID:       parentID,
			ExternalID:         strField(m, "externalId", "external_id"),
			ExternalProvider:   strField(m, "externalProvider", "external_provider"),
			ExternalURL:        strField(m, "externalUrl", "external_url"),
			ExternalStatus:     strField(m, "externalStatus", "external_status"),
			Kind:               kind,
			Title:              strField(m, "title", "name"),
			Description:        strField(m, "description", "body"),
			AcceptanceCriteria: strSliceField(m, "acceptance", "acceptanceCriteria"),
			Status:             st,
			Priority:           parseJSTaskPriority(m["priority"]),
			AssigneeActorID:    assigneeID,
			Tags:               strSliceField(m, "tags", "labels"),
			GitBranch:          branch,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		if mdRaw := rawMapString(m, "markdown", "markdownDoc", "doc"); strings.TrimSpace(mdRaw) != "" {
			if _, mdErr := s.taskSvc.PutTaskMarkdown(s.ctx, s.wsID, created.ID, mdRaw); mdErr != nil {
				s.throwErr(vm, mdErr)
			}
		}
		for _, depRef := range strSliceField(m, "dependsOn", "depends_on", "blockedBy", "blocked_by") {
			up, dErr := s.resolveTaskQuiet(depRef)
			if dErr != nil {
				s.throwErr(vm, dErr)
			}
			if _, rErr := s.taskSvc.AddRelation(s.ctx, task.AddRelationInput{
				WorkspaceID:  s.wsID,
				SourceTaskID: up.ID,
				TargetTaskID: created.ID,
				Type:         task.RelationBlocks,
			}); rErr != nil {
				s.throwErr(vm, rErr)
			}
		}
		reloaded, rErr := s.taskSvc.GetTask(authctx.WithSuppressTaskSignal(s.ctx), s.wsID, created.ID)
		if rErr != nil {
			s.throwErr(vm, rErr)
		}
		return vm.ToValue(s.fullTaskMap(reloaded))
	}))
	_ = tasksObj.Set("upsertExternal", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.tasks.upsertExternal"
		obj, m := argPlainObject(vm, call, 0, op)
		extID := strField(m, "externalId", "external_id")
		if extID == "" {
			s.throwErr(vm, errs.Validation(op, "externalId is required"))
		}
		branchVal, hasBranch := optWriteBranchProp(vm, obj, m, op)
		p, err := s.resolveProject(strField(m, "project"))
		if err != nil {
			s.throwErr(vm, err)
		}
		quietCtx := authctx.WithSuppressTaskSignal(s.ctx)
		existing, getErr := s.taskSvc.GetTaskByExternalID(quietCtx, s.wsID, p.ID, extID)
		if getErr != nil && !errors.Is(getErr, errs.ErrNotFound) {
			s.throwErr(vm, getErr)
		}
		if getErr == nil {
			upd := task.UpdateTaskInput{
				WorkspaceID: s.wsID,
				TaskID:      existing.ID,
			}
			if parsedKind, ok := parseJSTaskKind(strField(m, "kind")); ok {
				upd.Kind = &parsedKind
			}
			if v := strField(m, "title", "name"); v != "" {
				upd.Title = &v
			}
			if desc, hasDesc := hasRawMapString(m, "description", "body"); hasDesc {
				trimmed := strings.TrimSpace(desc)
				upd.Description = &trimmed
			}
			if rawP, hasP := m["priority"]; hasP {
				pr := parseJSTaskPriority(rawP)
				upd.Priority = &pr
			}
			if tags, hasTags := optStrSliceField(m, "tags", "labels"); hasTags {
				upd.Tags = tags
			}
			if acc, hasAcc := optStrSliceField(m, "acceptance", "acceptanceCriteria"); hasAcc {
				upd.AcceptanceCriteria = acc
			}
			if objRef, hasObj := hasRawMapString(m, "objective", "goal"); hasObj {
				if strings.TrimSpace(objRef) == "" {
					nilUUID := uuid.Nil
					upd.ObjectiveID = &nilUUID
				} else {
					o, oErr := s.resolveObjective(p.ID, objRef)
					if oErr != nil {
						s.throwErr(vm, oErr)
					}
					upd.ObjectiveID = &o.ID
				}
			}
			if parRef, hasPar := hasRawMapString(m, "parent"); hasPar {
				if strings.TrimSpace(parRef) == "" {
					nilUUID := uuid.Nil
					upd.ParentTaskID = &nilUUID
				} else {
					pt, pErr := s.resolveTaskQuiet(parRef)
					if pErr != nil {
						s.throwErr(vm, pErr)
					}
					upd.ParentTaskID = &pt.ID
				}
			}
			if hasBranch {
				bv := branchVal
				upd.GitBranch = &bv
			}
			applyJSExternalPatchFields(&upd, m)
			updated, uErr := s.taskSvc.UpdateTask(s.ctx, upd)
			if uErr != nil {
				s.throwErr(vm, uErr)
			}
			if deps, hasDeps := optStrSliceField(m, "dependsOn", "depends_on", "blockedBy", "blocked_by"); hasDeps {
				if syncErr := s.syncTaskBlockers(existing.ID, deps); syncErr != nil {
					s.throwErr(vm, syncErr)
				}
			}
			if rawSt := strField(m, "state", "status"); rawSt != "" {
				if mapped, ok := language.NormalizeStatusToken(rawSt); ok && mapped != updated.Status {
					updated, uErr = s.taskSvc.TransitionTask(s.ctx, task.TransitionTaskInput{
						WorkspaceID:        s.wsID,
						TaskID:             existing.ID,
						TargetStatus:       mapped,
						ReleaseActiveLease: mapped.IsTerminal(),
					})
					if uErr != nil {
						s.throwErr(vm, uErr)
					}
				}
			}
			if mdRaw, hasMD := hasRawMapString(m, "markdown", "markdownDoc", "doc"); hasMD {
				if strings.TrimSpace(mdRaw) == "" {
					updated, uErr = s.taskSvc.DeleteTaskMarkdown(s.ctx, s.wsID, existing.ID)
				} else {
					updated, uErr = s.taskSvc.PutTaskMarkdown(s.ctx, s.wsID, existing.ID, mdRaw)
				}
				if uErr != nil {
					s.throwErr(vm, uErr)
				}
			}
			reloaded, rErr := s.taskSvc.GetTask(quietCtx, s.wsID, existing.ID)
			if rErr != nil {
				s.throwErr(vm, rErr)
			}
			s.mutations++
			res := s.fullTaskMap(reloaded)
			res["upserted"] = "updated"
			return vm.ToValue(res)
		}

		var objID *uuid.UUID
		if objRef := strField(m, "objective", "goal"); objRef != "" {
			o, oErr := s.resolveObjective(p.ID, objRef)
			if oErr != nil {
				s.throwErr(vm, oErr)
			}
			objID = &o.ID
		}
		var parentID *uuid.UUID
		if parRef := strField(m, "parent"); parRef != "" {
			pt, pErr := s.resolveTaskQuiet(parRef)
			if pErr != nil {
				s.throwErr(vm, pErr)
			}
			parentID = &pt.ID
		}
		st := task.StatusReady
		if rawSt := strField(m, "state", "status"); rawSt != "" {
			if mapped, ok := language.NormalizeStatusToken(rawSt); ok {
				st = mapped
			}
		}
		kind := task.KindFeature
		if parsedKind, ok := parseJSTaskKind(strField(m, "kind")); ok {
			kind = parsedKind
		}
		createBranch := s.defaultBranch
		if hasBranch {
			createBranch = branchVal
		}
		created, cErr := s.taskSvc.CreateTask(s.ctx, task.CreateTaskInput{
			WorkspaceID:        s.wsID,
			ProjectID:          p.ID,
			ObjectiveID:        objID,
			ParentTaskID:       parentID,
			ExternalID:         extID,
			ExternalProvider:   strField(m, "externalProvider", "external_provider"),
			ExternalURL:        strField(m, "externalUrl", "external_url"),
			ExternalStatus:     strField(m, "externalStatus", "external_status"),
			Kind:               kind,
			Title:              strField(m, "title", "name"),
			Description:        strField(m, "description", "body"),
			AcceptanceCriteria: strSliceField(m, "acceptance", "acceptanceCriteria"),
			Status:             st,
			Priority:           parseJSTaskPriority(m["priority"]),
			Tags:               strSliceField(m, "tags", "labels"),
			GitBranch:          createBranch,
		})
		if cErr != nil {
			s.throwErr(vm, cErr)
		}
		s.mutations++
		if mdRaw := rawMapString(m, "markdown", "markdownDoc", "doc"); strings.TrimSpace(mdRaw) != "" {
			if _, mdErr := s.taskSvc.PutTaskMarkdown(s.ctx, s.wsID, created.ID, mdRaw); mdErr != nil {
				s.throwErr(vm, mdErr)
			}
		}
		for _, depRef := range strSliceField(m, "dependsOn", "depends_on", "blockedBy", "blocked_by") {
			up, dErr := s.resolveTaskQuiet(depRef)
			if dErr != nil {
				s.throwErr(vm, dErr)
			}
			if _, rErr := s.taskSvc.AddRelation(s.ctx, task.AddRelationInput{
				WorkspaceID:  s.wsID,
				SourceTaskID: up.ID,
				TargetTaskID: created.ID,
				Type:         task.RelationBlocks,
			}); rErr != nil {
				s.throwErr(vm, rErr)
			}
		}
		reloaded, rErr := s.taskSvc.GetTask(quietCtx, s.wsID, created.ID)
		if rErr != nil {
			s.throwErr(vm, rErr)
		}
		res := s.fullTaskMap(reloaded)
		res["upserted"] = "created"
		return vm.ToValue(res)
	}))
	_ = tasksObj.Set("update", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.tasks.update"
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		obj, m := argPlainObject(vm, call, 1, op)
		upd := task.UpdateTaskInput{
			WorkspaceID: s.wsID,
			TaskID:      t.ID,
		}
		if b, hasB := optWriteBranchProp(vm, obj, m, op); hasB {
			upd.GitBranch = &b
		}
		if parsedKind, ok := parseJSTaskKind(strField(m, "kind")); ok {
			upd.Kind = &parsedKind
		}
		if v := strField(m, "title", "name"); v != "" {
			upd.Title = &v
		}
		if desc, hasDesc := hasRawMapString(m, "description", "body"); hasDesc {
			trimmed := strings.TrimSpace(desc)
			upd.Description = &trimmed
		}
		if rawExt, hasExt := m["externalId"]; hasExt {
			v := strings.TrimSpace(fmt.Sprint(rawExt))
			if rawExt == nil {
				v = ""
			}
			upd.ExternalID = &v
		} else if rawExt, hasExt2 := m["external_id"]; hasExt2 {
			v := strings.TrimSpace(fmt.Sprint(rawExt))
			if rawExt == nil {
				v = ""
			}
			upd.ExternalID = &v
		}
		if rawP, ok := m["priority"]; ok {
			p := parseJSTaskPriority(rawP)
			upd.Priority = &p
		}
		if tags, hasTags := optStrSliceField(m, "tags", "labels"); hasTags {
			upd.Tags = tags
		}
		if acc, hasAcc := optStrSliceField(m, "acceptance", "acceptanceCriteria"); hasAcc {
			upd.AcceptanceCriteria = acc
		}
		if objRef, hasObj := hasRawMapString(m, "objective", "goal"); hasObj {
			if strings.TrimSpace(objRef) == "" {
				nilUUID := uuid.Nil
				upd.ObjectiveID = &nilUUID
			} else {
				o, oErr := s.resolveObjective(t.ProjectID, objRef)
				if oErr != nil {
					s.throwErr(vm, oErr)
				}
				upd.ObjectiveID = &o.ID
			}
		}
		if parRef, hasPar := hasRawMapString(m, "parent"); hasPar {
			if strings.TrimSpace(parRef) == "" {
				nilUUID := uuid.Nil
				upd.ParentTaskID = &nilUUID
			} else {
				pt, pErr := s.resolveTaskQuiet(parRef)
				if pErr != nil {
					s.throwErr(vm, pErr)
				}
				upd.ParentTaskID = &pt.ID
			}
		}
		if assRef, hasAss := hasRawMapString(m, "assignee", "assigneeActorId"); hasAss {
			if strings.TrimSpace(assRef) == "" {
				nilUUID := uuid.Nil
				upd.AssigneeActorID = &nilUUID
			} else if aid := s.resolveAssigneeInput(assRef); aid != nil {
				upd.AssigneeActorID = aid
			}
		}
		applyJSExternalPatchFields(&upd, m)
		updated, err := s.taskSvc.UpdateTask(s.ctx, upd)
		if err != nil {
			s.throwErr(vm, err)
		}
		if mdRaw, hasMD := hasRawMapString(m, "markdown", "markdownDoc", "doc"); hasMD {
			if strings.TrimSpace(mdRaw) == "" {
				updated, err = s.taskSvc.DeleteTaskMarkdown(s.ctx, s.wsID, t.ID)
			} else {
				updated, err = s.taskSvc.PutTaskMarkdown(s.ctx, s.wsID, t.ID, mdRaw)
			}
			if err != nil {
				s.throwErr(vm, err)
			}
		}
		s.mutations++
		return vm.ToValue(s.fullTaskMap(updated))
	}))
	_ = tasksObj.Set("getDoc", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		md, hasDoc, err := s.taskSvc.GetTaskMarkdown(s.ctx, s.wsID, t.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(map[string]any{
			"id":             t.ID.String(),
			"key":            t.Key,
			"markdown":       md,
			"hasMarkdownDoc": hasDoc,
		})
	}))
	_ = tasksObj.Set("setDoc", s.hostFn(func(call goja.FunctionCall) goja.Value {
		if len(call.Arguments) != 2 {
			panic(vm.NewTypeError("flowsk.tasks.setDoc expects (keyOrId: string, markdown: string)"))
		}
		taskRef := strings.TrimSpace(requireJSStringArg(vm, call, 0, "flowsk.tasks.setDoc", "keyOrId"))
		md := requireJSStringArg(vm, call, 1, "flowsk.tasks.setDoc", "markdown")
		t, err := s.resolveTaskQuiet(taskRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		var updated task.Task
		if strings.TrimSpace(md) == "" {
			updated, err = s.taskSvc.DeleteTaskMarkdown(s.ctx, s.wsID, t.ID)
		} else {
			updated, err = s.taskSvc.PutTaskMarkdown(s.ctx, s.wsID, t.ID, md)
		}
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.fullTaskMap(updated))
	}))
	_ = tasksObj.Set("deleteDoc", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		updated, err := s.taskSvc.DeleteTaskMarkdown(s.ctx, s.wsID, t.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.fullTaskMap(updated))
	}))
	_ = tasksObj.Set("move", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		targetRaw := optArgString(call, 1)
		note := optArgString(call, 2)
		st, ok := language.NormalizeStatusToken(targetRaw)
		if !ok {
			s.throwErr(vm, errs.Validation("flowsk.tasks.move", fmt.Sprintf("unknown state %q", targetRaw)))
		}
		updated, err := s.taskSvc.TransitionTask(s.ctx, task.TransitionTaskInput{
			WorkspaceID:        s.wsID,
			TaskID:             t.ID,
			TargetStatus:       st,
			ResolutionComment:  note,
			ReleaseActiveLease: st.IsTerminal(),
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.fullTaskMap(updated))
	}))
	_ = tasksObj.Set("done", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		note := optArgString(call, 1)
		updated, err := s.taskSvc.TransitionTask(s.ctx, task.TransitionTaskInput{
			WorkspaceID:        s.wsID,
			TaskID:             t.ID,
			TargetStatus:       task.StatusDone,
			ResolutionComment:  note,
			ReleaseActiveLease: true,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.fullTaskMap(updated))
	}))
	_ = tasksObj.Set("claim", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		ttl := int64(1800)
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) {
			if n := call.Arguments[1].ToInteger(); n > 0 {
				ttl = n
			}
		}
		if _, err := s.taskSvc.ClaimTask(s.ctx, task.ClaimTaskInput{
			WorkspaceID: s.wsID,
			TaskID:      t.ID,
			TTLSeconds:  ttl,
		}); err != nil {
			s.throwErr(vm, err)
		}
		if t.Status == task.StatusBacklog || t.Status == task.StatusReady {
			if _, err := s.taskSvc.TransitionTask(s.ctx, task.TransitionTaskInput{
				WorkspaceID:  s.wsID,
				TaskID:       t.ID,
				TargetStatus: task.StatusInProgress,
			}); err != nil {
				s.throwErr(vm, err)
			}
		}
		s.mutations++
		reloaded, err := s.taskSvc.GetTask(authctx.WithSuppressTaskSignal(s.ctx), s.wsID, t.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(s.fullTaskMap(reloaded))
	}))
	_ = tasksObj.Set("release", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		var stateRaw, note string
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			if m, ok := exportJSValue(call.Arguments[1]).(map[string]any); ok {
				stateRaw = strField(m, "state", "status")
				note = strField(m, "note", "comment")
			}
		}
		if err := s.taskSvc.ReleaseTask(s.ctx, task.ReleaseTaskInput{
			WorkspaceID:    s.wsID,
			TaskID:         t.ID,
			HandoffComment: note,
		}); err != nil {
			s.throwErr(vm, err)
		}
		if st, ok := language.NormalizeStatusToken(stateRaw); ok {
			_, err = s.taskSvc.TransitionTask(s.ctx, task.TransitionTaskInput{
				WorkspaceID:  s.wsID,
				TaskID:       t.ID,
				TargetStatus: st,
			})
			if err != nil {
				s.throwErr(vm, err)
			}
		}
		s.mutations++
		reloaded, err := s.taskSvc.GetTask(authctx.WithSuppressTaskSignal(s.ctx), s.wsID, t.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(s.fullTaskMap(reloaded))
	}))
	_ = tasksObj.Set("block", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		var (
			reason string
			byRefs []string
		)
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			switch v := exportJSValue(call.Arguments[1]).(type) {
			case map[string]any:
				reason = strField(v, "reason", "note")
				byRefs = strSliceField(v, "by", "blockedBy", "dependsOn")
			case string:
				reason = strings.TrimSpace(v)
				if len(call.Arguments) > 2 && !goja.IsUndefined(call.Arguments[2]) && !goja.IsNull(call.Arguments[2]) {
					byRefs = valueToStringSlice(exportJSValue(call.Arguments[2]))
				}
			default:
				panic(vm.NewTypeError("expected blocker reason string or options object"))
			}
		}
		for _, upRef := range byRefs {
			up, uErr := s.resolveTaskQuiet(upRef)
			if uErr != nil {
				s.throwErr(vm, uErr)
			}
			if _, rErr := s.taskSvc.AddRelation(s.ctx, task.AddRelationInput{
				WorkspaceID:  s.wsID,
				SourceTaskID: up.ID,
				TargetTaskID: t.ID,
				Type:         task.RelationBlocks,
			}); rErr != nil {
				s.throwErr(vm, rErr)
			}
		}
		if len(byRefs) == 0 {
			if _, err := s.taskSvc.TransitionTask(s.ctx, task.TransitionTaskInput{
				WorkspaceID:       s.wsID,
				TaskID:            t.ID,
				TargetStatus:      task.StatusBlocked,
				ResolutionComment: reason,
			}); err != nil {
				s.throwErr(vm, err)
			}
		} else if reason != "" {
			// Keep the task in its workflow column (e.g. ready/Todo with blocked=true)
			// just like `tasks.create({ dependsOn })` and CLI `task block --by`, so completing
			// upstream blockers via `tasks.done(...)` automatically unblocks `ready()`/`next()`.
			if _, err := s.taskSvc.AddComment(authctx.WithSuppressTaskSignal(s.ctx), task.AddCommentInput{
				WorkspaceID: s.wsID,
				TaskID:      t.ID,
				Kind:        task.CommentKindBlocker,
				Body:        reason,
			}); err != nil {
				s.throwErr(vm, err)
			}
		}
		s.mutations++
		reloaded, err := s.taskSvc.GetTask(authctx.WithSuppressTaskSignal(s.ctx), s.wsID, t.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(s.fullTaskMap(reloaded))
	}))
	_ = tasksObj.Set("unblock", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		var (
			filterSourceIDs map[uuid.UUID]bool
			hasClearedArg   bool
		)
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			hasClearedArg = true
			var clearedRefs []string
			if m, ok := exportJSValue(call.Arguments[1]).(map[string]any); ok {
				clearedRefs = strSliceField(m, "clearedBy", "by")
			} else {
				clearedRefs = valueToStringSlice(exportJSValue(call.Arguments[1]))
			}
			filterSourceIDs = make(map[uuid.UUID]bool, len(clearedRefs))
			for _, ref := range clearedRefs {
				up, uErr := s.resolveTaskQuiet(ref)
				if uErr != nil {
					s.throwErr(vm, uErr)
				}
				filterSourceIDs[up.ID] = true
			}
		}
		rels, err := s.taskSvc.ListRelations(s.ctx, s.wsID, t.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		for _, r := range rels {
			if r.TargetTaskID == t.ID && r.Type == task.RelationBlocks {
				if hasClearedArg && !filterSourceIDs[r.SourceTaskID] {
					continue
				}
				if rmErr := s.taskSvc.RemoveRelation(s.ctx, s.wsID, r.ID); rmErr != nil {
					s.throwErr(vm, rmErr)
				}
			}
		}
		reloaded, err := s.taskSvc.GetTask(authctx.WithSuppressTaskSignal(s.ctx), s.wsID, t.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		if reloaded.Status == task.StatusBlocked && reloaded.UnresolvedBlockerCount == 0 {
			reloaded, err = s.taskSvc.TransitionTask(s.ctx, task.TransitionTaskInput{
				WorkspaceID:  s.wsID,
				TaskID:       t.ID,
				TargetStatus: task.StatusReady,
			})
			if err != nil {
				s.throwErr(vm, err)
			}
		}
		s.mutations++
		return vm.ToValue(s.fullTaskMap(reloaded))
	}))
	_ = tasksObj.Set("comment", s.hostFn(func(call goja.FunctionCall) goja.Value {
		t, err := s.resolveTaskQuiet(optArgString(call, 0))
		if err != nil {
			s.throwErr(vm, err)
		}
		body := optArgString(call, 1)
		kindRaw := strings.ToLower(optArgString(call, 2))
		ck := task.CommentKindNote
		switch kindRaw {
		case "progress", "verification":
			ck = task.CommentKindProgress
		case "decision":
			ck = task.CommentKindDecision
		case "handoff":
			ck = task.CommentKindHandoff
		case "blocker":
			ck = task.CommentKindBlocker
		}
		cm, err := s.taskSvc.AddComment(s.ctx, task.AddCommentInput{
			WorkspaceID: s.wsID,
			TaskID:      t.ID,
			Kind:        ck,
			Body:        body,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(map[string]any{
			"id":     cm.ID.String(),
			"task":   t.Key,
			"kind":   string(cm.Kind),
			"author": firstNonEmpty(cm.AuthorHandle, s.ident.Handle),
			"body":   cm.Body,
		})
	}))

	questionsObj := vm.NewObject()
	_ = questionsObj.Set("ask", s.newAskQuestionFn(vm, "flowsk.questions.ask"))
	_ = questionsObj.Set("create", s.newAskQuestionFn(vm, "flowsk.questions.create"))
	_ = questionsObj.Set("search", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.search"
		queryStr := optStrictStringArg(vm, call, 0, op, "query")
		var (
			projRef     string
			objRef      string
			taskRef     string
			statusRaw   string
			branchOpt   string
			hasBranch   bool
			allBranches bool
			hasAll      bool
			limit       int
			hasLimit    bool
		)
		if len(call.Arguments) > 1 && !goja.IsUndefined(call.Arguments[1]) && !goja.IsNull(call.Arguments[1]) {
			obj, m := argPlainObject(vm, call, 1, op)
			projRef, _ = optObjStringProp(vm, obj, m, op, "project")
			objRef, _ = optObjStringProp(vm, obj, m, op, "objective")
			taskRef, _ = optObjStringProp(vm, obj, m, op, "task")
			statusRaw, _ = optObjStringProp(vm, obj, m, op, "status")
			branchOpt, hasBranch = optFirstObjStringProp(vm, obj, m, op, "branch", "gitBranch")
			allBranches, hasAll = optFirstObjBoolProp(vm, obj, m, op, "allBranches")
			limit, hasLimit = optObjIntProp(vm, obj, m, op, "limit")
		}
		parsed := language.ParseSearchQuery(queryStr)
		var (
			branchFilter   string
			unbranchedOnly bool
		)
		if hasAll && allBranches {
			branchFilter, unbranchedOnly = "", false
		} else if hasBranch && strings.TrimSpace(branchOpt) != "" {
			branchFilter, unbranchedOnly = s.effectiveReadBranch(branchOpt, false)
		} else {
			branchFilter, unbranchedOnly = s.effectiveQueryBranch(parsed)
		}
		var statusPtr *question.Status
		if trimmedStatus := strings.ToLower(strings.TrimSpace(statusRaw)); trimmedStatus != "" {
			st := question.Status(trimmedStatus)
			if !st.Valid() {
				panic(vm.NewTypeError(op + ": status must be open, submitted, answered, or dismissed"))
			}
			statusPtr = &st
		} else if len(parsed.QuestionStatuses) == 1 {
			st := question.Status(strings.ToLower(strings.TrimSpace(parsed.QuestionStatuses[0])))
			if st.Valid() {
				statusPtr = &st
			}
		}
		s.ensureQuestionsReady(vm, op)
		filter := question.ListQuestionsFilter{
			WorkspaceID:    s.wsID,
			Status:         statusPtr,
			SearchQuery:    strings.Join(parsed.Terms, " "),
			GitBranch:      branchFilter,
			UnbranchedOnly: unbranchedOnly,
		}
		if projRef != "" {
			p, err := s.resolveProject(projRef)
			if err != nil {
				s.throwErr(vm, err)
			}
			filter.ProjectID = p.ID
		} else if s.defaultProj != nil && *s.defaultProj != uuid.Nil {
			p, err := s.resolveProject("")
			if err != nil {
				s.throwErr(vm, err)
			}
			filter.ProjectID = p.ID
		}
		effObjRef := firstNonEmpty(strings.TrimSpace(objRef), strings.TrimSpace(parsed.Objective))
		if effObjRef != "" {
			o, oErr := s.resolveObjective(filter.ProjectID, effObjRef)
			if oErr != nil {
				s.throwErr(vm, oErr)
			}
			filter.ObjectiveID = &o.ID
		}
		effTaskRef := firstNonEmpty(strings.TrimSpace(taskRef), strings.TrimSpace(parsed.Task))
		if effTaskRef != "" {
			t, tErr := s.resolveTaskQuietInProject(filter.ProjectID, effTaskRef)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			filter.TaskID = &t.ID
		}
		if hasLimit && limit == 0 {
			return vm.ToValue([]map[string]any{})
		}
		needPostFilter := (statusPtr == nil && len(parsed.QuestionStatuses) > 1) || parsed.Priority != nil
		var (
			items []question.Question
			err   error
		)
		if hasLimit && !needPostFilter {
			items, err = s.listQuestionsWithLimit(filter, limit)
		} else {
			items, err = s.listAllQuestions(filter)
		}
		if err != nil {
			s.throwErr(vm, err)
		}
		if needPostFilter {
			filtered := make([]question.Question, 0, len(items))
			for _, q := range items {
				if statusPtr == nil && len(parsed.QuestionStatuses) > 1 {
					matched := false
					for _, st := range parsed.QuestionStatuses {
						if strings.EqualFold(st, string(q.Status)) {
							matched = true
							break
						}
					}
					if !matched {
						continue
					}
				}
				if parsed.Priority != nil && int(q.PriorityRank) != int(*parsed.Priority) {
					continue
				}
				filtered = append(filtered, q)
			}
			items = filtered
			if hasLimit && limit > 0 && len(items) > limit {
				items = items[:limit]
			}
		}
		return vm.ToValue(s.buildQuestionMaps(items, nil, nil, nil))
	}))
	_ = questionsObj.Set("linkTask", s.newQuestionTaskLinkFn(vm, "flowsk.questions.linkTask", true))
	_ = questionsObj.Set("unlinkTask", s.newQuestionTaskLinkFn(vm, "flowsk.questions.unlinkTask", false))
	_ = questionsObj.Set("get", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.get"
		ref := requireNonEmptyStringArg(vm, call, 0, op, "idOrKey")
		s.ensureQuestionsReady(vm, op)
		q, err := s.resolveQuestion(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(s.questionMap(q))
	}))
	_ = questionsObj.Set("list", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.list"
		var (
			projRef     string
			objRef      string
			taskRef     string
			statusRaw   string
			queryStr    string
			branchOpt   string
			allBranches bool
			limit       int
			hasLimit    bool
		)
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			obj, m := argPlainObject(vm, call, 0, op)
			projRef, _ = optObjStringProp(vm, obj, m, op, "project")
			objRef, _ = optObjStringProp(vm, obj, m, op, "objective")
			taskRef, _ = optObjStringProp(vm, obj, m, op, "task")
			statusRaw, _ = optObjStringProp(vm, obj, m, op, "status")
			queryStr, _ = optObjStringProp(vm, obj, m, op, "query")
			branchOpt, _ = optFirstObjStringProp(vm, obj, m, op, "branch", "gitBranch")
			allBranches, _ = optFirstObjBoolProp(vm, obj, m, op, "allBranches")
			limit, hasLimit = optObjIntProp(vm, obj, m, op, "limit")
		}

		var statusPtr *question.Status
		if trimmedStatus := strings.ToLower(strings.TrimSpace(statusRaw)); trimmedStatus != "" {
			st := question.Status(trimmedStatus)
			if !st.Valid() {
				panic(vm.NewTypeError(op + ": status must be open, submitted, answered, or dismissed"))
			}
			statusPtr = &st
		}

		s.ensureQuestionsReady(vm, op)
		branchFilter, unbranchedOnly := s.effectiveReadBranch(branchOpt, allBranches)

		filter := question.ListQuestionsFilter{
			WorkspaceID:    s.wsID,
			Status:         statusPtr,
			SearchQuery:    strings.TrimSpace(queryStr),
			GitBranch:      branchFilter,
			UnbranchedOnly: unbranchedOnly,
		}
		if projRef != "" {
			p, err := s.resolveProject(projRef)
			if err != nil {
				s.throwErr(vm, err)
			}
			filter.ProjectID = p.ID
		} else if s.defaultProj != nil && *s.defaultProj != uuid.Nil {
			p, err := s.resolveProject("")
			if err != nil {
				s.throwErr(vm, err)
			}
			filter.ProjectID = p.ID
		}

		if trimmedObj := strings.TrimSpace(objRef); trimmedObj != "" {
			if filter.ProjectID == uuid.Nil {
				if oid, err := uuid.Parse(trimmedObj); err == nil {
					o, oErr := s.objSvc.GetObjective(s.ctx, s.wsID, oid)
					if oErr != nil {
						s.throwErr(vm, oErr)
					}
					filter.ObjectiveID = &o.ID
				} else {
					p, pErr := s.resolveProject("")
					if pErr != nil {
						s.throwErr(vm, pErr)
					}
					filter.ProjectID = p.ID
				}
			}
			if filter.ObjectiveID == nil {
				o, oErr := s.resolveObjective(filter.ProjectID, trimmedObj)
				if oErr != nil {
					s.throwErr(vm, oErr)
				}
				filter.ObjectiveID = &o.ID
			}
		}

		if trimmedTask := strings.TrimSpace(taskRef); trimmedTask != "" {
			t, tErr := s.resolveTaskQuietInProject(filter.ProjectID, trimmedTask)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			filter.TaskID = &t.ID
		}

		var (
			items []question.Question
			err   error
		)
		if hasLimit {
			if limit == 0 {
				return vm.ToValue([]map[string]any{})
			}
			items, err = s.listQuestionsWithLimit(filter, limit)
		} else {
			items, err = s.listAllQuestions(filter)
		}
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(s.buildQuestionMaps(items, nil, nil, nil))
	}))
	_ = questionsObj.Set("update", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.update"
		ref := requireNonEmptyStringArg(vm, call, 0, op, "idOrKey")
		obj, m := argPlainObject(vm, call, 1, op)

		upd := question.UpdateQuestionInput{
			WorkspaceID: s.wsID,
		}
		if v, present := jsObjProp(obj, m, "title"); present {
			if goja.IsNull(v) {
				panic(vm.NewTypeError(op + ": title must be a non-empty string"))
			}
			rawTitle, ok := v.Export().(string)
			if !ok || strings.TrimSpace(rawTitle) == "" {
				panic(vm.NewTypeError(op + ": title must be a non-empty string"))
			}
			trimmed := strings.TrimSpace(rawTitle)
			upd.Title = &trimmed
		}
		if v, present := jsObjProp(obj, m, "context"); present {
			if goja.IsNull(v) {
				panic(vm.NewTypeError(op + ": context must be a string"))
			}
			rawCtx, ok := v.Export().(string)
			if !ok {
				panic(vm.NewTypeError(op + ": context must be a string"))
			}
			trimmed := strings.TrimSpace(rawCtx)
			upd.Context = &trimmed
		}
		if v, present := jsObjProp(obj, m, "priority"); present {
			if goja.IsNull(v) {
				panic(vm.NewTypeError(op + ": priority must be 0..4 or one of none, urgent, high, medium, low"))
			}
			pr := parseJSQuestionPriority(vm, op, v.Export())
			upd.PriorityRank = &pr
		}

		var objRef string
		if v, present := jsObjProp(obj, m, "objective"); present {
			if goja.IsNull(v) {
				upd.ClearObjective = true
			} else if rawObj, ok := v.Export().(string); ok {
				if strings.TrimSpace(rawObj) == "" {
					upd.ClearObjective = true
				} else {
					objRef = strings.TrimSpace(rawObj)
				}
			} else {
				panic(vm.NewTypeError(op + ": objective must be a string or null"))
			}
		}

		var taskRef string
		if v, present := jsObjProp(obj, m, "task"); present {
			if goja.IsNull(v) {
				upd.ClearTask = true
			} else if rawTask, ok := v.Export().(string); ok {
				if strings.TrimSpace(rawTask) == "" {
					upd.ClearTask = true
				} else {
					taskRef = strings.TrimSpace(rawTask)
				}
			} else {
				panic(vm.NewTypeError(op + ": task must be a string or null"))
			}
		}

		tasksRefs, hasTasks := optJSStringListProp(vm, obj, m, op, "tasks")
		addTaskRefs, _ := optJSStringListProp(vm, obj, m, op, "addTasks")
		removeTaskRefs, _ := optJSStringListProp(vm, obj, m, op, "removeTasks")

		if modeStr, hasMode := optFirstObjStringProp(vm, obj, m, op, "mode", "answerMode"); hasMode {
			am := question.AnswerMode(strings.ToLower(strings.TrimSpace(modeStr)))
			if !am.Valid() {
				panic(vm.NewTypeError(op + ": mode must be text, single_select, or multi_select"))
			}
			upd.AnswerMode = &am
		}
		if rawOpts, hasOpts := jsObjProp(obj, m, "options"); hasOpts && !goja.IsUndefined(rawOpts) {
			if goja.IsNull(rawOpts) {
				upd.ReplaceOptions = true
				upd.Options = nil
			} else {
				upd.ReplaceOptions = true
				upd.Options = parseJSQuestionOptions(vm, op, rawOpts)
			}
		}
		if allowCustom, hasAllow := optFirstObjBoolProp(vm, obj, m, op, "allowCustom", "allowCustomAnswer"); hasAllow {
			upd.AllowCustomAnswer = &allowCustom
		}
		if b, hasB := optWriteBranchProp(vm, obj, m, op); hasB {
			upd.GitBranch = &b
		}

		s.ensureQuestionsReady(vm, op)
		q, err := s.resolveQuestion(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		upd.QuestionID = q.ID
		if objRef != "" {
			o, oErr := s.resolveObjective(q.ProjectID, objRef)
			if oErr != nil {
				s.throwErr(vm, oErr)
			}
			upd.ObjectiveID = &o.ID
		}
		if taskRef != "" {
			t, tErr := s.resolveTaskQuietInProject(q.ProjectID, taskRef)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			upd.TaskID = &t.ID
		}
		if hasTasks {
			upd.ReplaceTaskIDs = true
			for _, tr := range tasksRefs {
				t, tErr := s.resolveTaskQuietInProject(q.ProjectID, tr)
				if tErr != nil {
					s.throwErr(vm, tErr)
				}
				upd.TaskIDs = append(upd.TaskIDs, t.ID)
			}
		}
		for _, tr := range addTaskRefs {
			t, tErr := s.resolveTaskQuietInProject(q.ProjectID, tr)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			upd.AddTaskIDs = append(upd.AddTaskIDs, t.ID)
		}
		for _, tr := range removeTaskRefs {
			t, tErr := s.resolveTaskQuietInProject(q.ProjectID, tr)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			upd.RemoveTaskIDs = append(upd.RemoveTaskIDs, t.ID)
		}

		updated, err := s.questionSvc.UpdateQuestion(s.ctx, upd)
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.questionMap(updated))
	}))
	_ = questionsObj.Set("answer", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.answer"
		ref := requireNonEmptyStringArg(vm, call, 0, op, "idOrKey")
		if len(call.Arguments) < 2 || goja.IsUndefined(call.Arguments[1]) || goja.IsNull(call.Arguments[1]) {
			panic(vm.NewTypeError(op + ": answer must be a non-empty string or object"))
		}
		var (
			ansText     string
			selectedIDs []string
		)
		if rawStr, ok := call.Arguments[1].Export().(string); ok {
			if strings.TrimSpace(rawStr) == "" {
				panic(vm.NewTypeError(op + ": answer must be a non-empty string"))
			}
			ansText = rawStr
		} else {
			obj, m := argPlainObject(vm, call, 1, op)
			if a, hasA := optObjStringProp(vm, obj, m, op, "answer"); hasA {
				ansText = a
			}
			if note, hasN := optObjStringProp(vm, obj, m, op, "note"); hasN && strings.TrimSpace(note) != "" {
				if ansText == "" {
					ansText = note
				} else {
					ansText = ansText + "\n\n" + note
				}
			}
			if sel, hasSel := optJSStringOrListProp(vm, obj, m, op, "selected"); hasSel {
				selectedIDs = append(selectedIDs, sel...)
			}
			if selIDs, hasSelIDs := optJSStringOrListProp(vm, obj, m, op, "selectedOptionIds"); hasSelIDs {
				selectedIDs = append(selectedIDs, selIDs...)
			}
			if strings.TrimSpace(ansText) == "" && len(selectedIDs) == 0 {
				panic(vm.NewTypeError(op + ": answer object requires answer/note or selected option IDs"))
			}
		}
		s.ensureQuestionsReady(vm, op)
		q, err := s.resolveQuestion(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		updated, err := s.questionSvc.AnswerQuestion(s.ctx, question.AnswerQuestionInput{
			WorkspaceID:       s.wsID,
			QuestionID:        q.ID,
			Answer:            ansText,
			SelectedOptionIDs: selectedIDs,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.questionMap(updated))
	}))
	_ = questionsObj.Set("submit", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.submit"
		ref := requireNonEmptyStringArg(vm, call, 0, op, "idOrKey")
		note := optStrictStringArg(vm, call, 1, op, "note")
		s.ensureQuestionsReady(vm, op)
		q, err := s.resolveQuestion(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		updated, err := s.questionSvc.SubmitQuestion(s.ctx, question.SubmitQuestionInput{
			WorkspaceID: s.wsID,
			QuestionID:  q.ID,
			Note:        note,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.questionMap(updated))
	}))
	_ = questionsObj.Set("reopen", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.reopen"
		ref := requireNonEmptyStringArg(vm, call, 0, op, "idOrKey")
		note := optStrictStringArg(vm, call, 1, op, "note")
		s.ensureQuestionsReady(vm, op)
		q, err := s.resolveQuestion(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		updated, err := s.questionSvc.ReopenQuestion(s.ctx, question.ReopenQuestionInput{
			WorkspaceID: s.wsID,
			QuestionID:  q.ID,
			Note:        note,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.questionMap(updated))
	}))
	_ = questionsObj.Set("dismiss", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.dismiss"
		ref := requireNonEmptyStringArg(vm, call, 0, op, "idOrKey")
		reason := optStrictStringArg(vm, call, 1, op, "reason")
		s.ensureQuestionsReady(vm, op)
		q, err := s.resolveQuestion(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		updated, err := s.questionSvc.DismissQuestion(s.ctx, question.DismissQuestionInput{
			WorkspaceID: s.wsID,
			QuestionID:  q.ID,
			Reason:      reason,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.questionMap(updated))
	}))
	_ = questionsObj.Set("delete", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.questions.delete"
		ref := requireNonEmptyStringArg(vm, call, 0, op, "idOrKey")
		s.ensureQuestionsReady(vm, op)
		q, err := s.resolveQuestion(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		if err := s.questionSvc.DeleteQuestion(s.ctx, s.wsID, q.ID); err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(map[string]any{
			"id":         q.ID.String(),
			"key":        q.Identifier,
			"identifier": q.Identifier,
			"deleted":    true,
		})
	}))

	snapshotsObj := vm.NewObject()
	_ = snapshotsObj.Set("create", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.snapshots.create"
		label := optStrictStringArg(vm, call, 0, op, "label")
		if label == "" {
			label = "manual"
		}
		s.ensureSnapshotsReady(vm, op)
		if s.dryRun {
			s.mutations++
			safeLabel := sanitizeDryRunSnapshotLabel(label)
			now := time.Now().UTC()
			simID := fmt.Sprintf("%s-%s-dryrun", now.Format("20060102T150405.000000000Z"), safeLabel)
			return vm.ToValue(map[string]any{
				"id":             simID,
				"filename":       simID + ".db",
				"label":          safeLabel,
				"sizeBytes":      int64(0),
				"checksumSha256": "",
				"createdAt":      now.Format(time.RFC3339Nano),
				"dryRun":         true,
				"created":        false,
			})
		}
		meta, err := s.snapshotMgr.CreateSnapshot(s.ctx, label)
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(snapshotJSMap(meta))
	}))
	_ = snapshotsObj.Set("list", s.hostFn(func(_ goja.FunctionCall) goja.Value {
		const op = "flowsk.snapshots.list"
		s.ensureSnapshotsReady(vm, op)
		items, err := s.snapshotMgr.ListSnapshots(s.ctx)
		if err != nil {
			s.throwErr(vm, err)
		}
		out := make([]map[string]any, 0, len(items))
		for _, item := range items {
			out = append(out, snapshotJSMap(item))
		}
		return vm.ToValue(out)
	}))
	_ = snapshotsObj.Set("verify", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.snapshots.verify"
		snapID := requireNonEmptyStringArg(vm, call, 0, op, "snapshotId")
		s.ensureSnapshotsReady(vm, op)
		ver, err := s.snapshotMgr.VerifySnapshot(s.ctx, snapID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(snapshotVerifyJSMap(ver))
	}))
	_ = snapshotsObj.Set("restore", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.snapshots.restore"
		snapID := requireNonEmptyStringArg(vm, call, 0, op, "snapshotId")
		s.ensureSnapshotsReady(vm, op)
		ver, err := s.snapshotMgr.VerifySnapshot(s.ctx, snapID)
		if err != nil {
			s.throwErr(vm, err)
		}
		if !ver.Valid {
			s.throwErr(vm, errs.Validation(op, fmt.Sprintf("snapshot %q failed verification (checksumMatch=%t, integrityOk=%t)", ver.ID, ver.ChecksumMatch, ver.IntegrityOK), errs.FieldViolation{
				Field:       "snapshotId",
				Description: "snapshot must pass SHA-256 checksum and SQLite integrity_check before restore",
			}))
		}
		s.mutations++
		if s.dryRun {
			return vm.ToValue(map[string]any{
				"restoredId": ver.ID,
				"verified":   true,
				"restored":   false,
				"scheduled":  false,
				"dryRun":     true,
			})
		}
		s.pendingRestoreID = ver.ID
		return vm.ToValue(map[string]any{
			"restoredId": ver.ID,
			"verified":   true,
			"scheduled":  true,
			"dryRun":     false,
		})
	}))
	_ = snapshotsObj.Set("prune", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.snapshots.prune"
		keepLatest := 10
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			keepLatest = parseNonNegativeJSIntValue(vm, call.Arguments[0].Export(), op, "keepLatest")
		}
		s.ensureSnapshotsReady(vm, op)
		if s.dryRun {
			items, err := s.snapshotMgr.ListSnapshots(s.ctx)
			if err != nil {
				s.throwErr(vm, err)
			}
			wouldRemove := max(0, len(items)-keepLatest)
			if wouldRemove > 0 {
				s.mutations++
			}
			return vm.ToValue(map[string]any{
				"kept":    keepLatest,
				"removed": wouldRemove,
				"dryRun":  true,
				"pruned":  false,
			})
		}
		removed, err := s.snapshotMgr.PruneSnapshots(s.ctx, keepLatest)
		if err != nil {
			s.throwErr(vm, err)
		}
		if removed > 0 {
			s.mutations++
		}
		return vm.ToValue(map[string]any{
			"kept":    keepLatest,
			"removed": removed,
			"dryRun":  false,
		})
	}))

	integrationsObj := vm.NewObject()
	_ = integrationsObj.Set("status", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.integrations.status"
		if s.trackerSvc == nil {
			s.throwErr(vm, errs.New(errs.ErrNotImplemented, op, "external tracker integrations are not configured in this sandbox"))
		}
		m := map[string]any{}
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			_, m = argPlainObject(vm, call, 0, op)
		}
		prov := tracker.ProviderClickUp
		if rawProv := strField(m, "provider"); rawProv != "" {
			parsedProv, pErr := tracker.ParseProviderKind(rawProv)
			if pErr != nil {
				s.throwErr(vm, pErr)
			}
			prov = parsedProv
		}
		var projIDPtr *uuid.UUID
		if projRef := strField(m, "project", "projectId", "project_id"); projRef != "" {
			p, pErr := s.resolveProject(projRef)
			if pErr != nil {
				s.throwErr(vm, pErr)
			}
			pid := p.ID
			projIDPtr = &pid
		}

		var connVal any
		connSummary, cErr := s.trackerSvc.GetConnection(s.ctx, s.wsID, prov)
		if cErr == nil {
			connVal = trackerConnectionSummaryMap(connSummary)
		} else if !errors.Is(cErr, errs.ErrNotFound) {
			s.throwErr(vm, cErr)
		}
		allConns, lcErr := s.trackerSvc.ListConnections(s.ctx, s.wsID)
		if lcErr != nil {
			s.throwErr(vm, lcErr)
		}
		connMaps := make([]map[string]any, 0, len(allConns))
		for _, c := range allConns {
			if c.Provider == prov {
				connMaps = append(connMaps, trackerConnectionSummaryMap(c))
			}
		}

		bindings, bErr := s.trackerSvc.ListProjectBindings(s.ctx, s.wsID, projIDPtr)
		if bErr != nil {
			s.throwErr(vm, bErr)
		}
		bindingMaps := make([]map[string]any, 0, len(bindings))
		for _, b := range bindings {
			if b.Provider != prov {
				continue
			}
			bindingMaps = append(bindingMaps, trackerBindingMap(b))
		}
		return vm.ToValue(map[string]any{
			"provider":    string(prov),
			"connection":  connVal,
			"connections": connMaps,
			"bindings":    bindingMaps,
		})
	}))
	_ = integrationsObj.Set("sync", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.integrations.sync"
		if s.trackerSvc == nil {
			s.throwErr(vm, errs.New(errs.ErrNotImplemented, op, "external tracker integrations are not configured in this sandbox"))
		}
		m := map[string]any{}
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			_, m = argPlainObject(vm, call, 0, op)
		}
		prov := tracker.ProviderClickUp
		if rawProv := strField(m, "provider"); rawProv != "" {
			parsedProv, pErr := tracker.ParseProviderKind(rawProv)
			if pErr != nil {
				s.throwErr(vm, pErr)
			}
			prov = parsedProv
		}
		var projIDPtr *uuid.UUID
		if projRef := strField(m, "project", "projectId", "project_id"); projRef != "" {
			p, pErr := s.resolveProject(projRef)
			if pErr != nil {
				s.throwErr(vm, pErr)
			}
			pid := p.ID
			projIDPtr = &pid
		}
		var bindingIDPtr *uuid.UUID
		if bidRaw := strField(m, "bindingId", "binding_id"); bidRaw != "" {
			bid, bidErr := uuid.Parse(bidRaw)
			if bidErr != nil || bid == uuid.Nil {
				s.throwErr(vm, errs.Validation(op, fmt.Sprintf("invalid bindingId %q: expected UUID", bidRaw)))
			}
			bindingIDPtr = &bid
		}
		effectiveDryRun := s.dryRun || boolField(m, "dryRun", "dry_run")

		res, syncErr := s.trackerSvc.TriggerSync(s.ctx, tracker.TriggerSyncInput{
			WorkspaceID: s.wsID,
			Provider:    prov,
			ProjectID:   projIDPtr,
			BindingID:   bindingIDPtr,
			DryRun:      effectiveDryRun,
		})
		if syncErr != nil {
			s.throwErr(vm, syncErr)
		}
		if !effectiveDryRun && (res.Summary.Created > 0 || res.Summary.Updated > 0 || res.Summary.Pushed > 0 || res.Summary.Drifted > 0 || res.Summary.Archived > 0 || res.Summary.QuestionRepliesSynced > 0) {
			s.mutations++
		}
		bindingMaps := make([]map[string]any, 0, len(res.Bindings))
		for _, bs := range res.Bindings {
			bindingMaps = append(bindingMaps, syncRunSummaryMap(bs))
		}
		return vm.ToValue(map[string]any{
			"provider": string(prov),
			"summary":  syncRunSummaryMap(res.Summary),
			"bindings": bindingMaps,
		})
	}))

	webhooksObj := vm.NewObject()
	_ = webhooksObj.Set("events", s.hostFn(func(goja.FunctionCall) goja.Value {
		catalog := webhook.EventCatalog()
		out := make([]map[string]any, len(catalog))
		for i, d := range catalog {
			out[i] = map[string]any{
				"eventType":   string(d.EventType),
				"category":    d.Category,
				"label":       d.Label,
				"description": d.Description,
				"featured":    d.Featured,
			}
		}
		return vm.ToValue(out)
	}))
	_ = webhooksObj.Set("config", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.webhooks.config"
		if s.webhookSvc == nil {
			s.throwErr(vm, errs.New(errs.ErrNotImplemented, op, "webhook service is not configured in this sandbox"))
		}
		projRef := ""
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			if m, ok := exportJSValue(call.Arguments[0]).(map[string]any); ok {
				projRef = strField(m, "project", "projectId", "project_id")
			} else {
				projRef = strings.TrimSpace(optArgString(call, 0))
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		cfg, err := s.webhookSvc.GetProjectConfig(s.ctx, s.wsID, p.ID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(webhookConfigMap(cfg))
	}))
	_ = webhooksObj.Set("get", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.webhooks.get"
		if s.webhookSvc == nil {
			s.throwErr(vm, errs.New(errs.ErrNotImplemented, op, "webhook service is not configured in this sandbox"))
		}
		whID, err := uuid.Parse(strings.TrimSpace(optArgString(call, 0)))
		if err != nil || whID == uuid.Nil {
			s.throwErr(vm, errs.Validation(op, "webhookId must be a valid non-nil UUID"))
		}
		w, err := s.webhookSvc.GetWebhook(s.ctx, s.wsID, whID)
		if err != nil {
			s.throwErr(vm, err)
		}
		return vm.ToValue(webhookMap(w))
	}))
	_ = webhooksObj.Set("list", s.hostFn(func(call goja.FunctionCall) goja.Value {
		if s.webhookSvc == nil {
			return vm.ToValue([]map[string]any{})
		}
		var projID *uuid.UUID
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			if m, ok := exportJSValue(call.Arguments[0]).(map[string]any); ok {
				if ref := strField(m, "project", "projectId", "project_id"); ref != "" {
					p, err := s.resolveProject(ref)
					if err != nil {
						s.throwErr(vm, err)
					}
					id := p.ID
					projID = &id
				}
			} else if ref := strings.TrimSpace(optArgString(call, 0)); ref != "" {
				p, err := s.resolveProject(ref)
				if err != nil {
					s.throwErr(vm, err)
				}
				id := p.ID
				projID = &id
			}
		}
		items, err := s.webhookSvc.ListWebhooks(s.ctx, s.wsID, projID)
		if err != nil {
			s.throwErr(vm, err)
		}
		out := make([]map[string]any, len(items))
		for i, w := range items {
			out[i] = webhookMap(w)
		}
		return vm.ToValue(out)
	}))
	_ = webhooksObj.Set("create", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.webhooks.create"
		if s.webhookSvc == nil {
			s.throwErr(vm, errs.New(errs.ErrNotImplemented, op, "webhook service is not configured in this sandbox"))
		}
		_, m := argPlainObject(vm, call, 0, op)
		p, err := s.resolveProject(strField(m, "project", "projectId", "project_id"))
		if err != nil {
			s.throwErr(vm, err)
		}
		enabled := true
		if rawEnabled, hasEnabled := m["enabled"]; hasEnabled && rawEnabled != nil {
			b, ok := rawEnabled.(bool)
			if !ok {
				s.throwErr(vm, errs.Validation(op, "enabled must be a boolean"))
			}
			enabled = b
		}
		created, cfg, err := s.webhookSvc.CreateWebhook(s.ctx, webhook.CreateWebhookInput{
			WorkspaceID: s.wsID,
			ProjectID:   p.ID,
			Name:        strField(m, "name"),
			TargetURL:   strField(m, "targetUrl", "target_url", "url"),
			Events:      strSliceField(m, "events"),
			Enabled:     enabled,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		out := webhookMap(created)
		out["signingToken"] = cfg.SigningToken
		return vm.ToValue(out)
	}))
	_ = webhooksObj.Set("update", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.webhooks.update"
		if s.webhookSvc == nil {
			s.throwErr(vm, errs.New(errs.ErrNotImplemented, op, "webhook service is not configured in this sandbox"))
		}
		whID, err := uuid.Parse(strings.TrimSpace(optArgString(call, 0)))
		if err != nil || whID == uuid.Nil {
			s.throwErr(vm, errs.Validation(op, "webhookId must be a valid non-nil UUID"))
		}
		_, m := argPlainObject(vm, call, 1, op)
		in := webhook.UpdateWebhookInput{
			WorkspaceID: s.wsID,
			WebhookID:   whID,
		}
		if rawName, hasName := m["name"]; hasName && rawName != nil {
			v, ok := rawName.(string)
			if !ok {
				s.throwErr(vm, errs.Validation(op, "name must be a string"))
			}
			in.Name = &v
		}
		for _, k := range []string{"targetUrl", "target_url", "url"} {
			if rawURL, hasURL := m[k]; hasURL && rawURL != nil {
				v, ok := rawURL.(string)
				if !ok {
					s.throwErr(vm, errs.Validation(op, fmt.Sprintf("%s must be a string", k)))
				}
				in.TargetURL = &v
				break
			}
		}
		if evts, hasEvents := optStrSliceField(m, "events"); hasEvents {
			in.ReplaceEvents = true
			in.Events = evts
		}
		if rawEnabled, hasEnabled := m["enabled"]; hasEnabled && rawEnabled != nil {
			b, ok := rawEnabled.(bool)
			if !ok {
				s.throwErr(vm, errs.Validation(op, "enabled must be a boolean"))
			}
			in.Enabled = &b
		}
		updated, err := s.webhookSvc.UpdateWebhook(s.ctx, in)
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(webhookMap(updated))
	}))
	_ = webhooksObj.Set("delete", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.webhooks.delete"
		if s.webhookSvc == nil {
			s.throwErr(vm, errs.New(errs.ErrNotImplemented, op, "webhook service is not configured in this sandbox"))
		}
		whID, err := uuid.Parse(strings.TrimSpace(optArgString(call, 0)))
		if err != nil || whID == uuid.Nil {
			s.throwErr(vm, errs.Validation(op, "webhookId must be a valid non-nil UUID"))
		}
		if err := s.webhookSvc.DeleteWebhook(s.ctx, s.wsID, whID); err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(map[string]any{
			"id":      whID.String(),
			"deleted": true,
		})
	}))
	_ = webhooksObj.Set("deliveries", s.hostFn(func(call goja.FunctionCall) goja.Value {
		if s.webhookSvc == nil {
			return vm.ToValue([]map[string]any{})
		}
		var (
			projRef string
			whID    *uuid.UUID
			limit   int32 = 25
		)
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			if m, ok := exportJSValue(call.Arguments[0]).(map[string]any); ok {
				projRef = strField(m, "project")
				if rawWID := strField(m, "webhookId", "webhook"); rawWID != "" {
					parsed, err := uuid.Parse(rawWID)
					if err != nil || parsed == uuid.Nil {
						s.throwErr(vm, errs.Validation("flowsk.webhooks.deliveries", "webhookId must be a valid UUID"))
					}
					whID = &parsed
				}
				if rawLim := intField(m, "limit"); rawLim > 0 {
					limit = int32(rawLim)
				}
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		items, err := s.webhookSvc.ListDeliveries(s.ctx, webhook.ListDeliveriesFilter{
			WorkspaceID: s.wsID,
			ProjectID:   p.ID,
			WebhookID:   whID,
			Limit:       limit,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		out := make([]map[string]any, len(items))
		for i, d := range items {
			entry := map[string]any{
				"id":           d.ID.String(),
				"projectId":    d.ProjectID.String(),
				"webhookId":    d.WebhookID.String(),
				"eventType":    d.EventType,
				"resourceType": d.ResourceType,
				"resourceId":   d.ResourceID,
				"status":       string(d.Status),
				"attemptCount": d.AttemptCount,
				"maxAttempts":  d.MaxAttempts,
				"httpStatus":   d.HTTPStatus,
				"errorMessage": d.ErrorMessage,
				"durationMs":   d.DurationMS,
				"createdAt":    d.CreatedAt.UTC().Format(time.RFC3339Nano),
			}
			if d.DeliveredAt != nil {
				entry["deliveredAt"] = d.DeliveredAt.UTC().Format(time.RFC3339Nano)
			}
			out[i] = entry
		}
		return vm.ToValue(out)
	}))

	root := vm.NewObject()
	_ = root.Set("projects", projectsObj)
	_ = root.Set("goals", goalsObj)
	_ = root.Set("objectives", goalsObj)
	_ = root.Set("tasks", tasksObj)
	_ = root.Set("questions", questionsObj)
	_ = root.Set("integrations", integrationsObj)
	_ = root.Set("webhooks", webhooksObj)
	_ = root.Set("snapshots", snapshotsObj)
	_ = root.Set("branch", s.hostFn(func(_ goja.FunctionCall) goja.Value {
		return vm.ToValue(s.defaultBranch)
	}))
	_ = root.Set("search", s.hostFn(func(call goja.FunctionCall) goja.Value {
		raw := optArgString(call, 0)
		q := language.ParseSearchQuery(raw)
		if q.Scope == language.SearchScopeSDK {
			return vm.ToValue(language.SearchCodeModeSDK(raw))
		}
		p, err := s.resolveProject("")
		if err != nil {
			s.throwErr(vm, err)
		}
		branchFilter, unbranchedOnly := s.effectiveQueryBranch(q)
		res := map[string]any{}
		if q.Scope == language.SearchScopeAll || q.Scope == language.SearchScopeTasks {
			tasks, tErr := s.searchProjectTasks(p.ID, q)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			res["tasks"] = tasks
		}
		if q.Scope == language.SearchScopeAll || q.Scope == language.SearchScopeGoals {
			objs, oErr := s.objSvc.ListObjectives(s.ctx, objective.ListObjectivesFilter{
				WorkspaceID:    s.wsID,
				ProjectID:      p.ID,
				GitBranch:      branchFilter,
				UnbranchedOnly: unbranchedOnly,
				Limit:          500,
			})
			if oErr != nil {
				s.throwErr(vm, oErr)
			}
			allTasks, tErr := s.listAllProjectTasks(p.ID)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			var matchedGoals []map[string]any
			for _, o := range objs {
				if q.MatchesText(o.Slug, o.Title, o.Summary, string(o.Status), o.GitBranch) {
					matchedGoals = append(matchedGoals, objectiveMap(o, allTasks))
				}
			}
			res["goals"] = matchedGoals
		}
		if (q.Scope == language.SearchScopeAll || q.Scope == language.SearchScopeQuestions) && s.questionSvc != nil {
			matchedQuestions, qErr := s.searchProjectQuestions(p.ID, q)
			if qErr != nil {
				s.throwErr(vm, qErr)
			}
			res["questions"] = matchedQuestions
		}
		return vm.ToValue(res)
	}))
	_ = root.Set("board", s.hostFn(func(call goja.FunctionCall) goja.Value {
		const op = "flowsk.board"
		var (
			projRef          string
			objRef           string
			branchOpt        string
			allBranches      bool
			includeCompleted bool
		)
		if len(call.Arguments) > 0 && !goja.IsUndefined(call.Arguments[0]) && !goja.IsNull(call.Arguments[0]) {
			obj, m := argPlainObject(vm, call, 0, op)
			projRef = strField(m, "project")
			objRef = strField(m, "objective", "goal")
			branchOpt, _ = optFirstObjStringProp(vm, obj, m, op, "branch", "gitBranch")
			allBranches, _ = optFirstObjBoolProp(vm, obj, m, op, "allBranches")
			if inc, okInc := m["includeCompleted"].(bool); okInc {
				includeCompleted = inc
			}
		}
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}
		var targetObj *objective.Objective
		if objRef != "" {
			resolvedObj, oErr := s.resolveObjective(p.ID, objRef)
			if oErr != nil {
				s.throwErr(vm, oErr)
			}
			targetObj = &resolvedObj
		}
		activeBranch, unbranchedOnly := s.effectiveReadBranch(branchOpt, allBranches)
		objs, err := s.objSvc.ListObjectives(s.ctx, objective.ListObjectivesFilter{
			WorkspaceID:    s.wsID,
			ProjectID:      p.ID,
			GitBranch:      activeBranch,
			UnbranchedOnly: unbranchedOnly,
			Limit:          500,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		scopedTasks, err := s.listAllProjectTasksFiltered(p.ID, activeBranch, unbranchedOnly)
		if err != nil {
			s.throwErr(vm, err)
		}
		goals := make([]map[string]any, 0, len(objs))
		for _, o := range objs {
			if targetObj != nil && o.ID != targetObj.ID {
				continue
			}
			if targetObj == nil && !includeCompleted && (o.Status == objective.StatusAchieved || o.Status == objective.StatusDropped) {
				continue
			}
			goals = append(goals, objectiveMap(o, scopedTasks))
		}
		rows := make([]map[string]any, 0, len(scopedTasks))
		for _, t := range scopedTasks {
			if targetObj != nil && !strings.EqualFold(t.ObjectiveSlug, targetObj.Slug) {
				continue
			}
			if !includeCompleted && t.Status.IsTerminal() {
				continue
			}
			rows = append(rows, summaryMap(t))
		}
		return vm.ToValue(map[string]any{
			"project": projectMap(p),
			"branch":  activeBranch,
			"goals":   goals,
			"tasks":   rows,
		})
	}))

	if err := vm.Set("flowsk", root); err != nil {
		return err
	}
	return vm.Set("api", root)
}

func (s *scriptSession) resolveProject(ref string) (project.Project, error) {
	trimmed := strings.TrimSpace(ref)
	if trimmed != "" {
		if pid, err := uuid.Parse(trimmed); err == nil {
			return s.projSvc.GetProject(s.ctx, s.wsID, pid)
		}
		if p, err := s.projSvc.GetProjectBySlug(s.ctx, s.wsID, strings.ToLower(trimmed)); err == nil {
			return p, nil
		}
	}
	if trimmed == "" && s.defaultProj != nil && *s.defaultProj != uuid.Nil {
		return s.projSvc.GetProject(s.ctx, s.wsID, *s.defaultProj)
	}
	items, err := s.projSvc.ListProjects(s.ctx, project.ListProjectsFilter{WorkspaceID: s.wsID, Limit: 100})
	if err != nil {
		return project.Project{}, err
	}
	if trimmed != "" {
		for _, it := range items {
			if strings.EqualFold(it.KeyPrefix, trimmed) || strings.EqualFold(it.Slug, trimmed) {
				return it, nil
			}
		}
		return project.Project{}, errs.New(errs.ErrNotFound, "codemode.resolveProject", fmt.Sprintf("project %q not found", trimmed))
	}
	if len(items) == 1 {
		return items[0], nil
	}
	return project.Project{}, errs.Validation("codemode.resolveProject", "project is required when workspace has zero or multiple projects")
}

func (s *scriptSession) resolveObjective(projID uuid.UUID, ref string) (objective.Objective, error) {
	trimmed := strings.TrimSpace(ref)
	if oid, err := uuid.Parse(trimmed); err == nil {
		return s.objSvc.GetObjective(s.ctx, s.wsID, oid)
	}
	if o, err := s.objSvc.GetObjectiveBySlug(s.ctx, s.wsID, projID, strings.ToLower(trimmed)); err == nil {
		return o, nil
	}
	items, err := s.objSvc.ListObjectives(s.ctx, objective.ListObjectivesFilter{WorkspaceID: s.wsID, ProjectID: projID, Limit: 500})
	if err != nil {
		return objective.Objective{}, err
	}
	for _, it := range items {
		if strings.EqualFold(it.Slug, trimmed) || strings.EqualFold(it.Title, trimmed) {
			return it, nil
		}
	}
	return objective.Objective{}, errs.New(errs.ErrNotFound, "codemode.resolveObjective", fmt.Sprintf("goal/objective %q not found", trimmed))
}

func (s *scriptSession) resolveTask(ref string) (task.Task, error) {
	return s.resolveTaskWithContext(s.ctx, ref)
}

func (s *scriptSession) resolveTaskQuiet(ref string) (task.Task, error) {
	return s.resolveTaskWithContext(authctx.WithSuppressTaskSignal(s.ctx), ref)
}

func (s *scriptSession) resolveTaskWithContext(ctx context.Context, ref string) (task.Task, error) {
	trimmed := strings.TrimSpace(ref)
	if tid, err := uuid.Parse(trimmed); err == nil {
		return s.taskSvc.GetTask(ctx, s.wsID, tid)
	}
	if t, err := s.taskSvc.GetTaskByKey(ctx, s.wsID, strings.ToUpper(trimmed)); err == nil {
		return t, nil
	}
	if p, pErr := s.resolveProject(""); pErr == nil && p.ID != uuid.Nil {
		if t, extErr := s.taskSvc.GetTaskByExternalID(ctx, s.wsID, p.ID, trimmed); extErr == nil {
			return t, nil
		}
	}
	return s.taskSvc.GetTaskByKey(ctx, s.wsID, strings.ToUpper(trimmed))
}

func (s *scriptSession) resolveTaskQuietInProject(projID uuid.UUID, ref string) (task.Task, error) {
	trimmed := strings.TrimSpace(ref)
	ctx := authctx.WithSuppressTaskSignal(s.ctx)
	if tid, err := uuid.Parse(trimmed); err == nil {
		return s.taskSvc.GetTask(ctx, s.wsID, tid)
	}
	if t, err := s.taskSvc.GetTaskByKey(ctx, s.wsID, strings.ToUpper(trimmed)); err == nil {
		return t, nil
	}
	if projID != uuid.Nil {
		if t, extErr := s.taskSvc.GetTaskByExternalID(ctx, s.wsID, projID, trimmed); extErr == nil {
			return t, nil
		}
	}
	return s.resolveTaskQuiet(trimmed)
}

func (s *scriptSession) ensureQuestionsReady(vm *goja.Runtime, op string) {
	if s.questionSvc == nil {
		s.throwErr(vm, errs.New(errs.ErrPreconditionFailed, op, "question repository is not configured"))
	}
}

func (s *scriptSession) ensureSnapshotsReady(vm *goja.Runtime, op string) {
	if s.snapshotMgr == nil {
		s.throwErr(vm, errs.Validation(op, "SQLite volume snapshots are unavailable in this runtime mode (requires file-backed SQLite)"))
	}
}

func snapshotBasename(id, filePath string) string {
	if trimmed := strings.TrimSpace(filePath); trimmed != "" {
		return filepath.Base(trimmed)
	}
	return id + ".db"
}

func snapshotJSMap(m volume.SnapshotMetadata) map[string]any {
	return map[string]any{
		"id":             m.ID,
		"filename":       snapshotBasename(m.ID, m.FilePath),
		"sizeBytes":      m.SizeBytes,
		"checksumSha256": m.ChecksumSHA256,
		"createdAt":      m.CreatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func snapshotVerifyJSMap(v volume.SnapshotVerification) map[string]any {
	return map[string]any{
		"id":             v.ID,
		"filename":       snapshotBasename(v.ID, v.FilePath),
		"sizeBytes":      v.SizeBytes,
		"expectedSha256": v.ExpectedSHA256,
		"actualSha256":   v.ActualSHA256,
		"checksumMatch":  v.ChecksumMatch,
		"integrityOk":    v.IntegrityOK,
		"valid":          v.Valid,
		"checkedAt":      v.CheckedAt.UTC().Format(time.RFC3339Nano),
	}
}

func sanitizeDryRunSnapshotLabel(raw string) string {
	cleaned := slugNonAlnum.ReplaceAllString(strings.ToLower(strings.TrimSpace(raw)), "-")
	cleaned = strings.Trim(cleaned, "-")
	if cleaned == "" {
		return "manual"
	}
	return cleaned
}

func (s *scriptSession) newAskQuestionFn(vm *goja.Runtime, op string) func(goja.FunctionCall) goja.Value {
	return s.hostFn(func(call goja.FunctionCall) goja.Value {
		obj, m := argPlainObject(vm, call, 0, op)

		title, hasTitle := optObjStringProp(vm, obj, m, op, "title")
		if !hasTitle || strings.TrimSpace(title) == "" {
			panic(vm.NewTypeError(op + ": title must be a non-empty string"))
		}
		ctxBody, _ := optObjStringProp(vm, obj, m, op, "context")
		projRef, _ := optObjStringProp(vm, obj, m, op, "project")
		objRef, _ := optObjStringProp(vm, obj, m, op, "objective")
		taskRef, _ := optObjStringProp(vm, obj, m, op, "task")
		tasksRefs, _ := optJSStringListProp(vm, obj, m, op, "tasks")

		var answerMode question.AnswerMode
		if modeStr, hasMode := optFirstObjStringProp(vm, obj, m, op, "mode", "answerMode"); hasMode {
			am := question.AnswerMode(strings.ToLower(strings.TrimSpace(modeStr)))
			if !am.Valid() {
				panic(vm.NewTypeError(op + ": mode must be text, single_select, or multi_select"))
			}
			answerMode = am
		}
		var options []question.Option
		if rawOpts, hasOpts := jsObjProp(obj, m, "options"); hasOpts && !goja.IsUndefined(rawOpts) && !goja.IsNull(rawOpts) {
			options = parseJSQuestionOptions(vm, op, rawOpts)
		}
		var allowCustomPtr *bool
		if allowCustom, hasAllow := optFirstObjBoolProp(vm, obj, m, op, "allowCustom", "allowCustomAnswer"); hasAllow {
			allowCustomPtr = &allowCustom
		}
		force := false
		if f, hasF := optFirstObjBoolProp(vm, obj, m, op, "force", "allowDuplicate"); hasF {
			force = f
		}

		var prioPtr *int32
		if v, present := jsObjProp(obj, m, "priority"); present && !goja.IsNull(v) {
			pr := parseJSQuestionPriority(vm, op, v.Export())
			prioPtr = &pr
		}

		s.ensureQuestionsReady(vm, op)
		p, err := s.resolveProject(projRef)
		if err != nil {
			s.throwErr(vm, err)
		}

		var objID *uuid.UUID
		if trimmedObj := strings.TrimSpace(objRef); trimmedObj != "" {
			o, oErr := s.resolveObjective(p.ID, trimmedObj)
			if oErr != nil {
				s.throwErr(vm, oErr)
			}
			objID = &o.ID
		}

		var taskID *uuid.UUID
		if trimmedTask := strings.TrimSpace(taskRef); trimmedTask != "" {
			t, tErr := s.resolveTaskQuietInProject(p.ID, trimmedTask)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			taskID = &t.ID
		}
		var taskIDs []uuid.UUID
		for _, tr := range tasksRefs {
			t, tErr := s.resolveTaskQuietInProject(p.ID, tr)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			taskIDs = append(taskIDs, t.ID)
		}

		branch := s.defaultBranch
		if b, hasB := optWriteBranchProp(vm, obj, m, op); hasB {
			branch = b
		}

		created, err := s.questionSvc.CreateQuestion(s.ctx, question.CreateQuestionInput{
			WorkspaceID:       s.wsID,
			ProjectID:         p.ID,
			ObjectiveID:       objID,
			TaskID:            taskID,
			TaskIDs:           taskIDs,
			Title:             strings.TrimSpace(title),
			Context:           ctxBody,
			PriorityRank:      prioPtr,
			AnswerMode:        answerMode,
			Options:           options,
			AllowCustomAnswer: allowCustomPtr,
			Force:             force,
			GitBranch:         branch,
		})
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.questionMap(created))
	})
}

func (s *scriptSession) newQuestionTaskLinkFn(vm *goja.Runtime, op string, add bool) func(goja.FunctionCall) goja.Value {
	return s.hostFn(func(call goja.FunctionCall) goja.Value {
		ref := requireNonEmptyStringArg(vm, call, 0, op, "idOrKey")
		if len(call.Arguments) < 2 || goja.IsUndefined(call.Arguments[1]) || goja.IsNull(call.Arguments[1]) {
			panic(vm.NewTypeError(op + ": taskOrTasks must be a non-empty string or string array"))
		}
		taskRefs := parseJSStringOrArrayValue(vm, op, "taskOrTasks", call.Arguments[1])
		if len(taskRefs) == 0 {
			panic(vm.NewTypeError(op + ": taskOrTasks must contain at least one task key or UUID"))
		}
		s.ensureQuestionsReady(vm, op)
		q, err := s.resolveQuestion(ref)
		if err != nil {
			s.throwErr(vm, err)
		}
		ids := make([]uuid.UUID, 0, len(taskRefs))
		for _, tr := range taskRefs {
			t, tErr := s.resolveTaskQuietInProject(q.ProjectID, tr)
			if tErr != nil {
				s.throwErr(vm, tErr)
			}
			ids = append(ids, t.ID)
		}
		upd := question.UpdateQuestionInput{
			WorkspaceID: s.wsID,
			QuestionID:  q.ID,
		}
		if add {
			upd.AddTaskIDs = ids
		} else {
			upd.RemoveTaskIDs = ids
		}
		updated, err := s.questionSvc.UpdateQuestion(s.ctx, upd)
		if err != nil {
			s.throwErr(vm, err)
		}
		s.mutations++
		return vm.ToValue(s.questionMap(updated))
	})
}

func optFirstObjStringProp(vm *goja.Runtime, obj *goja.Object, m map[string]any, op string, keys ...string) (string, bool) {
	for _, k := range keys {
		if v, ok := optObjStringProp(vm, obj, m, op, k); ok {
			return v, true
		}
	}
	return "", false
}

func optFirstObjBoolProp(vm *goja.Runtime, obj *goja.Object, m map[string]any, op string, keys ...string) (bool, bool) {
	for _, k := range keys {
		v, present := jsObjProp(obj, m, k)
		if !present || goja.IsUndefined(v) || goja.IsNull(v) {
			continue
		}
		b, ok := v.Export().(bool)
		if !ok {
			panic(vm.NewTypeError(op + ": " + k + " must be a boolean"))
		}
		return b, true
	}
	return false, false
}

func optJSStringListProp(vm *goja.Runtime, obj *goja.Object, m map[string]any, op, key string) ([]string, bool) {
	v, present := jsObjProp(obj, m, key)
	if !present || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, false
	}
	arr, ok := v.Export().([]any)
	if !ok {
		if strArr, okStr := v.Export().([]string); okStr {
			return strArr, true
		}
		panic(vm.NewTypeError(op + ": " + key + " must be an array of strings"))
	}
	out := make([]string, 0, len(arr))
	for _, el := range arr {
		s, okS := el.(string)
		if !okS || strings.TrimSpace(s) == "" {
			panic(vm.NewTypeError(op + ": " + key + " entries must be non-empty strings"))
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out, true
}

func optJSStringOrListProp(vm *goja.Runtime, obj *goja.Object, m map[string]any, op, key string) ([]string, bool) {
	v, present := jsObjProp(obj, m, key)
	if !present || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil, false
	}
	return parseJSStringOrArrayValue(vm, op, key, v), true
}

func parseJSStringOrArrayValue(vm *goja.Runtime, op, field string, v goja.Value) []string {
	if s, ok := v.Export().(string); ok {
		if strings.TrimSpace(s) == "" {
			panic(vm.NewTypeError(op + ": " + field + " must be a non-empty string"))
		}
		return []string{strings.TrimSpace(s)}
	}
	if strArr, ok := v.Export().([]string); ok {
		out := make([]string, 0, len(strArr))
		for _, s := range strArr {
			if strings.TrimSpace(s) == "" {
				panic(vm.NewTypeError(op + ": " + field + " entries must be non-empty strings"))
			}
			out = append(out, strings.TrimSpace(s))
		}
		return out
	}
	arr, ok := v.Export().([]any)
	if !ok {
		panic(vm.NewTypeError(op + ": " + field + " must be a string or array of strings"))
	}
	out := make([]string, 0, len(arr))
	for _, el := range arr {
		s, okS := el.(string)
		if !okS || strings.TrimSpace(s) == "" {
			panic(vm.NewTypeError(op + ": " + field + " entries must be non-empty strings"))
		}
		out = append(out, strings.TrimSpace(s))
	}
	return out
}

func parseJSQuestionOptions(vm *goja.Runtime, op string, v goja.Value) []question.Option {
	arr, ok := v.Export().([]any)
	if !ok {
		panic(vm.NewTypeError(op + ": options must be an array of strings or option objects"))
	}
	out := make([]question.Option, 0, len(arr))
	for i, raw := range arr {
		switch item := raw.(type) {
		case string:
			lbl := strings.TrimSpace(item)
			if lbl == "" {
				panic(vm.NewTypeError(op + fmt.Sprintf(": options[%d] must not be empty", i)))
			}
			out = append(out, question.Option{
				ID:    fmt.Sprintf("opt-%d", i+1),
				Label: lbl,
			})
		case map[string]any:
			lbl, _ := item["label"].(string)
			lbl = strings.TrimSpace(lbl)
			if lbl == "" {
				panic(vm.NewTypeError(op + fmt.Sprintf(": options[%d].label must be a non-empty string", i)))
			}
			idStr := ""
			if rawID, exists := item["id"]; exists && rawID != nil {
				s, okID := rawID.(string)
				if !okID {
					panic(vm.NewTypeError(op + fmt.Sprintf(": options[%d].id must be a string", i)))
				}
				idStr = strings.TrimSpace(s)
			}
			descStr := ""
			if rawDesc, exists := item["description"]; exists && rawDesc != nil {
				s, okDesc := rawDesc.(string)
				if !okDesc {
					panic(vm.NewTypeError(op + fmt.Sprintf(": options[%d].description must be a string", i)))
				}
				descStr = strings.TrimSpace(s)
			}
			rec := false
			if rawRec, exists := item["recommended"]; exists && rawRec != nil {
				b, okRec := rawRec.(bool)
				if !okRec {
					panic(vm.NewTypeError(op + fmt.Sprintf(": options[%d].recommended must be a boolean", i)))
				}
				rec = b
			}
			out = append(out, question.Option{
				ID:          idStr,
				Label:       lbl,
				Description: descStr,
				Recommended: rec,
			})
		default:
			panic(vm.NewTypeError(op + fmt.Sprintf(": options[%d] must be a string or plain object", i)))
		}
	}
	return out
}

func (s *scriptSession) resolveQuestion(ref string) (question.Question, error) {
	trimmed := strings.TrimSpace(ref)
	if id, err := uuid.Parse(trimmed); err == nil {
		return s.questionSvc.GetQuestion(s.ctx, s.wsID, id)
	}
	return s.questionSvc.GetQuestionByIdentifier(s.ctx, s.wsID, trimmed)
}

func (s *scriptSession) listAllQuestions(filter question.ListQuestionsFilter) ([]question.Question, error) {
	return s.listQuestionsWithLimit(filter, 0)
}

func (s *scriptSession) listQuestionsWithLimit(filter question.ListQuestionsFilter, maxItems int) ([]question.Question, error) {
	if s.questionSvc == nil {
		return nil, nil
	}
	const pageLimit int32 = 200
	var out []question.Question
	offset := filter.Offset
	for {
		batchLimit := pageLimit
		if maxItems > 0 {
			remaining := maxItems - len(out)
			if remaining <= 0 {
				break
			}
			if int32(remaining) < batchLimit {
				batchLimit = int32(remaining)
			}
		}
		pageFilter := filter
		pageFilter.Limit = batchLimit
		pageFilter.Offset = offset
		page, err := s.questionSvc.ListQuestions(s.ctx, pageFilter)
		if err != nil {
			return nil, err
		}
		out = append(out, page...)
		if len(page) < int(batchLimit) {
			break
		}
		if maxItems > 0 && len(out) >= maxItems {
			break
		}
		offset += int32(len(page))
	}
	return out, nil
}

func (s *scriptSession) searchProjectQuestions(projID uuid.UUID, q language.SearchQuery) ([]map[string]any, error) {
	if q.HasTaskOnlyStatus || len(q.Tags) > 0 || q.Blocked != nil || q.Claimed != nil || q.Parent != "" || q.ExternalID != "" || q.HasMarkdownDoc != nil || q.Actor != "" {
		return []map[string]any{}, nil
	}
	branchFilter, unbranchedOnly := s.effectiveQueryBranch(q)
	filter := question.ListQuestionsFilter{
		WorkspaceID:    s.wsID,
		ProjectID:      projID,
		SearchQuery:    strings.Join(q.Terms, " "),
		GitBranch:      branchFilter,
		UnbranchedOnly: unbranchedOnly,
	}
	if len(q.QuestionStatuses) == 1 {
		st := question.Status(q.QuestionStatuses[0])
		filter.Status = &st
	}
	if q.Objective != "" {
		o, err := s.resolveObjective(projID, q.Objective)
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				return []map[string]any{}, nil
			}
			return nil, err
		}
		filter.ObjectiveID = &o.ID
	}
	if q.Task != "" {
		t, err := s.resolveTaskQuietInProject(projID, q.Task)
		if err != nil {
			if errors.Is(err, errs.ErrNotFound) {
				return []map[string]any{}, nil
			}
			return nil, err
		}
		filter.TaskID = &t.ID
	}
	items, err := s.listAllQuestions(filter)
	if err != nil {
		return nil, err
	}
	var matched []question.Question
	for _, it := range items {
		if q.Priority != nil && it.PriorityRank != int32(*q.Priority) {
			continue
		}
		if len(q.QuestionStatuses) > 1 {
			okStatus := false
			for _, s := range q.QuestionStatuses {
				if strings.EqualFold(s, string(it.Status)) {
					okStatus = true
					break
				}
			}
			if !okStatus {
				continue
			}
		}
		matched = append(matched, it)
	}
	return s.buildQuestionMaps(matched, nil, nil, nil), nil
}

func (s *scriptSession) questionMap(q question.Question) map[string]any {
	return s.buildQuestionMaps([]question.Question{q}, nil, nil, nil)[0]
}

func (s *scriptSession) buildQuestionMaps(
	items []question.Question,
	projKeyCache map[uuid.UUID]string,
	objSlugCache map[uuid.UUID]string,
	taskKeyCache map[uuid.UUID]string,
) []map[string]any {
	if projKeyCache == nil {
		projKeyCache = make(map[uuid.UUID]string)
	}
	if objSlugCache == nil {
		objSlugCache = make(map[uuid.UUID]string)
	}
	if taskKeyCache == nil {
		taskKeyCache = make(map[uuid.UUID]string)
	}
	quietCtx := authctx.WithSuppressTaskSignal(s.ctx)
	out := make([]map[string]any, 0, len(items))
	for _, q := range items {
		projKey, hasProj := projKeyCache[q.ProjectID]
		if !hasProj && q.ProjectID != uuid.Nil {
			if p, err := s.projSvc.GetProject(s.ctx, s.wsID, q.ProjectID); err == nil {
				projKey = p.KeyPrefix
				projKeyCache[q.ProjectID] = projKey
			}
		}

		objSlug := ""
		var objID any
		if q.ObjectiveID != nil && *q.ObjectiveID != uuid.Nil {
			objID = q.ObjectiveID.String()
			if cached, ok := objSlugCache[*q.ObjectiveID]; ok {
				objSlug = cached
			} else if o, err := s.objSvc.GetObjective(s.ctx, s.wsID, *q.ObjectiveID); err == nil {
				objSlug = o.Slug
				objSlugCache[*q.ObjectiveID] = objSlug
			}
		}

		taskKeys := make([]string, 0, len(q.TaskIDs)+1)
		taskIDStrs := make([]string, 0, len(q.TaskIDs)+1)
		seenTasks := make(map[uuid.UUID]struct{}, len(q.TaskIDs)+1)
		addTaskRef := func(tid uuid.UUID) {
			if tid == uuid.Nil {
				return
			}
			if _, dup := seenTasks[tid]; dup {
				return
			}
			seenTasks[tid] = struct{}{}
			taskIDStrs = append(taskIDStrs, tid.String())
			if cached, ok := taskKeyCache[tid]; ok {
				taskKeys = append(taskKeys, cached)
			} else if t, err := s.taskSvc.GetTask(quietCtx, s.wsID, tid); err == nil {
				taskKeyCache[tid] = t.Key
				taskKeys = append(taskKeys, t.Key)
			} else {
				taskKeys = append(taskKeys, tid.String())
			}
		}
		for _, tid := range q.TaskIDs {
			addTaskRef(tid)
		}
		if len(taskIDStrs) == 0 && q.TaskID != nil {
			addTaskRef(*q.TaskID)
		}
		taskKey := ""
		var taskID any
		if len(taskIDStrs) > 0 {
			taskKey = taskKeys[0]
			taskID = taskIDStrs[0]
		}
		mode := q.AnswerMode
		if mode == "" {
			mode = question.AnswerModeText
		}
		optMaps := make([]map[string]any, 0, len(q.Options))
		for _, o := range q.Options {
			optMaps = append(optMaps, map[string]any{
				"id":          o.ID,
				"label":       o.Label,
				"description": o.Description,
				"recommended": o.Recommended,
			})
		}
		selIDs := append([]string{}, q.SelectedOptionIDs...)
		if selIDs == nil {
			selIDs = []string{}
		}
		allowCustom := q.AllowCustomAnswer
		if mode == question.AnswerModeText {
			allowCustom = true
		}

		var askedBy string
		if q.AskedByActorID != uuid.Nil {
			askedBy = q.AskedByActorID.String()
		}
		var submittedAt any
		if q.SubmittedAt != nil && !q.SubmittedAt.IsZero() {
			submittedAt = q.SubmittedAt.UTC().Format(time.RFC3339Nano)
		}
		var answeredBy any
		if q.AnsweredByActorID != nil && *q.AnsweredByActorID != uuid.Nil {
			answeredBy = q.AnsweredByActorID.String()
		}
		var answeredAt any
		if q.AnsweredAt != nil && !q.AnsweredAt.IsZero() {
			answeredAt = q.AnsweredAt.UTC().Format(time.RFC3339Nano)
		}
		var createdAt, updatedAt string
		if !q.CreatedAt.IsZero() {
			createdAt = q.CreatedAt.UTC().Format(time.RFC3339Nano)
		}
		if !q.UpdatedAt.IsZero() {
			updatedAt = q.UpdatedAt.UTC().Format(time.RFC3339Nano)
		}

		var extLastSynced any
		if q.ExternalLastSyncedAt != nil && !q.ExternalLastSyncedAt.IsZero() {
			extLastSynced = q.ExternalLastSyncedAt.UTC().Format(time.RFC3339)
		}
		extReplies := make([]map[string]any, 0, len(q.ExternalReplies))
		for _, r := range q.ExternalReplies {
			created := ""
			if !r.CreatedAt.IsZero() {
				created = r.CreatedAt.UTC().Format(time.RFC3339)
			}
			extReplies = append(extReplies, map[string]any{
				"id":         r.ID,
				"authorId":   r.AuthorID,
				"authorName": r.AuthorName,
				"body":       r.Body,
				"createdAt":  created,
				"isSelf":     r.IsSelf,
			})
		}
		out = append(out, map[string]any{
			"id":                   q.ID.String(),
			"key":                  q.Identifier,
			"identifier":           q.Identifier,
			"sequenceNumber":       q.SequenceNumber,
			"project":              projKey,
			"projectId":            q.ProjectID.String(),
			"objective":            objSlug,
			"objectiveId":          objID,
			"task":                 taskKey,
			"taskId":               taskID,
			"tasks":                taskKeys,
			"taskIds":              taskIDStrs,
			"title":                q.Title,
			"context":              q.Context,
			"status":               string(q.Status),
			"priority":             int(q.PriorityRank),
			"mode":                 string(mode),
			"options":              optMaps,
			"allowCustom":          allowCustom,
			"selectedOptionIds":    selIDs,
			"answer":               q.Answer,
			"submittedAt":          submittedAt,
			"submittedNote":        q.SubmittedNote,
			"externalProvider":     q.ExternalProvider,
			"externalTaskId":       q.ExternalTaskID,
			"externalCommentId":    q.ExternalCommentID,
			"externalCommentUrl":   q.ExternalCommentURL,
			"externalReplies":      extReplies,
			"externalLastSyncedAt": extLastSynced,
			"gitBranch":            q.GitBranch,
			"askedByActorId":       askedBy,
			"answeredByActorId":    answeredBy,
			"answeredAt":           answeredAt,
			"createdAt":            createdAt,
			"updatedAt":            updatedAt,
		})
	}
	return out
}

func (s *scriptSession) resolveAssigneeInput(raw string) *uuid.UUID {
	trimmed := strings.TrimPrefix(strings.TrimSpace(raw), "@")
	if trimmed == "" {
		return nil
	}
	if aid, err := uuid.Parse(trimmed); err == nil && aid != uuid.Nil {
		return &aid
	}
	if strings.EqualFold(trimmed, "me") || (s.ident.Handle != "" && strings.EqualFold(trimmed, s.ident.Handle)) {
		if s.ident.ActorID != uuid.Nil {
			idCopy := s.ident.ActorID
			return &idCopy
		}
	}
	return nil
}

func (s *scriptSession) syncTaskBlockers(taskID uuid.UUID, depRefs []string) error {
	wantSourceIDs := make([]uuid.UUID, 0, len(depRefs))
	wantSet := make(map[uuid.UUID]bool, len(depRefs))
	for _, depRef := range depRefs {
		up, err := s.resolveTaskQuiet(depRef)
		if err != nil {
			return err
		}
		if !wantSet[up.ID] {
			wantSet[up.ID] = true
			wantSourceIDs = append(wantSourceIDs, up.ID)
		}
	}
	rels, err := s.taskSvc.ListRelations(s.ctx, s.wsID, taskID)
	if err != nil {
		return err
	}
	existingSources := make(map[uuid.UUID]uuid.UUID)
	for _, r := range rels {
		if r.TargetTaskID == taskID && r.Type == task.RelationBlocks {
			existingSources[r.SourceTaskID] = r.ID
			if !wantSet[r.SourceTaskID] {
				if rmErr := s.taskSvc.RemoveRelation(s.ctx, s.wsID, r.ID); rmErr != nil {
					return rmErr
				}
			}
		}
	}
	for _, upID := range wantSourceIDs {
		if _, exists := existingSources[upID]; !exists {
			if _, addErr := s.taskSvc.AddRelation(s.ctx, task.AddRelationInput{
				WorkspaceID:  s.wsID,
				SourceTaskID: upID,
				TargetTaskID: taskID,
				Type:         task.RelationBlocks,
			}); addErr != nil {
				return addErr
			}
		}
	}
	return nil
}

func defaultNonArchivedStatuses() []task.Status {
	return []task.Status{
		task.StatusBacklog, task.StatusReady, task.StatusInProgress,
		task.StatusInReview, task.StatusBlocked, task.StatusDone, task.StatusCancelled,
	}
}

func (s *scriptSession) listAllProjectTasks(projID uuid.UUID) ([]task.CompactTaskSummary, error) {
	return s.listAllProjectTasksFiltered(projID, "", false)
}

func (s *scriptSession) listAllProjectTasksFiltered(projID uuid.UUID, gitBranch string, unbranchedOnly bool) ([]task.CompactTaskSummary, error) {
	return s.taskSvc.PollWorkQueue(s.ctx, task.AgentWorkQueueFilter{
		WorkspaceID:    s.wsID,
		ProjectID:      projID,
		GitBranch:      gitBranch,
		UnbranchedOnly: unbranchedOnly,
		Statuses:       defaultNonArchivedStatuses(),
		Limit:          1000,
	})
}

func (s *scriptSession) lookupFullTask(id uuid.UUID, prefetched map[uuid.UUID]task.Task) (task.Task, bool) {
	if prefetched != nil {
		if t, ok := prefetched[id]; ok {
			return t, true
		}
	}
	full, err := s.taskSvc.GetTask(authctx.WithSuppressTaskSignal(s.ctx), s.wsID, id)
	if err != nil {
		return task.Task{}, false
	}
	return full, true
}

func (s *scriptSession) matchesTaskActor(it task.CompactTaskSummary, actorQuery string, prefetched map[uuid.UUID]task.Task) bool {
	want := strings.TrimPrefix(strings.TrimSpace(actorQuery), "@")
	if want == "" {
		return true
	}
	if strings.EqualFold(it.HolderHandle, want) {
		return true
	}
	full, ok := s.lookupFullTask(it.ID, prefetched)
	if !ok {
		return false
	}
	if full.ActiveLease != nil {
		if strings.EqualFold(full.ActiveLease.HolderHandle, want) ||
			strings.EqualFold(full.ActiveLease.HolderActorID.String(), want) ||
			(strings.EqualFold(want, "me") && full.ActiveLease.HolderActorID == s.ident.ActorID) {
			return true
		}
	}
	if full.AssigneeActorID != nil && *full.AssigneeActorID != uuid.Nil {
		assigneeID := *full.AssigneeActorID
		if strings.EqualFold(assigneeID.String(), want) {
			return true
		}
		if (strings.EqualFold(want, "me") || (s.ident.Handle != "" && strings.EqualFold(s.ident.Handle, want))) && assigneeID == s.ident.ActorID {
			return true
		}
		if cms, cErr := s.taskSvc.ListComments(s.ctx, s.wsID, it.ID, 50); cErr == nil {
			for _, cm := range cms {
				if cm.AuthorActorID == assigneeID && strings.EqualFold(cm.AuthorHandle, want) {
					return true
				}
			}
		}
	}
	return false
}

func (s *scriptSession) searchProjectTasks(projID uuid.UUID, q language.SearchQuery) ([]map[string]any, error) {
	statuses := defaultNonArchivedStatuses()
	if len(q.Statuses) > 0 {
		statuses = append([]task.Status(nil), q.Statuses...)
	}
	branchFilter, unbranchedOnly := s.effectiveQueryBranch(q)
	filter := task.AgentWorkQueueFilter{
		WorkspaceID:    s.wsID,
		ProjectID:      projID,
		Statuses:       statuses,
		ExternalID:     q.ExternalID,
		GitBranch:      branchFilter,
		UnbranchedOnly: unbranchedOnly,
		Limit:          1000,
	}
	if len(q.Tags) > 0 {
		filter.RequiredTags = append([]string(nil), q.Tags...)
	}
	if q.Claimed != nil && !*q.Claimed {
		filter.OnlyUnclaimed = true
	}
	if q.Objective != "" {
		o, oErr := s.resolveObjective(projID, q.Objective)
		if oErr != nil {
			if errors.Is(oErr, errs.ErrNotFound) {
				return []map[string]any{}, nil
			}
			return nil, oErr
		}
		filter.ObjectiveID = &o.ID
	}

	all, err := s.taskSvc.PollWorkQueue(s.ctx, filter)
	if err != nil {
		return nil, err
	}

	var ftsRank map[uuid.UUID]int
	if len(all) > 0 && len(q.Terms) > 0 {
		if ftsSearcher, ok := s.taskRepo.(db.TaskFullTextSearcher); ok {
			ftsMatches, ftsErr := ftsSearcher.SearchTasksFullText(s.ctx, s.wsID, &projID, q.Terms, 1000)
			if ftsErr != nil {
				return nil, ftsErr
			}
			if len(ftsMatches) > 0 {
				ftsRank = make(map[uuid.UUID]int, len(ftsMatches))
				for idx, m := range ftsMatches {
					if _, exists := ftsRank[m.TaskID]; !exists {
						ftsRank[m.TaskID] = idx
					}
				}
			}
		}
	}

	var prefetched map[uuid.UUID]task.Task
	needTextFallback := len(q.Terms) > 0 && ftsRank == nil
	if len(all) > 1 && (q.Actor != "" || needTextFallback) && s.taskRepo != nil {
		if wsTasks, lErr := s.taskRepo.ListByWorkspace(s.ctx, s.wsID); lErr == nil {
			prefetched = make(map[uuid.UUID]task.Task, len(wsTasks))
			for _, wt := range wsTasks {
				prefetched[wt.ID] = wt
			}
		}
	}

	type rankedSummary struct {
		rank int
		row  map[string]any
	}
	ranked := make([]rankedSummary, 0, len(all))
	for _, it := range all {
		if len(q.Statuses) > 0 && !slices.Contains(q.Statuses, it.Status) {
			continue
		}
		if q.Priority != nil && it.Priority != *q.Priority {
			continue
		}
		if q.Parent != "" && !strings.EqualFold(it.ParentKey, q.Parent) {
			continue
		}
		if q.ExternalID != "" && it.ExternalID != q.ExternalID {
			continue
		}
		if q.Actor != "" && !s.matchesTaskActor(it, q.Actor, prefetched) {
			continue
		}
		isBlocked := it.UnresolvedBlockerCount > 0 || it.Status == task.StatusBlocked
		if q.Blocked != nil && isBlocked != *q.Blocked {
			continue
		}
		isClaimed := strings.TrimSpace(it.HolderHandle) != ""
		if q.Claimed != nil && isClaimed != *q.Claimed {
			continue
		}
		if q.HasMarkdownDoc != nil && it.HasMarkdownDoc != *q.HasMarkdownDoc {
			continue
		}
		if len(q.Tags) > 0 {
			okTags := true
			for _, want := range q.Tags {
				found := false
				for _, got := range it.Tags {
					if strings.EqualFold(got, want) {
						found = true
						break
					}
				}
				if !found {
					okTags = false
					break
				}
			}
			if !okTags {
				continue
			}
		}
		rank := 0
		if len(q.Terms) > 0 {
			if ftsRank != nil {
				r, matched := ftsRank[it.ID]
				if !matched {
					continue
				}
				rank = r
			} else {
				full, hasFull := s.lookupFullTask(it.ID, prefetched)
				var commentText string
				if cms, cErr := s.taskSvc.ListComments(s.ctx, s.wsID, it.ID, 20); cErr == nil {
					var cb strings.Builder
					for _, cm := range cms {
						cb.WriteString(cm.Body)
						cb.WriteByte('\n')
					}
					commentText = cb.String()
				}
				if hasFull {
					if !q.MatchesText(it.Key, it.ExternalID, it.Title, full.Description, strings.Join(full.AcceptanceCriteriaCopy(), " "), strings.Join(it.Tags, " "), commentText) {
						continue
					}
				} else if !q.MatchesText(it.Key, it.ExternalID, it.Title, strings.Join(it.Tags, " ")) {
					continue
				}
			}
		}
		ranked = append(ranked, rankedSummary{rank: rank, row: summaryMap(it)})
	}
	if ftsRank != nil && len(ranked) > 1 {
		slices.SortStableFunc(ranked, func(a, b rankedSummary) int {
			return cmp.Compare(a.rank, b.rank)
		})
	}
	out := make([]map[string]any, len(ranked))
	for i, r := range ranked {
		out[i] = r.row
	}
	return out, nil
}

func (s *scriptSession) fullTaskMap(t task.Task) map[string]any {
	objKey := ""
	if t.ObjectiveID != nil {
		if o, err := s.objSvc.GetObjective(s.ctx, s.wsID, *t.ObjectiveID); err == nil {
			objKey = o.Slug
		}
	}
	parentKey := ""
	if t.ParentTaskID != nil {
		if pt, err := s.taskSvc.GetTask(authctx.WithSuppressTaskSignal(s.ctx), s.wsID, *t.ParentTaskID); err == nil {
			parentKey = pt.Key
		}
	}
	holder := ""
	if t.ActiveLease != nil {
		holder = firstNonEmpty(t.ActiveLease.HolderHandle, t.ActiveLease.HolderActorID.String())
	}
	assignee := ""
	if t.AssigneeActorID != nil && *t.AssigneeActorID != uuid.Nil {
		assignee = t.AssigneeActorID.String()
	}
	tags := t.TagsCopy()
	if tags == nil {
		tags = []string{}
	}
	acc := t.AcceptanceCriteriaCopy()
	if acc == nil {
		acc = []string{}
	}
	var lastSignalAt any
	if t.LastSignalAt != nil && !t.LastSignalAt.IsZero() {
		lastSignalAt = t.LastSignalAt.UTC().Format(time.RFC3339Nano)
	}
	markdown := ""
	if t.HasMarkdownDoc {
		if md, hasDoc, mdErr := s.taskSvc.GetTaskMarkdown(s.ctx, s.wsID, t.ID); mdErr == nil && hasDoc {
			markdown = md
		}
	}
	questionMaps := []map[string]any{}
	if s.questionSvc != nil {
		if linked, qErr := s.listAllQuestions(question.ListQuestionsFilter{
			WorkspaceID: s.wsID,
			ProjectID:   t.ProjectID,
			TaskID:      &t.ID,
		}); qErr == nil && len(linked) > 0 {
			active := make([]question.Question, 0, len(linked))
			for _, q := range linked {
				if q.Status == question.StatusDismissed {
					continue
				}
				active = append(active, q)
			}
			if len(active) > 0 {
				questionMaps = s.buildQuestionMaps(active, nil, nil, map[uuid.UUID]string{t.ID: t.Key})
			}
		}
	}
	return map[string]any{
		"id":                      t.ID.String(),
		"key":                     t.Key,
		"kind":                    string(t.Kind),
		"externalId":              t.ExternalID,
		"externalProvider":        t.ExternalProvider,
		"externalUrl":             t.ExternalURL,
		"externalStatus":          t.ExternalStatus,
		"externalUpdatedAt":       formatNullableTimeRFC3339(t.ExternalUpdatedAt),
		"lastSyncedAt":            formatNullableTimeRFC3339(t.LastSyncedAt),
		"externalUpstreamDrifted": t.ExternalUpstreamDrifted,
		"gitBranch":               t.GitBranch,
		"title":                   t.Title,
		"description":             t.Description,
		"markdown":                markdown,
		"status":                  string(t.Status),
		"state":                   string(t.Status),
		"priority":                int(t.Priority),
		"tags":                    tags,
		"objective":               objKey,
		"parent":                  parentKey,
		"assignee":                assignee,
		"holder":                  holder,
		"blocked":                 t.UnresolvedBlockerCount > 0 || t.Status == task.StatusBlocked,
		"hasMarkdownDoc":          t.HasMarkdownDoc,
		"lastSignalAt":            lastSignalAt,
		"acceptance":              acc,
		"questions":               questionMaps,
	}
}

func projectMap(p project.Project) map[string]any {
	return map[string]any{
		"id":             p.ID.String(),
		"slug":           p.Slug,
		"key":            p.KeyPrefix,
		"name":           p.Name,
		"description":    p.Description,
		"status":         string(p.Status),
		"hasMarkdownDoc": p.HasMarkdownDoc,
	}
}

func objectiveMap(o objective.Objective, tasks []task.CompactTaskSummary) map[string]any {
	total, done, blocked := 0, 0, 0
	for _, t := range tasks {
		if strings.EqualFold(t.ObjectiveSlug, o.Slug) {
			total++
			if t.Status == task.StatusDone {
				done++
			}
			if t.UnresolvedBlockerCount > 0 || t.Status == task.StatusBlocked {
				blocked++
			}
		}
	}
	kind := string(o.Kind)
	if kind == "" {
		kind = string(objective.KindGoal)
	}
	criteria := o.SuccessCriteriaCopy()
	if criteria == nil {
		criteria = []string{}
	}
	var targetDate any
	if o.TargetDate != nil && !o.TargetDate.IsZero() {
		targetDate = o.TargetDate.UTC().Format("2006-01-02")
	}
	return map[string]any{
		"id":              o.ID.String(),
		"key":             o.Slug,
		"slug":            o.Slug,
		"kind":            kind,
		"title":           o.Title,
		"summary":         o.Summary,
		"status":          string(o.Status),
		"priority":        int(o.PriorityRank),
		"gitBranch":       o.GitBranch,
		"targetDate":      targetDate,
		"successCriteria": criteria,
		"totalTasks":      total,
		"completedTasks":  done,
		"blockedTasks":    blocked,
	}
}

func summaryMap(s task.CompactTaskSummary) map[string]any {
	tags := make([]string, len(s.Tags))
	copy(tags, s.Tags)
	var lastSignalAt any
	if s.LastSignalAt != nil && !s.LastSignalAt.IsZero() {
		lastSignalAt = s.LastSignalAt.UTC().Format(time.RFC3339Nano)
	}
	return map[string]any{
		"id":                      s.ID.String(),
		"key":                     s.Key,
		"kind":                    string(s.Kind),
		"externalId":              s.ExternalID,
		"externalProvider":        s.ExternalProvider,
		"externalUrl":             s.ExternalURL,
		"externalStatus":          s.ExternalStatus,
		"externalUpdatedAt":       formatNullableTimeRFC3339(s.ExternalUpdatedAt),
		"lastSyncedAt":            formatNullableTimeRFC3339(s.LastSyncedAt),
		"externalUpstreamDrifted": s.ExternalUpstreamDrifted,
		"gitBranch":               s.GitBranch,
		"title":                   s.Title,
		"status":                  string(s.Status),
		"state":                   string(s.Status),
		"priority":                int(s.Priority),
		"objective":               s.ObjectiveSlug,
		"parent":                  s.ParentKey,
		"holder":                  s.HolderHandle,
		"tags":                    tags,
		"blocked":                 s.UnresolvedBlockerCount > 0 || s.Status == task.StatusBlocked,
		"hasMarkdownDoc":          s.HasMarkdownDoc,
		"lastSignalAt":            lastSignalAt,
	}
}

func (s *scriptSession) effectiveReadBranch(explicitBranch string, allBranches bool) (branch string, unbranchedOnly bool) {
	if allBranches {
		return "", false
	}
	trimmed := strings.TrimSpace(explicitBranch)
	if trimmed != "" {
		switch strings.ToLower(trimmed) {
		case "all", "*":
			return "", false
		case "none", "unassigned", "empty", "unbranched":
			return "", true
		default:
			return gitref.EffectiveFilter(trimmed), false
		}
	}
	return s.defaultBranch, false
}

func (s *scriptSession) effectiveQueryBranch(q language.SearchQuery) (branch string, unbranchedOnly bool) {
	if q.UnbranchedOnly {
		return "", true
	}
	return s.effectiveReadBranch(q.Branch, q.AllBranches)
}

func applyBranchOptionsToQuery(vm *goja.Runtime, obj *goja.Object, m map[string]any, op string, q *language.SearchQuery) {
	if rawBranch, hasBranch := optFirstObjStringProp(vm, obj, m, op, "branch", "gitBranch"); hasBranch {
		trimmed := strings.TrimSpace(rawBranch)
		switch strings.ToLower(trimmed) {
		case "":
			// Empty string leaves query default branch scoping untouched.
		case "all", "*":
			q.AllBranches = true
			q.Branch = ""
			q.UnbranchedOnly = false
		case "none", "unassigned", "empty", "unbranched":
			q.UnbranchedOnly = true
			q.Branch = ""
			q.AllBranches = false
		default:
			q.Branch = trimmed
			q.AllBranches = false
			q.UnbranchedOnly = false
		}
	}
	if all, hasAll := optFirstObjBoolProp(vm, obj, m, op, "allBranches"); hasAll && all {
		q.AllBranches = true
		q.Branch = ""
		q.UnbranchedOnly = false
	}
}

func optWriteBranchProp(vm *goja.Runtime, obj *goja.Object, m map[string]any, op string) (value string, present bool) {
	for _, key := range []string{"branch", "gitBranch"} {
		v, ok := jsObjProp(obj, m, key)
		if !ok {
			continue
		}
		if goja.IsNull(v) {
			return "", true
		}
		s, isStr := v.Export().(string)
		if !isStr {
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string or null", op, key)))
		}
		return strings.TrimSpace(s), true
	}
	return "", false
}

func mapToSearchQuery(vm *goja.Runtime, obj *goja.Object, m map[string]any, op string) language.SearchQuery {
	q := language.ParseSearchQuery(strField(m, "q", "query"))
	if stRaw := strField(m, "state", "status"); stRaw != "" {
		for _, part := range strings.Split(stRaw, ",") {
			if st, ok := language.NormalizeStatusToken(part); ok && !slices.Contains(q.Statuses, st) {
				q.Statuses = append(q.Statuses, st)
			}
		}
	}
	if tag := strField(m, "tag", "label"); tag != "" {
		q.Tags = append(q.Tags, strings.ToLower(tag))
	}
	if tags, hasTags := optStrSliceField(m, "tags", "labels"); hasTags {
		for _, t := range tags {
			q.Tags = append(q.Tags, strings.ToLower(t))
		}
	}
	if obj := strField(m, "objective", "goal"); obj != "" {
		q.Objective = obj
	}
	if par := strField(m, "parent"); par != "" {
		q.Parent = par
	}
	if ext := strField(m, "externalId", "external_id", "ext"); ext != "" {
		q.ExternalID = ext
	}
	if act := strField(m, "actor", "assignee", "holder"); act != "" {
		q.Actor = strings.TrimPrefix(act, "@")
	}
	if b, ok := m["blocked"].(bool); ok {
		q.Blocked = &b
	}
	if c, ok := m["claimed"].(bool); ok {
		q.Claimed = &c
	}
	if md, ok := m["hasMarkdownDoc"].(bool); ok {
		q.HasMarkdownDoc = &md
	}
	applyBranchOptionsToQuery(vm, obj, m, op, &q)
	return q
}

func exportJSValue(v goja.Value) any {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	return v.Export()
}

func formatExecutionSummary(val any, console []string, mutations int, dryRun bool) string {
	var lines []string
	mode := "commit"
	if dryRun {
		mode = "dry_run"
	}
	lines = append(lines, fmt.Sprintf("codemode(%s) mutations=%d", mode, mutations))
	for _, c := range console {
		lines = append(lines, "log: "+c)
	}
	if val != nil {
		b, err := json.Marshal(val)
		if err == nil {
			lines = append(lines, "result: "+string(b))
		}
	}
	return strings.Join(lines, "\n")
}

func optArgString(call goja.FunctionCall, idx int) string {
	if idx >= len(call.Arguments) || goja.IsUndefined(call.Arguments[idx]) || goja.IsNull(call.Arguments[idx]) {
		return ""
	}
	return strings.TrimSpace(call.Arguments[idx].String())
}

func rawMapString(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if raw, ok := m[k]; ok && raw != nil {
			if s, okS := raw.(string); okS {
				return s
			}
		}
	}
	return ""
}

func hasRawMapString(m map[string]any, keys ...string) (string, bool) {
	for _, k := range keys {
		if raw, ok := m[k]; ok {
			if raw == nil {
				return "", true
			}
			if s, okS := raw.(string); okS {
				return s, true
			}
		}
	}
	return "", false
}

func parseJSObjectiveKind(raw string) objective.Kind {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "milestone":
		return objective.KindMilestone
	case "cycle", "sprint":
		return objective.KindCycle
	default:
		return objective.KindGoal
	}
}

func parseJSObjectiveStatus(raw string, fallback objective.Status) objective.Status {
	switch strings.ToLower(strings.ReplaceAll(strings.TrimSpace(raw), "-", "_")) {
	case "draft", "planned":
		return objective.StatusDraft
	case "active", "in_progress":
		return objective.StatusActive
	case "at_risk", "risk":
		return objective.StatusAtRisk
	case "achieved", "done", "completed":
		return objective.StatusAchieved
	case "dropped", "cancelled", "canceled":
		return objective.StatusDropped
	default:
		return fallback
	}
}

func argMap(vm *goja.Runtime, call goja.FunctionCall, idx int) map[string]any {
	if idx >= len(call.Arguments) || goja.IsUndefined(call.Arguments[idx]) || goja.IsNull(call.Arguments[idx]) {
		panic(vm.NewTypeError("expected options object argument"))
	}
	m, ok := call.Arguments[idx].Export().(map[string]any)
	if !ok {
		panic(vm.NewTypeError("expected plain object argument"))
	}
	return m
}

func strField(m map[string]any, keys ...string) string {
	for _, k := range keys {
		if raw, ok := m[k]; ok && raw != nil {
			if s, okS := raw.(string); okS && strings.TrimSpace(s) != "" {
				return strings.TrimSpace(s)
			}
		}
	}
	return ""
}

func intField(m map[string]any, keys ...string) int {
	for _, k := range keys {
		if raw, ok := m[k]; ok && raw != nil {
			switch n := raw.(type) {
			case int64:
				return int(n)
			case int:
				return n
			case float64:
				return int(n)
			}
		}
	}
	return 0
}

func strSliceField(m map[string]any, keys ...string) []string {
	vals, _ := optStrSliceField(m, keys...)
	return vals
}

func optStrSliceField(m map[string]any, keys ...string) ([]string, bool) {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		if raw == nil {
			return []string{}, true
		}
		return valueToStringSlice(raw), true
	}
	return nil, false
}

func valueToStringSlice(raw any) []string {
	switch v := raw.(type) {
	case string:
		if strings.TrimSpace(v) != "" {
			return []string{strings.TrimSpace(v)}
		}
		return []string{}
	case []string:
		out := make([]string, 0, len(v))
		for _, el := range v {
			if s := strings.TrimSpace(el); s != "" {
				out = append(out, s)
			}
		}
		return out
	case []any:
		out := make([]string, 0, len(v))
		for _, el := range v {
			if el == nil {
				continue
			}
			if s := strings.TrimSpace(fmt.Sprint(el)); s != "" {
				out = append(out, s)
			}
		}
		return out
	default:
		return []string{}
	}
}

func parseJSTaskKind(raw string) (task.Kind, bool) {
	k := task.Kind(strings.ToLower(strings.TrimSpace(raw)))
	switch k {
	case task.KindEpic, task.KindFeature, task.KindBug, task.KindChore, task.KindResearch:
		return k, true
	default:
		return "", false
	}
}

func parseOptionalTargetDate(op string, m map[string]any, keys ...string) (*time.Time, bool, error) {
	for _, k := range keys {
		raw, ok := m[k]
		if !ok {
			continue
		}
		if raw == nil {
			zero := time.Time{}
			return &zero, true, nil
		}
		switch v := raw.(type) {
		case time.Time:
			utc := v.UTC()
			return &utc, true, nil
		case string:
			trimmed := strings.TrimSpace(v)
			if trimmed == "" {
				zero := time.Time{}
				return &zero, true, nil
			}
			if parsed, err := time.Parse("2006-01-02", trimmed); err == nil {
				utc := parsed.UTC()
				return &utc, true, nil
			}
			if parsed, err := time.Parse(time.RFC3339Nano, trimmed); err == nil {
				utc := parsed.UTC()
				return &utc, true, nil
			}
			return nil, true, errs.Validation(op, fmt.Sprintf("invalid targetDate %q: expected YYYY-MM-DD or RFC3339 timestamp", trimmed), errs.FieldViolation{
				Field:       "targetDate",
				Description: "must be a valid YYYY-MM-DD date or RFC3339 timestamp",
			})
		default:
			return nil, true, errs.Validation(op, "invalid targetDate type: expected string or null", errs.FieldViolation{
				Field:       "targetDate",
				Description: "must be a YYYY-MM-DD or RFC3339 string, or null/empty to clear",
			})
		}
	}
	return nil, false, nil
}

func deriveProjectKeyPrefix(raw string) string {
	cleaned := nonUpperAlnum.ReplaceAllString(strings.ToUpper(strings.TrimSpace(raw)), "")
	if cleaned != "" && cleaned[0] >= '0' && cleaned[0] <= '9' {
		cleaned = "P" + cleaned
	}
	if len(cleaned) < 2 {
		return "PRJ"
	}
	if len(cleaned) > 10 {
		cleaned = cleaned[:10]
	}
	return cleaned
}

func parseJSTaskPriority(raw any) task.Priority {
	switch v := raw.(type) {
	case string:
		if p, ok := language.NormalizePriorityToken(v); ok {
			return p
		}
	case int64:
		if v >= 0 && v <= 4 {
			return task.Priority(v)
		}
	case float64:
		if v >= 0 && v <= 4 {
			return task.Priority(int32(v))
		}
	}
	return task.PriorityMedium
}

func parseJSPriorityRank(raw any) int32 {
	switch v := raw.(type) {
	case string:
		if p, ok := language.NormalizePriorityToken(v); ok {
			return int32(p)
		}
	case int64:
		if v >= 0 && v <= 4 {
			return int32(v)
		}
	case float64:
		if v >= 0 && v <= 4 {
			return int32(v)
		}
	}
	return int32(task.PriorityHigh)
}

func slugify(raw string) string {
	s := strings.ToLower(strings.TrimSpace(raw))
	s = slugNonAlnum.ReplaceAllString(s, "-")
	s = strings.Trim(s, "-")
	if len(s) < 2 {
		return "item-" + uuid.NewString()[:8]
	}
	if len(s) > 60 {
		s = strings.Trim(s[:60], "-")
	}
	return s
}

func requireJSStringArg(vm *goja.Runtime, call goja.FunctionCall, idx int, fnName, paramName string) string {
	if idx < 0 || idx >= len(call.Arguments) || goja.IsUndefined(call.Arguments[idx]) || goja.IsNull(call.Arguments[idx]) {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string", fnName, paramName)))
	}
	s, ok := call.Arguments[idx].Export().(string)
	if !ok {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string", fnName, paramName)))
	}
	return s
}

func requireNonEmptyStringArg(vm *goja.Runtime, call goja.FunctionCall, idx int, fnName, paramName string) string {
	s := strings.TrimSpace(requireJSStringArg(vm, call, idx, fnName, paramName))
	if s == "" {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must not be empty", fnName, paramName)))
	}
	return s
}

func optStrictStringArg(vm *goja.Runtime, call goja.FunctionCall, idx int, fnName, paramName string) string {
	if idx < 0 || idx >= len(call.Arguments) || goja.IsUndefined(call.Arguments[idx]) || goja.IsNull(call.Arguments[idx]) {
		return ""
	}
	s, ok := call.Arguments[idx].Export().(string)
	if !ok {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string", fnName, paramName)))
	}
	return strings.TrimSpace(s)
}

func argPlainObject(vm *goja.Runtime, call goja.FunctionCall, idx int, fnName string) (*goja.Object, map[string]any) {
	if idx < 0 || idx >= len(call.Arguments) || goja.IsUndefined(call.Arguments[idx]) || goja.IsNull(call.Arguments[idx]) {
		panic(vm.NewTypeError(fnName + ": expected options object argument"))
	}
	m, ok := call.Arguments[idx].Export().(map[string]any)
	if !ok {
		panic(vm.NewTypeError(fnName + ": expected plain object argument"))
	}
	return call.Arguments[idx].ToObject(vm), m
}

func jsObjProp(obj *goja.Object, own map[string]any, key string) (goja.Value, bool) {
	if obj == nil || own == nil {
		return nil, false
	}
	if _, exists := own[key]; !exists {
		return nil, false
	}
	v := obj.Get(key)
	if v == nil || goja.IsUndefined(v) {
		return nil, false
	}
	return v, true
}

func optObjStringProp(vm *goja.Runtime, obj *goja.Object, own map[string]any, fnName, key string) (string, bool) {
	v, present := jsObjProp(obj, own, key)
	if !present || goja.IsNull(v) {
		return "", false
	}
	s, ok := v.Export().(string)
	if !ok {
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a string", fnName, key)))
	}
	return s, true
}

func optObjIntProp(vm *goja.Runtime, obj *goja.Object, own map[string]any, fnName, key string) (int, bool) {
	v, present := jsObjProp(obj, own, key)
	if !present || goja.IsNull(v) {
		return 0, false
	}
	return parseNonNegativeJSIntValue(vm, v.Export(), fnName, key), true
}

func parseNonNegativeJSIntValue(vm *goja.Runtime, raw any, fnName, key string) int {
	switch n := raw.(type) {
	case int64:
		if n < 0 {
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a non-negative integer", fnName, key)))
		}
		return int(n)
	case int:
		if n < 0 {
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a non-negative integer", fnName, key)))
		}
		return n
	case float64:
		if math.IsNaN(n) || math.IsInf(n, 0) || math.Trunc(n) != n || n < 0 {
			panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a non-negative integer", fnName, key)))
		}
		return int(n)
	default:
		panic(vm.NewTypeError(fmt.Sprintf("%s: %s must be a non-negative integer", fnName, key)))
	}
}

func parseJSQuestionPriority(vm *goja.Runtime, fnName string, raw any) int32 {
	switch v := raw.(type) {
	case string:
		if p, ok := language.NormalizePriorityToken(v); ok {
			return int32(p)
		}
	case int64:
		if v >= 0 && v <= 4 {
			return int32(v)
		}
	case int:
		if v >= 0 && v <= 4 {
			return int32(v)
		}
	case float64:
		if !math.IsNaN(v) && !math.IsInf(v, 0) && math.Trunc(v) == v && v >= 0 && v <= 4 {
			return int32(v)
		}
	}
	panic(vm.NewTypeError(fmt.Sprintf("%s: priority must be 0..4 or one of none, urgent, high, medium, low", fnName)))
}

func applyJSExternalPatchFields(upd *task.UpdateTaskInput, m map[string]any) {
	if upd == nil || m == nil {
		return
	}
	if v, ok := hasRawMapString(m, "externalProvider", "external_provider"); ok {
		trimmed := strings.TrimSpace(v)
		upd.ExternalProvider = &trimmed
	}
	if v, ok := hasRawMapString(m, "externalUrl", "external_url"); ok {
		trimmed := strings.TrimSpace(v)
		upd.ExternalURL = &trimmed
	}
	if v, ok := hasRawMapString(m, "externalStatus", "external_status"); ok {
		trimmed := strings.TrimSpace(v)
		upd.ExternalStatus = &trimmed
	}
	if boolField(m, "acknowledgeExternalDrift", "acknowledge_external_drift") {
		upd.AcknowledgeExternalDrift = true
	}
}

func formatNullableTimeRFC3339(t *time.Time) any {
	if t == nil || t.IsZero() {
		return nil
	}
	return t.UTC().Format(time.RFC3339Nano)
}

func trackerConnectionSummaryMap(c tracker.ConnectionSummary) map[string]any {
	return map[string]any{
		"id":                  c.ID.String(),
		"workspaceId":         c.WorkspaceID.String(),
		"provider":            string(c.Provider),
		"displayName":         c.DisplayName,
		"hasApiToken":         c.HasAPIToken,
		"apiTokenHint":        c.APITokenHint,
		"apiBaseUrl":          c.APIBaseURL,
		"defaultTeamId":       c.DefaultTeamID,
		"defaultTeamName":     c.DefaultTeamName,
		"enabled":             c.Enabled,
		"pollIntervalSeconds": c.PollIntervalSeconds,
		"lastTestedAt":        formatNullableTimeRFC3339(c.LastTestedAt),
		"lastError":           c.LastError,
		"createdAt":           c.CreatedAt.UTC().Format(time.RFC3339Nano),
		"updatedAt":           c.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func webhookMap(w webhook.Webhook) map[string]any {
	entry := map[string]any{
		"id":                 w.ID.String(),
		"projectId":          w.ProjectID.String(),
		"name":               w.Name,
		"targetUrl":          w.TargetURL,
		"events":             append([]string(nil), w.Events...),
		"enabled":            w.Enabled,
		"lastDeliveryStatus": w.LastDeliveryStatus,
		"lastHttpStatus":     w.LastHTTPStatus,
		"lastError":          w.LastError,
		"createdAt":          w.CreatedAt.UTC().Format(time.RFC3339Nano),
		"updatedAt":          w.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
	if w.LastDeliveredAt != nil {
		entry["lastDeliveredAt"] = w.LastDeliveredAt.UTC().Format(time.RFC3339Nano)
	}
	return entry
}

func webhookConfigMap(c webhook.ProjectConfig) map[string]any {
	return map[string]any{
		"projectId":    c.ProjectID.String(),
		"workspaceId":  c.WorkspaceID.String(),
		"signingToken": c.SigningToken,
		"createdAt":    c.CreatedAt.UTC().Format(time.RFC3339Nano),
		"updatedAt":    c.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func trackerBindingMap(b tracker.ProjectBinding) map[string]any {
	var lastSummary any
	if b.LastSyncSummary != nil {
		lastSummary = syncRunSummaryMap(*b.LastSyncSummary)
	}
	scope := b.ScopeKind
	if !scope.IsValid() {
		scope = tracker.BindingScopeList
	}
	return map[string]any{
		"id":                  b.ID.String(),
		"workspaceId":         b.WorkspaceID.String(),
		"projectId":           b.ProjectID.String(),
		"connectionId":        b.ConnectionID.String(),
		"provider":            string(b.Provider),
		"scopeKind":           string(scope),
		"externalTeamId":      b.ExternalTeamID,
		"externalSpaceId":     b.ExternalSpaceID,
		"externalSpaceName":   b.ExternalSpaceName,
		"externalFolderId":    b.ExternalFolderID,
		"externalFolderName":  b.ExternalFolderName,
		"externalListId":      b.ExternalListID,
		"externalListName":    b.ExternalListName,
		"syncDirection":       string(b.SyncDirection),
		"onlyAssignedToMe":    b.OnlyAssignedToMe,
		"includeClosed":       b.IncludeClosed,
		"autoArchiveUpstream": b.AutoArchiveUpstream,
		"statusMapping": map[string]any{
			"pullMap": b.StatusMapping.Clone().PullMap,
			"pushMap": b.StatusMapping.Clone().PushMap,
		},
		"lastCursorMs":    b.LastCursorMS,
		"lastSyncedAt":    formatNullableTimeRFC3339(b.LastSyncedAt),
		"lastSyncStatus":  string(b.LastSyncStatus),
		"lastSyncSummary": lastSummary,
		"lastSyncError":   b.LastSyncError,
		"enabled":         b.Enabled,
		"createdAt":       b.CreatedAt.UTC().Format(time.RFC3339Nano),
		"updatedAt":       b.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
}

func syncRunSummaryMap(s tracker.SyncRunSummary) map[string]any {
	items := make([]map[string]any, 0, len(s.Items))
	for _, it := range s.Items {
		items = append(items, map[string]any{
			"taskKey":     it.TaskKey,
			"externalId":  it.ExternalID,
			"externalUrl": it.ExternalURL,
			"title":       it.Title,
			"action":      it.Action,
			"reason":      it.Reason,
		})
	}
	return map[string]any{
		"bindingId":   uuidToOptionalString(s.BindingID),
		"projectId":   uuidToOptionalString(s.ProjectID),
		"provider":    string(s.Provider),
		"dryRun":      s.DryRun,
		"fetched":     s.Fetched,
		"created":     s.Created,
		"updated":     s.Updated,
		"pushed":      s.Pushed,
		"drifted":     s.Drifted,
		"skipped":               s.Skipped,
		"errors":                s.Errors,
		"questionRepliesSynced": s.QuestionRepliesSynced,
		"archived":              s.Archived,
		"startedAt":             s.StartedAt.UTC().Format(time.RFC3339Nano),
		"completedAt": s.CompletedAt.UTC().Format(time.RFC3339Nano),
		"items":       items,
	}
}

func uuidToOptionalString(id uuid.UUID) string {
	if id == uuid.Nil {
		return ""
	}
	return id.String()
}

func boolField(m map[string]any, keys ...string) bool {
	for _, k := range keys {
		if raw, ok := m[k]; ok && raw != nil {
			if b, okB := raw.(bool); okB {
				return b
			}
		}
	}
	return false
}

func firstNonEmpty(vals ...string) string {
	for _, v := range vals {
		if t := strings.TrimSpace(v); t != "" {
			return t
		}
	}
	return ""
}
