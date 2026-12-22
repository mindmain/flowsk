// File service.go implements the pure domain external tracker service, including
// connection/binding lifecycle management, single-flight binding locks, and bidirectional
// ClickUp synchronization with hash drift detection.

package tracker

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

const (
	// cursorOverlapSkewMS subtracts 5 seconds from last_cursor_ms during incremental polling
	// so sub-second timestamp rounding upstream never skips boundary edits (deduplicated via external_id).
	cursorOverlapSkewMS int64 = 5000

	// maxImportedTitleRunes caps imported external task titles to Flowsk's 300-rune limit.
	maxImportedTitleRunes = 300

	// maxImportedDescRunes caps imported external descriptions to Flowsk's 32000-rune limit.
	maxImportedDescRunes = 32000

	// maxSummaryItems bounds persisted per-item outcomes stored inside last_sync_summary_json.
	maxSummaryItems = 100
)

// UpsertConnectionInput carries parameters to create or update a workspace external tracker connection.
// An empty APIToken preserves any previously persisted token unless ClearAPIToken is true.
type UpsertConnectionInput struct {
	// WorkspaceID is the mandatory tenant boundary.
	WorkspaceID uuid.UUID
	// ConnectionID optionally targets a specific existing connection UUID to update.
	ConnectionID *uuid.UUID
	// CreateNew forces creating a new connection even when another connection exists for Provider.
	CreateNew bool
	// Provider identifies the external tracker backend (for example, ProviderClickUp).
	Provider ProviderKind
	// DisplayName optionally names the connection in Settings.
	DisplayName string
	// APIToken supplies a write-only Personal API Token (empty retains existing token unless ClearAPIToken is true).
	APIToken string
	// ClearAPIToken removes any persisted token when true.
	ClearAPIToken bool
	// APIBaseURL optionally overrides the default provider API endpoint URL (validated http/https).
	APIBaseURL string
	// DefaultTeamID caches the default upstream team/workspace identifier.
	DefaultTeamID string
	// DefaultTeamName caches the display name of DefaultTeamID.
	DefaultTeamName string
	// Enabled toggles active syncing and polling for this connection.
	Enabled bool
	// PollIntervalSeconds configures background polling interval (0 disables; non-zero must be >= 60).
	PollIntervalSeconds int32
}

// TestConnectionInput configures verification against upstream using stored or ad-hoc candidate credentials.
type TestConnectionInput struct {
	// WorkspaceID is the mandatory tenant boundary.
	WorkspaceID uuid.UUID
	// ConnectionID optionally selects a specific saved connection UUID to verify.
	ConnectionID *uuid.UUID
	// Provider identifies the external tracker backend to verify.
	Provider ProviderKind
	// APIToken optionally supplies an unsaved Personal API Token candidate to test before saving.
	APIToken string
	// APIBaseURL optionally overrides the stored or default API base URL during verification.
	APIBaseURL string
}

// TestConnectionResult returns authenticated account details and accessible upstream teams without tokens.
type TestConnectionResult struct {
	// OK indicates credential verification succeeded upstream.
	OK bool
	// User identifies the authenticated external user account.
	User ExternalUser
	// Teams lists accessible upstream teams/workspaces.
	Teams []ExternalTeam
	// Connection contains the updated redacted connection summary when a saved connection exists.
	Connection *ConnectionSummary
}

// DiscoverHierarchyInput configures hierarchy discovery against an active workspace tracker connection.
type DiscoverHierarchyInput struct {
	// WorkspaceID is the mandatory tenant boundary.
	WorkspaceID uuid.UUID
	// ConnectionID optionally selects a specific saved connection UUID for discovery.
	ConnectionID *uuid.UUID
	// Provider identifies the external tracker backend.
	Provider ProviderKind
	// TeamID optionally restricts discovery to one upstream team/workspace ID.
	TeamID string
}

// UpsertProjectBindingInput creates or updates a Flowsk project to external list or folder binding.
type UpsertProjectBindingInput struct {
	// WorkspaceID is the mandatory tenant boundary.
	WorkspaceID uuid.UUID
	// BindingID optionally targets an existing binding UUID for update.
	BindingID *uuid.UUID
	// ConnectionID optionally binds this project to a specific workspace tracker connection UUID.
	ConnectionID *uuid.UUID
	// ProjectID identifies the target Flowsk project within WorkspaceID.
	ProjectID uuid.UUID
	// Provider identifies the external tracker backend.
	Provider ProviderKind
	// ScopeKind selects single-list binding or folder auto-tracking across all lists/sprints.
	ScopeKind BindingScope
	// ExternalTeamID identifies the upstream team/workspace.
	ExternalTeamID string
	// ExternalSpaceID identifies the upstream space.
	ExternalSpaceID string
	// ExternalSpaceName caches the upstream space display name.
	ExternalSpaceName string
	// ExternalFolderID identifies the upstream folder (required for folder scope; optional for list scope).
	ExternalFolderID string
	// ExternalFolderName caches the upstream folder display name.
	ExternalFolderName string
	// ExternalListID identifies the upstream list synchronized with ProjectID (required for list scope).
	ExternalListID string
	// ExternalListName caches the upstream list display name.
	ExternalListName string
	// SyncDirection controls pull-only import versus 2-way status push.
	SyncDirection SyncDirection
	// OnlyAssignedToMe restricts pulls to tasks assigned to the authenticated user.
	OnlyAssignedToMe bool
	// IncludeClosed includes closed upstream tasks in sync queries.
	IncludeClosed bool
	// AutoArchiveUpstream optionally overrides upstream auto-archive reconciliation (defaults to true for folder bindings, false for legacy list bindings).
	AutoArchiveUpstream *bool
	// StatusMapping supplies explicit upstream<->Flowsk status translations.
	StatusMapping StatusMapping
	// Enabled toggles active synchronization on this binding.
	Enabled bool
}

// TriggerSyncInput configures an on-demand or dry-run synchronization pass across one or more bindings.
type TriggerSyncInput struct {
	// WorkspaceID is the mandatory tenant boundary.
	WorkspaceID uuid.UUID
	// Provider optionally filters which provider's bindings are synchronized.
	Provider ProviderKind
	// ProjectID optionally scopes sync to bindings owned by this Flowsk project.
	ProjectID *uuid.UUID
	// BindingID optionally targets one specific binding UUID.
	BindingID *uuid.UUID
	// ConnectionID optionally restricts sync to bindings owned by one tracker connection UUID.
	ConnectionID *uuid.UUID
	// DryRun computes preview outcomes without mutating Flowsk tasks, cursors, or upstream status.
	DryRun bool
}

// TriggerSyncResult bundles aggregate counts alongside per-binding synchronization summaries.
type TriggerSyncResult struct {
	// Summary aggregates counts and outcomes across all executed bindings.
	Summary SyncRunSummary
	// Bindings holds individual summaries per synchronized project binding.
	Bindings []SyncRunSummary
}

// Service defines pure domain operations for managing workspace tracker connections,
// project list bindings, hierarchy discovery, and bidirectional status synchronization.
type Service interface {
	// GetConnection returns the redacted connection summary for (workspaceID, provider).
	GetConnection(ctx context.Context, workspaceID uuid.UUID, provider ProviderKind) (ConnectionSummary, error)
	// GetConnectionByID returns the redacted connection summary for (workspaceID, connectionID).
	GetConnectionByID(ctx context.Context, workspaceID, connID uuid.UUID) (ConnectionSummary, error)
	// ListConnections returns redacted connection summaries for all active providers in workspaceID.
	ListConnections(ctx context.Context, workspaceID uuid.UUID) ([]ConnectionSummary, error)
	// UpsertConnection creates or updates workspace tracker settings and write-only credentials.
	UpsertConnection(ctx context.Context, in UpsertConnectionInput) (ConnectionSummary, error)
	// DeleteConnection soft-deletes a workspace connection and cascades removal to its bindings.
	DeleteConnection(ctx context.Context, workspaceID uuid.UUID, provider ProviderKind) (bool, error)
	// DeleteConnectionByID soft-deletes a specific workspace connection UUID and its bindings.
	DeleteConnectionByID(ctx context.Context, workspaceID, connID uuid.UUID) (bool, error)
	// TestConnection verifies stored or candidate credentials upstream and records test health.
	TestConnection(ctx context.Context, in TestConnectionInput) (TestConnectionResult, error)
	// DiscoverHierarchy inspects accessible teams, spaces, folders, lists, and list statuses.
	DiscoverHierarchy(ctx context.Context, in DiscoverHierarchyInput) (ExternalHierarchy, error)
	// ListProjectBindings returns active project bindings in workspaceID (optionally filtered to projectID).
	ListProjectBindings(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]ProjectBinding, error)
	// UpsertProjectBinding creates or updates a Flowsk project to external list binding.
	UpsertProjectBinding(ctx context.Context, in UpsertProjectBindingInput) (ProjectBinding, error)
	// DeleteProjectBinding soft-deletes one project binding by UUID within workspaceID.
	DeleteProjectBinding(ctx context.Context, workspaceID, bindingID uuid.UUID) (bool, error)
	// TriggerSync runs immediate live or dry-run synchronization across matching enabled bindings.
	TriggerSync(ctx context.Context, in TriggerSyncInput) (TriggerSyncResult, error)
	// PublishQuestionComment posts a neutral comment to a ClickUp task and links it to the Question.
	PublishQuestionComment(ctx context.Context, in PublishQuestionCommentInput) (PublishQuestionCommentResult, error)
	// SyncQuestionReplies pulls threaded replies for submitted externally-linked Questions.
	SyncQuestionReplies(ctx context.Context, in SyncQuestionRepliesInput) (SyncQuestionRepliesResult, error)
}

type bindingLockEntry struct {
	ch            chan struct{}
	refs          int
	deletePending bool
}

// BindingLocks coordinates single-flight per-binding synchronization locks using
// cap-1 buffered channels so Lock honors context cancellation, TryLock supports
// non-blocking contention checks, and Delete safely cleans up removed bindings
// without racing concurrent lock holders.
type BindingLocks struct {
	mu      sync.Mutex
	entries map[uuid.UUID]*bindingLockEntry
}

// NewBindingLocks creates an empty thread-safe per-binding lock registry.
func NewBindingLocks() *BindingLocks {
	return &BindingLocks{
		entries: make(map[uuid.UUID]*bindingLockEntry),
	}
}

func (b *BindingLocks) acquireEntry(bindingID uuid.UUID) *bindingLockEntry {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.entries == nil {
		b.entries = make(map[uuid.UUID]*bindingLockEntry)
	}
	entry, ok := b.entries[bindingID]
	if !ok {
		entry = &bindingLockEntry{ch: make(chan struct{}, 1)}
		b.entries[bindingID] = entry
	}
	entry.refs++
	return entry
}

func (b *BindingLocks) releaseRef(bindingID uuid.UUID, entry *bindingLockEntry) {
	b.mu.Lock()
	defer b.mu.Unlock()
	entry.refs--
	if entry.refs <= 0 && entry.deletePending {
		if b.entries[bindingID] == entry {
			delete(b.entries, bindingID)
		}
	}
}

// Lock acquires the exclusive single-flight lock for bindingID while honoring ctx.Done().
// Returns an idempotent unlock function on success.
func (b *BindingLocks) Lock(ctx context.Context, bindingID uuid.UUID) (func(), error) {
	if b == nil {
		return nil, errs.Validation("tracker.BindingLocks.Lock", "binding locks must not be nil")
	}
	if ctx == nil {
		return nil, errs.Validation("tracker.BindingLocks.Lock", "context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	entry := b.acquireEntry(bindingID)
	select {
	case entry.ch <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.ch
				b.releaseRef(bindingID, entry)
			})
		}, nil
	case <-ctx.Done():
		b.releaseRef(bindingID, entry)
		return nil, ctx.Err()
	}
}

// TryLock attempts non-blocking acquisition of the single-flight lock for bindingID.
// Returns (unlock, true) if acquired or (nil, false) if already held.
func (b *BindingLocks) TryLock(bindingID uuid.UUID) (func(), bool) {
	if b == nil {
		return nil, false
	}
	entry := b.acquireEntry(bindingID)
	select {
	case entry.ch <- struct{}{}:
		var once sync.Once
		return func() {
			once.Do(func() {
				<-entry.ch
				b.releaseRef(bindingID, entry)
			})
		}, true
	default:
		b.releaseRef(bindingID, entry)
		return nil, false
	}
}

