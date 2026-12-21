// Package db defines dialect-agnostic database lifecycle contracts, Goose schema
// migration runner interfaces, and fine-grained Dependency Injection connection
// provider interfaces for Flowsk's dual SQLite (`modernc.org/sqlite`) and
// PostgreSQL (`jackc/pgx/v5`) persistence backends.
//
// Dependency Injection Invariants (`ocinsh-go-dependency-injection`):
//   - Transport handlers (ConnectRPC, MCP, CLI) declare local segregated dependency
//     interfaces (for example, `type DataDependencies interface { db.TxManagerProvider; db.TaskRepoProvider }`)
//     embedding ONLY the single-method accessors required by that handler's domain.
//   - Handlers MUST resolve these accessors immediately inside their `New(...)`
//     constructor, pass the concrete resolved `tx.Manager` and domain `Repository`
//     instances into `domain.NewService(...)`, and NEVER leak connection provider
//     interfaces into `internal/domain` or store unresolved providers for request-time lookup.
package db

import (
	"context"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/audit"
	"github.com/mindmain/flowsk/internal/domain/objective"
	"github.com/mindmain/flowsk/internal/domain/project"
	"github.com/mindmain/flowsk/internal/domain/question"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/domain/tracker"
	"github.com/mindmain/flowsk/internal/domain/tx"
	"github.com/mindmain/flowsk/internal/domain/webhook"
	"github.com/mindmain/flowsk/internal/domain/workspace"
)

// Dialect identifies the active relational SQL engine backing a DatabaseAdapter.
type Dialect string

const (
	// DialectSQLite selects the embedded pure-Go `modernc.org/sqlite` engine
	// running in WAL mode on local disk or a shared local/Docker volume.
	DialectSQLite Dialect = "sqlite"

	// DialectPostgres selects the pooled `github.com/jackc/pgx/v5` PostgreSQL engine
	// for networked multi-replica server deployments.
	DialectPostgres Dialect = "postgres"
)

// Valid reports whether d is a supported SQL Dialect.
func (d Dialect) Valid() bool {
	return d == DialectSQLite || d == DialectPostgres
}

// MigrationVersionStatus describes the applied state of a single Goose SQL migration.
type MigrationVersionStatus struct {
	// Version is the numeric Goose migration version (for example, 20261115000001).
	Version int64

	// Name is the descriptive migration filename stem.
	Name string

	// IsApplied reports whether this migration has been applied to the target database.
	IsApplied bool

	// AppliedAt is the UTC timestamp when the migration ran (zero if unapplied).
	AppliedAt time.Time
}

// MigrationRunner wraps Goose (`github.com/pressly/goose/v3`) to apply, roll back,
// and inspect embedded SQL schema migrations deterministically for the active Dialect.
//
// Operational Invariants:
//   - SQLite migrations run under an exclusive advisory volume lock when backed by a
//     shared volume so concurrent processes cannot race during DDL upgrades.
//   - All Goose migrations must be strictly reversible (`-- +goose Up` and `-- +goose Down`).
type MigrationRunner interface {
	// Up applies all pending embedded Goose migrations in ascending version order,
	// returning the final applied schema version.
	Up(ctx context.Context) (currentVersion int64, err error)

	// Down rolls back the single most recently applied Goose migration, returning
	// the resulting schema version.
	Down(ctx context.Context) (currentVersion int64, err error)

	// Status inspects applied vs. pending Goose migrations without mutating schema state,
	// returning a defensive slice of MigrationVersionStatus records.
	Status(ctx context.Context) ([]MigrationVersionStatus, error)
}

// TxManagerProvider is a single-method DI accessor exposing the resolved ACID
// transaction Manager (`tx.Manager`).
type TxManagerProvider interface {
	TxManager() tx.Manager
}

// WorkspaceRepoProvider is a single-method DI accessor exposing the dialect-backed
// `workspace.Repository`.
type WorkspaceRepoProvider interface {
	WorkspaceRepository() workspace.Repository
}

// ProjectRepoProvider is a single-method DI accessor exposing the dialect-backed
// `project.Repository`.
type ProjectRepoProvider interface {
	ProjectRepository() project.Repository
}

// ObjectiveRepoProvider is a single-method DI accessor exposing the dialect-backed
// `objective.Repository`.
type ObjectiveRepoProvider interface {
	ObjectiveRepository() objective.Repository
}

// TaskRepoProvider is a single-method DI accessor exposing the dialect-backed
// `task.Repository`.
type TaskRepoProvider interface {
	TaskRepository() task.Repository
}

// AuditRepoProvider is a single-method DI accessor exposing the dialect-backed
// `audit.Repository`.
type AuditRepoProvider interface {
	AuditRepository() audit.Repository
}

// QuestionRepoProvider is a single-method DI accessor exposing the dialect-backed
// `question.Repository`.
type QuestionRepoProvider interface {
	QuestionRepository() question.Repository
}

// TrackerRepoProvider is a single-method DI accessor exposing the dialect-backed
// `tracker.Repository`.
type TrackerRepoProvider interface {
	TrackerRepository() tracker.Repository
}

// WebhookRepoProvider is a single-method DI accessor exposing the dialect-backed
// `webhook.Repository`.
type WebhookRepoProvider interface {
	WebhookRepository() webhook.Repository
}