// Delete removes the lock entry for bindingID when no goroutine holds or waits on it,
// or marks it for cleanup as soon as the final active holder or waiter exits.
func (b *BindingLocks) Delete(bindingID uuid.UUID) {
	if b == nil {
		return
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	entry, ok := b.entries[bindingID]
	if !ok {
		return
	}
	if entry.refs <= 0 {
		delete(b.entries, bindingID)
		return
	}
	entry.deletePending = true
}

// ServiceImpl implements `Service` with strict workspace isolation, write-only secret hygiene,
// atomic configuration audit logging, single-flight binding locks, and ClickUp sync semantics.
type ServiceImpl struct {
	repo        Repository
	taskSvc     task.Service
	projectSvc  project.Service
	questionSvc question.Service
	txMgr       tx.Manager
	registry    *Registry
	locks       *BindingLocks
	tryLockOnly bool
}

var _ Service = (*ServiceImpl)(nil)

// NewService constructs a tracker domain ServiceImpl wiring persistence, task/project services,
// transaction management, and external provider client registry.
func NewService(
	repo Repository,
	taskSvc task.Service,
	projectSvc project.Service,
	txMgr tx.Manager,
	registry *Registry,
) *ServiceImpl {
	return &ServiceImpl{
		repo:       repo,
		taskSvc:    taskSvc,
		projectSvc: projectSvc,
		txMgr:      txMgr,
		registry:   registry,
		locks:      NewBindingLocks(),
	}
}

// WithBindingLocks attaches a shared BindingLocks instance so multiple tracker service
// instances (for example, ConnectRPC, background Poller, and Code Mode) coordinate
// single-flight per-binding execution locks (nil inputs are ignored).
func (s *ServiceImpl) WithBindingLocks(locks *BindingLocks) *ServiceImpl {
	if s != nil && locks != nil {
		s.locks = locks
	}
	return s
}

// WithTryLockOnly switches binding synchronization to non-blocking TryLock acquisition,
// returning errs.ErrConflict when a sync for the target binding is already running
// (preventing AB-BA transaction deadlocks when executed inside an outer Code Mode transaction).
func (s *ServiceImpl) WithTryLockOnly() *ServiceImpl {
	if s != nil {
		s.tryLockOnly = true
	}
	return s
}

// WithQuestionService attaches a `question.Service` so the tracker service can
// publish neutral external question comments and synchronize threaded client replies.
func (s *ServiceImpl) WithQuestionService(qSvc question.Service) *ServiceImpl {
	if s != nil && qSvc != nil {
		s.questionSvc = qSvc
	}
	return s
}

// GetConnectionByID returns the redacted connection summary for (workspaceID, connID).
func (s *ServiceImpl) GetConnectionByID(ctx context.Context, workspaceID, connID uuid.UUID) (ConnectionSummary, error) {
	const op = "tracker.Service.GetConnectionByID"
	if err := checkContext(ctx, op); err != nil {
		return ConnectionSummary{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return ConnectionSummary{}, err
	}
	if s.repo == nil {
		return ConnectionSummary{}, errs.New(errs.ErrNotImplemented, op, "tracker repository is not configured")
	}
	if connID == uuid.Nil {
		return ConnectionSummary{}, errs.Validation(op, "connection_id is required", errs.FieldViolation{
			Field:       "connection_id",
			Description: "connection_id must be a non-nil UUID",
		})
	}
	conn, err := s.repo.GetConnectionByID(ctx, caller.WorkspaceID, connID)
	if err != nil {
		return ConnectionSummary{}, err
	}
	return conn.Summary(), nil
}

// GetConnection returns the redacted connection summary for (workspaceID, provider).
func (s *ServiceImpl) GetConnection(ctx context.Context, workspaceID uuid.UUID, provider ProviderKind) (ConnectionSummary, error) {
	const op = "tracker.Service.GetConnection"
	if err := checkContext(ctx, op); err != nil {
		return ConnectionSummary{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return ConnectionSummary{}, err
	}
	if s.repo == nil {
		return ConnectionSummary{}, errs.New(errs.ErrNotImplemented, op, "tracker repository is not configured")
	}
	prov, err := ParseProviderKind(string(provider))
	if err != nil {
		return ConnectionSummary{}, err
	}
	conn, err := s.repo.GetConnectionByProvider(ctx, caller.WorkspaceID, prov)
	if err != nil {
		return ConnectionSummary{}, err
	}
	return conn.Summary(), nil
}

// ListConnections returns redacted connection summaries for all active connections in workspaceID.
func (s *ServiceImpl) ListConnections(ctx context.Context, workspaceID uuid.UUID) ([]ConnectionSummary, error) {
	const op = "tracker.Service.ListConnections"
	if err := checkContext(ctx, op); err != nil {
		return nil, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if s.repo == nil {
		return nil, errs.New(errs.ErrNotImplemented, op, "tracker repository is not configured")
	}
	conns, err := s.repo.ListConnectionsByWorkspace(ctx, caller.WorkspaceID)
	if err != nil {
		return nil, err
	}
	out := make([]ConnectionSummary, 0, len(conns))
	for _, c := range conns {
		out = append(out, c.Summary())
	}
	return out, nil
}

// UpsertConnection creates or updates workspace tracker settings and write-only credentials.
// Audit logs serialize strictly redacted `ConnectionSummary` payloads so raw tokens never hit DB audit rows.
func (s *ServiceImpl) UpsertConnection(ctx context.Context, in UpsertConnectionInput) (ConnectionSummary, error) {
	const op = "tracker.Service.UpsertConnection"
	if err := checkContext(ctx, op); err != nil {
		return ConnectionSummary{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return ConnectionSummary{}, err
	}
	if s.repo == nil || s.txMgr == nil {
		return ConnectionSummary{}, errs.New(errs.ErrNotImplemented, op, "tracker repository or transaction manager is not configured")
	}

	var violations []errs.FieldViolation
	prov, provErr := ParseProviderKind(string(in.Provider))
	if provErr != nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "provider",
			Description: "provider must be one of: clickup",
		})
	}
	normBaseURL, urlViolation := task.NormalizeExternalURL(in.APIBaseURL)
	if urlViolation != nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "api_base_url",
			Description: urlViolation.Description,
		})
	}
	if in.PollIntervalSeconds != 0 && in.PollIntervalSeconds < 60 {
		violations = append(violations, errs.FieldViolation{
			Field:       "poll_interval_seconds",
			Description: "poll_interval_seconds must be 0 or >= 60",
		})
	}
	if utf8.RuneCountInString(strings.TrimSpace(in.DisplayName)) > 128 {
		violations = append(violations, errs.FieldViolation{
			Field:       "display_name",
			Description: "display_name must not exceed 128 characters",
		})
	}
	trimmedToken := strings.TrimSpace(in.APIToken)
	if trimmedToken != "" && in.ClearAPIToken {
		violations = append(violations, errs.FieldViolation{
			Field:       "clear_api_token",
			Description: "cannot supply api_token and clear_api_token=true simultaneously",
		})
	}
	if len(violations) > 0 {
		return ConnectionSummary{}, errs.Validation(op, "invalid tracker connection settings", violations...)
	}

	trimmedDisplayName := strings.TrimSpace(in.DisplayName)

	var out ConnectionSummary
	if err := s.txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		now := time.Now().UTC()

		var (
			existing Connection
			err      error
		)
		switch {
		case in.CreateNew:
			err = errs.ErrNotFound
		case in.ConnectionID != nil && *in.ConnectionID != uuid.Nil:
			existing, err = scopedRepo.GetConnectionByID(txCtx, caller.WorkspaceID, *in.ConnectionID)
			if err != nil {
				return err
			}
			if existing.Provider != prov {
				return errs.Validation(op, "connection_id does not match provider", errs.FieldViolation{
					Field:       "connection_id",
					Description: "existing connection belongs to a different tracker provider",
				})
			}
		default:
			existing, err = scopedRepo.GetConnectionByProvider(txCtx, caller.WorkspaceID, prov)
			if err != nil && !errors.Is(err, errs.ErrNotFound) {
				return err
			}
		}

		if err == nil {
			oldBytes, mErr := marshalJSON(op, existing.Summary())
			if mErr != nil {
				return mErr
			}
			next := existing.Clone()
			if trimmedDisplayName != "" {
				next.DisplayName = trimmedDisplayName
			} else if strings.TrimSpace(next.DisplayName) == "" {
				next.DisplayName = "ClickUp"
			}
			if trimmedToken != "" {
				next.APIToken = trimmedToken
				next.LastError = ""
			} else if in.ClearAPIToken {
				next.APIToken = ""
				next.LastError = ""
			}
			next.APIBaseURL = normBaseURL
			if strings.TrimSpace(in.DefaultTeamID) != "" || in.DefaultTeamName != "" {
				next.DefaultTeamID = strings.TrimSpace(in.DefaultTeamID)
				next.DefaultTeamName = strings.TrimSpace(in.DefaultTeamName)
			}
			next.Enabled = in.Enabled
			next.PollIntervalSeconds = in.PollIntervalSeconds
			next.UpdatedAt = now

			if uErr := scopedRepo.UpdateConnection(txCtx, next); uErr != nil {
				return uErr
			}
			saved, gErr := scopedRepo.GetConnectionByID(txCtx, caller.WorkspaceID, next.ID)
			if gErr != nil {
				return gErr
			}
			summary := saved.Summary()
			newBytes, mErr := marshalJSON(op, summary)
			if mErr != nil {
				return mErr
			}
			if aErr := scope.Audit().Record(txCtx, tx.AuditEntry{
				WorkspaceID:  caller.WorkspaceID,
				ActorID:      caller.ActorID,
				Action:       tx.AuditActionUpdate,
				ResourceType: "tracker_connection",
				ResourceID:   saved.ID.String(),
				OldValues:    oldBytes,
				NewValues:    newBytes,
			}); aErr != nil {
				return aErr
			}
			out = summary
			return nil
		}

		displayName := trimmedDisplayName
		if displayName == "" {
			displayName = "ClickUp"
		}
		tok := trimmedToken
		if in.ClearAPIToken {
			tok = ""
		}
		conn := Connection{
			ID:                  newUUID(),
			WorkspaceID:         caller.WorkspaceID,
			Provider:            prov,
			DisplayName:         displayName,
			APIToken:            tok,
			APIBaseURL:          normBaseURL,
			DefaultTeamID:       strings.TrimSpace(in.DefaultTeamID),
			DefaultTeamName:     strings.TrimSpace(in.DefaultTeamName),
			Enabled:             in.Enabled,
			PollIntervalSeconds: in.PollIntervalSeconds,
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		if cErr := scopedRepo.CreateConnection(txCtx, conn); cErr != nil {
			return cErr
		}
		saved, gErr := scopedRepo.GetConnectionByID(txCtx, caller.WorkspaceID, conn.ID)
		if gErr != nil {
			return gErr
		}
		summary := saved.Summary()
		newBytes, mErr := marshalJSON(op, summary)
		if mErr != nil {
			return mErr
		}
		if aErr := scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  caller.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionCreate,
			ResourceType: "tracker_connection",
			ResourceID:   saved.ID.String(),
			NewValues:    newBytes,
		}); aErr != nil {
			return aErr
		}
		out = summary
		return nil
	}); err != nil {
		return ConnectionSummary{}, err
	}
	return out, nil
}

// DeleteConnection soft-deletes a workspace connection and all linked project bindings atomically.
func (s *ServiceImpl) DeleteConnection(ctx context.Context, workspaceID uuid.UUID, provider ProviderKind) (bool, error) {
	const op = "tracker.Service.DeleteConnection"
	if err := checkContext(ctx, op); err != nil {
		return false, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return false, err
	}
	if s.repo == nil || s.txMgr == nil {
		return false, errs.New(errs.ErrNotImplemented, op, "tracker repository or transaction manager is not configured")
	}
	prov, err := ParseProviderKind(string(provider))
	if err != nil {
		return false, err
	}
	var deletedBindingIDs []uuid.UUID
	if err := s.txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		conn, err := scopedRepo.GetConnectionByProvider(txCtx, caller.WorkspaceID, prov)
		if err != nil {
			return err
		}
		bindings, lErr := scopedRepo.ListBindings(txCtx, caller.WorkspaceID, nil)
		if lErr != nil {
			return lErr
		}
		for _, b := range bindings {
			if b.ConnectionID == conn.ID {
				deletedBindingIDs = append(deletedBindingIDs, b.ID)
			}
		}
		oldBytes, mErr := marshalJSON(op, conn.Summary())
		if mErr != nil {
			return mErr
		}
		if bErr := scopedRepo.SoftDeleteBindingsByConnection(txCtx, caller.WorkspaceID, conn.ID); bErr != nil {
			return bErr
		}
		if dErr := scopedRepo.SoftDeleteConnection(txCtx, caller.WorkspaceID, conn.ID); dErr != nil {
			return dErr
		}
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  caller.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionDelete,
			ResourceType: "tracker_connection",
			ResourceID:   conn.ID.String(),
			OldValues:    oldBytes,
		})
	}); err != nil {
		return false, err
	}
	for _, bid := range deletedBindingIDs {
		s.locks.Delete(bid)
	}
	return true, nil
}

// DeleteConnectionByID soft-deletes a specific workspace connection UUID and cascades removal to its bindings.
func (s *ServiceImpl) DeleteConnectionByID(ctx context.Context, workspaceID, connID uuid.UUID) (bool, error) {
	const op = "tracker.Service.DeleteConnectionByID"
	if err := checkContext(ctx, op); err != nil {
		return false, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return false, err
	}
	if s.repo == nil || s.txMgr == nil {
		return false, errs.New(errs.ErrNotImplemented, op, "tracker repository or transaction manager is not configured")
	}
	if connID == uuid.Nil {
		return false, errs.Validation(op, "connection_id is required", errs.FieldViolation{
			Field:       "connection_id",
			Description: "connection_id must be a non-nil UUID",
		})
	}
	var deletedBindingIDs []uuid.UUID
	if err := s.txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		conn, err := scopedRepo.GetConnectionByID(txCtx, caller.WorkspaceID, connID)
		if err != nil {
			return err
		}
		bindings, lErr := scopedRepo.ListBindings(txCtx, caller.WorkspaceID, nil)
		if lErr != nil {
			return lErr
		}
		for _, b := range bindings {
			if b.ConnectionID == conn.ID {
				deletedBindingIDs = append(deletedBindingIDs, b.ID)
			}
		}
		oldBytes, mErr := marshalJSON(op, conn.Summary())
		if mErr != nil {
			return mErr
		}
		if bErr := scopedRepo.SoftDeleteBindingsByConnection(txCtx, caller.WorkspaceID, conn.ID); bErr != nil {
			return bErr
		}
		if dErr := scopedRepo.SoftDeleteConnection(txCtx, caller.WorkspaceID, conn.ID); dErr != nil {
			return dErr
		}
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  caller.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionDelete,
			ResourceType: "tracker_connection",
			ResourceID:   conn.ID.String(),
			OldValues:    oldBytes,
		})
	}); err != nil {
		return false, err
	}
	for _, bid := range deletedBindingIDs {
		s.locks.Delete(bid)
	}
	return true, nil
}

// TestConnection verifies credentials against the provider API and records diagnostic health on
// saved connections without ever returning raw tokens.
func (s *ServiceImpl) TestConnection(ctx context.Context, in TestConnectionInput) (TestConnectionResult, error) {
	const op = "tracker.Service.TestConnection"
	if err := checkContext(ctx, op); err != nil {
		return TestConnectionResult{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return TestConnectionResult{}, err
	}
	if s.repo == nil || s.registry == nil {
		return TestConnectionResult{}, errs.New(errs.ErrNotImplemented, op, "tracker dependencies are not configured")
	}
	prov, err := ParseProviderKind(string(in.Provider))
	if err != nil {
		return TestConnectionResult{}, err
	}
	client, err := s.registry.Get(prov)
	if err != nil {
		return TestConnectionResult{}, err
	}

	var stored Connection
	hasStored := false
	if in.ConnectionID != nil && *in.ConnectionID != uuid.Nil {
		existing, gErr := s.repo.GetConnectionByID(ctx, caller.WorkspaceID, *in.ConnectionID)
		if gErr != nil {
			return TestConnectionResult{}, gErr
		}
		if existing.Provider != prov {
			return TestConnectionResult{}, errs.Validation(op, "connection_id does not match provider", errs.FieldViolation{
				Field:       "connection_id",
				Description: "connection belongs to a different tracker provider",
			})
		}
		stored = existing
		hasStored = true
	} else if existing, gErr := s.repo.GetConnectionByProvider(ctx, caller.WorkspaceID, prov); gErr == nil {
		stored = existing
		hasStored = true
	} else if !errors.Is(gErr, errs.ErrNotFound) {
		return TestConnectionResult{}, gErr
	}

	token := strings.TrimSpace(in.APIToken)
	adHocToken := token != ""
	if token == "" && hasStored {
		token = strings.TrimSpace(stored.APIToken)
	}
	if token == "" {
		return TestConnectionResult{}, errs.Validation(op, "API token is not configured", errs.FieldViolation{
			Field:       "api_token",
			Description: "save a ClickUp Personal API Token or pass api_token to test",
		})
	}

	baseURL, urlViolation := task.NormalizeExternalURL(in.APIBaseURL)
	if urlViolation != nil {
		return TestConnectionResult{}, errs.Validation(op, "invalid API base URL", errs.FieldViolation{
			Field:       "api_base_url",
			Description: urlViolation.Description,
		})
	}
	adHocBaseURL := baseURL != ""
	if baseURL == "" && hasStored {
		baseURL = strings.TrimSpace(stored.APIBaseURL)
	}

	// Execute remote network call completely outside any database transaction.
	now := time.Now().UTC()
	user, teams, verifyErr := client.VerifyCredentials(ctx, Credentials{
		APIToken: token,
		BaseURL:  baseURL,
	})

	var updatedSummary *ConnectionSummary
	if hasStored && !adHocToken && !adHocBaseURL {
		errMsg := ""
		if verifyErr != nil {
			errMsg = sanitizeErrorMessage(verifyErr, token)
		}
		teamID, teamName := stored.DefaultTeamID, stored.DefaultTeamName
		if verifyErr == nil && teamID == "" && len(teams) > 0 {
			teamID = teams[0].ID
			teamName = teams[0].Name
		}
		if s.txMgr != nil {
			_ = s.txMgr.WithNoAuditTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
				upd, uErr := s.repo.WithScope(scope).UpdateConnectionTestResult(
					txCtx, caller.WorkspaceID, stored.ID, now, errMsg, teamID, teamName,
				)
				if uErr == nil {
					sum := upd.Summary()
					updatedSummary = &sum
				}
				return uErr
			})
		}
	}

	if verifyErr != nil {
		return TestConnectionResult{}, verifyErr
	}
	return TestConnectionResult{
		OK:         true,
		User:       user,
		Teams:      teams,
		Connection: updatedSummary,
	}, nil
}