// CommitHookSetter is an optional adapter capability allowing runtime wiring of
// a transactional `tx.TxCommitHook` (such as the outbound webhook outbox hook).
type CommitHookSetter interface {
	// SetCommitHook registers hook (or clears it when nil) for subsequent audited transactions.
	SetCommitHook(hook tx.TxCommitHook)
}

// InstanceMetadata holds the permanent immutable UUID of a Flowsk database node
// together with optional provenance metadata from the most recent peer sync import.
type InstanceMetadata struct {
	// InstanceID is the permanent immutable UUID identifying this Flowsk database instance.
	InstanceID uuid.UUID

	// LastSyncedFromInstanceID is the optional UUID of the source peer instance from the latest sync import.
	LastSyncedFromInstanceID *uuid.UUID

	// LastSyncedAt is the optional UTC timestamp recording when the latest sync import completed.
	LastSyncedAt *time.Time

	// CreatedAt is the UTC timestamp when this instance identity was minted.
	CreatedAt time.Time

	// UpdatedAt is the UTC timestamp of the most recent instance metadata update.
	UpdatedAt time.Time
}

// InstanceRepository manages the permanent singleton `instance_metadata` identity
// and peer-sync tracking fields for either SQLite or PostgreSQL.
type InstanceRepository interface {
	// EnsureInstanceID idempotently returns the singleton instance metadata, atomically
	// minting a permanent UUIDv7 on first initialization without ever overwriting an
	// existing instance_id across concurrent startups or restarts.
	EnsureInstanceID(ctx context.Context) (InstanceMetadata, error)

	// GetInstanceMetadata retrieves the singleton instance metadata row, returning
	// errs.ErrNotFound if EnsureInstanceID has not yet initialized it.
	GetInstanceMetadata(ctx context.Context) (InstanceMetadata, error)

	// RecordSyncMetadata updates the last peer sync provenance (sourceInstanceID and
	// syncedAt) inside an optional enclosing transaction scope without ever modifying
	// the permanent instance_id.
	RecordSyncMetadata(ctx context.Context, scope tx.Scope, sourceInstanceID uuid.UUID, syncedAt time.Time) (InstanceMetadata, error)
}

// InstanceRepoProvider is a single-method DI accessor exposing the dialect-backed
// `InstanceRepository`.
type InstanceRepoProvider interface {
	InstanceRepository() InstanceRepository
}

// MigrationRunnerProvider is a single-method DI accessor exposing the dialect-specific
// Goose `MigrationRunner`.
type MigrationRunnerProvider interface {
	Migrations() MigrationRunner
}

// TaskSearchMatch represents a single active task hit returned by an adapter-backed
// full-text search query, pairing the matched task UUID with a normalized relevance
// score where higher positive values indicate stronger matches.
type TaskSearchMatch struct {
	// TaskID is the UUID of the matching active task.
	TaskID uuid.UUID

	// Score is the relevance rank score (higher positive values rank first).
	Score float64
}

// TaskFullTextSearcher is an optional repository extension interface for database
// backends that support native full-text search and relevance ranking (for example,
// SQLite FTS5 with weighted BM25 scoring).
type TaskFullTextSearcher interface {
	// SearchTasksFullText searches active tasks within workspaceID (optionally
	// restricted to projectID) for all non-empty tokens in terms, returning matches
	// ordered from most relevant to least relevant up to limit results.
	SearchTasksFullText(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, terms []string, limit int) ([]TaskSearchMatch, error)
}

// QuestionSearchMatch represents a single active question hit returned by a
// native full-text search query, pairing its UUID with a positive relevance score.
type QuestionSearchMatch struct {
	// QuestionID is the UUID of the matching active question.
	QuestionID uuid.UUID

	// Score is the relevance rank score (higher positive values rank first).
	Score float64
}

// QuestionFullTextSearcher is an optional repository extension interface for
// database backends providing native full-text search and ranking over questions
// (SQLite FTS5 BM25 or PostgreSQL GIN tsvector).
type QuestionFullTextSearcher interface {
	// SearchQuestionsFullText searches active questions within workspaceID (optionally
	// restricted to projectID) for all non-empty tokens in terms, returning matches
	// ordered from most relevant to least relevant up to limit results.
	SearchQuestionsFullText(ctx context.Context, workspaceID uuid.UUID, projectID *uuid.UUID, terms []string, limit int) ([]QuestionSearchMatch, error)
}

// DatabaseConnection composes the fine-grained repository and transaction manager
// provider interfaces for bootstrap wiring, while individual transport handlers
// embed ONLY the narrow single-method provider interfaces they actually consume.
type DatabaseConnection interface {
	TxManagerProvider
	WorkspaceRepoProvider
	ProjectRepoProvider
	ObjectiveRepoProvider
	TaskRepoProvider
	AuditRepoProvider
	QuestionRepoProvider
	TrackerRepoProvider
	WebhookRepoProvider
	InstanceRepoProvider
	MigrationRunnerProvider
}

// DatabaseAdapter manages the full connection pool lifecycle, health probes,
// schema migrations, transaction management, and sqlc repository provisioning
// for either SQLite or PostgreSQL.
type DatabaseAdapter interface {
	DatabaseConnection

	// Dialect returns DialectSQLite or DialectPostgres for diagnostics and telemetry.
	Dialect() Dialect

	// Ping verifies live connectivity and write/read health against the underlying database.
	Ping(ctx context.Context) error

	// Close gracefully drains in-flight transactions, checkpoints WAL if applicable,
	// and releases all underlying database connections.
	Close() error
}