// DiscoverHierarchy inspects accessible upstream teams, spaces, folders, lists, and workflow statuses
// using the workspace's configured credentials.
func (s *ServiceImpl) DiscoverHierarchy(ctx context.Context, in DiscoverHierarchyInput) (ExternalHierarchy, error) {
	const op = "tracker.Service.DiscoverHierarchy"
	if err := checkContext(ctx, op); err != nil {
		return ExternalHierarchy{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return ExternalHierarchy{}, err
	}
	if s.repo == nil || s.registry == nil {
		return ExternalHierarchy{}, errs.New(errs.ErrNotImplemented, op, "tracker dependencies are not configured")
	}
	prov, err := ParseProviderKind(string(in.Provider))
	if err != nil {
		return ExternalHierarchy{}, err
	}
	var (
		conn Connection
		cErr error
	)
	if in.ConnectionID != nil && *in.ConnectionID != uuid.Nil {
		conn, cErr = s.repo.GetConnectionByID(ctx, caller.WorkspaceID, *in.ConnectionID)
		if cErr == nil && conn.Provider != prov {
			return ExternalHierarchy{}, errs.Validation(op, "connection_id does not match provider", errs.FieldViolation{
				Field:       "connection_id",
				Description: "connection belongs to a different tracker provider",
			})
		}
	} else {
		conn, cErr = s.repo.GetConnectionByProvider(ctx, caller.WorkspaceID, prov)
	}
	if cErr != nil {
		return ExternalHierarchy{}, cErr
	}
	if strings.TrimSpace(conn.APIToken) == "" {
		return ExternalHierarchy{}, errs.New(errs.ErrPreconditionFailed, op, "no Personal API Token is configured on this tracker connection")
	}
	client, err := s.registry.Get(prov)
	if err != nil {
		return ExternalHierarchy{}, err
	}
	return client.DiscoverHierarchy(ctx, Credentials{
		APIToken: conn.APIToken,
		BaseURL:  conn.APIBaseURL,
	}, strings.TrimSpace(in.TeamID))
}

// ListProjectBindings lists active tracker bindings within workspaceID, optionally scoped to projectID.
func (s *ServiceImpl) ListProjectBindings(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID) ([]ProjectBinding, error) {
	const op = "tracker.Service.ListProjectBindings"
	if err := checkContext(ctx, op); err != nil {
		return nil, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return nil, err
	}
	if s.repo == nil {
		return nil, errs.New(errs.ErrNotImplemented, op, "tracker repository is not configured")
	}
	bindings, err := s.repo.ListBindings(ctx, caller.WorkspaceID, projectID)
	if err != nil {
		return nil, err
	}
	out := make([]ProjectBinding, len(bindings))
	for i := range bindings {
		out[i] = bindings[i].Clone()
	}
	return out, nil
}

// UpsertProjectBinding validates target project + parent tracker connection and creates or updates
// the binding linking projectID to an external tracker list.
func (s *ServiceImpl) UpsertProjectBinding(ctx context.Context, in UpsertProjectBindingInput) (ProjectBinding, error) {
	const op = "tracker.Service.UpsertProjectBinding"
	if err := checkContext(ctx, op); err != nil {
		return ProjectBinding{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return ProjectBinding{}, err
	}
	if s.repo == nil || s.projectSvc == nil || s.txMgr == nil {
		return ProjectBinding{}, errs.New(errs.ErrNotImplemented, op, "tracker dependencies are not configured")
	}

	var violations []errs.FieldViolation
	if in.ProjectID == uuid.Nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "project_id",
			Description: "project_id must be a non-nil UUID",
		})
	}
	prov, pErr := ParseProviderKind(string(in.Provider))
	if pErr != nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "provider",
			Description: "provider must be one of: clickup",
		})
	}
	bindingScope, scErr := ParseBindingScope(string(in.ScopeKind))
	if scErr != nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "scope_kind",
			Description: "scope_kind must be list or folder",
		})
	}
	folderID := strings.TrimSpace(in.ExternalFolderID)
	listID := strings.TrimSpace(in.ExternalListID)
	listName := strings.TrimSpace(in.ExternalListName)
	if bindingScope == BindingScopeFolder {
		if folderID == "" {
			violations = append(violations, errs.FieldViolation{
				Field:       "external_folder_id",
				Description: "external_folder_id must not be empty for folder bindings",
			})
		}
		listID = ""
		listName = ""
	} else if listID == "" {
		violations = append(violations, errs.FieldViolation{
			Field:       "external_list_id",
			Description: "external_list_id must not be empty",
		})
	}
	dir, dErr := ParseSyncDirection(string(in.SyncDirection))
	if dErr != nil {
		violations = append(violations, errs.FieldViolation{
			Field:       "sync_direction",
			Description: "sync_direction must be pull_only or two_way_status",
		})
	}
	if len(violations) > 0 {
		return ProjectBinding{}, errs.Validation(op, "invalid tracker project binding", violations...)
	}

	if _, err := s.projectSvc.GetProject(ctx, caller.WorkspaceID, in.ProjectID); err != nil {
		return ProjectBinding{}, err
	}

	var out ProjectBinding
	if err := s.txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		var (
			conn Connection
			err  error
		)
		if in.ConnectionID != nil && *in.ConnectionID != uuid.Nil {
			conn, err = scopedRepo.GetConnectionByID(txCtx, caller.WorkspaceID, *in.ConnectionID)
			if err != nil {
				return err
			}
			if conn.Provider != prov {
				return errs.Validation(op, "connection_id does not match provider", errs.FieldViolation{
					Field:       "connection_id",
					Description: "selected connection belongs to a different tracker provider",
				})
			}
		} else {
			conn, err = scopedRepo.GetConnectionByProvider(txCtx, caller.WorkspaceID, prov)
			if err != nil {
				return err
			}
		}
		now := time.Now().UTC()

		var existing ProjectBinding
		hasExisting := false
		if in.BindingID != nil && *in.BindingID != uuid.Nil {
			loaded, gErr := scopedRepo.GetBindingByID(txCtx, caller.WorkspaceID, *in.BindingID)
			if gErr != nil {
				return gErr
			}
			if loaded.ProjectID != in.ProjectID || loaded.Provider != prov {
				return errs.Validation(op, "binding_id does not match project_id and provider",
					errs.FieldViolation{
						Field:       "binding_id",
						Description: "existing binding belongs to a different project_id or provider",
					},
				)
			}
			existing = loaded
			hasExisting = true
		} else if bindingScope == BindingScopeFolder {
			if loaded, gErr := scopedRepo.GetBindingByUniqueFolder(txCtx, caller.WorkspaceID, in.ProjectID, prov, folderID); gErr == nil {
				existing = loaded
				hasExisting = true
			} else if !errors.Is(gErr, errs.ErrNotFound) {
				return gErr
			}
		} else if loaded, gErr := scopedRepo.GetBindingByUniqueList(txCtx, caller.WorkspaceID, in.ProjectID, prov, listID); gErr == nil {
			existing = loaded
			hasExisting = true
		} else if !errors.Is(gErr, errs.ErrNotFound) {
			return gErr
		}

		resolveAutoArchive := func() bool {
			if in.AutoArchiveUpstream != nil {
				return *in.AutoArchiveUpstream
			}
			if hasExisting {
				if existing.ScopeKind != bindingScope && bindingScope == BindingScopeFolder {
					return true
				}
				return existing.AutoArchiveUpstream
			}
			return bindingScope == BindingScopeFolder
		}
		autoArchive := resolveAutoArchive()

		if hasExisting {
			oldBytes, mErr := marshalJSON(op, existing)
			if mErr != nil {
				return mErr
			}
			next := existing.Clone()
			if in.ConnectionID != nil && *in.ConnectionID != uuid.Nil {
				next.ConnectionID = conn.ID
			}
			next.ScopeKind = bindingScope
			next.ExternalTeamID = strings.TrimSpace(in.ExternalTeamID)
			next.ExternalSpaceID = strings.TrimSpace(in.ExternalSpaceID)
			next.ExternalSpaceName = strings.TrimSpace(in.ExternalSpaceName)
			next.ExternalFolderID = folderID
			next.ExternalFolderName = strings.TrimSpace(in.ExternalFolderName)
			next.ExternalListID = listID
			next.ExternalListName = listName
			next.SyncDirection = dir
			next.OnlyAssignedToMe = in.OnlyAssignedToMe
			next.IncludeClosed = in.IncludeClosed
			next.AutoArchiveUpstream = autoArchive
			next.StatusMapping = in.StatusMapping.Clone()
			next.Enabled = in.Enabled
			next.UpdatedAt = now
			if next.ConnectionID != existing.ConnectionID ||
				next.ScopeKind != existing.ScopeKind ||
				next.ExternalListID != existing.ExternalListID ||
				next.ExternalFolderID != existing.ExternalFolderID ||
				(existing.OnlyAssignedToMe && !in.OnlyAssignedToMe) ||
				(!existing.IncludeClosed && in.IncludeClosed) {
				next.LastCursorMS = 0
				next.SyncState = BindingSyncState{}
			}

			if uErr := scopedRepo.UpdateBinding(txCtx, next); uErr != nil {
				return uErr
			}
			saved, gErr := scopedRepo.GetBindingByID(txCtx, caller.WorkspaceID, next.ID)
			if gErr != nil {
				return gErr
			}
			newBytes, mErr := marshalJSON(op, saved)
			if mErr != nil {
				return mErr
			}
			if aErr := scope.Audit().Record(txCtx, tx.AuditEntry{
				WorkspaceID:  caller.WorkspaceID,
				ActorID:      caller.ActorID,
				Action:       tx.AuditActionUpdate,
				ResourceType: "tracker_project_binding",
				ResourceID:   saved.ID.String(),
				OldValues:    oldBytes,
				NewValues:    newBytes,
			}); aErr != nil {
				return aErr
			}
			out = saved
			return nil
		}

		created := ProjectBinding{
			ID:                  newUUID(),
			WorkspaceID:         caller.WorkspaceID,
			ProjectID:           in.ProjectID,
			ConnectionID:        conn.ID,
			Provider:            prov,
			ScopeKind:           bindingScope,
			ExternalTeamID:      strings.TrimSpace(in.ExternalTeamID),
			ExternalSpaceID:     strings.TrimSpace(in.ExternalSpaceID),
			ExternalSpaceName:   strings.TrimSpace(in.ExternalSpaceName),
			ExternalFolderID:    folderID,
			ExternalFolderName:  strings.TrimSpace(in.ExternalFolderName),
			ExternalListID:      listID,
			ExternalListName:    listName,
			SyncDirection:       dir,
			OnlyAssignedToMe:    in.OnlyAssignedToMe,
			IncludeClosed:       in.IncludeClosed,
			AutoArchiveUpstream: autoArchive,
			StatusMapping:       in.StatusMapping.Clone(),
			LastSyncStatus:      SyncStatusIdle,
			Enabled:             in.Enabled,
			CreatedAt:           now,
			UpdatedAt:           now,
		}
		if cErr := scopedRepo.CreateBinding(txCtx, created); cErr != nil {
			return cErr
		}
		saved, gErr := scopedRepo.GetBindingByID(txCtx, caller.WorkspaceID, created.ID)
		if gErr != nil {
			return gErr
		}
		newBytes, mErr := marshalJSON(op, saved)
		if mErr != nil {
			return mErr
		}
		if aErr := scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  caller.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionCreate,
			ResourceType: "tracker_project_binding",
			ResourceID:   saved.ID.String(),
			NewValues:    newBytes,
		}); aErr != nil {
			return aErr
		}
		out = saved
		return nil
	}); err != nil {
		return ProjectBinding{}, err
	}
	return out.Clone(), nil
}

// DeleteProjectBinding soft-deletes a project binding by UUID within workspaceID.
func (s *ServiceImpl) DeleteProjectBinding(ctx context.Context, workspaceID, bindingID uuid.UUID) (bool, error) {
	const op = "tracker.Service.DeleteProjectBinding"
	if err := checkContext(ctx, op); err != nil {
		return false, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, workspaceID)
	if err != nil {
		return false, err
	}
	if s.repo == nil || s.txMgr == nil {
		return false, errs.New(errs.ErrNotImplemented, op, "tracker dependencies are not configured")
	}
	if bindingID == uuid.Nil {
		return false, errs.Validation(op, "binding_id must be a non-nil UUID", errs.FieldViolation{
			Field:       "binding_id",
			Description: "binding_id must not be empty",
		})
	}
	if err := s.txMgr.WithTransaction(ctx, func(txCtx context.Context, scope tx.Scope) error {
		scopedRepo := s.repo.WithScope(scope)
		existing, gErr := scopedRepo.GetBindingByID(txCtx, caller.WorkspaceID, bindingID)
		if gErr != nil {
			return gErr
		}
		oldBytes, mErr := marshalJSON(op, existing)
		if mErr != nil {
			return mErr
		}
		if dErr := scopedRepo.SoftDeleteBinding(txCtx, caller.WorkspaceID, bindingID); dErr != nil {
			return dErr
		}
		return scope.Audit().Record(txCtx, tx.AuditEntry{
			WorkspaceID:  caller.WorkspaceID,
			ActorID:      caller.ActorID,
			Action:       tx.AuditActionDelete,
			ResourceType: "tracker_project_binding",
			ResourceID:   bindingID.String(),
			OldValues:    oldBytes,
		})
	}); err != nil {
		return false, err
	}
	s.locks.Delete(bindingID)
	return true, nil
}

// TriggerSync executes an immediate pull (+ optional 2-way status push) synchronization run across
// targeted enabled bindings in workspaceID, supporting non-mutating DryRun previews.
func (s *ServiceImpl) TriggerSync(ctx context.Context, in TriggerSyncInput) (TriggerSyncResult, error) {
	const op = "tracker.Service.TriggerSync"
	if err := checkContext(ctx, op); err != nil {
		return TriggerSyncResult{}, err
	}
	caller, err := authctx.RequireWorkspaceOwnership(ctx, in.WorkspaceID)
	if err != nil {
		return TriggerSyncResult{}, err
	}
	if s.repo == nil || s.taskSvc == nil || s.txMgr == nil || s.registry == nil {
		return TriggerSyncResult{}, errs.New(errs.ErrNotImplemented, op, "tracker dependencies are not configured")
	}

	var filterProvider ProviderKind
	if strings.TrimSpace(string(in.Provider)) != "" {
		prov, pErr := ParseProviderKind(string(in.Provider))
		if pErr != nil {
			return TriggerSyncResult{}, pErr
		}
		filterProvider = prov
	}

	var targets []ProjectBinding
	if in.BindingID != nil && *in.BindingID != uuid.Nil {
		b, gErr := s.repo.GetBindingByID(ctx, caller.WorkspaceID, *in.BindingID)
		if gErr != nil {
			return TriggerSyncResult{}, gErr
		}
		if in.ProjectID != nil && *in.ProjectID != uuid.Nil && b.ProjectID != *in.ProjectID {
			return TriggerSyncResult{}, errs.Validation(op, "binding_id does not belong to project_id",
				errs.FieldViolation{
					Field:       "binding_id",
					Description: "binding_id belongs to a different project_id",
				},
			)
		}
		if filterProvider != "" && b.Provider != filterProvider {
			return TriggerSyncResult{}, errs.Validation(op, "binding_id does not match provider",
				errs.FieldViolation{
					Field:       "provider",
					Description: "binding_id belongs to a different tracker provider",
				},
			)
		}
		if in.ConnectionID != nil && *in.ConnectionID != uuid.Nil && b.ConnectionID != *in.ConnectionID {
			return TriggerSyncResult{}, errs.Validation(op, "binding_id does not belong to connection_id",
				errs.FieldViolation{
					Field:       "connection_id",
					Description: "binding_id belongs to a different tracker connection",
				},
			)
		}
		if !b.Enabled {
			return TriggerSyncResult{}, errs.New(errs.ErrPreconditionFailed, op, "target tracker project binding is disabled")
		}
		targets = []ProjectBinding{b}
	} else {
		var projFilter *uuid.UUID
		if in.ProjectID != nil && *in.ProjectID != uuid.Nil {
			projFilter = in.ProjectID
		}
		allBindings, lErr := s.repo.ListBindings(ctx, caller.WorkspaceID, projFilter)
		if lErr != nil {
			return TriggerSyncResult{}, lErr
		}
		for _, b := range allBindings {
			if !b.Enabled {
				continue
			}
			if filterProvider != "" && b.Provider != filterProvider {
				continue
			}
			if in.ConnectionID != nil && *in.ConnectionID != uuid.Nil && b.ConnectionID != *in.ConnectionID {
				continue
			}
			targets = append(targets, b)
		}
	}

	startedAt := time.Now().UTC()
	agg := SyncRunSummary{
		Provider:  filterProvider,
		DryRun:    in.DryRun,
		StartedAt: startedAt,
	}
	if len(targets) == 1 {
		agg.BindingID = targets[0].ID
		agg.ProjectID = targets[0].ProjectID
		agg.Provider = targets[0].Provider
	}

	results := make([]SyncRunSummary, 0, len(targets))
	for _, target := range targets {
		runSum, sErr := s.syncBinding(ctx, op, caller, target.ID, in.DryRun)
		if sErr != nil {
			return TriggerSyncResult{}, sErr
		}
		results = append(results, runSum)
		agg.Fetched += runSum.Fetched
		agg.Created += runSum.Created
		agg.Updated += runSum.Updated
		agg.Pushed += runSum.Pushed
		agg.Drifted += runSum.Drifted
		agg.Skipped += runSum.Skipped
		agg.Errors += runSum.Errors
		agg.QuestionRepliesSynced += runSum.QuestionRepliesSynced
		agg.Archived += runSum.Archived
		for _, item := range runSum.Items {
			if len(agg.Items) < maxSummaryItems {
				agg.Items = append(agg.Items, item)
			}
		}
	}
	agg.CompletedAt = time.Now().UTC()
	return TriggerSyncResult{
		Summary:  agg,
		Bindings: results,
	}, nil
}

func (s *ServiceImpl) syncBinding(
	ctx context.Context,
	op string,
	caller authctx.Identity,
	bindingID uuid.UUID,
	dryRun bool,
) (SyncRunSummary, error) {
	if s.locks != nil {
		if s.tryLockOnly {
			unlock, ok := s.locks.TryLock(bindingID)
			if !ok {
				return SyncRunSummary{}, errs.New(errs.ErrConflict, op, "tracker binding sync already in progress")
			}
			defer unlock()
		} else {
			unlock, lErr := s.locks.Lock(ctx, bindingID)
			if lErr != nil {
				return SyncRunSummary{}, fmt.Errorf("%s: %w", op, lErr)
			}
			defer unlock()
		}
	}

	binding, err := s.repo.GetBindingByID(ctx, caller.WorkspaceID, bindingID)
	if err != nil {
		return SyncRunSummary{}, err
	}
	conn, err := s.repo.GetConnectionByID(ctx, caller.WorkspaceID, binding.ConnectionID)
	if err != nil {
		return SyncRunSummary{}, err
	}
	if !conn.Enabled {
		return SyncRunSummary{}, errs.New(errs.ErrPreconditionFailed, op, fmt.Sprintf("tracker connection %q is disabled", conn.Provider))
	}
	if strings.TrimSpace(conn.APIToken) == "" {
		return SyncRunSummary{}, errs.New(errs.ErrPreconditionFailed, op, "tracker Personal API Token is not configured")
	}

	client, err := s.registry.Get(binding.Provider)
	if err != nil {
		return SyncRunSummary{}, err
	}
	creds := Credentials{
		APIToken: conn.APIToken,
		BaseURL:  conn.APIBaseURL,
	}

	startedAt := time.Now().UTC()
	summary := SyncRunSummary{
		BindingID: binding.ID,
		ProjectID: binding.ProjectID,
		Provider:  binding.Provider,
		DryRun:    dryRun,
		StartedAt: startedAt,
	}
	appendItem := func(item SyncItemOutcome) {
		if len(summary.Items) < maxSummaryItems {
			summary.Items = append(summary.Items, item)
		}
	}
	nextState := binding.SyncState.Clone()
	ensureBindingSyncStateMaps(&nextState)
	persistSyncState := func(cursorMS int64, stState BindingSyncState, st SyncStatus, runSum *SyncRunSummary, errStr string) {
		if dryRun {
			return
		}
		completed := time.Now().UTC()
		_ = s.txMgr.WithNoAuditTransaction(context.WithoutCancel(ctx), func(txCtx context.Context, scope tx.Scope) error {
			_, uErr := s.repo.WithScope(scope).UpdateBindingSyncState(
				txCtx, caller.WorkspaceID, binding.ID, cursorMS, stState, &completed, st, runSum, errStr,
			)
			return uErr
		})
	}

	// Suppress signal glow bumps on automated tracker sync writes so board cards do not
	// show misleading "active AI agent working" pulses on every synced ClickUp item.
	syncCtx := authctx.WithSuppressTaskSignal(ctx)

	scope := binding.ScopeKind
	if !scope.IsValid() {
		scope = BindingScopeList
	}

	activeLists, archivedLists, err := resolveBindingTargetLists(ctx, client, creds, binding, scope)
	if err != nil {
		cleanErr := sanitizeErrorMessage(err, conn.APIToken)
		persistSyncState(binding.LastCursorMS, binding.SyncState, SyncStatusError, nil, cleanErr)
		return SyncRunSummary{}, err
	}
	statusesByListID := make(map[string][]ExternalStatusOption, len(activeLists)+len(archivedLists))
	var fallbackStatuses []ExternalStatusOption
	for _, lst := range activeLists {
		if len(lst.Statuses) > 0 {
			statusesByListID[lst.ID] = lst.Statuses
			if len(fallbackStatuses) == 0 {
				fallbackStatuses = lst.Statuses
			}
		}
	}
	for _, lst := range archivedLists {
		if len(lst.Statuses) > 0 {
			statusesByListID[lst.ID] = lst.Statuses
			if len(fallbackStatuses) == 0 {
				fallbackStatuses = lst.Statuses
			}
		}
	}

	var assignees []string
	if binding.OnlyAssignedToMe && len(activeLists) > 0 {
		extUser, _, uErr := client.VerifyCredentials(ctx, creds)
		if uErr != nil {
			cleanErr := sanitizeErrorMessage(uErr, conn.APIToken)
			persistSyncState(binding.LastCursorMS, binding.SyncState, SyncStatusError, nil, cleanErr)
			return SyncRunSummary{}, uErr
		}
		if extUser.ID != "" {
			assignees = []string{extUser.ID}
		}
	}

	maxCursorMS := binding.LastCursorMS
	hadPullError := false
	now := time.Now().UTC()
	fetchedByExtID := make(map[string]ExternalTask)
	observedActiveExtIDs := make(map[string]struct{})
	activeSet := make(map[string]struct{}, len(activeLists))
	deferredToPush := make(map[uuid.UUID]struct{})
	updatedInPull := make(map[uuid.UUID]struct{})
	skippedInPull := make(map[uuid.UUID]struct{})
	archivedInPull := make(map[uuid.UUID]struct{})

	// 1. PULL PHASE (Upstream -> Flowsk across all resolved active lists/sprints)
	for _, lst := range activeLists {
		activeSet[lst.ID] = struct{}{}
		listCursor := nextState.ListCursors[lst.ID]
		if scope == BindingScopeList && listCursor == 0 && len(binding.SyncState.ListCursors) == 0 && binding.LastCursorMS > 0 {
			listCursor = binding.LastCursorMS
		}
		dateUpdatedGT := computeCursorGT(listCursor)

		fetchedTasks, lErr := client.ListTasks(ctx, creds, ListTasksOptions{
			ListID:        lst.ID,
			IncludeClosed: binding.IncludeClosed,
			Subtasks:      true,
			DateUpdatedGT: dateUpdatedGT,
			Assignees:     assignees,
			Archived:      false,
		})
		if lErr != nil {
			cleanErr := sanitizeErrorMessage(lErr, conn.APIToken)
			persistSyncState(binding.LastCursorMS, binding.SyncState, SyncStatusError, nil, cleanErr)
			return SyncRunSummary{}, lErr
		}
		summary.Fetched += int32(len(fetchedTasks))

		listStatuses := statusesByListID[lst.ID]
		if len(listStatuses) == 0 {
			listStatuses = fallbackStatuses
		}
		listMaxCursor := listCursor
		listHadError := false

		for _, cuTask := range fetchedTasks {
			extID := formatFlowskExternalID(binding.Provider, cuTask.ID)
			if extID == "" {
				continue
			}
			fetchedByExtID[extID] = cuTask
			observedActiveExtIDs[extID] = struct{}{}
			nextState.TaskLists[extID] = lst.ID
			advanceCursor := func() {
				if !cuTask.UpdatedAt.IsZero() {
					ms := cuTask.UpdatedAt.UnixMilli()
					if ms > maxCursorMS {
						maxCursorMS = ms
					}
					if ms > listMaxCursor {
						listMaxCursor = ms
					}
				}
			}

			mappedPullStatus := ResolvePullStatus(binding.StatusMapping, cuTask.StatusName, cuTask.StatusType)
			contentHash := ComputeContentHash(cuTask.Name, cuTask.Description)
			var cuUpdatedPtr *time.Time
			if !cuTask.UpdatedAt.IsZero() {
				t := cuTask.UpdatedAt.UTC()
				cuUpdatedPtr = &t
			}

			existing, gErr := s.taskSvc.GetTaskByExternalID(syncCtx, caller.WorkspaceID, binding.ProjectID, extID)
			if errors.Is(gErr, errs.ErrNotFound) {
				if dryRun {
					summary.Created++
					appendItem(SyncItemOutcome{
						ExternalID:  extID,
						ExternalURL: cuTask.URL,
						Title:       cuTask.Name,
						Action:      "created",
						Reason:      fmt.Sprintf("would import as %s", mappedPullStatus),
					})
					continue
				}

				created, cErr := s.taskSvc.CreateTask(syncCtx, task.CreateTaskInput{
					WorkspaceID:             caller.WorkspaceID,
					ProjectID:               binding.ProjectID,
					ExternalID:              extID,
					ExternalProvider:        string(binding.Provider),
					ExternalURL:             cuTask.URL,
					ExternalStatus:          cuTask.StatusName,
					ExternalUpdatedAt:       cuUpdatedPtr,
					LastSyncedAt:            &now,
					ExternalContentHash:     contentHash,
					ExternalUpstreamDrifted: false,
					Kind:                    task.KindFeature,
					Title:                   truncateRunes(cuTask.Name, maxImportedTitleRunes),
					Description:             truncateRunes(cuTask.Description, maxImportedDescRunes),
					Status:                  mappedPullStatus,
					Priority:                task.Priority(cuTask.Priority),
					Tags:                    sanitizeImportedTags(cuTask.Tags),
				})
				if cErr != nil {
					hadPullError = true
					listHadError = true
					summary.Errors++
					appendItem(SyncItemOutcome{
						ExternalID: extID,
						Title:      cuTask.Name,
						Action:     "error",
						Reason:     sanitizeErrorMessage(cErr, conn.APIToken),
					})
					continue
				}
				updatedInPull[created.ID] = struct{}{}
				if _, sErr := s.taskSvc.SyncTaskExternalMetadata(syncCtx, task.SyncTaskExternalMetadataInput{
					WorkspaceID:  caller.WorkspaceID,
					TaskID:       created.ID,
					LastSyncedAt: nil,
				}); sErr != nil {
					hadPullError = true
					listHadError = true
					summary.Errors++
					appendItem(SyncItemOutcome{
						TaskKey:     created.Key,
						ExternalID:  extID,
						ExternalURL: cuTask.URL,
						Title:       created.Title,
						Action:      "error",
						Reason:      sanitizeErrorMessage(sErr, conn.APIToken),
					})
					continue
				}
				summary.Created++
				appendItem(SyncItemOutcome{
					TaskKey:     created.Key,
					ExternalID:  extID,
					ExternalURL: cuTask.URL,
					Title:       created.Title,
					Action:      "created",
				})
				advanceCursor()
				continue
			} else if gErr != nil {
				hadPullError = true
				listHadError = true
				summary.Errors++
				appendItem(SyncItemOutcome{
					ExternalID: extID,
					Title:      cuTask.Name,
					Action:     "error",
					Reason:     sanitizeErrorMessage(gErr, conn.APIToken),
				})
				continue
			}

			// Task already exists in Flowsk: NEVER overwrite local Description or .md docs!
			driftedNow := existing.ExternalContentHash != "" && contentHash != existing.ExternalContentHash
			hashChanged := existing.ExternalContentHash != contentHash
			urlChanged := cuTask.URL != "" && cuTask.URL != existing.ExternalURL

			// Resolve expected Flowsk status using the cached upstream status's own category.
			oldStatusType := lookupStatusType(listStatuses, existing.ExternalStatus)
			expectedFromLastExt := ResolvePullStatus(binding.StatusMapping, existing.ExternalStatus, oldStatusType)
			upstreamStatusChanged := !strings.EqualFold(strings.TrimSpace(cuTask.StatusName), strings.TrimSpace(existing.ExternalStatus))
			localDiverged := existing.ExternalStatus != "" && existing.Status != expectedFromLastExt
			unarchiveRecovery := existing.Status == task.StatusArchived && mappedPullStatus != task.StatusArchived

			// Determine if local Flowsk transition should take precedence over ClickUp in two_way_status mode.
			localStatusModified := false
			if !unarchiveRecovery && binding.SyncDirection == SyncDirectionTwoWayStatus && localDiverged {
				if !upstreamStatusChanged {
					localStatusModified = true
					deferredToPush[existing.ID] = struct{}{}
				} else {
					localNotOlderThanUpstream := !existing.UpdatedAt.Before(cuTask.UpdatedAt)
					localChangedAtOrAfterSync := existing.LastSyncedAt == nil || !existing.UpdatedAt.Before(*existing.LastSyncedAt)
					if localNotOlderThanUpstream && localChangedAtOrAfterSync {
						localStatusModified = true
						deferredToPush[existing.ID] = struct{}{}
					}
				}
			}

			upstreamNewerStatus := unarchiveRecovery ||
				(!localStatusModified &&
					(!localDiverged || upstreamStatusChanged) &&
					mappedPullStatus != existing.Status &&
					(existing.ExternalUpdatedAt == nil || upstreamStatusChanged || cuTask.UpdatedAt.After(*existing.ExternalUpdatedAt)))

			// Guard leased tasks safely against pull-phase mutations held by another actor.
			if existing.ActiveLease != nil && existing.ActiveLease.ExpiresAt.After(now) && existing.ActiveLease.HolderActorID != caller.ActorID {
				if driftedNow || upstreamNewerStatus {
					skippedInPull[existing.ID] = struct{}{}
					summary.Skipped++
					appendItem(SyncItemOutcome{
						TaskKey:     existing.Key,
						ExternalID:  extID,
						ExternalURL: cuTask.URL,
						Title:       existing.Title,
						Action:      "skipped",
						Reason:      fmt.Sprintf("active claim lease held by %s", existing.ActiveLease.HolderHandle),
					})
					advanceCursor()
					continue
				}
			}

			if !driftedNow && !hashChanged && !urlChanged && !upstreamNewerStatus {
				advanceCursor()
				continue
			}

			if dryRun {
				if driftedNow {
					summary.Drifted++
					appendItem(SyncItemOutcome{
						TaskKey:     existing.Key,
						ExternalID:  extID,
						ExternalURL: cuTask.URL,
						Title:       existing.Title,
						Action:      "drifted",
						Reason:      "upstream title or description changed while local specs remain preserved",
					})
				}
				if upstreamNewerStatus {
					if existing.UnresolvedBlockerCount > 0 && (mappedPullStatus == task.StatusInProgress || mappedPullStatus == task.StatusDone) {
						skippedInPull[existing.ID] = struct{}{}
						summary.Skipped++
						appendItem(SyncItemOutcome{
							TaskKey:     existing.Key,
							ExternalID:  extID,
							ExternalURL: cuTask.URL,
							Title:       existing.Title,
							Action:      "skipped",
							Reason:      "task has unresolved upstream Flowsk blockers",
						})
					} else {
						updatedInPull[existing.ID] = struct{}{}
						summary.Updated++
						appendItem(SyncItemOutcome{
							TaskKey:     existing.Key,
							ExternalID:  extID,
							ExternalURL: cuTask.URL,
							Title:       existing.Title,
							Action:      "updated",
							Reason:      fmt.Sprintf("would transition status %s -> %s", existing.Status, mappedPullStatus),
						})
					}
				}
				continue
			}

			if driftedNow {
				driftTrue := true
				syncMetaIn := task.SyncTaskExternalMetadataInput{
					WorkspaceID:             caller.WorkspaceID,
					TaskID:                  existing.ID,
					ExternalProvider:        strPtr(string(binding.Provider)),
					ExternalURL:             nonEmptyStrPtr(cuTask.URL),
					ExternalUpdatedAt:       cuUpdatedPtr,
					LastSyncedAt:            nil,
					ExternalContentHash:     &contentHash,
					ExternalUpstreamDrifted: &driftTrue,
				}
				if !upstreamNewerStatus && !localStatusModified {
					syncMetaIn.ExternalStatus = &cuTask.StatusName
				}
				if _, uErr := s.taskSvc.SyncTaskExternalMetadata(syncCtx, syncMetaIn); uErr != nil {
					if isSafeSkipError(uErr) {
						skippedInPull[existing.ID] = struct{}{}
						summary.Skipped++
						appendItem(SyncItemOutcome{
							TaskKey:     existing.Key,
							ExternalID:  extID,
							ExternalURL: cuTask.URL,
							Title:       existing.Title,
							Action:      "skipped",
							Reason:      sanitizeErrorMessage(uErr, conn.APIToken),
						})
						advanceCursor()
						continue
					}
					hadPullError = true
					listHadError = true
					summary.Errors++
					appendItem(SyncItemOutcome{
						TaskKey:    existing.Key,
						ExternalID: extID,
						Title:      existing.Title,
						Action:     "error",
						Reason:     sanitizeErrorMessage(uErr, conn.APIToken),
					})
					continue
				}
				summary.Drifted++
				appendItem(SyncItemOutcome{
					TaskKey:     existing.Key,
					ExternalID:  extID,
					ExternalURL: cuTask.URL,
					Title:       existing.Title,
					Action:      "drifted",
					Reason:      "upstream prose changed; local description and .md preserved",
				})
				noteBody := fmt.Sprintf(
					"[%s] Upstream ClickUp title or description changed since import (local Flowsk description and .md specs preserved). Upstream task: %s",
					now.Format(time.RFC3339), cuTask.URL,
				)
				if _, cErr := s.taskSvc.AddComment(syncCtx, task.AddCommentInput{
					WorkspaceID: caller.WorkspaceID,
					TaskID:      existing.ID,
					Kind:        task.CommentKindNote,
					Body:        noteBody,
				}); cErr != nil {
					if isSafeSkipError(cErr) {
						skippedInPull[existing.ID] = struct{}{}
						summary.Skipped++
						appendItem(SyncItemOutcome{
							TaskKey:     existing.Key,
							ExternalID:  extID,
							ExternalURL: cuTask.URL,
							Title:       existing.Title,
							Action:      "skipped",
							Reason:      sanitizeErrorMessage(cErr, conn.APIToken),
						})
						advanceCursor()
						continue
					}
					hadPullError = true
					listHadError = true
					summary.Errors++
					appendItem(SyncItemOutcome{
						TaskKey:    existing.Key,
						ExternalID: extID,
						Title:      existing.Title,
						Action:     "error",
						Reason:     sanitizeErrorMessage(cErr, conn.APIToken),
					})
					continue
				}
			}

			if upstreamNewerStatus {
				if _, tErr := s.taskSvc.TransitionTask(syncCtx, task.TransitionTaskInput{
					WorkspaceID:  caller.WorkspaceID,
					TaskID:       existing.ID,
					TargetStatus: mappedPullStatus,
				}); tErr != nil {
					if isSafeSkipError(tErr) {
						skippedInPull[existing.ID] = struct{}{}
						summary.Skipped++
						appendItem(SyncItemOutcome{
							TaskKey:     existing.Key,
							ExternalID:  extID,
							ExternalURL: cuTask.URL,
							Title:       existing.Title,
							Action:      "skipped",
							Reason:      sanitizeErrorMessage(tErr, conn.APIToken),
						})
						advanceCursor()
						continue
					}
					hadPullError = true
					listHadError = true
					summary.Errors++
					appendItem(SyncItemOutcome{
						TaskKey:    existing.Key,
						ExternalID: extID,
						Title:      existing.Title,
						Action:     "error",
						Reason:     sanitizeErrorMessage(tErr, conn.APIToken),
					})
					continue
				}
				updatedInPull[existing.ID] = struct{}{}
				if _, uErr := s.taskSvc.SyncTaskExternalMetadata(syncCtx, task.SyncTaskExternalMetadataInput{
					WorkspaceID:         caller.WorkspaceID,
					TaskID:              existing.ID,
					ExternalProvider:    strPtr(string(binding.Provider)),
					ExternalURL:         nonEmptyStrPtr(cuTask.URL),
					ExternalStatus:      &cuTask.StatusName,
					ExternalUpdatedAt:   cuUpdatedPtr,
					LastSyncedAt:        nil,
					ExternalContentHash: &contentHash,
				}); uErr != nil {
					if isSafeSkipError(uErr) {
						skippedInPull[existing.ID] = struct{}{}
						summary.Skipped++
						appendItem(SyncItemOutcome{
							TaskKey:     existing.Key,
							ExternalID:  extID,
							ExternalURL: cuTask.URL,
							Title:       existing.Title,
							Action:      "skipped",
							Reason:      sanitizeErrorMessage(uErr, conn.APIToken),
						})
						advanceCursor()
						continue
					}
					hadPullError = true
					listHadError = true
					summary.Errors++
					appendItem(SyncItemOutcome{
						TaskKey:    existing.Key,
						ExternalID: extID,
						Title:      existing.Title,
						Action:     "error",
						Reason:     sanitizeErrorMessage(uErr, conn.APIToken),
					})
					continue
				}
				summary.Updated++
				reason := fmt.Sprintf("transitioned status %s -> %s from ClickUp", existing.Status, mappedPullStatus)
				if unarchiveRecovery {
					reason = fmt.Sprintf("restored unarchived ClickUp task (%s -> %s)", existing.Status, mappedPullStatus)
				}
				appendItem(SyncItemOutcome{
					TaskKey:     existing.Key,
					ExternalID:  extID,
					ExternalURL: cuTask.URL,
					Title:       existing.Title,
					Action:      "updated",
					Reason:      reason,
				})
			} else if !driftedNow && (hashChanged || urlChanged) && !localStatusModified {
				if _, uErr := s.taskSvc.SyncTaskExternalMetadata(syncCtx, task.SyncTaskExternalMetadataInput{
					WorkspaceID:         caller.WorkspaceID,
					TaskID:              existing.ID,
					ExternalProvider:    strPtr(string(binding.Provider)),
					ExternalURL:         nonEmptyStrPtr(cuTask.URL),
					ExternalUpdatedAt:   cuUpdatedPtr,
					LastSyncedAt:        nil,
					ExternalContentHash: &contentHash,
				}); uErr != nil {
					if isSafeSkipError(uErr) {
						skippedInPull[existing.ID] = struct{}{}
						summary.Skipped++
						appendItem(SyncItemOutcome{
							TaskKey:     existing.Key,
							ExternalID:  extID,
							ExternalURL: cuTask.URL,
							Title:       existing.Title,
							Action:      "skipped",
							Reason:      sanitizeErrorMessage(uErr, conn.APIToken),
						})
						advanceCursor()
						continue
					}
					hadPullError = true
					listHadError = true
					summary.Errors++
					appendItem(SyncItemOutcome{
						TaskKey:    existing.Key,
						ExternalID: extID,
						Title:      existing.Title,
						Action:     "error",
						Reason:     sanitizeErrorMessage(uErr, conn.APIToken),
					})
					continue
				}
			}

			advanceCursor()
		}

		nextState.KnownLists[lst.ID] = lst.Name
		if !listHadError && listMaxCursor > nextState.ListCursors[lst.ID] {
			nextState.ListCursors[lst.ID] = listMaxCursor
		}
	}

	// 1b. AUTO-ARCHIVE RECONCILIATION (Upstream archived lists/sprints & individually archived tasks)
	if binding.AutoArchiveUpstream {
		archHadErr := s.reconcileArchivedUpstream(
			syncCtx,
			ctx,
			caller,
			binding,
			conn,
			client,
			creds,
			scope,
			activeLists,
			archivedLists,
			activeSet,
			observedActiveExtIDs,
			&nextState,
			archivedInPull,
			&summary,
			appendItem,
			dryRun,
			now,
		)
		if archHadErr {
			hadPullError = true
		}
	}

	persistCursor := maxCursorMS
	if hadPullError {
		persistCursor = binding.LastCursorMS
	}

	// 2. PUSH PHASE (Flowsk -> ClickUp Status Only, strictly when TWO_WAY_STATUS is enabled)
	if binding.SyncDirection == SyncDirectionTwoWayStatus && len(activeLists) > 0 {
		projBindings, bErr := s.repo.ListBindings(ctx, caller.WorkspaceID, &binding.ProjectID)
		if bErr != nil {
			cleanErr := sanitizeErrorMessage(bErr, conn.APIToken)
			persistSyncState(persistCursor, nextState, SyncStatusError, nil, cleanErr)
			return SyncRunSummary{}, bErr
		}
		providerBindingCount := 0
		for _, pb := range projBindings {
			if pb.Provider == binding.Provider {
				providerBindingCount++
			}
		}
		var listTaskIDs map[string]struct{}
		listTaskIDsLoaded := false
		if providerBindingCount > 1 && binding.IncludeClosed && !binding.OnlyAssignedToMe {
			allListsZeroCursor := true
			for _, lst := range activeLists {
				if binding.SyncState.ListCursors[lst.ID] > 0 || (scope == BindingScopeList && len(binding.SyncState.ListCursors) == 0 && binding.LastCursorMS > 0) {
					allListsZeroCursor = false
					break
				}
			}
			if allListsZeroCursor {
				listTaskIDs = make(map[string]struct{}, len(fetchedByExtID))
				for extID := range fetchedByExtID {
					listTaskIDs[extID] = struct{}{}
				}
				listTaskIDsLoaded = true
			}
		}

		linkedTasks, lErr := s.taskSvc.ListTasksByExternalProvider(syncCtx, caller.WorkspaceID, binding.ProjectID, string(binding.Provider))
		if lErr != nil {
			cleanErr := sanitizeErrorMessage(lErr, conn.APIToken)
			persistSyncState(persistCursor, nextState, SyncStatusError, nil, cleanErr)
			return SyncRunSummary{}, lErr
		}
		for _, localTask := range linkedTasks {
			rawUpstreamID, ok := extractRawUpstreamID(binding.Provider, localTask.ExternalID)
			if !ok {
				continue
			}
			if _, skipped := skippedInPull[localTask.ID]; skipped {
				continue
			}
			if _, archivedNow := archivedInPull[localTask.ID]; archivedNow {
				continue
			}
			if localTask.Status == task.StatusArchived && strings.TrimSpace(binding.StatusMapping.PushMap[string(task.StatusArchived)]) == "" {
				continue
			}
			// Do not bounce an item whose status was just created/updated from ClickUp in Pull Phase.
			if _, pulled := updatedInPull[localTask.ID]; pulled {
				if _, deferred := deferredToPush[localTask.ID]; !deferred {
					continue
				}
			}

			taskStatuses := statusesByListID[nextState.TaskLists[localTask.ExternalID]]
			if len(taskStatuses) == 0 {
				taskStatuses = fallbackStatuses
			}

			// Skip when Flowsk's canonical status still equals the mapped cached upstream status.
			if localTask.ExternalStatus != "" {
				extStatusType := lookupStatusType(taskStatuses, localTask.ExternalStatus)
				if localTask.Status == ResolvePullStatus(binding.StatusMapping, localTask.ExternalStatus, extStatusType) {
					continue
				}
			}

			// Determine most recent known upstream modification time and enforce local recency.
			upstreamUpdatedAt := localTask.ExternalUpdatedAt
			if fetched, inFetched := fetchedByExtID[localTask.ExternalID]; inFetched && !fetched.UpdatedAt.IsZero() {
				fetchedAt := fetched.UpdatedAt.UTC()
				if upstreamUpdatedAt == nil || fetchedAt.After(*upstreamUpdatedAt) {
					upstreamUpdatedAt = &fetchedAt
				}
			}
			if _, deferred := deferredToPush[localTask.ID]; !deferred {
				if localTask.LastSyncedAt != nil && localTask.UpdatedAt.Before(*localTask.LastSyncedAt) {
					continue
				}
				if upstreamUpdatedAt != nil && localTask.UpdatedAt.Before(*upstreamUpdatedAt) {
					continue
				}
			}

			// Isolate multi-binding projects so one binding never pushes another binding's tasks.
			if providerBindingCount > 1 {
				if _, inFetched := fetchedByExtID[localTask.ExternalID]; !inFetched {
					recordedLID, hasRecorded := nextState.TaskLists[localTask.ExternalID]
					if hasRecorded {
						if _, inActive := activeSet[recordedLID]; !inActive {
							continue
						}
					} else {
						if !listTaskIDsLoaded {
							listTaskIDs = make(map[string]struct{}, len(fetchedByExtID))
							for extID := range fetchedByExtID {
								listTaskIDs[extID] = struct{}{}
							}
							for _, lst := range activeLists {
								fullListTasks, fErr := client.ListTasks(ctx, creds, ListTasksOptions{
									ListID:        lst.ID,
									IncludeClosed: true,
									Subtasks:      true,
									Archived:      false,
								})
								if fErr != nil {
									cleanErr := sanitizeErrorMessage(fErr, conn.APIToken)
									persistSyncState(persistCursor, nextState, SyncStatusError, nil, cleanErr)
									return SyncRunSummary{}, fErr
								}
								for _, ft := range fullListTasks {
									if id := formatFlowskExternalID(binding.Provider, ft.ID); id != "" {
										listTaskIDs[id] = struct{}{}
									}
								}
							}
							listTaskIDsLoaded = true
						}
						if _, belongsToList := listTaskIDs[localTask.ExternalID]; !belongsToList {
							continue
						}
					}
				}
			}

			targetStatus := ResolvePushStatus(binding.StatusMapping, taskStatuses, localTask.Status)
			if targetStatus == "" {
				summary.Skipped++
				appendItem(SyncItemOutcome{
					TaskKey:     localTask.Key,
					ExternalID:  localTask.ExternalID,
					ExternalURL: localTask.ExternalURL,
					Title:       localTask.Title,
					Action:      "skipped",
					Reason:      fmt.Sprintf("no upstream status mapping for Flowsk status %q", localTask.Status),
				})
				continue
			}
			if strings.EqualFold(targetStatus, strings.TrimSpace(localTask.ExternalStatus)) {
				continue
			}

			// Skip safely if held by another actor's ClaimLease or blocked when target upstream is closed.
			if localTask.ActiveLease != nil && localTask.ActiveLease.ExpiresAt.After(now) && localTask.ActiveLease.HolderActorID != caller.ActorID {
				summary.Skipped++
				appendItem(SyncItemOutcome{
					TaskKey:     localTask.Key,
					ExternalID:  localTask.ExternalID,
					ExternalURL: localTask.ExternalURL,
					Title:       localTask.Title,
					Action:      "skipped",
					Reason:      fmt.Sprintf("active claim lease held by %s", localTask.ActiveLease.HolderHandle),
				})
				continue
			}
			if localTask.Status != task.StatusDone && localTask.UnresolvedBlockerCount > 0 && isClosedTarget(taskStatuses, targetStatus) {
				summary.Skipped++
				appendItem(SyncItemOutcome{
					TaskKey:     localTask.Key,
					ExternalID:  localTask.ExternalID,
					ExternalURL: localTask.ExternalURL,
					Title:       localTask.Title,
					Action:      "skipped",
					Reason:      "task has unresolved upstream Flowsk blockers",
				})
				continue
			}

			if dryRun {
				summary.Pushed++
				appendItem(SyncItemOutcome{
					TaskKey:     localTask.Key,
					ExternalID:  localTask.ExternalID,
					ExternalURL: localTask.ExternalURL,
					Title:       localTask.Title,
					Action:      "pushed",
					Reason:      fmt.Sprintf("would update ClickUp status %q -> %q", localTask.ExternalStatus, targetStatus),
				})
				continue
			}

			if pErr := client.UpdateTaskStatus(ctx, creds, rawUpstreamID, targetStatus); pErr != nil {
				summary.Errors++
				appendItem(SyncItemOutcome{
					TaskKey:    localTask.Key,
					ExternalID: localTask.ExternalID,
					Title:      localTask.Title,
					Action:     "error",
					Reason:     sanitizeErrorMessage(pErr, conn.APIToken),
				})
				continue
			}

			pushAt := time.Now().UTC()
			if _, uErr := s.taskSvc.SyncTaskExternalMetadata(syncCtx, task.SyncTaskExternalMetadataInput{
				WorkspaceID:       caller.WorkspaceID,
				TaskID:            localTask.ID,
				ExternalStatus:    &targetStatus,
				ExternalUpdatedAt: &pushAt,
				LastSyncedAt:      nil,
			}); uErr != nil {
				if isSafeSkipError(uErr) {
					summary.Skipped++
					appendItem(SyncItemOutcome{
						TaskKey:     localTask.Key,
						ExternalID:  localTask.ExternalID,
						ExternalURL: localTask.ExternalURL,
						Title:       localTask.Title,
						Action:      "skipped",
						Reason:      sanitizeErrorMessage(uErr, conn.APIToken),
					})
					continue
				}
				summary.Errors++
				appendItem(SyncItemOutcome{
					TaskKey:    localTask.Key,
					ExternalID: localTask.ExternalID,
					Title:      localTask.Title,
					Action:     "error",
					Reason:     sanitizeErrorMessage(uErr, conn.APIToken),
				})
				continue
			}
			summary.Pushed++
			appendItem(SyncItemOutcome{
				TaskKey:     localTask.Key,
				ExternalID:  localTask.ExternalID,
				ExternalURL: localTask.ExternalURL,
				Title:       localTask.Title,
				Action:      "pushed",
				Reason:      fmt.Sprintf("updated ClickUp status %q -> %q", localTask.ExternalStatus, targetStatus),
			})
		}
	}

	// 3. QUESTION REPLY SYNC PHASE (Read-only discussion pull for submitted external threads)
	if !dryRun && s.questionSvc != nil {
		summary.QuestionRepliesSynced = s.syncBindingQuestionReplies(ctx, caller.WorkspaceID, binding, conn, client, creds)
	}

	summary.CompletedAt = time.Now().UTC()
	runStatus := SyncStatusOK
	errMsg := ""
	if summary.Errors > 0 {
		runStatus = SyncStatusError
		errMsg = fmt.Sprintf("%d item(s) encountered synchronization errors", summary.Errors)
	}
	persistSyncState(persistCursor, nextState, runStatus, &summary, errMsg)
	return summary, nil
}

func ensureBindingSyncStateMaps(st *BindingSyncState) {
	if st.ListCursors == nil {
		st.ListCursors = make(map[string]int64)
	}
	if st.ArchivedListCursors == nil {
		st.ArchivedListCursors = make(map[string]int64)
	}
	if st.KnownLists == nil {
		st.KnownLists = make(map[string]string)
	}
	if st.TaskLists == nil {
		st.TaskLists = make(map[string]string)
	}
}

func computeCursorGT(cursorMS int64) int64 {
	if cursorMS <= 0 {
		return 0
	}
	if cursorMS > cursorOverlapSkewMS {
		return cursorMS - cursorOverlapSkewMS
	}
	return 1
}

func resolveBindingTargetLists(
	ctx context.Context,
	client Client,
	creds Credentials,
	binding ProjectBinding,
	scope BindingScope,
) ([]ExternalList, []ExternalList, error) {
	if scope == BindingScopeFolder {
		activeLists, err := client.ListFolderLists(ctx, creds, binding.ExternalFolderID, false)
		if err != nil {
			return nil, nil, err
		}
		var archivedLists []ExternalList
		if binding.AutoArchiveUpstream {
			arch, aErr := client.ListFolderLists(ctx, creds, binding.ExternalFolderID, true)
			if aErr != nil {
				if !errors.Is(aErr, errs.ErrNotFound) && !errors.Is(aErr, errs.ErrPermissionDenied) {
					return nil, nil, aErr
				}
			} else {
				archivedLists = arch
			}
		}
		return activeLists, archivedLists, nil
	}

	listMeta, err := client.GetList(ctx, creds, binding.ExternalListID)
	if err != nil {
		return nil, nil, err
	}
	if listMeta.Archived {
		return nil, []ExternalList{listMeta}, nil
	}
	return []ExternalList{listMeta}, nil, nil
}

func (s *ServiceImpl) reconcileArchivedUpstream(
	syncCtx context.Context,
	ctx context.Context,
	caller authctx.Identity,
	binding ProjectBinding,
	conn Connection,
	client Client,
	creds Credentials,
	scope BindingScope,
	activeLists []ExternalList,
	archivedLists []ExternalList,
	activeSet map[string]struct{},
	observedActiveExtIDs map[string]struct{},
	nextState *BindingSyncState,
	archivedInPull map[uuid.UUID]struct{},
	summary *SyncRunSummary,
	appendItem func(SyncItemOutcome),
	dryRun bool,
	now time.Time,
) bool {
	hadErr := false
	archiveReasons := make(map[string]string)

	archivedListLabels := make(map[string]string, len(archivedLists)+len(binding.SyncState.KnownLists))
	for _, al := range archivedLists {
		if strings.TrimSpace(al.ID) != "" {
			archivedListLabels[al.ID] = al.Name
		}
	}
	for lid, name := range binding.SyncState.KnownLists {
		if _, isActive := activeSet[lid]; !isActive {
			if _, already := archivedListLabels[lid]; !already {
				archivedListLabels[lid] = name
			}
		}
	}

	// 1. Archive tasks belonging to archived or removed folder lists (unless rolled over to an active list).
	for extID, recordedListID := range nextState.TaskLists {
		if _, activeNow := observedActiveExtIDs[extID]; activeNow {
			continue
		}
		if label, isArchivedList := archivedListLabels[recordedListID]; isArchivedList {
			archiveReasons[extID] = fmt.Sprintf("archived ClickUp list %q", firstNonEmptyLabel(label, recordedListID))
		}
	}

	// Legacy single-list fallback: archive imported tasks when the bound list itself is archived
	// even if sync_state_json was empty prior to this migration.
	if scope == BindingScopeList && len(archivedLists) > 0 && len(activeLists) == 0 {
		projBindings, bErr := s.repo.ListBindings(ctx, caller.WorkspaceID, &binding.ProjectID)
		if bErr == nil {
			providerBindingCount := 0
			for _, pb := range projBindings {
				if pb.Provider == binding.Provider {
					providerBindingCount++
				}
			}
			linkedTasks, lErr := s.taskSvc.ListTasksByExternalProvider(syncCtx, caller.WorkspaceID, binding.ProjectID, string(binding.Provider))
			if lErr == nil {
				label := firstNonEmptyLabel(archivedLists[0].Name, archivedLists[0].ID)
				for _, lt := range linkedTasks {
					recLID := nextState.TaskLists[lt.ExternalID]
					if recLID == binding.ExternalListID || (recLID == "" && providerBindingCount <= 1) {
						archiveReasons[lt.ExternalID] = fmt.Sprintf("archived ClickUp list %q", label)
						if recLID == "" {
							nextState.TaskLists[lt.ExternalID] = binding.ExternalListID
						}
					}
				}
			}
		}
	}

	// 2. Archive tasks explicitly archived inside active lists (`GET /list/{id}/task?archived=true`).
	for _, lst := range activeLists {
		archCursor := nextState.ArchivedListCursors[lst.ID]
		archTasks, aErr := client.ListTasks(ctx, creds, ListTasksOptions{
			ListID:        lst.ID,
			IncludeClosed: true,
			Subtasks:      true,
			DateUpdatedGT: computeCursorGT(archCursor),
			Archived:      true,
		})
		if aErr != nil {
			hadErr = true
			summary.Errors++
			appendItem(SyncItemOutcome{
				Title:  lst.Name,
				Action: "error",
				Reason: sanitizeErrorMessage(aErr, conn.APIToken),
			})
			continue
		}
		archMax := archCursor
		for _, at := range archTasks {
			extID := formatFlowskExternalID(binding.Provider, at.ID)
			if extID == "" {
				continue
			}
			if _, activeNow := observedActiveExtIDs[extID]; !activeNow {
				archiveReasons[extID] = fmt.Sprintf("archived in ClickUp list %q", firstNonEmptyLabel(lst.Name, lst.ID))
			}
			if !at.UpdatedAt.IsZero() && at.UpdatedAt.UnixMilli() > archMax {
				archMax = at.UpdatedAt.UnixMilli()
			}
		}
		if archMax > nextState.ArchivedListCursors[lst.ID] {
			nextState.ArchivedListCursors[lst.ID] = archMax
		}
	}

	extIDs := make([]string, 0, len(archiveReasons))
	for extID := range archiveReasons {
		extIDs = append(extIDs, extID)
	}
	sort.Strings(extIDs)

	listStillHasPending := make(map[string]bool)
	for _, extID := range extIDs {
		reason := archiveReasons[extID]
		recordedLID := nextState.TaskLists[extID]

		existing, gErr := s.taskSvc.GetTaskByExternalID(syncCtx, caller.WorkspaceID, binding.ProjectID, extID)
		if errors.Is(gErr, errs.ErrNotFound) {
			delete(nextState.TaskLists, extID)
			continue
		}
		if gErr != nil {
			hadErr = true
			summary.Errors++
			listStillHasPending[recordedLID] = true
			appendItem(SyncItemOutcome{
				ExternalID: extID,
				Action:     "error",
				Reason:     sanitizeErrorMessage(gErr, conn.APIToken),
			})
			continue
		}
		if existing.ExternalProvider != string(binding.Provider) {
			continue
		}
		if existing.Status == task.StatusArchived {
			delete(nextState.TaskLists, extID)
			continue
		}
		if existing.ActiveLease != nil && existing.ActiveLease.ExpiresAt.After(now) && existing.ActiveLease.HolderActorID != caller.ActorID {
			summary.Skipped++
			listStillHasPending[recordedLID] = true
			appendItem(SyncItemOutcome{
				TaskKey:     existing.Key,
				ExternalID:  extID,
				ExternalURL: existing.ExternalURL,
				Title:       existing.Title,
				Action:      "skipped",
				Reason:      fmt.Sprintf("active claim lease held by %s (auto-archive deferred)", existing.ActiveLease.HolderHandle),
			})
			continue
		}
		if dryRun {
			summary.Archived++
			appendItem(SyncItemOutcome{
				TaskKey:     existing.Key,
				ExternalID:  extID,
				ExternalURL: existing.ExternalURL,
				Title:       existing.Title,
				Action:      "archived",
				Reason:      fmt.Sprintf("would archive (%s)", reason),
			})
			continue
		}
		if _, tErr := s.taskSvc.TransitionTask(syncCtx, task.TransitionTaskInput{
			WorkspaceID:  caller.WorkspaceID,
			TaskID:       existing.ID,
			TargetStatus: task.StatusArchived,
		}); tErr != nil {
			if isSafeSkipError(tErr) {
				summary.Skipped++
				listStillHasPending[recordedLID] = true
				appendItem(SyncItemOutcome{
					TaskKey:     existing.Key,
					ExternalID:  extID,
					ExternalURL: existing.ExternalURL,
					Title:       existing.Title,
					Action:      "skipped",
					Reason:      sanitizeErrorMessage(tErr, conn.APIToken),
				})
				continue
			}
			hadErr = true
			summary.Errors++
			listStillHasPending[recordedLID] = true
			appendItem(SyncItemOutcome{
				TaskKey:     existing.Key,
				ExternalID:  extID,
				ExternalURL: existing.ExternalURL,
				Title:       existing.Title,
				Action:      "error",
				Reason:      sanitizeErrorMessage(tErr, conn.APIToken),
			})
			continue
		}
		if _, uErr := s.taskSvc.SyncTaskExternalMetadata(syncCtx, task.SyncTaskExternalMetadataInput{
			WorkspaceID:  caller.WorkspaceID,
			TaskID:       existing.ID,
			LastSyncedAt: nil,
		}); uErr != nil && !isSafeSkipError(uErr) {
			hadErr = true
			summary.Errors++
			appendItem(SyncItemOutcome{
				TaskKey:     existing.Key,
				ExternalID:  extID,
				ExternalURL: existing.ExternalURL,
				Title:       existing.Title,
				Action:      "error",
				Reason:      sanitizeErrorMessage(uErr, conn.APIToken),
			})
			continue
		}
		archivedInPull[existing.ID] = struct{}{}
		delete(nextState.TaskLists, extID)
		summary.Archived++
		appendItem(SyncItemOutcome{
			TaskKey:     existing.Key,
			ExternalID:  extID,
			ExternalURL: existing.ExternalURL,
			Title:       existing.Title,
			Action:      "archived",
			Reason:      reason,
		})
	}

	// Clean up archived list cursors/names once no pending/skipped tasks remain attached.
	for lid := range archivedListLabels {
		if listStillHasPending[lid] {
			continue
		}
		delete(nextState.KnownLists, lid)
		delete(nextState.ListCursors, lid)
		delete(nextState.ArchivedListCursors, lid)
	}
	return hadErr
}

func firstNonEmptyLabel(primary, fallback string) string {
	if t := strings.TrimSpace(primary); t != "" {
		return t
	}
	return strings.TrimSpace(fallback)
}

func lookupStatusType(statuses []ExternalStatusOption, name string) string {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" {
		return ""
	}
	for _, st := range statuses {
		if strings.EqualFold(strings.TrimSpace(st.Name), trimmed) {
			return st.Type
		}
	}
	return ""
}

func isClosedTarget(statuses []ExternalStatusOption, target string) bool {
	for _, st := range statuses {
		if strings.EqualFold(st.Name, target) {
			return strings.EqualFold(st.Type, "closed") || strings.EqualFold(st.Type, "done")
		}
	}
	return strings.EqualFold(target, "complete") || strings.EqualFold(target, "closed") || strings.EqualFold(target, "done")
}

func isSafeSkipError(err error) bool {
	return errors.Is(err, errs.ErrLeaseHeld) || errors.Is(err, errs.ErrPreconditionFailed)
}

func formatFlowskExternalID(provider ProviderKind, rawID string) string {
	trimmed := strings.TrimSpace(rawID)
	if trimmed == "" {
		return ""
	}
	switch provider {
	case ProviderClickUp:
		if strings.HasPrefix(trimmed, "CU-") {
			return trimmed
		}
		return "CU-" + trimmed
	default:
		return trimmed
	}
}

func extractRawUpstreamID(provider ProviderKind, extID string) (string, bool) {
	trimmed := strings.TrimSpace(extID)
	if trimmed == "" {
		return "", false
	}
	switch provider {
	case ProviderClickUp:
		if strings.HasPrefix(trimmed, "CU-") && len(trimmed) > 3 {
			return strings.TrimPrefix(trimmed, "CU-"), true
		}
		return "", false
	default:
		return trimmed, true
	}
}

func sanitizeImportedTags(tags []string) []string {
	if len(tags) == 0 {
		return nil
	}
	out := make([]string, 0, len(tags))
	for _, t := range tags {
		trimmed := strings.TrimSpace(t)
		if trimmed == "" {
			continue
		}
		out = append(out, truncateRunes(trimmed, 64))
	}
	return out
}

func truncateRunes(raw string, maxRunes int) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(trimmed) <= maxRunes {
		return trimmed
	}
	runes := []rune(trimmed)
	return strings.TrimSpace(string(runes[:maxRunes]))
}

func sanitizeErrorMessage(err error, secretToken string) string {
	if err == nil {
		return ""
	}
	msg := err.Error()
	if tok := strings.TrimSpace(secretToken); tok != "" {
		msg = strings.ReplaceAll(msg, tok, "[REDACTED]")
	}
	return msg
}

func strPtr(s string) *string {
	return &s
}

func nonEmptyStrPtr(s string) *string {
	trimmed := strings.TrimSpace(s)
	if trimmed == "" {
		return nil
	}
	return &trimmed
}

func checkContext(ctx context.Context, op string) error {
	if ctx == nil {
		return errs.Validation(op, "context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	return nil
}

func marshalJSON(op string, v any) ([]byte, error) {
	b, err := json.Marshal(v)
	if err != nil {
		return nil, errs.Wrap(errs.ErrValidation, op, "failed to encode JSON payload", err)
	}
	return b, nil
}

func newUUID() uuid.UUID {
	if id, err := uuid.NewV7(); err == nil && id != uuid.Nil {
		return id
	}
	return uuid.New()
}
