// Package cli implements the Cobra + Viper command-line tree powering the
// unified flowsk binary for both human developers and autonomous AI agents.
//
// Architectural Invariants:
//  1. Segregated Dual-Mode Client Contracts: Every command resolves fine-grained
//     client interfaces in its constructor so cmd/flowsk/main.go can wire either
//     Local Embedded SQLite services or Remote ConnectRPC clients transparently
//     without importing database drivers into internal/cli.
//  2. First-Class Terminal UX & Token-Frugal Output: Interactive terminals
//     receive aligned tables, Kanban columns, and goal progress bars (--format human,
//     auto-selected on TTYs), while autonomous AI agents receive single-line
//     symbolic encodings (--format compact, tsv, jsonl) bounded by --max-tokens.
//  3. Strict Client-Only Local Path Isolation: Only client-side CLI commands
//     (specifically project link, project unlink, project where, and implicit
//     working-directory project resolution) interact with LocalPathRegistry
//     (~/.flowsk/local_paths.json). Flowsk NEVER writes metadata files
//     inside a user's Git repository and NEVER transmits host filesystem paths
//     to any server.
package cli

import (
	"context"
	"errors"
	"io"
	"time"

	"github.com/mindmain/flowsk/internal/config"
	"github.com/mindmain/flowsk/internal/transport/mcp"
)

// ErrNotImplemented is the canonical sentinel error returned when an optional
// or unconfigured CLI dependency port has not been wired.
var ErrNotImplemented = errors.New("not implemented: interface skeleton only")

// ServeConfig captures validated daemon parameters for `flowsk serve`.
type ServeConfig struct {
	// ListenAddr is the TCP listen address (for example, "127.0.0.1:8080").
	ListenAddr string `json:"listen_addr"`

	// DBDriver selects the persistence engine ("sqlite" or "postgres").
	DBDriver string `json:"db_driver"`

	// DBDSN holds the SQLite file path or PostgreSQL connection URI.
	DBDSN string `json:"db_dsn"`

	// VolumeDir specifies the shared directory used for advisory locks and snapshots.
	VolumeDir string `json:"volume_dir"`

	// AutoMigrate controls whether pending Goose migrations execute on startup.
	AutoMigrate bool `json:"auto_migrate"`

	// EnableUI mounts the embedded Angular Web UI SPA and `/api/ui-config` bootstrap route.
	EnableUI bool `json:"enable_ui,omitempty"`

	// EnableProfileSwitcher enables loopback-only dynamic switching between
	// `~/.flowsk/config.yaml` profiles (`flowsk ui` only; strictly disabled on `flowsk serve`).
	EnableProfileSwitcher bool `json:"enable_profile_switcher,omitempty"`

	// UIWorkspace seeds the initial default workspace slug/UUID for the Web UI bootstrap endpoint.
	UIWorkspace string `json:"ui_workspace,omitempty"`

	// UIProject seeds the initial focused project key/slug/UUID for the Web UI bootstrap endpoint.
	UIProject string `json:"ui_project,omitempty"`

	// UIBranch seeds the initial active feature Git branch for the Web UI bootstrap endpoint.
	UIBranch string `json:"ui_branch,omitempty"`

	// UIActor seeds the default operator handle for the Web UI bootstrap endpoint.
	UIActor string `json:"ui_actor,omitempty"`

	// OnListen is an optional callback invoked with the bound TCP `host:port` once listening starts.
	OnListen func(boundAddr string) `json:"-"`
}

// LocalProjectBinding represents a strictly client-local mapping stored in
// ~/.flowsk/local_paths.json associating a host directory on one
// developer's workstation (e.g., Mario's ~/Desktop/app vs Paolo's
// ~/Downloads/app) with a remote logical (WorkspaceID, ProjectID) pair.
type LocalProjectBinding struct {
	// LocalDir is the cleaned absolute directory path on THIS client machine only.
	LocalDir string `json:"local_dir"`

	// WorkspaceID identifies the bound workspace slug or UUID.
	WorkspaceID string `json:"workspace_id"`

	// ProjectID identifies the bound logical project key, slug, or UUID.
	ProjectID string `json:"project_id"`

	// ProjectKey holds an optional uppercase task-key prefix (for example, "CORE").
	ProjectKey string `json:"project_key,omitempty"`

	// GitCommonDir caches the shared local `.git` common directory when LocalDir
	// belongs to a Git checkout or worktree on this machine.
	GitCommonDir string `json:"git_common_dir,omitempty"`

	// GitRelPath caches LocalDir relative to its enclosing Git worktree root
	// (empty for root checkouts; e.g., "apps/web" for sub-projects).
	GitRelPath string `json:"git_rel_path,omitempty"`

	// LinkedAt records the UTC timestamp when the local folder binding was saved.
	LinkedAt time.Time `json:"linked_at"`
}

// UnlinkResultView summarizes local directory bindings removed on the client.
type UnlinkResultView struct {
	// WorkspaceID identifies the workspace filter when --all was used.
	WorkspaceID string `json:"workspace_id,omitempty"`

	// ProjectID identifies the project filter when --all was used.
	ProjectID string `json:"project_id,omitempty"`

	// RemovedDirs lists client-local directories removed from local_paths.json.
	RemovedDirs []string `json:"removed_dirs"`

	// Count is the number of local bindings removed.
	Count int `json:"count"`
}

// CreateWorkspaceInput carries parameters for `flowsk workspace create`.
type CreateWorkspaceInput struct {
	// Slug is the unique URL/CLI-safe workspace identifier.
	Slug string `json:"slug"`

	// Name is the human-readable workspace display name.
	Name string `json:"name"`

	// Description summarizes the purpose of the workspace.
	Description string `json:"description,omitempty"`

	// Actor identifies the human or agent principal creating the workspace.
	Actor string `json:"actor,omitempty"`
}

// ListWorkspacesInput carries pagination parameters for `flowsk workspace list`.
type ListWorkspacesInput struct {
	// Limit bounds the maximum number of workspaces returned.
	Limit int `json:"limit"`

	// Cursor holds an opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
}

// WorkspaceView represents a tenant workspace rendered by the CLI.
type WorkspaceView struct {
	// ID is the immutable workspace UUID or canonical identifier.
	ID string `json:"id"`

	// Slug is the unique workspace slug.
	Slug string `json:"slug"`

	// Name is the human-readable display title.
	Name string `json:"name"`

	// Description summarizes the workspace scope.
	Description string `json:"description,omitempty"`

	// DefaultLeaseTTLSeconds configures the default task claim lease duration in seconds.
	DefaultLeaseTTLSeconds int64 `json:"default_lease_ttl_seconds,omitempty"`

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`

	// UpdatedAt is the UTC last-modified timestamp.
	UpdatedAt time.Time `json:"updated_at"`
}

// WorkspaceListResult wraps paginated workspaces for `flowsk workspace list`.
type WorkspaceListResult struct {
	// Items contains the returned workspace projections.
	Items []WorkspaceView `json:"items"`

	// NextCursor holds the continuation token when more rows remain.
	NextCursor string `json:"next_cursor,omitempty"`
}

// WorkspaceUseView reports a persisted default workspace update in config.yaml.
type WorkspaceUseView struct {
	// Workspace is the newly persisted default workspace slug or UUID.
	Workspace string `json:"workspace"`

	// ConfigFile is the user-scoped config.yaml file path updated on disk.
	ConfigFile string `json:"config_file"`
}

// RegisterActorInput carries parameters for `flowsk workspace actor register`.
type RegisterActorInput struct {
	// Workspace identifies the target tenant workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Handle is the workspace-unique actor handle (e.g., "mario", "claude-arch").
	Handle string `json:"handle"`

	// DisplayName is the optional human-friendly actor label.
	DisplayName string `json:"display_name,omitempty"`

	// Kind classifies the actor ("human", "agent", or "ci").
	Kind string `json:"kind"`

	// Model records the underlying LLM identifier when Kind is "agent".
	Model string `json:"model,omitempty"`

	// Role records an operational role or RBAC hint.
	Role string `json:"role,omitempty"`
}

// ListActorsInput carries filtering and pagination options for `flowsk workspace actor list`.
type ListActorsInput struct {
	// Workspace identifies the target workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Kind optionally filters actors by category ("human", "agent", "ci").
	Kind string `json:"kind,omitempty"`

	// Limit caps the maximum number of actors returned.
	Limit int `json:"limit"`

	// Cursor holds an opaque pagination token.
	Cursor string `json:"cursor,omitempty"`
}

// ActorView represents a registered human, AI agent, or CI actor within a workspace.
type ActorView struct {
	// ID is the immutable actor UUID or identifier.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// Handle is the unique actor handle.
	Handle string `json:"handle"`

	// DisplayName is the display name of the actor.
	DisplayName string `json:"display_name,omitempty"`

	// Kind classifies the actor ("human", "agent", "ci").
	Kind string `json:"kind"`

	// Model identifies the backing LLM model for agent actors.
	Model string `json:"model,omitempty"`

	// Role describes the actor's role in the workspace.
	Role string `json:"role,omitempty"`

	// CreatedAt records when the actor was registered in UTC.
	CreatedAt time.Time `json:"created_at"`
}

// ActorListResult wraps paginated actors for `flowsk workspace actor list`.
type ActorListResult struct {
	// Items holds the matching workspace actors.
	Items []ActorView `json:"items"`

	// NextCursor holds an optional continuation cursor.
	NextCursor string `json:"next_cursor,omitempty"`
}

// CreateProjectInput carries parameters for `flowsk project create`.
// Notice that host filesystem paths are strictly excluded.
type CreateProjectInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Key is the short logical project key prefix (for example, "CORE").
	Key string `json:"key"`

	// Name is the human-readable project display title.
	Name string `json:"name"`

	// Description provides concise architectural context for humans and agents.
	Description string `json:"description,omitempty"`

	// DefaultWorkflow seeds canonical Linear-style workflow states when true.
	DefaultWorkflow bool `json:"default_workflow"`

	// Actor identifies the principal creating the project.
	Actor string `json:"actor,omitempty"`
}

// ListProjectsInput carries filter parameters for `flowsk project list`.
type ListProjectsInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// IncludeArchived includes soft-archived projects when true.
	IncludeArchived bool `json:"include_archived"`

	// Limit bounds returned project rows.
	Limit int `json:"limit"`

	// Cursor holds an opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
}

// UpdateProjectInput carries partial updates for `flowsk project update`.
type UpdateProjectInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the target project UUID, slug, or key.
	Project string `json:"project"`

	// Name updates the project display title when non-nil.
	Name *string `json:"name,omitempty"`

	// Description updates the project summary when non-nil.
	Description *string `json:"description,omitempty"`

	// Actor identifies the principal updating the project.
	Actor string `json:"actor,omitempty"`
}

// ArchiveProjectInput carries parameters for `flowsk project archive`.
type ArchiveProjectInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the target project UUID, slug, or key.
	Project string `json:"project"`

	// Reason records an optional audit explanation for archiving the project.
	Reason string `json:"reason,omitempty"`

	// Actor identifies the principal archiving the project.
	Actor string `json:"actor,omitempty"`
}

// ProjectView represents a logical Flowsk project with zero host path fields.
type ProjectView struct {
	// ID is the immutable project UUID or identifier.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// Slug is the workspace-unique project slug.
	Slug string `json:"slug,omitempty"`

	// Key is the uppercase task key prefix (for example, "CORE").
	Key string `json:"key"`

	// Name is the human-readable project title.
	Name string `json:"name"`

	// Description summarizes the project's purpose.
	Description string `json:"description,omitempty"`

	// Status reflects the lifecycle status ("active", "paused", "archived").
	Status string `json:"status"`

	// HasMarkdownDoc reports whether an extended Markdown document exists for this project.
	HasMarkdownDoc bool `json:"has_markdown_doc,omitempty"`

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`

	// UpdatedAt is the UTC last-modified timestamp.
	UpdatedAt time.Time `json:"updated_at"`
}

// ProjectListResult wraps paginated logical projects for `flowsk project list`.
type ProjectListResult struct {
	// Items contains the returned logical projects.
	Items []ProjectView `json:"items"`

	// NextCursor holds an optional pagination cursor.
	NextCursor string `json:"next_cursor,omitempty"`
}

// CreateStateInput carries parameters for `flowsk project state create`.
type CreateStateInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the owning project UUID, slug, or key.
	Project string `json:"project"`

	// Name is the display label of the workflow state (e.g., "QA Verification").
	Name string `json:"name"`

	// Category maps the state to a canonical lifecycle bucket.
	Category string `json:"category"`

	// Position controls column sort ordering within the project pipeline.
	Position int `json:"position"`

	// Color holds an optional hex color badge (e.g., "#0EA5E9").
	Color string `json:"color,omitempty"`

	// Actor identifies the principal creating the workflow state.
	Actor string `json:"actor,omitempty"`
}

// WorkflowStateView represents a configured workflow column inside a project.
type WorkflowStateView struct {
	// ID is the workflow state identifier.
	ID string `json:"id"`

	// ProjectID identifies the owning project.
	ProjectID string `json:"project_id"`

	// Name is the state display name.
	Name string `json:"name"`

	// Category is the canonical workflow category (backlog, todo, in_progress, review, blocked, done, canceled).
	Category string `json:"category"`

	// Position determines column ordering on boards.
	Position int `json:"position"`

	// Color holds an optional hex color code.
	Color string `json:"color,omitempty"`
}

// CreateLabelInput carries parameters for `flowsk project label create`.
type CreateLabelInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the owning project UUID, slug, or key.
	Project string `json:"project"`

	// Name is the label token (for example, "storage" or "security").
	Name string `json:"name"`

	// Color holds an optional hex badge color.
	Color string `json:"color,omitempty"`

	// Description explains when humans and agents should apply this label.
	Description string `json:"description,omitempty"`

	// Actor identifies the principal creating the label.
	Actor string `json:"actor,omitempty"`
}

// LabelView represents a project classification label.
type LabelView struct {
	// ID is the label identifier.
	ID string `json:"id"`

	// ProjectID identifies the owning project.
	ProjectID string `json:"project_id"`

	// Name is the unique label name within the project.
	Name string `json:"name"`

	// Color holds an optional hex color string.
	Color string `json:"color,omitempty"`

	// Description summarizes label usage.
	Description string `json:"description,omitempty"`
}

// CreateObjectiveInput carries parameters for `flowsk objective create` (`goal create`).
type CreateObjectiveInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the owning project UUID, slug, or key.
	Project string `json:"project"`

	// Title is the concise goal, milestone, or cycle headline.
	Title string `json:"title"`

	// Kind classifies the objective ("goal", "milestone", or "cycle").
	Kind string `json:"kind"`

	// Slug optionally sets the explicit project-scoped URL/SDK slug (derived from Title when empty).
	Slug string `json:"slug,omitempty"`

	// Summary describes measurable outcome context.
	Summary string `json:"summary,omitempty"`

	// SuccessCriteria lists explicit verifiable Definition-of-Done checkpoints.
	SuccessCriteria []string `json:"success_criteria,omitempty"`

	// Priority ranks objective urgency (0..4).
	Priority int `json:"priority"`

	// TargetDate holds an optional YYYY-MM-DD deadline string.
	TargetDate string `json:"target_date,omitempty"`

	// Owner identifies the responsible actor handle.
	Owner string `json:"owner,omitempty"`

	// GitBranch optionally associates this objective with a logical Git branch.
	GitBranch string `json:"git_branch,omitempty"`

	// Actor identifies the principal creating the objective.
	Actor string `json:"actor,omitempty"`
}

// ListObjectivesInput carries filter parameters for `flowsk objective list`.
type ListObjectivesInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the owning project UUID, slug, or key.
	Project string `json:"project"`

	// Kind filters by "goal", "milestone", or "cycle" when non-empty.
	Kind string `json:"kind,omitempty"`

	// Status filters by lifecycle status when non-empty.
	Status string `json:"status,omitempty"`

	// Owner filters by responsible actor handle when non-empty.
	Owner string `json:"owner,omitempty"`

	// GitBranch optionally restricts results to objectives matching a logical feature branch.
	GitBranch string `json:"git_branch,omitempty"`

	// AllBranches disables default feature-branch isolation when true.
	AllBranches bool `json:"all_branches,omitempty"`

	// UnbranchedOnly restricts results to objectives with no assigned Git branch when true.
	UnbranchedOnly bool `json:"unbranched_only,omitempty"`

	// Limit bounds the maximum objectives returned.
	Limit int `json:"limit"`

	// Cursor holds an opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
}

// UpdateObjectiveInput carries partial updates for `flowsk objective update`.
type UpdateObjectiveInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup when Objective is a project-relative key.
	Project string `json:"project,omitempty"`

	// Objective identifies the target objective UUID, key, or slug.
	Objective string `json:"objective"`

	// Title updates the objective title when non-nil.
	Title *string `json:"title,omitempty"`

	// Summary updates the outcome summary when non-nil.
	Summary *string `json:"summary,omitempty"`

	// SuccessCriteria replaces verifiable completion criteria when non-nil.
	SuccessCriteria *[]string `json:"success_criteria,omitempty"`

	// Status updates the lifecycle status when non-nil.
	Status *string `json:"status,omitempty"`

	// Priority updates the priority rank (0..4) when non-nil.
	Priority *int `json:"priority,omitempty"`

	// TargetDate updates the YYYY-MM-DD deadline when non-nil.
	TargetDate *string `json:"target_date,omitempty"`

	// Owner updates the responsible actor handle when non-nil.
	Owner *string `json:"owner,omitempty"`

	// GitBranch updates the associated logical Git branch when non-nil (empty string clears it).
	GitBranch *string `json:"git_branch,omitempty"`

	// ClearGitBranch explicitly clears the associated logical Git branch when true.
	ClearGitBranch bool `json:"clear_git_branch,omitempty"`

	// Actor identifies the principal performing the update.
	Actor string `json:"actor,omitempty"`
}

// CloseObjectiveInput carries parameters for `flowsk objective close`.
type CloseObjectiveInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup when Objective is a project-relative key.
	Project string `json:"project,omitempty"`

	// Objective identifies the target objective UUID, key, or slug.
	Objective string `json:"objective"`

	// Resolution specifies the closure outcome ("completed", "canceled", "superseded").
	Resolution string `json:"resolution"`

	// Note records an optional closure summary in the audit trail.
	Note string `json:"note,omitempty"`

	// Actor identifies the principal closing the objective.
	Actor string `json:"actor,omitempty"`
}

// ObjectiveView represents a strategic goal, milestone, or cycle along with live
// task completion counts so terminal views render accurate progress bars.
type ObjectiveView struct {
	// ID is the immutable objective UUID or identifier.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// ProjectID identifies the owning project.
	ProjectID string `json:"project_id"`

	// Key is the short human/LLM reference slug or key (e.g., "CORE-O1" or "q4-storage").
	Key string `json:"key"`

	// Kind classifies the objective ("goal", "milestone", "cycle").
	Kind string `json:"kind"`

	// Title is the concise objective statement.
	Title string `json:"title"`

	// Summary explains the outcome criteria.
	Summary string `json:"summary,omitempty"`

	// SuccessCriteria lists verifiable completion checkpoints when present.
	SuccessCriteria []string `json:"success_criteria,omitempty"`

	// Status tracks current lifecycle state (planned, active, at_risk, completed, achieved, canceled, dropped).
	Status string `json:"status"`

	// Priority indicates relative urgency (0..4).
	Priority int `json:"priority"`

	// TargetDate holds an optional YYYY-MM-DD target completion date.
	TargetDate string `json:"target_date,omitempty"`

	// Owner identifies the responsible actor handle.
	Owner string `json:"owner,omitempty"`

	// GitBranch holds the optional logical Git branch name associated with this objective.
	GitBranch string `json:"git_branch,omitempty"`

	// Resolution records closure resolution when closed.
	Resolution string `json:"resolution,omitempty"`

	// CompletedTasks is the count of linked tasks in a completed state.
	CompletedTasks int `json:"completed_tasks"`

	// TotalTasks is the total count of non-deleted tasks linked to this objective.
	TotalTasks int `json:"total_tasks"`

	// BlockedTasks is the count of linked tasks currently blocked by unfinished dependencies.
	BlockedTasks int `json:"blocked_tasks,omitempty"`

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`

	// UpdatedAt is the UTC last-modified timestamp.
	UpdatedAt time.Time `json:"updated_at"`
}

// ObjectiveListResult wraps paginated objectives for `flowsk objective list`.
type ObjectiveListResult struct {
	// Items holds the returned objectives with live progress counters.
	Items []ObjectiveView `json:"items"`

	// NextCursor holds an optional pagination cursor.
	NextCursor string `json:"next_cursor,omitempty"`
}

// CreateTaskInput carries parameters for `flowsk task create`.
type CreateTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the owning project UUID, slug, or key.
	Project string `json:"project"`

	// Title is the concise imperative task title.
	Title string `json:"title"`

	// Kind optionally classifies the task ("epic", "feature", "bug", "chore", "research").
	Kind string `json:"kind,omitempty"`

	// ExternalID optionally attaches a project-scoped external tracker ID (e.g., "CU-869abc").
	ExternalID string `json:"external_id,omitempty"`

	// Description holds Markdown technical specification details.
	Description string `json:"description,omitempty"`

	// Objective links the task to a parent objective UUID, slug, or key.
	Objective string `json:"objective,omitempty"`

	// Parent links the task under a parent epic/task UUID or key.
	Parent string `json:"parent,omitempty"`

	// State specifies the initial workflow state name or category.
	State string `json:"state,omitempty"`

	// Priority sets urgency rank (0..4).
	Priority int `json:"priority"`

	// Assignee pre-assigns an actor handle.
	Assignee string `json:"assignee,omitempty"`

	// Labels attaches classification labels.
	Labels []string `json:"labels,omitempty"`

	// Estimate records optional complexity points.
	Estimate int `json:"estimate,omitempty"`

	// DependsOn lists upstream prerequisite task keys or UUIDs.
	DependsOn []string `json:"depends_on,omitempty"`

	// Acceptance defines deterministic verification criteria.
	Acceptance string `json:"acceptance,omitempty"`

	// GitBranch optionally associates this task with a logical Git branch.
	GitBranch string `json:"git_branch,omitempty"`

	// Actor identifies the principal creating the task.
	Actor string `json:"actor,omitempty"`
}

// ListTasksInput carries filter parameters for `flowsk task list`.
type ListTasksInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the owning project UUID, slug, or key.
	Project string `json:"project"`

	// Objective filters tasks belonging to an objective UUID, slug, or key.
	Objective string `json:"objective,omitempty"`

	// Parent filters direct subtasks of a parent task UUID or key.
	Parent string `json:"parent,omitempty"`

	// ExternalID filters tasks by exact project-scoped external tracker ID.
	ExternalID string `json:"external_id,omitempty"`

	// State filters by workflow state name or canonical category.
	State string `json:"state,omitempty"`

	// Priority filters by exact priority rank when >= 0 (-1 means unfiltered).
	Priority int `json:"priority"`

	// Assignee filters by assigned or claiming actor handle.
	Assignee string `json:"assignee,omitempty"`

	// Labels requires all specified labels.
	Labels []string `json:"labels,omitempty"`

	// Unclaimed restricts results to tasks without an active actor lease.
	Unclaimed bool `json:"unclaimed,omitempty"`

	// Blocked restricts results to tasks with unresolved blockers.
	Blocked bool `json:"blocked,omitempty"`

	// IncludeArchived includes archived tasks when no explicit state filter is set.
	IncludeArchived bool `json:"include_archived,omitempty"`

	// Query applies a GitHub/Linear-style structured & free-text search expression
	// (e.g., `state:done #storage "sqlite wal"`).
	Query string `json:"query,omitempty"`

	// GitBranch optionally restricts results to tasks matching a logical feature branch.
	GitBranch string `json:"git_branch,omitempty"`

	// AllBranches disables default feature-branch isolation when true.
	AllBranches bool `json:"all_branches,omitempty"`

	// UnbranchedOnly restricts results to tasks with no assigned or inherited branch when true.
	UnbranchedOnly bool `json:"unbranched_only,omitempty"`

	// Limit caps maximum tasks returned.
	Limit int `json:"limit"`

	// Cursor holds an opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
}

// SDKMethodView summarizes a JavaScript method on the Code Mode `flowsk` SDK.
type SDKMethodView struct {
	// Name is the qualified JS method name (e.g., "flowsk.tasks.claim").
	Name string `json:"name"`

	// Category groups related SDK methods ("tasks", "goals", "projects", "search").
	Category string `json:"category"`

	// Signature gives the concise TypeScript signature.
	Signature string `json:"signature"`

	// Summary describes the method behavior.
	Summary string `json:"summary"`

	// Example gives a runnable one-line JS snippet.
	Example string `json:"example"`
}

// SearchView aggregates cross-entity `flowsk search` results for tasks, goals,
// and Code Mode JS SDK discovery.
type SearchView struct {
	// Query echoes the effective search query expression.
	Query string `json:"query"`

	// Scope identifies the searched domain ("all", "tasks", "goals", "sdk").
	Scope string `json:"scope"`

	// ActiveBranch holds the active normalized feature Git branch filter (empty when showing all).
	ActiveBranch string `json:"active_branch,omitempty"`

	// Tasks contains matching task summaries.
	Tasks []TaskSummaryView `json:"tasks,omitempty"`

	// Goals contains matching strategic goals/objectives.
	Goals []ObjectiveView `json:"goals,omitempty"`

	// Questions contains matching clarification questions.
	Questions []QuestionView `json:"questions,omitempty"`

	// SDKMethods contains matching Code Mode JS SDK methods when Scope == "sdk".
	SDKMethods []SDKMethodView `json:"sdk_methods,omitempty"`
}

// GetTaskInput carries lookup options for `flowsk task get`.
type GetTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup when Task is a project-scoped reference.
	Project string `json:"project,omitempty"`

	// Task identifies the target task UUID or key (e.g., "CORE-42").
	Task string `json:"task"`

	// IncludeComments includes recent structured handoff/progress comments.
	IncludeComments bool `json:"include_comments"`

	// IncludeSubtasks includes child subtask summaries.
	IncludeSubtasks bool `json:"include_subtasks"`

	// IncludeDeps includes upstream/downstream dependency keys.
	IncludeDeps bool `json:"include_deps"`
}

// UpdateTaskInput carries partial modifications for `flowsk task update`.
type UpdateTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes task lookup.
	Project string `json:"project,omitempty"`

	// Task identifies the target task UUID or key.
	Task string `json:"task"`

	// Title updates the task title when non-nil.
	Title *string `json:"title,omitempty"`

	// ExternalID updates (or clears when empty string) the project-scoped external tracker ID when non-nil.
	ExternalID *string `json:"external_id,omitempty"`

	// Description updates the technical specification when non-nil.
	Description *string `json:"description,omitempty"`

	// Objective updates the linked objective UUID/key when non-nil.
	Objective *string `json:"objective,omitempty"`

	// Parent updates the parent task UUID/key when non-nil.
	Parent *string `json:"parent,omitempty"`

	// Priority updates urgency rank (0..4) when non-nil.
	Priority *int `json:"priority,omitempty"`

	// Assignee updates the assigned actor handle when non-nil.
	Assignee *string `json:"assignee,omitempty"`

	// AddLabels lists labels to attach.
	AddLabels []string `json:"add_labels,omitempty"`

	// RemoveLabels lists labels to detach.
	RemoveLabels []string `json:"remove_labels,omitempty"`

	// Estimate updates complexity points when non-nil.
	Estimate *int `json:"estimate,omitempty"`

	// Acceptance updates verification criteria when non-nil.
	Acceptance *string `json:"acceptance,omitempty"`

	// GitBranch updates the associated logical Git branch when non-nil (empty string clears it).
	GitBranch *string `json:"git_branch,omitempty"`

	// ClearGitBranch explicitly clears the associated logical Git branch when true.
	ClearGitBranch bool `json:"clear_git_branch,omitempty"`

	// Actor identifies the principal updating the task.
	Actor string `json:"actor,omitempty"`
}

// MoveTaskInput carries state transition parameters for `flowsk task move`.
type MoveTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes task lookup.
	Project string `json:"project,omitempty"`

	// Task identifies the target task UUID or key.
	Task string `json:"task"`

	// State is the target workflow state name or category.
	State string `json:"state"`

	// Note records an optional transition note in the audit/comment log.
	Note string `json:"note,omitempty"`

	// Actor identifies the principal moving the task.
	Actor string `json:"actor,omitempty"`
}

// ClaimTaskInput carries lease acquisition parameters for `flowsk task claim`.
type ClaimTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes task lookup.
	Project string `json:"project,omitempty"`

	// Task identifies the target task UUID or key.
	Task string `json:"task"`

	// Actor identifies the claiming human or agent handle.
	Actor string `json:"actor"`

	// LeaseTTL specifies the exclusive lease duration before expiry.
	LeaseTTL time.Duration `json:"lease_ttl"`

	// Note records an optional execution intent note.
	Note string `json:"note,omitempty"`
}

// ReleaseTaskInput carries lease release parameters for `flowsk task release`.
type ReleaseTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes task lookup.
	Project string `json:"project,omitempty"`

	// Task identifies the target task UUID or key.
	Task string `json:"task"`

	// Actor identifies the actor releasing the lease.
	Actor string `json:"actor,omitempty"`

	// TargetState optionally transitions the task upon release (e.g., "Review" or "Done").
	TargetState string `json:"target_state,omitempty"`

	// Note records an optional handoff summary for the next worker.
	Note string `json:"note,omitempty"`
}

// BlockTaskInput carries blocker edge and impediment details for `flowsk task block`.
type BlockTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes task lookup.
	Project string `json:"project,omitempty"`

	// Task identifies the blocked task UUID or key.
	Task string `json:"task"`

	// BlockedBy lists upstream task keys or UUIDs that must finish first.
	BlockedBy []string `json:"blocked_by,omitempty"`

	// Reason explains the blocking dependency or external impediment.
	Reason string `json:"reason,omitempty"`

	// Actor identifies the principal recording the blocker.
	Actor string `json:"actor,omitempty"`
}

// UnblockTaskInput carries blocker removal parameters for `flowsk task unblock`.
type UnblockTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes task lookup.
	Project string `json:"project,omitempty"`

	// Task identifies the task UUID or key to unblock.
	Task string `json:"task"`

	// ClearedBy lists specific upstream blocker keys to detach (empty clears impediment state).
	ClearedBy []string `json:"cleared_by,omitempty"`

	// Note records an optional unblock resolution note.
	Note string `json:"note,omitempty"`

	// Actor identifies the principal clearing the blocker.
	Actor string `json:"actor,omitempty"`
}

// AddCommentInput carries structured timeline comment fields for `flowsk task comment`.
type AddCommentInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes task lookup.
	Project string `json:"project,omitempty"`

	// Task identifies the target task UUID or key.
	Task string `json:"task"`

	// Actor identifies the authoring human or agent handle.
	Actor string `json:"actor,omitempty"`

	// Kind classifies the comment (note, handoff, decision, verification, progress, blocker).
	Kind string `json:"kind"`

	// Body contains the Markdown comment content.
	Body string `json:"body"`
}

// ListCommentsInput carries pagination fields for `flowsk task comments`.
type ListCommentsInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes task lookup.
	Project string `json:"project,omitempty"`

	// Task identifies the target task UUID or key.
	Task string `json:"task"`

	// Limit caps returned comments.
	Limit int `json:"limit"`

	// Cursor holds an opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
}

// NextTaskInput carries selection and atomic claim options for `flowsk task next`.
type NextTaskInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the active logical project UUID, slug, or key.
	Project string `json:"project"`

	// Objective optionally restricts selection to a single objective UUID/key.
	Objective string `json:"objective,omitempty"`

	// Labels requires all listed capability labels.
	Labels []string `json:"labels,omitempty"`

	// GitBranch optionally restricts selection to tasks matching a logical feature branch.
	GitBranch string `json:"git_branch,omitempty"`

	// AllBranches disables default feature-branch isolation when true.
	AllBranches bool `json:"all_branches,omitempty"`

	// UnbranchedOnly restricts selection to tasks with no assigned or inherited branch when true.
	UnbranchedOnly bool `json:"unbranched_only,omitempty"`

	// Claim atomically acquires a lease on the selected task when true.
	Claim bool `json:"claim"`

	// Actor identifies the claiming actor handle when Claim is true.
	Actor string `json:"actor,omitempty"`

	// LeaseTTL sets the lease duration when Claim is true.
	LeaseTTL time.Duration `json:"lease_ttl,omitempty"`
}

// TaskDigestInput configures `flowsk task digest`.
type TaskDigestInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the logical project UUID, slug, or key.
	Project string `json:"project"`

	// Objective optionally scopes the digest to one objective.
	Objective string `json:"objective,omitempty"`

	// GitBranch optionally restricts the digest to a logical feature branch.
	GitBranch string `json:"git_branch,omitempty"`

	// AllBranches disables default feature-branch isolation when true.
	AllBranches bool `json:"all_branches,omitempty"`

	// UnbranchedOnly restricts the digest to items with no assigned or inherited branch when true.
	UnbranchedOnly bool `json:"unbranched_only,omitempty"`

	// IncludeBlocked includes blocked tasks in the digest when true.
	IncludeBlocked bool `json:"include_blocked"`

	// Limit bounds summarized tasks across queues.
	Limit int `json:"limit"`

	// MaxTokens provides an optional token budget hint.
	MaxTokens int `json:"max_tokens,omitempty"`
}

// ClaimLeaseView describes an active exclusive actor lease on a task.
type ClaimLeaseView struct {
	// Holder is the actor handle holding the lease.
	Holder string `json:"holder"`

	// LeaseToken is the opaque fencing token for renewals/releases.
	LeaseToken string `json:"lease_token,omitempty"`

	// AcquiredAt is the UTC timestamp when the lease was acquired.
	AcquiredAt time.Time `json:"acquired_at"`

	// ExpiresAt is the UTC expiration timestamp of the lease.
	ExpiresAt time.Time `json:"expires_at"`
}

// CommentView represents a structured comment on a task timeline.
type CommentView struct {
	// ID is the comment UUID or identifier.
	ID string `json:"id"`

	// TaskID identifies the parent task UUID.
	TaskID string `json:"task_id,omitempty"`

	// TaskKey is the compact parent task key (e.g., "CORE-42").
	TaskKey string `json:"task_key,omitempty"`

	// Author is the handle of the human or agent author.
	Author string `json:"author"`

	// Kind classifies the comment (note, handoff, decision, verification, progress, blocker).
	Kind string `json:"kind"`

	// Body holds the Markdown comment text.
	Body string `json:"body"`

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`
}

// CommentListResult wraps paginated task comments.
type CommentListResult struct {
	// Items holds the returned task comments.
	Items []CommentView `json:"items"`

	// NextCursor holds an optional continuation cursor.
	NextCursor string `json:"next_cursor,omitempty"`
}

// TaskSummaryView is a token-frugal single-line projection of a task used in
// lists, Kanban board columns, and project digests.
type TaskSummaryView struct {
	// ID is the task UUID or identifier.
	ID string `json:"id"`

	// Key is the compact project-scoped task key (e.g., "CORE-42").
	Key string `json:"key"`

	// ExternalID is the optional project-scoped external tracker ID (e.g., "CU-869abc").
	ExternalID string `json:"external_id,omitempty"`

	// Title is the concise task summary.
	Title string `json:"title"`

	// State is the display workflow state name (e.g., "In Progress", "Ready").
	State string `json:"state"`

	// Category is the canonical state category (backlog, todo, ready, in_progress, review, blocked, done, canceled).
	Category string `json:"category,omitempty"`

	// Priority is the numeric urgency rank (0..4).
	Priority int `json:"priority"`

	// ObjectiveKey is the linked objective slug or key, if any.
	ObjectiveKey string `json:"objective_key,omitempty"`

	// ParentKey is the parent task key when this item is a subtask.
	ParentKey string `json:"parent_key,omitempty"`

	// Assignee is the assigned actor handle, if any.
	Assignee string `json:"assignee,omitempty"`

	// Holder is the active lease holder handle, if claimed.
	Holder string `json:"holder,omitempty"`

	// LeaseExpiresAt is the optional UTC expiration timestamp of the active claim lease.
	LeaseExpiresAt *time.Time `json:"lease_expires_at,omitempty"`

	// Labels lists attached label names.
	Labels []string `json:"labels,omitempty"`

	// Blocked reports whether the task is currently blocked.
	Blocked bool `json:"blocked,omitempty"`

	// BlockedBy lists unresolved upstream blocker task keys.
	BlockedBy []string `json:"blocked_by,omitempty"`

	// HasMarkdownDoc reports whether an extended Markdown document exists for this task.
	HasMarkdownDoc bool `json:"has_markdown_doc,omitempty"`

	// GitBranch holds the effective logical Git branch name (task or inherited objective branch).
	GitBranch string `json:"git_branch,omitempty"`

	// LastSignalAt is the optional UTC timestamp of the most recent agent/CLI/MCP signal.
	LastSignalAt *time.Time `json:"last_signal_at,omitempty"`

	// UpdatedAt is the UTC timestamp of the last modification.
	UpdatedAt time.Time `json:"updated_at"`
}

// TaskView represents a full task aggregate including optional subtasks,
// dependency edges, lease details, and comments.
type TaskView struct {
	// ID is the immutable task UUID or identifier.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// ProjectID identifies the owning project.
	ProjectID string `json:"project_id"`

	// Key is the compact task key (e.g., "CORE-42").
	Key string `json:"key"`

	// ExternalID is the optional project-scoped external tracker ID (e.g., "CU-869abc").
	ExternalID string `json:"external_id,omitempty"`

	// Title is the imperative task headline.
	Title string `json:"title"`

	// Description holds Markdown technical details.
	Description string `json:"description,omitempty"`

	// State is the current workflow state name.
	State string `json:"state"`

	// Category is the canonical workflow category.
	Category string `json:"category,omitempty"`

	// Priority is the numeric urgency rank (0..4).
	Priority int `json:"priority"`

	// ObjectiveKey identifies the linked objective slug or key, if any.
	ObjectiveKey string `json:"objective_key,omitempty"`

	// ParentKey identifies the parent task key, if any.
	ParentKey string `json:"parent_key,omitempty"`

	// Assignee identifies the assigned actor handle, if any.
	Assignee string `json:"assignee,omitempty"`

	// Labels lists attached classification labels.
	Labels []string `json:"labels,omitempty"`

	// Estimate holds complexity points when > 0.
	Estimate int `json:"estimate,omitempty"`

	// Acceptance holds deterministic verification criteria.
	Acceptance string `json:"acceptance,omitempty"`

	// Blocked reports whether unresolved blockers or impediments exist.
	Blocked bool `json:"blocked,omitempty"`

	// BlockedBy lists upstream blocking task keys.
	BlockedBy []string `json:"blocked_by,omitempty"`

	// Blocks lists downstream task keys blocked by this task.
	Blocks []string `json:"blocks,omitempty"`

	// BlockerReason holds an explicit impediment explanation when blocked.
	BlockerReason string `json:"blocker_reason,omitempty"`

	// Lease holds the active exclusive actor claim, or nil if unclaimed.
	Lease *ClaimLeaseView `json:"lease,omitempty"`

	// Subtasks holds child subtask summaries when requested.
	Subtasks []TaskSummaryView `json:"subtasks,omitempty"`

	// Comments holds recent structured timeline comments when requested.
	Comments []CommentView `json:"comments,omitempty"`

	// Questions holds active non-dismissed clarification questions linked to this task.
	Questions []QuestionView `json:"questions,omitempty"`

	// HasMarkdownDoc reports whether an extended Markdown document exists for this task.
	HasMarkdownDoc bool `json:"has_markdown_doc,omitempty"`

	// GitBranch holds the optional logical Git branch name associated with this task.
	GitBranch string `json:"git_branch,omitempty"`

	// LastSignalAt is the optional UTC timestamp of the most recent agent/CLI/MCP signal.
	LastSignalAt *time.Time `json:"last_signal_at,omitempty"`

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`

	// UpdatedAt is the UTC last-modified timestamp.
	UpdatedAt time.Time `json:"updated_at"`
}

// TaskListResult wraps paginated task summaries for `flowsk task list`.
type TaskListResult struct {
	// Items holds the matching task summaries.
	Items []TaskSummaryView `json:"items"`

	// NextCursor holds an optional continuation cursor.
	NextCursor string `json:"next_cursor,omitempty"`
}

// NextTaskResult wraps the candidate returned by `flowsk task next`.
type NextTaskResult struct {
	// Task is the highest-priority unblocked ready task, or nil when the queue is empty.
	Task *TaskView `json:"task"`

	// Claimed reports whether an exclusive lease was atomically acquired.
	Claimed bool `json:"claimed"`
}

// ProjectDigestView provides an ultra-compact situational snapshot of a project
// for `flowsk task digest`.
type ProjectDigestView struct {
	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// ProjectID identifies the project UUID or slug.
	ProjectID string `json:"project_id"`

	// ProjectKey is the short uppercase project prefix (e.g., "CORE").
	ProjectKey string `json:"project_key"`

	// ProjectName is the human-readable project name.
	ProjectName string `json:"project_name,omitempty"`

	// GitBranch holds the active normalized feature Git branch filter applied to this digest.
	GitBranch string `json:"git_branch,omitempty"`

	// GeneratedAt is the UTC snapshot timestamp.
	GeneratedAt time.Time `json:"generated_at"`

	// CountsByState maps workflow state names/categories to task counts.
	CountsByState map[string]int `json:"counts_by_state,omitempty"`

	// Objectives summarizes active goals and milestones with completion counts.
	Objectives []ObjectiveView `json:"objectives,omitempty"`

	// ActiveLeases lists tasks currently claimed by human or AI agent workers.
	ActiveLeases []TaskSummaryView `json:"active_leases,omitempty"`

	// ReadyQueue lists top unblocked, unclaimed tasks ready for work.
	ReadyQueue []TaskSummaryView `json:"ready_queue,omitempty"`

	// BlockedTasks lists tasks awaiting upstream blockers.
	BlockedTasks []TaskSummaryView `json:"blocked_tasks,omitempty"`

	// OpenQuestionsCount records the count of active open clarification questions in the project.
	OpenQuestionsCount int `json:"open_questions_count,omitempty"`

	// OpenQuestions lists active open clarification questions awaiting answers.
	OpenQuestions []QuestionView `json:"open_questions,omitempty"`
}

// BoardColumnView represents one workflow state column on `flowsk board`.
type BoardColumnView struct {
	// State is the column header name.
	State string `json:"state"`

	// Category is the canonical workflow category of the column.
	Category string `json:"category,omitempty"`

	// Tasks holds the visible tasks in this column (capped by --limit-per-state).
	Tasks []TaskSummaryView `json:"tasks"`

	// TotalCount is the total number of matching tasks in this workflow column.
	TotalCount int `json:"total_count"`

	// OmittedCount is the count of additional tasks truncated by --limit-per-state.
	OmittedCount int `json:"omitted_count,omitempty"`
}

// WorktreeCommitView summarizes one local Git checkout/worktree (or sub-project
// subpath) and its latest Git commit inspected strictly on the client machine.
type WorktreeCommitView struct {
	// Path is the normalized local directory path of the worktree or sub-project.
	Path string `json:"path"`

	// RelSubpath is the relative path inside the Git worktree when scoped to a sub-project.
	RelSubpath string `json:"rel_subpath,omitempty"`

	// Branch is the checked-out Git branch name (or "detached").
	Branch string `json:"branch,omitempty"`

	// ShortSHA is the abbreviated commit hash.
	ShortSHA string `json:"short_sha,omitempty"`

	// Subject is the single-line commit summary.
	Subject string `json:"subject,omitempty"`

	// RelativeTime is the human-readable age of the commit (e.g., "2 hours ago").
	RelativeTime string `json:"relative_time,omitempty"`
}

// ProjectStateCountsView partitions all non-deleted tasks of a project across
// Flowsk's canonical lifecycle buckets.
type ProjectStateCountsView struct {
	// Total is the total count of non-deleted tasks in the project.
	Total int `json:"total"`

	// Backlog counts tasks in triage/backlog states.
	Backlog int `json:"backlog"`

	// Planned counts unblocked tasks in todo/ready states.
	Planned int `json:"planned"`

	// InProgress counts active tasks in progress.
	InProgress int `json:"in_progress"`

	// InReview counts tasks awaiting review or QA.
	InReview int `json:"in_review"`

	// Blocked counts tasks in a blocked state or waiting on unresolved blockers.
	Blocked int `json:"blocked"`

	// Done counts completed tasks.
	Done int `json:"done"`

	// Canceled counts canceled tasks.
	Canceled int `json:"canceled"`

	// Archived counts archived tasks.
	Archived int `json:"archived,omitempty"`

	// ActiveClaims counts tasks currently holding a live actor lease.
	ActiveClaims int `json:"active_claims"`
}

// ProjectStatusSummaryView summarizes one project's task state counts, goal
// completion, local Git worktrees/commits, and nested child sub-projects.
type ProjectStatusSummaryView struct {
	// Project holds the logical project metadata.
	Project ProjectView `json:"project"`

	// ScopeSubpath holds the relative subpath under its parent project when bound as a sub-project.
	ScopeSubpath string `json:"scope_subpath,omitempty"`

	// Depth indicates nesting depth in the multi-project hierarchy (0 = root project).
	Depth int `json:"depth"`

	// GoalsDone counts completed/achieved objectives in this project.
	GoalsDone int `json:"goals_done"`

	// GoalsTotal counts total objectives in this project.
	GoalsTotal int `json:"goals_total"`

	// Counts holds the separate per-state task breakdown for THIS project only.
	Counts ProjectStateCountsView `json:"counts"`

	// Worktrees lists local Git worktrees (or subpath commits) bound on this machine.
	Worktrees []WorktreeCommitView `json:"worktrees,omitempty"`

	// Children lists direct sub-projects bound beneath this project in project_bindings.
	Children []ProjectStatusSummaryView `json:"children,omitempty"`
}

// WorkspaceOverviewView renders the global multi-project `flowsk status` (`--all`
// or outside any bound directory) across all active projects and sub-projects.
type WorkspaceOverviewView struct {
	// Workspace is the active workspace slug or UUID.
	Workspace string `json:"workspace"`

	// TotalProjects counts distinct active projects in the workspace.
	TotalProjects int `json:"total_projects"`

	// TotalSubprojects counts distinct active projects bound under at least one parent.
	TotalSubprojects int `json:"total_subprojects"`

	// Counts aggregates task counts across every distinct active project in the workspace.
	Counts ProjectStateCountsView `json:"counts"`

	// Projects holds root/macro projects with nested child sub-projects underneath.
	Projects []ProjectStatusSummaryView `json:"projects"`

	// OrphanIssuesCount counts detected orphan `.md` files or broken DB Markdown references.
	OrphanIssuesCount int `json:"orphan_issues_count,omitempty"`
}

// BoardView represents the unified project dashboard rendered by `flowsk board`
// (`flowsk status`, `flowsk dash`).
type BoardView struct {
	// Project holds the active project metadata header.
	Project ProjectView `json:"project"`

	// StateCounts holds the full per-state task breakdown across the entire project.
	StateCounts ProjectStateCountsView `json:"state_counts"`

	// ScopeSubpath holds the relative subpath when this project is bound under a parent.
	ScopeSubpath string `json:"scope_subpath,omitempty"`

	// ParentKeys lists parent macro project keys when this project is a sub-project.
	ParentKeys []string `json:"parent_keys,omitempty"`

	// Worktrees lists local Git worktrees and latest commits for this project on this machine.
	Worktrees []WorktreeCommitView `json:"worktrees,omitempty"`

	// Subprojects lists child sub-projects bound under this project, treated separately.
	Subprojects []ProjectStatusSummaryView `json:"subprojects,omitempty"`

	// Objectives holds goals, milestones, and cycles with live completion progress.
	Objectives []ObjectiveView `json:"objectives"`

	// Columns holds tasks grouped by workflow state pipeline order.
	Columns []BoardColumnView `json:"columns"`

	// ActiveClaims counts tasks with an active actor lease.
	ActiveClaims int `json:"active_claims"`

	// BlockedCount counts tasks currently blocked.
	BlockedCount int `json:"blocked_count"`

	// TotalTasks counts all matching tasks across board columns.
	TotalTasks int `json:"total_tasks"`

	// ActiveBranch holds the active normalized feature Git branch filter (empty when showing all).
	ActiveBranch string `json:"active_branch,omitempty"`

	// TotalUnfilteredTasks holds the total non-archived task count across all branches when ActiveBranch is active.
	TotalUnfilteredTasks int `json:"total_unfiltered_tasks,omitempty"`

	// OrphanIssuesCount counts detected orphan `.md` files or broken DB Markdown references.
	OrphanIssuesCount int `json:"orphan_issues_count,omitempty"`
}

// ExecuteScriptInput carries client-read ES6 JavaScript parameters for
// `flowsk code` (`exec`) and MCP `flowsk_execute`. Local script file paths are
// never included on the wire.
type ExecuteScriptInput struct {
	// Workspace identifies the target workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally provides an ambient default project UUID, slug, or key.
	Project string `json:"project,omitempty"`

	// GitBranch optionally scopes Code Mode execution to a logical feature Git branch.
	GitBranch string `json:"git_branch,omitempty"`

	// AllBranches disables default feature-branch isolation during script execution when true.
	AllBranches bool `json:"all_branches,omitempty"`

	// Actor identifies the executing human or agent handle.
	Actor string `json:"actor,omitempty"`

	// Script contains the raw UTF-8 ES6 JavaScript source code targeting `flowsk.*`.
	Script string `json:"script"`

	// DryRun simulates execution in a rolled-back transaction without committing mutations.
	DryRun bool `json:"dry_run"`

	// IdempotencyKey provides an optional deduplication token for safe retries.
	IdempotencyKey string `json:"idempotency_key,omitempty"`

	// Density controls response verbosity ("minimal", "standard", "verbose").
	Density string `json:"density"`

	// MaxTokens caps serialized execution summary size when > 0.
	MaxTokens int `json:"max_tokens,omitempty"`
}

// ExecuteScriptResult captures the outcome of `flowsk code` (`flowsk_execute`).
type ExecuteScriptResult struct {
	// DryRun reports whether the script ran in rollback simulation mode.
	DryRun bool `json:"dry_run"`

	// Density echoes the requested output verbosity tier.
	Density string `json:"density"`

	// AppliedCount is the number of domain mutations performed during execution.
	AppliedCount int `json:"applied_count"`

	// FormattedSummary holds the rendered console output and serialized JS return value.
	FormattedSummary string `json:"formatted_summary,omitempty"`
}

// LanguageGuideView wraps the Code Mode TypeScript SDK Markdown specification.
type LanguageGuideView struct {
	// Section echoes the requested documentation slice.
	Section string `json:"section"`

	// Version identifies the specification revision.
	Version string `json:"version,omitempty"`

	// Markdown holds the specification content.
	Markdown string `json:"markdown"`

	// WrittenToPath is populated when written to a local file.
	WrittenToPath string `json:"written_to_path,omitempty"`
}

// ListAuditEventsInput carries filter parameters for `flowsk audit list`.
type ListAuditEventsInput struct {
	// Workspace identifies the mandatory tenant workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally filters events scoped to a project UUID or key.
	Project string `json:"project,omitempty"`

	// Actor optionally filters events triggered by an actor handle.
	Actor string `json:"actor,omitempty"`

	// EntityType optionally filters by domain aggregate kind (task, objective, project, etc.).
	EntityType string `json:"entity_type,omitempty"`

	// EntityID optionally filters by target entity UUID or key.
	EntityID string `json:"entity_id,omitempty"`

	// Action optionally filters by mutation verb (e.g., "task.claimed").
	Action string `json:"action,omitempty"`

	// Since restricts events to OccurredAt >= *Since when non-nil.
	Since *time.Time `json:"since,omitempty"`

	// Limit bounds the maximum events returned.
	Limit int `json:"limit"`

	// Cursor holds an opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
}

// AuditEventView represents an immutable workspace mutation audit entry.
type AuditEventView struct {
	// ID is the unique audit event UUID or identifier.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// ProjectID optionally identifies the affected project.
	ProjectID string `json:"project_id,omitempty"`

	// Actor is the handle or ID of the actor who performed the mutation.
	Actor string `json:"actor"`

	// ActorKind classifies the actor ("human", "agent", "ci").
	ActorKind string `json:"actor_kind,omitempty"`

	// Action names the recorded mutation verb.
	Action string `json:"action"`

	// EntityType identifies the mutated resource category.
	EntityType string `json:"entity_type"`

	// EntityID identifies the mutated entity UUID or key.
	EntityID string `json:"entity_id"`

	// Summary provides a compact one-line description of the change.
	Summary string `json:"summary,omitempty"`

	// OldValues holds an optional JSON snapshot prior to mutation.
	OldValues string `json:"old_values,omitempty"`

	// NewValues holds an optional JSON snapshot after mutation.
	NewValues string `json:"new_values,omitempty"`

	// OccurredAt is the UTC transaction timestamp.
	OccurredAt time.Time `json:"occurred_at"`
}

// AuditEventListResult wraps paginated audit entries for `flowsk audit list`.
type AuditEventListResult struct {
	// Items holds the returned audit events.
	Items []AuditEventView `json:"items"`

	// NextCursor holds an optional continuation cursor.
	NextCursor string `json:"next_cursor,omitempty"`
}

// MigrateUpInput carries forward schema migration options for `flowsk db migrate up`.
type MigrateUpInput struct {
	// Driver selects "sqlite" or "postgres".
	Driver string `json:"driver"`

	// DSN is the SQLite file path or PostgreSQL connection URI.
	DSN string `json:"dsn"`

	// TargetVersion optionally caps forward migration to a specific version (0 = latest).
	TargetVersion int64 `json:"target_version,omitempty"`
}

// MigrateDownInput carries rollback schema migration options for `flowsk db migrate down`.
type MigrateDownInput struct {
	// Driver selects "sqlite" or "postgres".
	Driver string `json:"driver"`

	// DSN is the SQLite file path or PostgreSQL connection URI.
	DSN string `json:"dsn"`

	// Steps specifies how many applied migrations to roll back.
	Steps int `json:"steps"`
}

// MigrationResult summarizes applied or rolled-back Goose migrations.
type MigrationResult struct {
	// Driver echoes "sqlite" or "postgres".
	Driver string `json:"driver"`

	// Direction indicates "up" or "down".
	Direction string `json:"direction"`

	// CurrentVersion is the active schema version after migration.
	CurrentVersion int64 `json:"current_version"`

	// AppliedCount is the number of migration files executed.
	AppliedCount int `json:"applied_count"`
}

// MigrationStatusEntry describes a single Goose schema migration file's state.
type MigrationStatusEntry struct {
	// Version is the numeric migration version.
	Version int64 `json:"version"`

	// Name is the descriptive migration filename or title.
	Name string `json:"name"`

	// Applied reports whether the migration has been applied to the target DB.
	Applied bool `json:"applied"`

	// AppliedAt records the UTC timestamp when applied, if available.
	AppliedAt *time.Time `json:"applied_at,omitempty"`
}

// DBPingView reports connectivity status for `flowsk db ping`.
type DBPingView struct {
	// Status is "ok" when the database responded within timeout.
	Status string `json:"status"`

	// Driver echoes "sqlite" or "postgres".
	Driver string `json:"driver"`

	// LatencyMS records round-trip ping duration in milliseconds.
	LatencyMS int64 `json:"latency_ms"`
}

// CreateSnapshotInput carries parameters for `flowsk db snapshot create`.
type CreateSnapshotInput struct {
	// Driver selects the persistence engine ("sqlite" required).
	Driver string `json:"driver"`

	// DSN holds the target SQLite database file path.
	DSN string `json:"dsn"`

	// VolumeDir specifies the Flowsk volume directory holding `snapshots/`, `locks/`, and `tmp/`.
	VolumeDir string `json:"volume_dir"`

	// Label attaches a descriptive tag to the snapshot ID (defaults to "manual").
	Label string `json:"label,omitempty"`
}

// ListSnapshotsInput carries parameters for `flowsk db snapshot list`.
type ListSnapshotsInput struct {
	// Driver selects the persistence engine ("sqlite" required).
	Driver string `json:"driver"`

	// DSN holds the target SQLite database file path.
	DSN string `json:"dsn"`

	// VolumeDir specifies the Flowsk volume directory holding `snapshots/`.
	VolumeDir string `json:"volume_dir"`
}

// VerifySnapshotInput carries parameters for `flowsk db snapshot verify`.
type VerifySnapshotInput struct {
	// Driver selects the persistence engine ("sqlite" required).
	Driver string `json:"driver"`

	// DSN holds the target SQLite database file path.
	DSN string `json:"dsn"`

	// VolumeDir specifies the Flowsk volume directory holding `snapshots/`.
	VolumeDir string `json:"volume_dir"`

	// SnapshotID identifies the target snapshot (with or without `.db` suffix).
	SnapshotID string `json:"snapshot_id"`
}

// RestoreSnapshotInput carries parameters for `flowsk db snapshot restore`.
type RestoreSnapshotInput struct {
	// Driver selects the persistence engine ("sqlite" required).
	Driver string `json:"driver"`

	// DSN holds the target SQLite database file path.
	DSN string `json:"dsn"`

	// VolumeDir specifies the Flowsk volume directory holding `snapshots/`, `locks/`, and `tmp/`.
	VolumeDir string `json:"volume_dir"`

	// SnapshotID identifies the verified snapshot to restore.
	SnapshotID string `json:"snapshot_id"`
}

// PruneSnapshotsInput carries parameters for `flowsk db snapshot prune`.
type PruneSnapshotsInput struct {
	// Driver selects the persistence engine ("sqlite" required).
	Driver string `json:"driver"`

	// DSN holds the target SQLite database file path.
	DSN string `json:"dsn"`

	// VolumeDir specifies the Flowsk volume directory holding `snapshots/` and `locks/`.
	VolumeDir string `json:"volume_dir"`

	// KeepLatest specifies how many newest snapshots to retain (>= 0).
	KeepLatest int `json:"keep_latest"`
}

// SnapshotView represents a finalized point-in-time SQLite backup artifact.
type SnapshotView struct {
	// ID is the unique timestamped snapshot identifier.
	ID string `json:"id"`

	// Filename is the `.db` basename inside SnapshotsDir.
	Filename string `json:"filename"`

	// FilePath is the local snapshot artifact path for CLI operator inspection.
	FilePath string `json:"file_path,omitempty"`

	// SizeBytes is the finalized byte length of the snapshot `.db` file.
	SizeBytes int64 `json:"size_bytes"`

	// ChecksumSHA256 is the hex-encoded SHA-256 digest of the snapshot artifact.
	ChecksumSHA256 string `json:"checksum_sha256"`

	// CreatedAt is the UTC timestamp when the snapshot completed.
	CreatedAt time.Time `json:"created_at"`
}

// SnapshotListResult wraps finalized snapshots ordered newest-first for `flowsk db snapshot list`.
type SnapshotListResult struct {
	// Items contains the discovered snapshot artifacts.
	Items []SnapshotView `json:"items"`
}

// SnapshotVerifyView reports SHA-256 and SQLite `PRAGMA integrity_check` verification results.
type SnapshotVerifyView struct {
	// ID is the verified snapshot identifier.
	ID string `json:"id"`

	// Filename is the `.db` basename inside SnapshotsDir.
	Filename string `json:"filename"`

	// FilePath is the local snapshot artifact path inspected on disk.
	FilePath string `json:"file_path,omitempty"`

	// SizeBytes is the byte length of the snapshot file.
	SizeBytes int64 `json:"size_bytes"`

	// ExpectedSHA256 holds the expected hex SHA-256 from the sidecar metadata, if present.
	ExpectedSHA256 string `json:"expected_sha256,omitempty"`

	// ActualSHA256 holds the freshly computed SHA-256 digest of the snapshot file.
	ActualSHA256 string `json:"actual_sha256"`

	// ChecksumMatch reports whether ActualSHA256 matches ExpectedSHA256.
	ChecksumMatch bool `json:"checksum_match"`

	// IntegrityOK reports whether SQLite `PRAGMA integrity_check` returned `"ok"`.
	IntegrityOK bool `json:"integrity_ok"`

	// Valid is true only when both ChecksumMatch and IntegrityOK pass.
	Valid bool `json:"valid"`

	// CheckedAt is the UTC timestamp when verification completed.
	CheckedAt time.Time `json:"checked_at"`
}

// SnapshotRestoreView summarizes an atomic SQLite snapshot restore operation.
type SnapshotRestoreView struct {
	// RestoredID is the snapshot identifier whose verified contents replaced TargetPath.
	RestoredID string `json:"restored_id"`

	// TargetPath is the local SQLite database file path replaced on disk.
	TargetPath string `json:"target_path,omitempty"`

	// PreRestoreBackupID identifies the automatic safety snapshot created before replacement, if any.
	PreRestoreBackupID string `json:"pre_restore_backup_id,omitempty"`

	// SizeBytes is the byte length of the restored database file.
	SizeBytes int64 `json:"size_bytes"`

	// ChecksumSHA256 is the verified SHA-256 digest of the restored database file.
	ChecksumSHA256 string `json:"checksum_sha256"`

	// RestoredAt is the UTC timestamp when the restore completed.
	RestoredAt time.Time `json:"restored_at"`
}

// SnapshotPruneView summarizes retention pruning of older SQLite snapshots.
type SnapshotPruneView struct {
	// Kept is the retention threshold of newest snapshots kept.
	Kept int `json:"kept"`

	// Removed is the count of older snapshot files deleted.
	Removed int `json:"removed"`
}

// ConfigPathsView displays resolved user-scoped Flowsk client file locations.
type ConfigPathsView struct {
	// ConfigDir is the user-level configuration directory (~/.flowsk).
	ConfigDir string `json:"config_dir"`

	// ConfigFile is the resolved YAML configuration path (~/.flowsk/config.yaml).
	ConfigFile string `json:"config_file"`

	// LocalPathsFile is the client-only folder binding registry (~/.flowsk/local_paths.json).
	LocalPathsFile string `json:"local_paths_file"`

	// LocalDBFile is the local embedded SQLite WAL database path (~/.flowsk/flowsk.db).
	LocalDBFile string `json:"local_db_file"`
}

// ConfigShowView displays merged effective client settings for `flowsk config show`.
type ConfigShowView struct {
	// Mode reports "local" (embedded SQLite) or "remote" (ConnectRPC server).
	Mode string `json:"mode"`

	// Profile is the active or selected named profile from config.yaml, if any.
	Profile string `json:"profile,omitempty"`

	// InstanceID is the cached permanent Flowsk instance UUID for the active profile, if recorded.
	InstanceID string `json:"instance_id,omitempty"`

	// ConfigFile is the active config.yaml path.
	ConfigFile string `json:"config_file"`

	// LocalPathsFile is the client-local directory registry path.
	LocalPathsFile string `json:"local_paths_file"`

	// DBPath is the local SQLite database path used in local mode.
	DBPath string `json:"db_path"`

	// ServerURL is the remote ConnectRPC server URL when configured.
	ServerURL string `json:"server_url,omitempty"`

	// AuthToken is either empty, redacted ("***REDACTED***"), or raw when --redact=false.
	AuthToken string `json:"auth_token,omitempty"`

	// Workspace is the active default workspace slug or UUID.
	Workspace string `json:"workspace"`

	// Project is the explicit active project key/UUID, if set.
	Project string `json:"project,omitempty"`

	// Actor is the active human or AI agent handle, if set.
	Actor string `json:"actor,omitempty"`

	// Format is the configured output encoding.
	Format string `json:"format"`

	// MaxTokens is the configured output token ceiling (0 = unlimited).
	MaxTokens int `json:"max_tokens"`
}

// ConfigInitView reports files initialized by `flowsk config init`.
type ConfigInitView struct {
	// ConfigFile is the created or updated config.yaml path.
	ConfigFile string `json:"config_file"`

	// LocalPathsFile is the initialized or preserved local_paths.json path.
	LocalPathsFile string `json:"local_paths_file"`

	// Overwritten reports whether an existing config.yaml was overwritten via --force.
	Overwritten bool `json:"overwritten"`
}

// ConfigProfileView summarizes one named instance profile or profile mutation
// outcome for `flowsk config add|set|use|list|remove`.
type ConfigProfileView struct {
	// Action optionally identifies the config mutation performed (`added`, `updated`, `activated`, `cleared`, `removed`).
	Action string `json:"action,omitempty"`

	// Name is the validated profile slug (or empty when updating top-level legacy settings).
	Name string `json:"name"`

	// Kind identifies the runtime topology (`local`, `docker`, or `remote`).
	Kind string `json:"kind"`

	// Active reports whether this profile is currently set as active-profile in config.yaml.
	Active bool `json:"active"`

	// InstanceID is the cached permanent Flowsk instance UUID, if known.
	InstanceID string `json:"instance_id,omitempty"`

	// DBPath is the configured local SQLite database file path.
	DBPath string `json:"db_path,omitempty"`

	// ServerURL is the configured HTTP/ConnectRPC endpoint for docker or remote profiles.
	ServerURL string `json:"server_url,omitempty"`

	// AuthToken is either empty, redacted ("***REDACTED***"), or raw when --redact=false.
	AuthToken string `json:"auth_token,omitempty"`

	// HasAuth reports whether an authentication token is configured on this profile.
	HasAuth bool `json:"has_auth"`

	// Workspace is the default workspace slug override on this profile, if set.
	Workspace string `json:"workspace,omitempty"`

	// Project is the default logical project key/UUID override on this profile, if set.
	Project string `json:"project,omitempty"`

	// Actor is the default actor handle override on this profile, if set.
	Actor string `json:"actor,omitempty"`

	// Format is the default CLI output format override on this profile, if set.
	Format string `json:"format,omitempty"`

	// MaxTokens is the default output token budget override on this profile, if set.
	MaxTokens int `json:"max_tokens,omitempty"`

	// Docker carries optional managed container metadata when Kind is `docker`.
	Docker *config.DockerProfileMeta `json:"docker,omitempty"`

	// ConfigFile is the resolved config.yaml file path inspected or modified.
	ConfigFile string `json:"config_file,omitempty"`
}

// ConfigProfileListView lists all named instance profiles stored in config.yaml.
type ConfigProfileListView struct {
	// ConfigFile is the resolved config.yaml file path inspected.
	ConfigFile string `json:"config_file"`

	// ActiveProfile is the currently active profile name in config.yaml (empty for default local mode).
	ActiveProfile string `json:"active_profile,omitempty"`

	// Items holds the deterministically sorted registered profile summaries.
	Items []ConfigProfileView `json:"items"`
}

// MCPToolItemView summarizes a canonical Flowsk MCP tool for `flowsk mcp tools`.
type MCPToolItemView struct {
	// Name is the MCP tool identifier (e.g., "flowsk_execute").
	Name string `json:"name"`

	// Title is the human-readable tool title.
	Title string `json:"title"`

	// Description summarizes tool behavior and agent guidance.
	Description string `json:"description"`

	// ReadOnly reports whether the tool is side-effect free.
	ReadOnly bool `json:"read_only"`

	// Idempotent reports whether repeated identical calls are idempotent.
	Idempotent bool `json:"idempotent"`

	// InputSchema holds the JSON Schema when --schema is requested.
	InputSchema any `json:"input_schema,omitempty"`
}

// MCPToolsView aggregates canonical MCP tools and resources for `flowsk mcp tools`.
type MCPToolsView struct {
	// Tools lists registered Flowsk MCP tools.
	Tools []MCPToolItemView `json:"tools"`

	// Resources lists registered read-only Flowsk MCP resources.
	Resources []mcp.ResourceSpec `json:"resources"`

	// IncludeSchema indicates whether full JSON Schemas are included.
	IncludeSchema bool `json:"include_schema"`
}

// MCPClientSnippetView provides copy-paste setup instructions for one AI harness.
type MCPClientSnippetView struct {
	// Client identifies the target harness ("claude", "gemini", "antigravity", "codex", "chatgpt").
	Client string `json:"client"`

	// ConfigPathHint indicates where the client reads its MCP config.
	ConfigPathHint string `json:"config_path_hint"`

	// ConfigSnippet contains the copy-paste JSON/TOML/CLI setup block.
	ConfigSnippet string `json:"config_snippet"`

	// SystemPrompt contains a minimal token-frugal agent instruction snippet.
	SystemPrompt string `json:"system_prompt"`
}

// MCPGuideView holds onboarding configurations rendered by `flowsk mcp guide`.
type MCPGuideView struct {
	// TargetClient echoes the requested client filter ("all" or specific harness).
	TargetClient string `json:"target_client"`

	// Snippets holds the matching harness setup blocks.
	Snippets []MCPClientSnippetView `json:"snippets"`
}

// ServerRunner executes the HTTP/ConnectRPC Flowsk API daemon (`flowsk serve`).
type ServerRunner interface {
	// RunServer starts the ConnectRPC server and blocks until ctx is canceled or fatal error.
	RunServer(ctx context.Context, cfg ServeConfig) error
}

// MCPRunner constructs the Flowsk Model Context Protocol server for `flowsk mcp serve`.
type MCPRunner interface {
	// NewMCPServer builds an MCP Server bound to cfg.
	NewMCPServer(cfg mcp.Config) mcp.Server
}

// WorkspaceClient defines the local/remote client port for tenant workspaces and
// registered human/agent actors.
type WorkspaceClient interface {
	// CreateWorkspace provisions a new multi-tenant workspace.
	CreateWorkspace(ctx context.Context, in CreateWorkspaceInput) (WorkspaceView, error)

	// ListWorkspaces lists accessible workspaces.
	ListWorkspaces(ctx context.Context, in ListWorkspacesInput) (WorkspaceListResult, error)

	// GetWorkspace fetches a single workspace by UUID or slug.
	GetWorkspace(ctx context.Context, workspaceRef string) (WorkspaceView, error)

	// RegisterActor registers or updates a human, AI agent, or CI actor in a workspace.
	RegisterActor(ctx context.Context, in RegisterActorInput) (ActorView, error)

	// ListActors lists registered actors within a workspace.
	ListActors(ctx context.Context, in ListActorsInput) (ActorListResult, error)
}

// DeleteProjectInput carries parameters for `flowsk project delete`.
type DeleteProjectInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the target project UUID, slug, or key.
	Project string `json:"project"`

	// Actor identifies the principal deleting the project.
	Actor string `json:"actor,omitempty"`
}

// DeleteProjectResultView reports soft-deletion of a project (with non-destructive
// detachment of any sub-project bindings).
type DeleteProjectResultView struct {
	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// DeletedProjectID is the soft-deleted project UUID.
	DeletedProjectID string `json:"deleted_project_id"`

	// DeletedKey is the uppercase key of the deleted project.
	DeletedKey string `json:"deleted_key,omitempty"`
}

// BindSubprojectInput carries parameters for `flowsk project bind`.
type BindSubprojectInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// ParentProject identifies the parent macro project UUID, slug, or key.
	ParentProject string `json:"parent_project"`

	// ChildProject identifies the child sub-project UUID, slug, or key.
	ChildProject string `json:"child_project"`

	// ScopeSubpath holds an optional clean relative subpath (never an absolute host path).
	ScopeSubpath string `json:"scope_subpath,omitempty"`

	// Actor identifies the principal creating the binding.
	Actor string `json:"actor,omitempty"`
}

// UnbindSubprojectInput carries parameters for `flowsk project unbind`.
type UnbindSubprojectInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// ParentProject identifies the parent macro project UUID, slug, or key.
	ParentProject string `json:"parent_project"`

	// ChildProject identifies the child sub-project UUID, slug, or key.
	ChildProject string `json:"child_project"`

	// Actor identifies the principal removing the binding.
	Actor string `json:"actor,omitempty"`
}

// UnbindSubprojectResultView reports non-destructive removal of a sub-project binding.
type UnbindSubprojectResultView struct {
	// ParentProject is the parent project key.
	ParentProject string `json:"parent_project"`

	// ChildProject is the child sub-project key.
	ChildProject string `json:"child_project"`

	// Removed reports whether an active binding edge existed and was removed.
	Removed bool `json:"removed"`
}

// ListProjectBindingsInput carries filter parameters for `flowsk project bindings`.
type ListProjectBindingsInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// ParentProject optionally filters edges by parent project UUID, slug, or key.
	ParentProject string `json:"parent_project,omitempty"`

	// ChildProject optionally filters edges by child project UUID, slug, or key.
	ChildProject string `json:"child_project,omitempty"`
}

// ProjectBindingView represents a directed parent->child sub-project edge.
type ProjectBindingView struct {
	// ID is the immutable binding UUID.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// ParentProjectID is the parent project UUID.
	ParentProjectID string `json:"parent_project_id"`

	// ParentKey is the parent project key prefix.
	ParentKey string `json:"parent_key,omitempty"`

	// ChildProjectID is the child sub-project UUID.
	ChildProjectID string `json:"child_project_id"`

	// ChildKey is the child sub-project key prefix.
	ChildKey string `json:"child_key,omitempty"`

	// ScopeSubpath holds the optional relative subfolder under the parent repo.
	ScopeSubpath string `json:"scope_subpath,omitempty"`

	// CreatedAt records when the binding was established in UTC.
	CreatedAt time.Time `json:"created_at"`
}

// InitResultView summarizes the outcome of `flowsk init`.
type InitResultView struct {
	// Project is the created or reused logical project.
	Project ProjectView `json:"project"`

	// LocalDir is the client-local folder bound in ~/.flowsk/local_paths.json.
	LocalDir string `json:"local_dir"`

	// HasDirectDotGit reports whether a direct .git entry was found in LocalDir.
	HasDirectDotGit bool `json:"has_direct_dot_git"`

	// ReusedExisting reports whether an existing project (or sibling Git worktree) was reused.
	ReusedExisting bool `json:"reused_existing"`

	// WorktreeOf holds the shared project key when LocalDir was auto-grouped as a Git worktree.
	WorktreeOf string `json:"worktree_of,omitempty"`

	// ParentKey holds the parent macro project key when auto-bound as a sub-project.
	ParentKey string `json:"parent_key,omitempty"`

	// ScopeSubpath holds the relative subpath under ParentKey when auto-bound.
	ScopeSubpath string `json:"scope_subpath,omitempty"`

	// AdoptedSubprojects lists existing child sub-project keys automatically adopted beneath LocalDir.
	AdoptedSubprojects []string `json:"adopted_subprojects,omitempty"`

	// Worktrees lists discovered Git worktrees and commits for this project on this machine.
	Worktrees []WorktreeCommitView `json:"worktrees,omitempty"`
}

// MarkdownDocView represents an extended `.md` document attached to a task or project.
type MarkdownDocView struct {
	// EntityKind identifies "task" or "project".
	EntityKind string `json:"entity_kind"`

	// EntityKey is the compact task identifier (e.g. "CORE-1") or project key (e.g. "CORE").
	EntityKey string `json:"entity_key"`

	// EntityID is the target entity UUID.
	EntityID string `json:"entity_id"`

	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// HasMarkdownDoc reports whether a Markdown document currently exists for the entity.
	HasMarkdownDoc bool `json:"has_markdown_doc"`

	// Markdown holds the UTF-8 Markdown content when fetched or updated.
	Markdown string `json:"markdown,omitempty"`

	// Action describes the operation performed ("get", "put", "delete").
	Action string `json:"action"`
}

// BundledTaskView pairs a full TaskView (including dependencies and comments)
// with its optional extended Markdown specification body inside a composed blueprint.
type BundledTaskView struct {
	// Task holds full task metadata, acceptance criteria, dependencies, and comments.
	Task TaskView `json:"task"`

	// Markdown holds the contents of `<task_id>.md` when HasMarkdownDoc is true.
	Markdown string `json:"markdown,omitempty"`
}

// BlueprintBundleView represents a self-contained composed Markdown blueprint for
// a single strategic goal (`Kind == "goal"`) or an entire project (`Kind == "project"`),
// aggregating project charter, goal success criteria, execution summary table,
// dependency edges, comments, and every task's `.md` specification.
type BlueprintBundleView struct {
	// Kind identifies the bundle scope ("goal" or "project").
	Kind string `json:"kind"`

	// Project holds the owning project metadata.
	Project ProjectView `json:"project"`

	// ProjectMarkdown holds the project's `.md` charter when included and present.
	ProjectMarkdown string `json:"project_markdown,omitempty"`

	// Goal holds the target goal metadata when Kind == "goal".
	Goal *ObjectiveView `json:"goal,omitempty"`

	// Goals lists project goals when Kind == "project".
	Goals []ObjectiveView `json:"goals,omitempty"`

	// Tasks lists hydrated tasks and their inline `.md` specifications in execution order.
	Tasks []BundledTaskView `json:"tasks"`

	// OpenQuestionsCount reports how many open questions belong to the bundled goal or project.
	OpenQuestionsCount int `json:"open_questions_count,omitempty"`

	// Questions lists open and answered clarification questions relevant to the bundle.
	Questions []QuestionView `json:"questions,omitempty"`

	// Markdown contains the complete composed GitHub-Flavored Markdown blueprint document.
	Markdown string `json:"markdown"`
}

// QuestionOptionView describes one selectable choice on a structured Question.
type QuestionOptionView struct {
	// ID is the stable option identifier unique within the question.
	ID string `json:"id"`

	// Label is the concise human-facing option title.
	Label string `json:"label"`

	// Description provides an optional one-line trade-off hint.
	Description string `json:"description,omitempty"`

	// Recommended marks this option as the preferred default choice.
	Recommended bool `json:"recommended,omitempty"`
}

// CreateQuestionInput carries parameters for `flowsk question ask` (`create`).
type CreateQuestionInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project identifies the owning project UUID, slug, or key.
	Project string `json:"project"`

	// Objective optionally links the question to an objective UUID, slug, or key.
	Objective string `json:"objective,omitempty"`

	// Task optionally links the question to a task UUID or compact key (e.g., "FLW-12").
	Task string `json:"task,omitempty"`

	// Tasks optionally links the question to multiple task UUIDs or compact keys.
	Tasks []string `json:"tasks,omitempty"`

	// Title is the concise single-line question headline.
	Title string `json:"title"`

	// Context provides optional Markdown background details and candidate options.
	Context string `json:"context,omitempty"`

	// Priority ranks question urgency (0=none, 1=urgent .. 4=low).
	Priority int `json:"priority"`

	// AnswerMode specifies text, single_select, or multi_select.
	AnswerMode string `json:"answer_mode,omitempty"`

	// Options defines selectable choices for structured answer modes.
	Options []QuestionOptionView `json:"options,omitempty"`

	// AllowCustomAnswer optionally overrides whether custom notes/answers are allowed (default true).
	AllowCustomAnswer *bool `json:"allow_custom_answer,omitempty"`

	// Force bypasses the soft server-side deduplication check when true.
	Force bool `json:"force,omitempty"`

	// GitBranch optionally associates this question with a logical Git branch.
	GitBranch string `json:"git_branch,omitempty"`

	// Actor identifies the human or agent raising the question.
	Actor string `json:"actor,omitempty"`
}

// ListQuestionsInput carries filter parameters for `flowsk question list`.
type ListQuestionsInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally filters questions by project UUID, slug, or key.
	Project string `json:"project,omitempty"`

	// Objective optionally filters questions linked to an objective UUID, slug, or key.
	Objective string `json:"objective,omitempty"`

	// Task optionally filters questions linked to a task UUID or key.
	Task string `json:"task,omitempty"`

	// Status optionally filters by lifecycle status ("open", "answered", "dismissed").
	Status string `json:"status,omitempty"`

	// Query optionally matches across identifier, title, context, and answer text.
	Query string `json:"query,omitempty"`

	// GitBranch optionally restricts results to questions matching a logical feature branch.
	GitBranch string `json:"git_branch,omitempty"`

	// AllBranches disables default feature-branch isolation when true.
	AllBranches bool `json:"all_branches,omitempty"`

	// UnbranchedOnly restricts results to questions with no direct or inherited branch when true.
	UnbranchedOnly bool `json:"unbranched_only,omitempty"`

	// Limit caps the maximum number of questions returned.
	Limit int `json:"limit"`

	// Cursor holds an opaque pagination cursor.
	Cursor string `json:"cursor,omitempty"`
}

// UpdateQuestionInput carries partial updates for `flowsk question update`.
type UpdateQuestionInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup when Question or Objective is project-relative.
	Project string `json:"project,omitempty"`

	// Question identifies the target question UUID or compact key (e.g., "FLW-Q1").
	Question string `json:"question"`

	// Title updates the question headline when non-nil.
	Title *string `json:"title,omitempty"`

	// Context updates the Markdown context when non-nil.
	Context *string `json:"context,omitempty"`

	// Priority updates the priority rank (0..4) when non-nil.
	Priority *int `json:"priority,omitempty"`

	// Objective updates or clears the linked objective when non-nil ("" clears).
	Objective *string `json:"objective,omitempty"`

	// Task updates or clears the linked task when non-nil ("" clears).
	Task *string `json:"task,omitempty"`

	// Tasks replaces all linked tasks when ReplaceTasks is true.
	Tasks []string `json:"tasks,omitempty"`

	// ReplaceTasks replaces linked tasks with Tasks when true.
	ReplaceTasks bool `json:"replace_tasks,omitempty"`

	// AddTasks attaches additional tasks without removing existing links.
	AddTasks []string `json:"add_tasks,omitempty"`

	// RemoveTasks detaches specified tasks from this question.
	RemoveTasks []string `json:"remove_tasks,omitempty"`

	// AnswerMode updates the answer mode when non-nil.
	AnswerMode *string `json:"answer_mode,omitempty"`

	// Options replaces structured choices when ReplaceOptions is true.
	Options []QuestionOptionView `json:"options,omitempty"`

	// ReplaceOptions updates structured choices from Options when true.
	ReplaceOptions bool `json:"replace_options,omitempty"`

	// AllowCustomAnswer updates whether custom answers/notes are permitted when non-nil.
	AllowCustomAnswer *bool `json:"allow_custom_answer,omitempty"`

	// GitBranch updates the associated logical Git branch when non-nil (empty string clears it).
	GitBranch *string `json:"git_branch,omitempty"`

	// ClearGitBranch explicitly clears the associated logical Git branch when true.
	ClearGitBranch bool `json:"clear_git_branch,omitempty"`

	// Actor identifies the principal updating the question.
	Actor string `json:"actor,omitempty"`
}

// AnswerQuestionInput carries parameters for `flowsk question answer`.
type AnswerQuestionInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup when Question is resolved locally.
	Project string `json:"project,omitempty"`

	// Question identifies the target question UUID or compact key (e.g., "FLW-Q1").
	Question string `json:"question"`

	// Answer holds the authoritative Markdown answer or supplemental note.
	Answer string `json:"answer,omitempty"`

	// SelectedOptionIDs lists option IDs selected for structured questions.
	SelectedOptionIDs []string `json:"selected_option_ids,omitempty"`

	// Actor identifies the principal answering the question.
	Actor string `json:"actor,omitempty"`
}

// SubmitQuestionInput carries parameters for `flowsk question submit`.
type SubmitQuestionInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup.
	Project string `json:"project,omitempty"`

	// Question identifies the target question UUID or compact key.
	Question string `json:"question"`

	// Note records an optional external tracking reference (e.g., ClickUp ticket/comment link).
	Note string `json:"note,omitempty"`

	// PushClickUp posts a neutral zero-branding comment to the linked ClickUp task and links the thread.
	PushClickUp bool `json:"push_clickup,omitempty"`

	// CommentBody optionally overrides the auto-composed neutral comment body when PushClickUp is true.
	CommentBody string `json:"comment_body,omitempty"`

	// NotifyAll requests upstream participant notifications when PushClickUp is true.
	NotifyAll bool `json:"notify_all,omitempty"`

	// Connection optionally selects a ClickUp connection UUID or display name when PushClickUp is true.
	Connection string `json:"connection,omitempty"`

	// Actor identifies the principal marking the question as submitted externally.
	Actor string `json:"actor,omitempty"`
}

// QuestionExternalReplyView represents one synchronized reply posted on an external tracker thread.
type QuestionExternalReplyView struct {
	// ID is the immutable upstream reply identifier.
	ID string `json:"id"`

	// AuthorID is the optional upstream user identifier of the reply author.
	AuthorID string `json:"author_id,omitempty"`

	// AuthorName is the display name of the reply author.
	AuthorName string `json:"author_name,omitempty"`

	// Body is the reply text returned by the external tracker.
	Body string `json:"body"`

	// CreatedAt is the UTC timestamp when the reply was authored.
	CreatedAt time.Time `json:"created_at"`

	// IsSelf reports whether the reply was authored by the connected tracker account.
	IsSelf bool `json:"is_self,omitempty"`
}

// ReopenQuestionInput carries parameters for `flowsk question reopen`.
type ReopenQuestionInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup.
	Project string `json:"project,omitempty"`

	// Question identifies the target question UUID or compact key.
	Question string `json:"question"`

	// Note optionally explains why the question is being reopened.
	Note string `json:"note,omitempty"`

	// Actor identifies the principal reopening the question.
	Actor string `json:"actor,omitempty"`
}

// DismissQuestionInput carries parameters for `flowsk question dismiss`.
type DismissQuestionInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup.
	Project string `json:"project,omitempty"`

	// Question identifies the target question UUID or compact key.
	Question string `json:"question"`

	// Reason records an optional dismissal rationale.
	Reason string `json:"reason,omitempty"`

	// Actor identifies the principal dismissing the question.
	Actor string `json:"actor,omitempty"`
}

// DeleteQuestionInput carries parameters for `flowsk question delete`.
type DeleteQuestionInput struct {
	// Workspace identifies the owning workspace UUID or slug.
	Workspace string `json:"workspace"`

	// Project optionally scopes lookup.
	Project string `json:"project,omitempty"`

	// Question identifies the target question UUID or compact key.
	Question string `json:"question"`

	// Actor identifies the principal deleting the question.
	Actor string `json:"actor,omitempty"`
}

// QuestionView represents an open, submitted, answered, or dismissed clarification question.
type QuestionView struct {
	// ID is the immutable question UUID or identifier.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// ProjectID identifies the owning project.
	ProjectID string `json:"project_id"`

	// Key is the compact project-prefixed question key (e.g., "FLW-Q1").
	Key string `json:"key"`

	// ObjectiveKey holds the linked objective slug, key, or UUID when present.
	ObjectiveKey string `json:"objective_key,omitempty"`

	// TaskKey holds the primary linked task key or UUID when present.
	TaskKey string `json:"task_key,omitempty"`

	// TaskKeys holds all linked task keys or UUIDs in deterministic order.
	TaskKeys []string `json:"task_keys,omitempty"`

	// TaskIDs holds all linked task UUIDs in deterministic order.
	TaskIDs []string `json:"task_ids,omitempty"`

	// Title is the concise question headline.
	Title string `json:"title"`

	// Context holds the optional Markdown background details.
	Context string `json:"context,omitempty"`

	// Status tracks the resolution lifecycle ("open", "submitted", "answered", "dismissed").
	Status string `json:"status"`

	// Priority ranks urgency (0=none, 1=urgent .. 4=low).
	Priority int `json:"priority"`

	// AnswerMode indicates text, single_select, or multi_select.
	AnswerMode string `json:"answer_mode,omitempty"`

	// Options lists structured selectable choices when defined.
	Options []QuestionOptionView `json:"options,omitempty"`

	// AllowCustomAnswer indicates whether custom notes/answers are permitted.
	AllowCustomAnswer bool `json:"allow_custom_answer,omitempty"`

	// SelectedOptionIDs lists selected option identifiers recorded upon resolution.
	SelectedOptionIDs []string `json:"selected_option_ids,omitempty"`

	// Answer holds the authoritative Markdown answer or dismissal rationale once resolved.
	Answer string `json:"answer,omitempty"`

	// SubmittedAt is the UTC timestamp when the question was marked externally submitted.
	SubmittedAt *time.Time `json:"submitted_at,omitempty"`

	// SubmittedNote records an optional external tracking note (e.g., ClickUp reference).
	SubmittedNote string `json:"submitted_note,omitempty"`

	// ExternalProvider identifies the linked upstream tracker provider (e.g., "clickup").
	ExternalProvider string `json:"external_provider,omitempty"`

	// ExternalTaskID identifies the upstream task hosting the published question comment.
	ExternalTaskID string `json:"external_task_id,omitempty"`

	// ExternalCommentID identifies the top-level upstream comment thread root.
	ExternalCommentID string `json:"external_comment_id,omitempty"`

	// ExternalCommentURL holds an optional validated HTTP(S) link to the upstream task/comment.
	ExternalCommentURL string `json:"external_comment_url,omitempty"`

	// ExternalReplies holds chronologically ordered replies synced from the external thread.
	ExternalReplies []QuestionExternalReplyView `json:"external_replies,omitempty"`

	// ExternalLastSyncedAt records the UTC timestamp of the last reply sync attempt.
	ExternalLastSyncedAt *time.Time `json:"external_last_synced_at,omitempty"`

	// AskedBy identifies the actor handle or UUID that raised the question.
	AskedBy string `json:"asked_by,omitempty"`

	// AnsweredBy identifies the actor handle or UUID that answered or dismissed the question.
	AnsweredBy string `json:"answered_by,omitempty"`

	// AnsweredAt is the UTC resolution timestamp when answered or dismissed.
	AnsweredAt *time.Time `json:"answered_at,omitempty"`

	// GitBranch holds the optional logical Git branch name associated with this question.
	GitBranch string `json:"git_branch,omitempty"`

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`

	// UpdatedAt is the UTC last-modified timestamp.
	UpdatedAt time.Time `json:"updated_at"`
}

// QuestionListResult wraps paginated questions for `flowsk question list`.
type QuestionListResult struct {
	// Items holds the matching question views.
	Items []QuestionView `json:"items"`

	// NextCursor holds an optional pagination continuation token.
	NextCursor string `json:"next_cursor,omitempty"`
}

// DeleteQuestionResultView confirms soft-deletion of a question.
type DeleteQuestionResultView struct {
	// WorkspaceID identifies the owning workspace.
	WorkspaceID string `json:"workspace_id"`

	// DeletedQuestionID is the soft-deleted question UUID or ID.
	DeletedQuestionID string `json:"deleted_question_id"`

	// DeletedKey is the compact question key (e.g., "FLW-Q1") when available.
	DeletedKey string `json:"deleted_key,omitempty"`
}

// PurgeArchivedView summarizes permanent deletion of all archived tasks in a workspace.
type PurgeArchivedView struct {
	// WorkspaceID identifies the purged workspace.
	WorkspaceID string `json:"workspace_id"`

	// DeletedTaskCount is the number of archived tasks permanently deleted from the database.
	DeletedTaskCount int `json:"deleted_task_count"`

	// DeletedMarkdownCount is the number of associated task `.md` files removed from global storage.
	DeletedMarkdownCount int `json:"deleted_markdown_count"`

	// DeletedTaskKeys lists the compact task keys permanently removed.
	DeletedTaskKeys []string `json:"deleted_task_keys,omitempty"`
}

// OrphanReportView summarizes detected orphan `.md` files and broken DB Markdown flags.
type OrphanReportView struct {
	// WorkspaceID identifies the inspected workspace.
	WorkspaceID string `json:"workspace_id"`

	// OrphanTaskFilesCount counts `.md` files in `tasks/<ws>/` without an active DB task.
	OrphanTaskFilesCount int `json:"orphan_task_files_count"`

	// MissingTaskFilesCount counts active DB tasks with `has_markdown_doc=true` missing their `.md` file.
	MissingTaskFilesCount int `json:"missing_task_files_count"`

	// OrphanProjectFilesCount counts `.md` files in `projects/<ws>/` without an active DB project.
	OrphanProjectFilesCount int `json:"orphan_project_files_count"`

	// MissingProjectFilesCount counts active DB projects with `has_markdown_doc=true` missing their `.md` file.
	MissingProjectFilesCount int `json:"missing_project_files_count"`

	// TotalIssues is the total number of detected discrepancies across tasks and projects.
	TotalIssues int `json:"total_issues"`

	// IssueSummaries lists concise diagnostic lines (never exposing host filesystem paths).
	IssueSummaries []string `json:"issue_summaries,omitempty"`
}

// PruneResultView summarizes reconciliation performed by `flowsk prune`.
type PruneResultView struct {
	// WorkspaceID identifies the pruned workspace.
	WorkspaceID string `json:"workspace_id"`

	// DryRun reports whether `flowsk prune --dry-run` ran without mutating state.
	DryRun bool `json:"dry_run"`

	// RemovedTaskFilesCount counts orphan task `.md` files removed (or matched in dry-run).
	RemovedTaskFilesCount int `json:"removed_task_files_count"`

	// ClearedTaskRefsCount counts broken task `has_markdown_doc` flags reset.
	ClearedTaskRefsCount int `json:"cleared_task_refs_count"`

	// RemovedProjectFilesCount counts orphan project `.md` files removed (or matched in dry-run).
	RemovedProjectFilesCount int `json:"removed_project_files_count"`

	// ClearedProjectRefsCount counts broken project `has_markdown_doc` flags reset.
	ClearedProjectRefsCount int `json:"cleared_project_refs_count"`

	// TotalCleaned is the total number of reconciled orphan files and broken flags.
	TotalCleaned int `json:"total_cleaned"`

	// CleanedSummaries lists human-readable reconciliation lines.
	CleanedSummaries []string `json:"cleaned_summaries,omitempty"`
}

// SkillInstallItemView summarizes a single AI provider `SKILL.md` installation outcome.
type SkillInstallItemView struct {
	// ProviderID is the canonical provider slug ("claude", "codex", "antigravity", etc.).
	ProviderID string `json:"provider_id"`

	// ProviderName is the human-readable AI agent name.
	ProviderName string `json:"provider_name"`

	// SkillPath is the absolute path of the installed `SKILL.md`.
	SkillPath string `json:"skill_path"`

	// Action reports "installed", "updated", or "unchanged".
	Action string `json:"action"`

	// SHA256 is the verified hex SHA-256 digest of the installed `SKILL.md`.
	SHA256 string `json:"sha256"`

	// PreviousSHA256 holds the prior digest when Action == "updated".
	PreviousSHA256 string `json:"previous_sha256,omitempty"`

	// MCPConfigured reports whether the provider's MCP configuration already mentions `flowsk`.
	MCPConfigured bool `json:"mcp_configured"`

	// MCPConfigPath is the provider's primary MCP config file hint, if applicable.
	MCPConfigPath string `json:"mcp_config_path,omitempty"`
}

// MCPInstallItemView records the result of registering or updating the Flowsk MCP
// server inside one AI client configuration file during `flowsk install`.
type MCPInstallItemView struct {
	// ProviderID is the canonical provider slug (claude, codex, antigravity, gemini, cursor).
	ProviderID string `json:"provider_id"`

	// ProviderName is the human-readable AI client name.
	ProviderName string `json:"provider_name"`

	// ConfigPath is the configured MCP file path.
	ConfigPath string `json:"config_path"`

	// SyncedSecondaryPaths lists any secondary profile MCP config files synchronized alongside ConfigPath.
	SyncedSecondaryPaths []string `json:"synced_secondary_paths,omitempty"`

	// Command is the executable configured for `flowsk`.
	Command string `json:"command"`

	// Args lists the CLI arguments configured for `flowsk`.
	Args []string `json:"args"`

	// Action reports "installed", "updated", or "unchanged".
	Action string `json:"action"`
}

// InstallSkillView summarizes the execution of `flowsk install` across both
// global `SKILL.md` directories and client MCP server configuration files.
type InstallSkillView struct {
	// EmbeddedSHA256 is the canonical SHA-256 digest embedded in the running `flowsk` binary.
	EmbeddedSHA256 string `json:"embedded_sha256"`

	// InstalledCount counts newly created `SKILL.md` files.
	InstalledCount int `json:"installed_count"`

	// UpdatedCount counts overwritten `SKILL.md` files whose prior hash differed.
	UpdatedCount int `json:"updated_count"`

	// UnchangedCount counts `SKILL.md` files already matching EmbeddedSHA256.
	UnchangedCount int `json:"unchanged_count"`

	// Items lists per-provider `SKILL.md` installation outcomes.
	Items []SkillInstallItemView `json:"items"`

	// MCPInstalledCount counts newly registered `flowsk` MCP server entries.
	MCPInstalledCount int `json:"mcp_installed_count"`

	// MCPUpdatedCount counts refreshed `flowsk` MCP server entries.
	MCPUpdatedCount int `json:"mcp_updated_count"`

	// MCPUnchangedCount counts `flowsk` MCP server entries already up to date.
	MCPUnchangedCount int `json:"mcp_unchanged_count"`

	// MCPItems lists per-provider MCP configuration outcomes.
	MCPItems []MCPInstallItemView `json:"mcp_items,omitempty"`
}

// SkillUninstallItemView records the result of removing `SKILL.md` from one AI provider.
type SkillUninstallItemView struct {
	// ProviderID is the canonical provider slug.
	ProviderID string `json:"provider_id"`

	// ProviderName is the human-readable AI tool name.
	ProviderName string `json:"provider_name"`

	// SkillPath is the target `SKILL.md` path inspected/removed.
	SkillPath string `json:"skill_path"`

	// Action is "removed" or "not_found".
	Action string `json:"action"`
}

// MCPUninstallItemView records the result of removing the Flowsk MCP server from one AI client config.
type MCPUninstallItemView struct {
	// ProviderID is the canonical provider slug.
	ProviderID string `json:"provider_id"`

	// ProviderName is the human-readable AI client name.
	ProviderName string `json:"provider_name"`

	// ConfigPath is the configured MCP file path inspected/updated.
	ConfigPath string `json:"config_path"`

	// Action is "removed" or "not_found".
	Action string `json:"action"`
}

// UninstallSkillView summarizes the execution of `flowsk uninstall` across both
// global `SKILL.md` directories and client MCP server configuration files.
type UninstallSkillView struct {
	// RemovedSkillCount counts deleted `SKILL.md` files.
	RemovedSkillCount int `json:"removed_skill_count"`

	// NotFoundSkillCount counts selected skill paths that were already absent.
	NotFoundSkillCount int `json:"not_found_skill_count"`

	// SkillItems lists per-provider skill removal outcomes.
	SkillItems []SkillUninstallItemView `json:"skill_items,omitempty"`

	// RemovedMCPCount counts removed `flowsk` MCP server entries.
	RemovedMCPCount int `json:"removed_mcp_count"`

	// NotFoundMCPCount counts selected MCP configs where `flowsk` was already absent.
	NotFoundMCPCount int `json:"not_found_mcp_count"`

	// MCPItems lists per-provider MCP removal outcomes.
	MCPItems []MCPUninstallItemView `json:"mcp_items,omitempty"`
}

// DoctorCheckView represents one diagnostic subsystem check inside `flowsk doctor`.
type DoctorCheckView struct {
	// Name identifies the inspected subsystem ("home", "database", "migrations", "prune", "skills", "mcp").
	Name string `json:"name"`

	// Status is "ok", "warn", "fail", or "skip".
	Status string `json:"status"`

	// Summary is a concise human/agent status explanation.
	Summary string `json:"summary"`

	// Hint provides an actionable remediation command when Status is "warn" or "fail".
	Hint string `json:"hint,omitempty"`

	// Details lists optional diagnostic sub-bullets.
	Details []string `json:"details,omitempty"`
}

// DoctorSkillView reports per-provider `SKILL.md` hash and MCP registration status in `flowsk doctor`.
type DoctorSkillView struct {
	// ProviderID is the canonical provider slug.
	ProviderID string `json:"provider_id"`

	// ProviderName is the human-readable AI tool name.
	ProviderName string `json:"provider_name"`

	// Detected reports whether the provider's home folder exists on this machine.
	Detected bool `json:"detected"`

	// Installed reports whether `<provider>/skills/flowsk/SKILL.md` exists on disk.
	Installed bool `json:"installed"`

	// UpToDate reports whether InstalledSHA256 matches ExpectedSHA256.
	UpToDate bool `json:"up_to_date"`

	// InstalledSHA256 is the hex SHA-256 of the on-disk `SKILL.md`, if installed.
	InstalledSHA256 string `json:"installed_sha256,omitempty"`

	// ExpectedSHA256 is the hex SHA-256 embedded in the running `flowsk` binary.
	ExpectedSHA256 string `json:"expected_sha256"`

	// SkillPath is the target `SKILL.md` path for this provider.
	SkillPath string `json:"skill_path"`

	// MCPConfigured reports whether the provider's MCP config mentions `flowsk`.
	MCPConfigured bool `json:"mcp_configured"`

	// UnsyncedMCPPaths lists secondary profile MCP config files (e.g. T3 Code Antigravity profiles)
	// where `flowsk` is missing or out of sync when this provider is installed/configured.
	UnsyncedMCPPaths []string `json:"unsynced_mcp_paths,omitempty"`
}

// DoctorReportView aggregates all diagnostic checks produced by `flowsk doctor`.
type DoctorReportView struct {
	// Version is the semantic version of the running `flowsk` binary.
	Version string `json:"version"`

	// Mode indicates "local" or "remote".
	Mode string `json:"mode"`

	// InstanceID holds the resolved permanent immutable Flowsk instance UUID, if available.
	InstanceID string `json:"instance_id,omitempty"`

	// EmbeddedSkillSHA256 is the hex SHA-256 digest of the embedded `SKILL.md`.
	EmbeddedSkillSHA256 string `json:"embedded_skill_sha256"`

	// OKCount counts passing subsystem checks.
	OKCount int `json:"ok_count"`

	// WarnCount counts warning subsystem checks.
	WarnCount int `json:"warn_count"`

	// FailCount counts failing subsystem checks.
	FailCount int `json:"fail_count"`

	// Checks lists individual subsystem diagnostic entries.
	Checks []DoctorCheckView `json:"checks"`

	// Skills lists per-provider skill installation & hash verification statuses.
	Skills []DoctorSkillView `json:"skills"`
}

// UpdateCheckView summarizes GitHub release inspection performed by `flowsk update`.
type UpdateCheckView struct {
	// Repo is the GitHub `owner/repo` slug inspected (default "mindmain/flowsk").
	Repo string `json:"repo"`

	// CurrentVersion is the semantic version of the running `flowsk` binary.
	CurrentVersion string `json:"current_version"`

	// LatestVersion is the latest published GitHub release/tag version, if any.
	LatestVersion string `json:"latest_version,omitempty"`

	// Status is "up_to_date", "update_available", "ahead", or "unpublished".
	Status string `json:"status"`

	// UpdateAvailable is true when LatestVersion is newer than CurrentVersion.
	UpdateAvailable bool `json:"update_available"`

	// ReleaseURL links to the GitHub release page when available.
	ReleaseURL string `json:"release_url,omitempty"`

	// PublishedAt holds the UTC ISO-8601 release timestamp when available.
	PublishedAt string `json:"published_at,omitempty"`

	// UpgradeCommand provides the one-line command to install the latest release when UpdateAvailable is true.
	UpgradeCommand string `json:"upgrade_command,omitempty"`

	// Message provides a human-readable summary of the update check.
	Message string `json:"message"`
}

// DockerImageTagView describes one public GHCR image tag inspected by `flowsk docker images`.
type DockerImageTagView struct {
	// Image is the OCI image repository name (for example, "ghcr.io/mindmain/flowsk").
	Image string `json:"image"`

	// Tag is the OCI image tag string (for example, "v1.2.0" or "latest").
	Tag string `json:"tag"`

	// Available reports whether the tag is pullable from the registry.
	Available bool `json:"available"`

	// IsSemver reports whether Tag parses as a semantic version.
	IsSemver bool `json:"is_semver"`

	// IsPrerelease reports whether Tag carries a semver prerelease suffix.
	IsPrerelease bool `json:"is_prerelease"`

	// UsedBy lists registered `kind: docker` profile names in `~/.flowsk/config.yaml` pinning this tag.
	UsedBy []string `json:"used_by,omitempty"`
}

// DockerImageListView aggregates GHCR image discovery results for `flowsk docker images`.
type DockerImageListView struct {
	// Image is the inspected OCI image repository name.
	Image string `json:"image"`

	// IncludePrereleases reports whether prerelease tags were included in Items.
	IncludePrereleases bool `json:"include_prereleases,omitempty"`

	// Status is "ok" or "unpublished".
	Status string `json:"status"`

	// Message provides an optional status or remediation hint (such as when unpublished).
	Message string `json:"message,omitempty"`

	// Items holds the discovered image tags sorted newest semver first.
	Items []DockerImageTagView `json:"items"`
}

// DockerInstallInput carries validated parameters for `flowsk docker install`.
type DockerInstallInput struct {
	// Profile is the validated profile slug (defaults to "docker").
	Profile string `json:"profile"`

	// Image is the OCI image repository without tag.
	Image string `json:"image,omitempty"`

	// Tag is the explicit image tag (empty resolves latest stable semver from GHCR).
	Tag string `json:"tag,omitempty"`

	// Port is the host TCP port bound to container port 8080.
	Port int `json:"port"`

	// BindHost is the host loopback or interface address bound on the host.
	BindHost string `json:"bind_host,omitempty"`

	// DBDriver selects "sqlite" or "postgres" persistence inside the container.
	DBDriver string `json:"db_driver"`

	// EnableAuth requests an auto-generated bearer secret when AuthToken is empty.
	EnableAuth bool `json:"enable_auth,omitempty"`

	// AuthToken specifies an explicit bearer authentication secret.
	AuthToken string `json:"auth_token,omitempty"`

	// DisableUI disables the embedded Angular Web UI when true.
	DisableUI bool `json:"disable_ui,omitempty"`

	// LocalImage skips GHCR registry verification and `docker compose pull` when true.
	LocalImage bool `json:"local_image,omitempty"`

	// DryRun computes the deployment plan without writing files or invoking Docker.
	DryRun bool `json:"dry_run,omitempty"`

	// ComposeDir specifies the client-local managed compose directory (`~/.flowsk/docker/<profile>`).
	ComposeDir string `json:"compose_dir,omitempty"`

	// DefaultWorkspace sets the container's FLOWSK_DEFAULT_WORKSPACE when explicitly configured.
	DefaultWorkspace string `json:"default_workspace,omitempty"`
}

// DockerInstallView summarizes the outcome of `flowsk docker install`.
type DockerInstallView struct {
	// Profile is the registered (or simulated) Flowsk profile slug.
	Profile string `json:"profile"`

	// Image is the OCI image repository deployed.
	Image string `json:"image"`

	// Tag is the resolved OCI image tag deployed.
	Tag string `json:"tag"`

	// ContainerName is the primary Flowsk container name (`flowsk-<profile>-server`).
	ContainerName string `json:"container_name"`

	// StackPrefix is the isolated Docker Compose project name (`flowsk-<profile>`).
	StackPrefix string `json:"stack_prefix"`

	// ComposeDir is the client-local directory holding `docker-compose.yml` and `.env`.
	ComposeDir string `json:"compose_dir"`

	// Port is the bound host TCP port.
	Port int `json:"port"`

	// BindHost is the host interface address bound for the published port.
	BindHost string `json:"bind_host"`

	// DBDriver is the configured container database backend ("sqlite" or "postgres").
	DBDriver string `json:"db_driver"`

	// ServerURL is the reachable ConnectRPC/Web UI HTTP base URL persisted in config.yaml.
	ServerURL string `json:"server_url"`

	// AuthToken is either empty, redacted (`***REDACTED***`), or raw when `--redact=false`.
	AuthToken string `json:"auth_token,omitempty"`

	// HasAuth reports whether bearer authentication is configured on the stack.
	HasAuth bool `json:"has_auth"`

	// InstanceID holds the permanent UUID captured from `/api/ui-config`, if available.
	InstanceID string `json:"instance_id,omitempty"`

	// UIEnabled reports whether the embedded Web UI is enabled inside the container.
	UIEnabled bool `json:"ui_enabled"`

	// LocalImage reports whether `--local-image` was used without GHCR pull.
	LocalImage bool `json:"local_image,omitempty"`

	// DryRun reports whether `--dry-run` simulated installation without mutations.
	DryRun bool `json:"dry_run,omitempty"`

	// Active reports whether this profile is currently `active-profile` in config.yaml.
	Active bool `json:"active"`

	// ConfigFile is the `~/.flowsk/config.yaml` path updated on disk.
	ConfigFile string `json:"config_file,omitempty"`

	// SwitchCommand provides the exact `flowsk config use <name>` command when Active is false.
	SwitchCommand string `json:"switch_command,omitempty"`
}

// DockerStatusInput carries registered profile metadata for `flowsk docker status`.
type DockerStatusInput struct {
	// Profile is the Flowsk Docker profile slug.
	Profile string `json:"profile"`

	// Active reports whether Profile is currently set as `active-profile` in config.yaml.
	Active bool `json:"active"`

	// Image is the configured OCI image repository from config.yaml.
	Image string `json:"image,omitempty"`

	// Tag is the configured OCI image tag from config.yaml.
	Tag string `json:"tag,omitempty"`

	// ContainerName is the primary container name from config.yaml.
	ContainerName string `json:"container_name,omitempty"`

	// StackPrefix is the Docker Compose project prefix from config.yaml.
	StackPrefix string `json:"stack_prefix,omitempty"`

	// ComposeDir is the managed compose directory path from config.yaml.
	ComposeDir string `json:"compose_dir,omitempty"`

	// Port is the mapped host TCP port from config.yaml.
	Port int `json:"port,omitempty"`

	// DBDriver is the configured container database backend from config.yaml.
	DBDriver string `json:"db_driver,omitempty"`

	// ServerURL is the ConnectRPC/Web UI base URL from config.yaml.
	ServerURL string `json:"server_url,omitempty"`

	// AuthToken is the optional bearer secret used to probe `/api/ui-config`.
	AuthToken string `json:"auth_token,omitempty"`

	// InstanceID is the cached permanent UUID stored in config.yaml.
	InstanceID string `json:"instance_id,omitempty"`
}

// DockerStatusItemView reports live container state and HTTP `/healthz` reachability
// for one registered Flowsk Docker profile.
type DockerStatusItemView struct {
	// Profile is the Flowsk Docker profile slug.
	Profile string `json:"profile"`

	// Active reports whether Profile is currently `active-profile` in config.yaml.
	Active bool `json:"active"`

	// Image is the OCI image repository.
	Image string `json:"image,omitempty"`

	// Tag is the OCI image tag.
	Tag string `json:"tag,omitempty"`

	// ContainerName is the primary Docker container name.
	ContainerName string `json:"container_name,omitempty"`

	// StackPrefix is the Docker Compose project prefix.
	StackPrefix string `json:"stack_prefix,omitempty"`

	// ComposeDir is the client-local managed compose directory.
	ComposeDir string `json:"compose_dir,omitempty"`

	// Port is the mapped host TCP port.
	Port int `json:"port,omitempty"`

	// DBDriver is the configured container database backend ("sqlite" or "postgres").
	DBDriver string `json:"db_driver,omitempty"`

	// State is the runtime state reported by Docker (`running`, `exited`, `stopped`, `missing`, etc.).
	State string `json:"state"`

	// Health is the Docker container health status (`healthy`, `starting`, `unhealthy`, etc.), if reported.
	Health string `json:"health,omitempty"`

	// Running reports whether the primary Flowsk container is running.
	Running bool `json:"running"`

	// HealthzOK reports whether `GET <serverURL>/healthz` succeeded with HTTP 200 OK.
	HealthzOK bool `json:"healthz_ok"`

	// ServerURL is the configured HTTP/ConnectRPC base URL.
	ServerURL string `json:"server_url,omitempty"`

	// InstanceID holds the permanent instance UUID reported by `/api/ui-config` or cached in config.yaml.
	InstanceID string `json:"instance_id,omitempty"`

	// ServerVersion holds the running container binary version tag reported by `/api/ui-config`, if reachable.
	ServerVersion string `json:"server_version,omitempty"`
}

// DockerStatusListView wraps inspected status entries for `flowsk docker status`.
type DockerStatusListView struct {
	// ConfigFile is the resolved `~/.flowsk/config.yaml` file inspected.
	ConfigFile string `json:"config_file,omitempty"`

	// Items holds status projections for the inspected Docker profile(s).
	Items []DockerStatusItemView `json:"items"`
}

// DockerActionView summarizes lifecycle mutations performed by `flowsk docker start|stop|remove`.
type DockerActionView struct {
	// Action identifies the operation completed ("started", "stopped", or "removed").
	Action string `json:"action"`

	// Profile is the target Flowsk Docker profile slug.
	Profile string `json:"profile"`

	// ContainerName is the primary container name associated with the profile.
	ContainerName string `json:"container_name,omitempty"`

	// ComposeDir is the client-local managed compose directory acted upon.
	ComposeDir string `json:"compose_dir,omitempty"`

	// ServerURL is the configured ConnectRPC/Web UI base URL for this profile.
	ServerURL string `json:"server_url,omitempty"`

	// PurgedVolumes reports whether named Docker volumes were destroyed (`--purge-volumes`).
	PurgedVolumes bool `json:"purged_volumes,omitempty"`

	// ConfigFile is the `~/.flowsk/config.yaml` file updated during `remove`, if applicable.
	ConfigFile string `json:"config_file,omitempty"`
}

// DockerUpgradeInput carries parameters for upgrading an existing managed Docker
// stack via `flowsk update --docker`.
type DockerUpgradeInput struct {
	// Profile is the Flowsk Docker profile slug owning the stack.
	Profile string `json:"profile"`

	// ComposeDir is the client-local directory holding `docker-compose.yml` and `.env`.
	ComposeDir string `json:"compose_dir"`

	// Image optionally overrides the OCI image repository; empty reads the compose file.
	Image string `json:"image,omitempty"`

	// NewTag selects the target OCI image tag; empty resolves the latest stable GHCR tag.
	NewTag string `json:"new_tag,omitempty"`

	// DBDriver optionally specifies "sqlite" or "postgres"; empty reads compose/`.env`.
	DBDriver string `json:"db_driver,omitempty"`

	// Port optionally overrides the `/healthz` probe port.
	Port int `json:"port,omitempty"`

	// AuthToken optionally supplies the bearer token for `/api/ui-config` probes.
	AuthToken string `json:"auth_token,omitempty"`

	// TakePreUpgradeSnapshot requests a pre-upgrade SQLite snapshot before upgrading.
	TakePreUpgradeSnapshot bool `json:"take_pre_upgrade_snapshot,omitempty"`

	// Force runs the upgrade even when PreviousTag already matches the resolved target tag.
	Force bool `json:"force,omitempty"`

	// LocalImage skips GHCR tag checks and `docker compose pull` when true.
	LocalImage bool `json:"local_image,omitempty"`

	// DryRun resolves the target tag without mutating files or containers.
	DryRun bool `json:"dry_run,omitempty"`
}

// DockerUpgradeView summarizes upgrading a managed Flowsk Docker stack.
type DockerUpgradeView struct {
	// Profile is the Flowsk Docker profile slug.
	Profile string `json:"profile"`

	// ComposeDir is the managed compose directory updated.
	ComposeDir string `json:"compose_dir"`

	// Image is the OCI image repository.
	Image string `json:"image"`

	// PreviousTag is the image tag before upgrading.
	PreviousTag string `json:"previous_tag"`

	// NewTag is the target image tag after upgrading.
	NewTag string `json:"new_tag"`

	// DBDriver is the active database driver ("sqlite" or "postgres").
	DBDriver string `json:"db_driver"`

	// SnapshotID holds the pre-upgrade SQLite snapshot ID, if captured.
	SnapshotID string `json:"snapshot_id,omitempty"`

	// InstanceID caches the permanent container UUID from `/api/ui-config`, if reachable.
	InstanceID string `json:"instance_id,omitempty"`

	// ServerURL is the HTTP base URL of the upgraded container.
	ServerURL string `json:"server_url,omitempty"`

	// AlreadyLatest reports whether PreviousTag already matched NewTag.
	AlreadyLatest bool `json:"already_latest,omitempty"`

	// DryRun reports whether Upgrade simulated without mutating state.
	DryRun bool `json:"dry_run,omitempty"`
}

// SyncEndpointRef identifies a source or target Flowsk peer endpoint for
// `flowsk sync` and live instance identity inspection.
type SyncEndpointRef struct {
	// Ref holds a named profile from `~/.flowsk/config.yaml`, an HTTP/HTTPS
	// ConnectRPC server URL, a local SQLite database file path, or empty for
	// the currently active CLI target.
	Ref string `json:"ref,omitempty"`

	// AuthToken optionally overrides the bearer token when connecting to a remote endpoint.
	AuthToken string `json:"auth_token,omitempty"`
}

// SyncEntityCountsView summarizes row and Markdown document counts across all
// 14 mirrored Flowsk collections (12 SQL tables + project/task mdstore docs).
type SyncEntityCountsView struct {
	// Workspaces is the count of rows in `workspaces`.
	Workspaces int64 `json:"workspaces"`

	// Actors is the count of rows in `actors`.
	Actors int64 `json:"actors"`

	// Projects is the count of rows in `projects`.
	Projects int64 `json:"projects"`

	// ProjectBindings is the count of rows in `project_bindings`.
	ProjectBindings int64 `json:"project_bindings"`

	// WorkflowStates is the count of rows in `workflow_states`.
	WorkflowStates int64 `json:"workflow_states"`

	// Labels is the count of rows in `labels`.
	Labels int64 `json:"labels"`

	// Objectives is the count of rows in `objectives`.
	Objectives int64 `json:"objectives"`

	// Tasks is the count of rows in `tasks`.
	Tasks int64 `json:"tasks"`

	// TaskLabels is the count of rows in `task_labels`.
	TaskLabels int64 `json:"task_labels"`

	// TaskRelations is the count of rows in `task_relations`.
	TaskRelations int64 `json:"task_relations"`

	// TaskComments is the count of rows in `task_comments`.
	TaskComments int64 `json:"task_comments"`

	// Questions is the count of rows in `questions`.
	Questions int64 `json:"questions"`

	// QuestionTasks is the count of rows in `question_tasks`.
	QuestionTasks int64 `json:"question_tasks"`

	// ProjectDocs is the count of extended project Markdown files in mdstore.
	ProjectDocs int64 `json:"project_docs"`

	// TaskDocs is the count of extended task Markdown files in mdstore.
	TaskDocs int64 `json:"task_docs"`
}

// Total returns the combined count across all 14 mirrored collections.
func (c SyncEntityCountsView) Total() int64 {
	return c.Workspaces +
		c.Actors +
		c.Projects +
		c.ProjectBindings +
		c.WorkflowStates +
		c.Labels +
		c.Objectives +
		c.Tasks +
		c.TaskLabels +
		c.TaskRelations +
		c.TaskComments +
		c.Questions +
		c.QuestionTasks +
		c.ProjectDocs +
		c.TaskDocs
}

// SyncEntityDiffCountsView breaks down created, updated, and deleted counts
// for one mirrored collection.
type SyncEntityDiffCountsView struct {
	// Created is the count of records present in source and absent in target.
	Created int64 `json:"created"`

	// Updated is the count of records present in both with different canonical fields.
	Updated int64 `json:"updated"`

	// Deleted is the count of records present in target scope and absent in source.
	Deleted int64 `json:"deleted"`
}

// SyncDiffSummaryView aggregates total and per-collection mutation counts and
// affected sample keys between a source snapshot and a target instance.
type SyncDiffSummaryView struct {
	// Created is the sum of created records across all 14 collections.
	Created int64 `json:"created"`

	// Updated is the sum of updated records across all 14 collections.
	Updated int64 `json:"updated"`

	// Deleted is the sum of deleted records across all 14 collections.
	Deleted int64 `json:"deleted"`

	// Workspaces breaks down workspace row diffs.
	Workspaces SyncEntityDiffCountsView `json:"workspaces"`

	// Actors breaks down actor row diffs.
	Actors SyncEntityDiffCountsView `json:"actors"`

	// Projects breaks down project row diffs.
	Projects SyncEntityDiffCountsView `json:"projects"`

	// ProjectBindings breaks down project_bindings row diffs.
	ProjectBindings SyncEntityDiffCountsView `json:"project_bindings"`

	// WorkflowStates breaks down workflow_states row diffs.
	WorkflowStates SyncEntityDiffCountsView `json:"workflow_states"`

	// Labels breaks down labels row diffs.
	Labels SyncEntityDiffCountsView `json:"labels"`

	// Objectives breaks down objectives row diffs.
	Objectives SyncEntityDiffCountsView `json:"objectives"`

	// Tasks breaks down tasks row diffs.
	Tasks SyncEntityDiffCountsView `json:"tasks"`

	// TaskLabels breaks down task_labels row diffs.
	TaskLabels SyncEntityDiffCountsView `json:"task_labels"`

	// TaskRelations breaks down task_relations row diffs.
	TaskRelations SyncEntityDiffCountsView `json:"task_relations"`

	// TaskComments breaks down task_comments row diffs.
	TaskComments SyncEntityDiffCountsView `json:"task_comments"`

	// Questions breaks down questions row diffs.
	Questions SyncEntityDiffCountsView `json:"questions"`

	// QuestionTasks breaks down question_tasks row diffs.
	QuestionTasks SyncEntityDiffCountsView `json:"question_tasks"`

	// ProjectDocs breaks down project Markdown doc diffs.
	ProjectDocs SyncEntityDiffCountsView `json:"project_docs"`

	// TaskDocs breaks down task Markdown doc diffs.
	TaskDocs SyncEntityDiffCountsView `json:"task_docs"`

	// SampleKeys lists affected entity descriptors (+/~/-) up to 50 items.
	SampleKeys []string `json:"sample_keys,omitempty"`
}

// HasChanges reports whether any created, updated, or deleted entities exist.
func (d SyncDiffSummaryView) HasChanges() bool {
	return d.Created > 0 || d.Updated > 0 || d.Deleted > 0
}

// SyncInstanceInfoView reports resolved permanent instance identity, endpoint
// provenance, and entity counts for a single Flowsk node.
type SyncInstanceInfoView struct {
	// Endpoint labels the resolved endpoint (profile name, URL, or local DB label).
	Endpoint string `json:"endpoint"`

	// Kind identifies the endpoint topology ("local", "docker", or "remote").
	Kind string `json:"kind"`

	// InstanceID is the permanent immutable UUID of the Flowsk instance.
	InstanceID string `json:"instance_id"`

	// LastSyncedFromInstanceID records the peer UUID from the latest completed import, if any.
	LastSyncedFromInstanceID string `json:"last_synced_from_instance_id,omitempty"`

	// LastSyncedAt records the UTC timestamp of the latest completed import, if any.
	LastSyncedAt *time.Time `json:"last_synced_at,omitempty"`

	// ServerVersion holds the normalized version reported by the node, if available.
	ServerVersion string `json:"server_version,omitempty"`

	// WorkspaceSlug echoes the optional workspace scope applied to entity counts.
	WorkspaceSlug string `json:"workspace_slug,omitempty"`

	// Counts holds current entity counts across all 14 mirrored collections.
	Counts SyncEntityCountsView `json:"counts"`
}

// SyncStatusInput carries parameters for `flowsk sync status`.
type SyncStatusInput struct {
	// From selects the source peer endpoint (`--from`).
	From SyncEndpointRef `json:"from"`

	// To selects the target peer endpoint (`--to`, empty uses active CLI target).
	To SyncEndpointRef `json:"to"`

	// WorkspaceSlug optionally scopes comparison to a single workspace slug.
	WorkspaceSlug string `json:"workspace_slug,omitempty"`
}

// SyncStatusView compares two Flowsk instances without mutating either peer.
type SyncStatusView struct {
	// Status is "IDENTICAL" when SHA-256 fingerprints match, else "DRIFTED".
	Status string `json:"status"`

	// Identical reports whether SourceFingerprintSHA256 == TargetFingerprintSHA256.
	Identical bool `json:"identical"`

	// SelfSync reports whether SourceInstanceID == TargetInstanceID.
	SelfSync bool `json:"self_sync,omitempty"`

	// WorkspaceSlug echoes the optional workspace scope filter.
	WorkspaceSlug string `json:"workspace_slug,omitempty"`

	// SourceEndpoint describes the resolved source endpoint label.
	SourceEndpoint string `json:"source_endpoint"`

	// SourceKind describes the resolved source kind ("local", "docker", or "remote").
	SourceKind string `json:"source_kind"`

	// SourceInstanceID is the source node's permanent immutable UUID.
	SourceInstanceID string `json:"source_instance_id"`

	// SourceFingerprintSHA256 is the source node's canonical SHA-256 digest.
	SourceFingerprintSHA256 string `json:"source_fingerprint_sha256"`

	// SourceCounts holds entity counts on the source node.
	SourceCounts SyncEntityCountsView `json:"source_counts"`

	// TargetEndpoint describes the resolved target endpoint label.
	TargetEndpoint string `json:"target_endpoint"`

	// TargetKind describes the resolved target kind ("local", "docker", or "remote").
	TargetKind string `json:"target_kind"`

	// TargetInstanceID is the target node's permanent immutable UUID.
	TargetInstanceID string `json:"target_instance_id"`

	// TargetFingerprintSHA256 is the target node's canonical SHA-256 digest.
	TargetFingerprintSHA256 string `json:"target_fingerprint_sha256"`

	// TargetCounts holds entity counts on the target node.
	TargetCounts SyncEntityCountsView `json:"target_counts"`

	// CheckedAt is the UTC timestamp when the comparison completed.
	CheckedAt time.Time `json:"checked_at"`
}

// SyncDiffInput carries parameters for `flowsk sync diff`.
type SyncDiffInput struct {
	// From selects the source peer endpoint (`--from`).
	From SyncEndpointRef `json:"from"`

	// To selects the target peer endpoint (`--to`, empty uses active CLI target).
	To SyncEndpointRef `json:"to"`

	// WorkspaceSlug optionally scopes diff preview to a single workspace slug.
	WorkspaceSlug string `json:"workspace_slug,omitempty"`
}

// SyncDiffView previews exact created, updated, and deleted mutations required
// to mirror source onto target without mutating either instance.
type SyncDiffView struct {
	// Identical reports whether source and target already share the exact same canonical state.
	Identical bool `json:"identical"`

	// WorkspaceSlug echoes the optional workspace scope filter.
	WorkspaceSlug string `json:"workspace_slug,omitempty"`

	// SourceEndpoint describes the resolved source endpoint label.
	SourceEndpoint string `json:"source_endpoint"`

	// SourceKind describes the resolved source kind ("local", "docker", or "remote").
	SourceKind string `json:"source_kind"`

	// SourceInstanceID is the source node's permanent immutable UUID.
	SourceInstanceID string `json:"source_instance_id"`

	// SourceFingerprintSHA256 is the source node's canonical SHA-256 digest.
	SourceFingerprintSHA256 string `json:"source_fingerprint_sha256"`

	// TargetEndpoint describes the resolved target endpoint label.
	TargetEndpoint string `json:"target_endpoint"`

	// TargetKind describes the resolved target kind ("local", "docker", or "remote").
	TargetKind string `json:"target_kind"`

	// TargetInstanceID is the target node's permanent immutable UUID.
	TargetInstanceID string `json:"target_instance_id"`

	// TargetFingerprintBeforeSHA256 is the target's canonical digest before mirroring.
	TargetFingerprintBeforeSHA256 string `json:"target_fingerprint_before_sha256"`

	// TargetFingerprintAfterSHA256 is the projected canonical digest after mirroring.
	TargetFingerprintAfterSHA256 string `json:"target_fingerprint_after_sha256"`

	// Diff captures created/updated/deleted breakdown and sample keys.
	Diff SyncDiffSummaryView `json:"diff"`

	// CheckedAt is the UTC timestamp when the diff preview was computed.
	CheckedAt time.Time `json:"checked_at"`
}

// SyncImportInput carries parameters for `flowsk sync import`.
type SyncImportInput struct {
	// From selects the source peer endpoint (`--from`).
	From SyncEndpointRef `json:"from"`

	// To selects the target peer endpoint (`--to`, empty uses active CLI target).
	To SyncEndpointRef `json:"to"`

	// WorkspaceSlug optionally scopes mirroring strictly to one workspace slug.
	WorkspaceSlug string `json:"workspace_slug,omitempty"`

	// DryRun simulates the import inside a rolled-back transaction without creating snapshots or modifying mdstore.
	DryRun bool `json:"dry_run,omitempty"`
}

// SyncImportView reports the outcome of a full-mirror `flowsk sync import`.
type SyncImportView struct {
	// WorkspaceSlug echoes the optional workspace scope filter.
	WorkspaceSlug string `json:"workspace_slug,omitempty"`

	// SourceEndpoint describes the resolved source endpoint label.
	SourceEndpoint string `json:"source_endpoint"`

	// SourceKind describes the resolved source kind ("local", "docker", or "remote").
	SourceKind string `json:"source_kind"`

	// SourceInstanceID is the source node's permanent immutable UUID.
	SourceInstanceID string `json:"source_instance_id"`

	// SourceFingerprintSHA256 is the source node's canonical SHA-256 digest.
	SourceFingerprintSHA256 string `json:"source_fingerprint_sha256"`

	// TargetEndpoint describes the resolved target endpoint label.
	TargetEndpoint string `json:"target_endpoint"`

	// TargetKind describes the resolved target kind ("local", "docker", or "remote").
	TargetKind string `json:"target_kind"`

	// TargetInstanceID is the target node's permanent immutable UUID (never overwritten).
	TargetInstanceID string `json:"target_instance_id"`

	// TargetFingerprintBeforeSHA256 is the target's digest immediately before import.
	TargetFingerprintBeforeSHA256 string `json:"target_fingerprint_before_sha256"`

	// TargetFingerprintAfterSHA256 is the target's digest after import (or projected in dry-run).
	TargetFingerprintAfterSHA256 string `json:"target_fingerprint_after_sha256"`

	// PreSyncSnapshotID holds the automatic SQLite pre-sync backup ID when target is local SQLite and !DryRun.
	PreSyncSnapshotID string `json:"pre_sync_snapshot_id,omitempty"`

	// Diff captures created/updated/deleted breakdown and sample keys.
	Diff SyncDiffSummaryView `json:"diff"`

	// DryRun reports whether import simulated without persisting changes.
	DryRun bool `json:"dry_run"`

	// Applied reports whether SQL and Markdown changes were committed to target.
	Applied bool `json:"applied"`

	// ImportedAt is the UTC timestamp when the import completed or was simulated.
	ImportedAt time.Time `json:"imported_at"`
}

// ProjectClient defines the local/remote client port for logical projects,
// multi-binding sub-project DAG edges, workflow states, and labels. Host
// filesystem paths are never accepted by this port.
type ProjectClient interface {
	// CreateProject creates a new logical project within a workspace.
	CreateProject(ctx context.Context, in CreateProjectInput) (ProjectView, error)

	// ListProjects lists logical projects in a workspace.
	ListProjects(ctx context.Context, in ListProjectsInput) (ProjectListResult, error)

	// GetProject inspects a logical project by UUID, slug, or key.
	GetProject(ctx context.Context, workspaceRef, projectRef string) (ProjectView, error)

	// UpdateProject updates mutable metadata on a logical project.
	UpdateProject(ctx context.Context, in UpdateProjectInput) (ProjectView, error)

	// ArchiveProject soft-archives a logical project while preserving history.
	ArchiveProject(ctx context.Context, in ArchiveProjectInput) (ProjectView, error)

	// DeleteProject soft-deletes a logical project while detaching (never deleting) sub-projects.
	DeleteProject(ctx context.Context, in DeleteProjectInput) (DeleteProjectResultView, error)

	// BindSubproject creates or updates a parent->child sub-project edge in the workspace DAG.
	BindSubproject(ctx context.Context, in BindSubprojectInput) (ProjectBindingView, error)

	// UnbindSubproject detaches a parent->child sub-project edge without deleting either project.
	UnbindSubproject(ctx context.Context, in UnbindSubprojectInput) (UnbindSubprojectResultView, error)

	// ListProjectBindings lists active parent->child sub-project bindings in a workspace.
	ListProjectBindings(ctx context.Context, in ListProjectBindingsInput) ([]ProjectBindingView, error)

	// ListStates lists ordered workflow states configured for a project.
	ListStates(ctx context.Context, workspaceRef, projectRef string) ([]WorkflowStateView, error)

	// CreateState appends a custom workflow state to a project's pipeline.
	CreateState(ctx context.Context, in CreateStateInput) (WorkflowStateView, error)

	// ListLabels lists classification labels defined in a project.
	ListLabels(ctx context.Context, workspaceRef, projectRef string) ([]LabelView, error)

	// CreateLabel creates a classification label inside a project.
	CreateLabel(ctx context.Context, in CreateLabelInput) (LabelView, error)

	// GetProjectMarkdown retrieves the optional extended Markdown document for a project.
	GetProjectMarkdown(ctx context.Context, workspaceRef, projectRef string) (MarkdownDocView, error)

	// PutProjectMarkdown creates or overwrites the optional Markdown document for a project.
	PutProjectMarkdown(ctx context.Context, workspaceRef, projectRef, actor, markdown string) (MarkdownDocView, error)

	// DeleteProjectMarkdown removes the optional Markdown document for a project.
	DeleteProjectMarkdown(ctx context.Context, workspaceRef, projectRef, actor string) (MarkdownDocView, error)
}

// LocalPathRegistry manages the client-only local path store at
// ~/.flowsk/local_paths.json. Implementations must NEVER touch files
// inside target Git repositories and must NEVER send LocalDir values to any
// remote Flowsk server.
type LocalPathRegistry interface {
	// Link binds localDir on this workstation to (workspaceID, projectID).
	Link(ctx context.Context, localDir, workspaceID, projectID string) (LocalProjectBinding, error)

	// Unlink removes the local binding for localDir on this workstation.
	Unlink(ctx context.Context, localDir string) error

	// ResolveByDir resolves localDir (or its nearest bound ancestor) to a logical project.
	ResolveByDir(ctx context.Context, localDir string) (LocalProjectBinding, error)

	// ListByProject returns all local directories on this workstation bound to (workspaceID, projectID).
	ListByProject(ctx context.Context, workspaceID, projectID string) ([]LocalProjectBinding, error)
}

// ObjectiveClient defines the local/remote client port for strategic goals,
// milestones, and cycles with live task completion counts.
type ObjectiveClient interface {
	// CreateObjective creates a strategic goal, milestone, or cycle in a project.
	CreateObjective(ctx context.Context, in CreateObjectiveInput) (ObjectiveView, error)

	// ListObjectives lists objectives with live task completion roll-ups.
	ListObjectives(ctx context.Context, in ListObjectivesInput) (ObjectiveListResult, error)

	// GetObjective fetches a single objective and its task completion counts.
	GetObjective(ctx context.Context, workspaceRef, projectRef, objectiveRef string) (ObjectiveView, error)

	// UpdateObjective modifies objective fields, status, or priority.
	UpdateObjective(ctx context.Context, in UpdateObjectiveInput) (ObjectiveView, error)

	// CloseObjective closes an objective as completed, canceled, or superseded.
	CloseObjective(ctx context.Context, in CloseObjectiveInput) (ObjectiveView, error)
}

// TaskClient defines the local/remote client port for hierarchical tasks,
// optimistic agent claims/leases, dependency blockers, structured handoff
// comments, next-task selection, and low-token board digests.
type TaskClient interface {
	// CreateTask creates a task or subtask in a project.
	CreateTask(ctx context.Context, in CreateTaskInput) (TaskView, error)

	// ListTasks lists tasks matching compact filter criteria.
	ListTasks(ctx context.Context, in ListTasksInput) (TaskListResult, error)

	// GetTask fetches full task details by UUID or key.
	GetTask(ctx context.Context, in GetTaskInput) (TaskView, error)

	// UpdateTask applies partial updates to a task.
	UpdateTask(ctx context.Context, in UpdateTaskInput) (TaskView, error)

	// MoveTask transitions a task to another workflow state.
	MoveTask(ctx context.Context, in MoveTaskInput) (TaskView, error)

	// ClaimTask acquires an exclusive time-bounded lease on a task for an actor.
	ClaimTask(ctx context.Context, in ClaimTaskInput) (TaskView, error)

	// ReleaseTask releases an active lease and optionally transitions state.
	ReleaseTask(ctx context.Context, in ReleaseTaskInput) (TaskView, error)

	// BlockTask marks a task as blocked by upstream tasks or an impediment.
	BlockTask(ctx context.Context, in BlockTaskInput) (TaskView, error)

	// UnblockTask clears dependency blockers or impediments on a task.
	UnblockTask(ctx context.Context, in UnblockTaskInput) (TaskView, error)

	// AddComment appends a structured comment to a task timeline.
	AddComment(ctx context.Context, in AddCommentInput) (CommentView, error)

	// ListComments lists structured comments on a task.
	ListComments(ctx context.Context, in ListCommentsInput) (CommentListResult, error)

	// NextTask selects (and optionally claims) the highest-priority unblocked ready task.
	NextTask(ctx context.Context, in NextTaskInput) (NextTaskResult, error)

	// Digest returns an ultra-compact project board, lease, ready-queue, and blocker snapshot.
	Digest(ctx context.Context, in TaskDigestInput) (ProjectDigestView, error)

	// GetTaskMarkdown retrieves the optional extended Markdown document for a task.
	GetTaskMarkdown(ctx context.Context, workspaceRef, taskRef string) (MarkdownDocView, error)

	// PutTaskMarkdown creates or overwrites the optional Markdown document for a task.
	PutTaskMarkdown(ctx context.Context, workspaceRef, taskRef, actor, markdown string) (MarkdownDocView, error)

	// DeleteTaskMarkdown removes the optional Markdown document for a task.
	DeleteTaskMarkdown(ctx context.Context, workspaceRef, taskRef, actor string) (MarkdownDocView, error)

	// PurgeArchivedTasks permanently deletes all archived tasks and their `.md` files in a workspace.
	PurgeArchivedTasks(ctx context.Context, workspaceRef, actor string) (PurgeArchivedView, error)

	// InspectOrphans inspects a workspace for orphan `.md` files and broken DB Markdown flags.
	InspectOrphans(ctx context.Context, workspaceRef string) (OrphanReportView, error)

	// PruneOrphans reconciles orphan `.md` files and broken DB Markdown flags in a workspace.
	PruneOrphans(ctx context.Context, workspaceRef, actor string, dryRun bool) (PruneResultView, error)
}

// QuestionClient defines the local/remote client port for workspace- and
// project-scoped open, answered, and dismissed clarification questions.
type QuestionClient interface {
	// CreateQuestion mints a sequential question key and opens a new question.
	CreateQuestion(ctx context.Context, in CreateQuestionInput) (QuestionView, error)

	// ListQuestions queries questions matching filters across a workspace or project.
	ListQuestions(ctx context.Context, in ListQuestionsInput) (QuestionListResult, error)

	// GetQuestion retrieves a single question by UUID or compact key (e.g., "FLW-Q1").
	GetQuestion(ctx context.Context, workspaceRef, questionRef string) (QuestionView, error)

	// UpdateQuestion updates mutable question metadata or linked objective/task refs.
	UpdateQuestion(ctx context.Context, in UpdateQuestionInput) (QuestionView, error)

	// AnswerQuestion records an authoritative answer and marks the question answered.
	AnswerQuestion(ctx context.Context, in AnswerQuestionInput) (QuestionView, error)

	// SubmitQuestion marks a question as externally submitted (awaiting client reply).
	SubmitQuestion(ctx context.Context, in SubmitQuestionInput) (QuestionView, error)

	// ReopenQuestion returns a submitted, answered, or dismissed question to open status.
	ReopenQuestion(ctx context.Context, in ReopenQuestionInput) (QuestionView, error)

	// DismissQuestion closes a question as dismissed with an optional rationale.
	DismissQuestion(ctx context.Context, in DismissQuestionInput) (QuestionView, error)

	// DeleteQuestion soft-deletes a question within a workspace.
	DeleteQuestion(ctx context.Context, in DeleteQuestionInput) (DeleteQuestionResultView, error)
}

// LanguageClient defines the local/remote port for Cloudflare Code Mode
// JavaScript execution (`flowsk code` / `flowsk_execute`) and on-demand
// TypeScript SDK specification retrieval (`flowsk_language_guide`).
type LanguageClient interface {
	// ExecuteScript atomically evaluates an ES6 JavaScript snippet against `flowsk.*`.
	ExecuteScript(ctx context.Context, in ExecuteScriptInput) (ExecuteScriptResult, error)

	// GetGuide retrieves the Code Mode JavaScript SDK Markdown specification.
	GetGuide(ctx context.Context, section string) (LanguageGuideView, error)
}

// AuditClient defines the local/remote client port for querying immutable,
// workspace-scoped mutation audit events.
type AuditClient interface {
	// ListAuditEvents queries workspace-scoped audit records matching filters.
	ListAuditEvents(ctx context.Context, in ListAuditEventsInput) (AuditEventListResult, error)

	// GetAuditEvent fetches a single audit event by ID within workspaceRef.
	GetAuditEvent(ctx context.Context, workspaceRef, eventID string) (AuditEventView, error)
}

// DatabaseAdmin defines schema migration (Goose) and health ping operations for
// SQLite and PostgreSQL backends (`flowsk db`).
type DatabaseAdmin interface {
	// MigrateUp applies pending forward Goose schema migrations.
	MigrateUp(ctx context.Context, in MigrateUpInput) (MigrationResult, error)

	// MigrateDown rolls back applied Goose schema migrations.
	MigrateDown(ctx context.Context, in MigrateDownInput) (MigrationResult, error)

	// MigrateStatus returns applied and pending Goose migration versions.
	MigrateStatus(ctx context.Context, driver, dsn string) ([]MigrationStatusEntry, error)

	// PingDB verifies database connectivity and readiness.
	PingDB(ctx context.Context, driver, dsn string) error
}

// SnapshotAdmin defines SQLite volume snapshot backup, listing, verification,
// atomic restore, and retention pruning operations for `flowsk db snapshot`.
type SnapshotAdmin interface {
	// CreateSnapshot exports a consistent online SQLite snapshot via `VACUUM INTO`.
	CreateSnapshot(ctx context.Context, in CreateSnapshotInput) (SnapshotView, error)

	// ListSnapshots returns finalized SQLite snapshots ordered newest-first.
	ListSnapshots(ctx context.Context, in ListSnapshotsInput) (SnapshotListResult, error)

	// VerifySnapshot checks a snapshot's SHA-256 digest and SQLite `PRAGMA integrity_check`.
	VerifySnapshot(ctx context.Context, in VerifySnapshotInput) (SnapshotVerifyView, error)

	// RestoreSnapshot verifies a snapshot, creates an automatic pre-restore backup, and restores atomically.
	RestoreSnapshot(ctx context.Context, in RestoreSnapshotInput) (SnapshotRestoreView, error)

	// PruneSnapshots deletes older snapshots exceeding KeepLatest and returns counts.
	PruneSnapshots(ctx context.Context, in PruneSnapshotsInput) (SnapshotPruneView, error)
}

// OutputFormatter encodes structured command outputs into terminal-human or
// token-efficient wire representations (human, compact, tsv, jsonl, json, md)
// honoring --max-tokens caps.
type OutputFormatter interface {
	// Format serializes payload to w using format and optional maxTokens ceiling.
	Format(w io.Writer, format OutputFormat, maxTokens int, payload any) error
}

// Segregated single-method dependency accessors resolved immediately inside
// subcommand constructors per constructor-resolution DI rules.

// ServerDependency provides the daemon runner required by `flowsk serve`.
type ServerDependency interface {
	ServerRunner() ServerRunner
}

// MCPDependency provides the MCP server factory required by `flowsk mcp`.
type MCPDependency interface {
	MCPRunner() MCPRunner
}

// WorkspaceDependency provides the workspace client required by `flowsk workspace`.
type WorkspaceDependency interface {
	WorkspaceClient() WorkspaceClient
}

// ProjectDependency provides the logical project client required by `flowsk project`.
type ProjectDependency interface {
	ProjectClient() ProjectClient
}

// LocalPathDependency provides the client-only host directory registry required
// by `flowsk project link|unlink|where` and working-directory resolution.
type LocalPathDependency interface {
	LocalPathRegistry() LocalPathRegistry
}

// ObjectiveDependency provides the objective client required by `flowsk objective`.
type ObjectiveDependency interface {
	ObjectiveClient() ObjectiveClient
}

// TaskDependency provides the task client required by `flowsk task`.
type TaskDependency interface {
	TaskClient() TaskClient
}

// QuestionDependency provides the question client required by `flowsk question`.
type QuestionDependency interface {
	QuestionClient() QuestionClient
}

// LanguageDependency provides the Code Mode JavaScript client required by `flowsk code`.
type LanguageDependency interface {
	LanguageClient() LanguageClient
}

// AuditDependency provides the audit client required by `flowsk audit`.
type AuditDependency interface {
	AuditClient() AuditClient
}

// DatabaseDependency provides the migration/ping admin required by `flowsk db`.
type DatabaseDependency interface {
	DatabaseAdmin() DatabaseAdmin
}

// SnapshotDependency optionally provides SQLite snapshot administration to `flowsk db snapshot`.
type SnapshotDependency interface {
	SnapshotAdmin() SnapshotAdmin
}

// DockerManager defines GHCR image discovery, managed Docker Compose stack
// provisioning, status inspection, lifecycle control, and teardown operations
// required by `flowsk docker`.
type DockerManager interface {
	// ListImages queries public GHCR tags for imageRef (defaulting to ghcr.io/mindmain/flowsk).
	ListImages(ctx context.Context, imageRef string, includePrereleases bool) (DockerImageListView, error)

	// Install provisions a managed Docker Compose stack under ~/.flowsk/docker/<profile>/
	// and verifies `/healthz` and `/api/ui-config` readiness.
	Install(ctx context.Context, in DockerInstallInput) (DockerInstallView, error)

	// Status inspects container runtime state and `/healthz` reachability for a registered Docker profile.
	Status(ctx context.Context, in DockerStatusInput) (DockerStatusItemView, error)

	// Start starts an existing stopped Docker Compose stack at composeDir.
	Start(ctx context.Context, composeDir string) error

	// Stop stops a running Docker Compose stack at composeDir without removing volumes.
	Stop(ctx context.Context, composeDir string) error

	// Remove tears down a Docker Compose stack at composeDir (optionally purging volumes)
	// and removes the managed compose directory from disk.
	Remove(ctx context.Context, composeDir string, purgeVolumes bool) error
}

// DockerDependency optionally provides Docker stack lifecycle administration to `flowsk docker`.
type DockerDependency interface {
	DockerManager() DockerManager
}

// DockerUpgrader is an optional extension interface on `DockerManager` for
// upgrading managed Docker Compose stacks during `flowsk update --docker`.
type DockerUpgrader interface {
	// Upgrade snapshots SQLite when applicable, updates the OCI image tag, pulls,
	// recreates the container, and verifies `/healthz`.
	Upgrade(ctx context.Context, in DockerUpgradeInput) (DockerUpgradeView, error)
}

// SyncClient defines peer-to-peer instance inspection, drift detection, diff
// preview, and atomic full-mirror import operations for `flowsk sync`, `doctor`,
// and `config show`.
type SyncClient interface {
	// GetInstanceInfo resolves target (or the active CLI target when target.Ref is empty)
	// and retrieves its permanent instance_id, sync provenance, and entity counts.
	GetInstanceInfo(ctx context.Context, target SyncEndpointRef, workspaceSlug string) (SyncInstanceInfoView, error)

	// Status compares canonical SHA-256 fingerprints and counts between two peers without mutating either.
	Status(ctx context.Context, in SyncStatusInput) (SyncStatusView, error)

	// Diff previews exact +created, ~updated, and -deleted entities without mutating either peer.
	Diff(ctx context.Context, in SyncDiffInput) (SyncDiffView, error)

	// Import exports source and atomically mirrors it onto target (creating a pre-sync
	// SQLite snapshot on local targets when !DryRun and rejecting self-sync).
	Import(ctx context.Context, in SyncImportInput) (SyncImportView, error)
}

// SyncDependency optionally provides peer sync and instance identity inspection
// to `flowsk sync`, `flowsk doctor`, and `flowsk config show`.
type SyncDependency interface {
	SyncClient() SyncClient
}

// IntegrationConnectionView renders redacted workspace external tracker
// connection metadata across CLI formats without ever including raw API tokens.
type IntegrationConnectionView struct {
	// ID identifies the connection UUID.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace UUID.
	WorkspaceID string `json:"workspace_id"`

	// Provider identifies the canonical external tracker slug (for example, "clickup").
	Provider string `json:"provider"`

	// DisplayName holds the optional human-friendly label shown in Settings.
	DisplayName string `json:"display_name,omitempty"`

	// HasAPIToken reports whether a Personal API Token is saved without disclosing it.
	HasAPIToken bool `json:"has_api_token"`

	// APITokenHint renders the heavily masked token hint (for example, "pk_...EF99").
	APITokenHint string `json:"api_token_hint,omitempty"`

	// APIBaseURL holds the optional custom endpoint URL override.
	APIBaseURL string `json:"api_base_url,omitempty"`

	// DefaultTeamID caches the default upstream team/workspace identifier.
	DefaultTeamID string `json:"default_team_id,omitempty"`

	// DefaultTeamName caches the display name of the default upstream team/workspace.
	DefaultTeamName string `json:"default_team_name,omitempty"`

	// Enabled reports whether synchronization and background polling are active.
	Enabled bool `json:"enabled"`

	// PollIntervalSeconds configures background poll cadence (0 = manual; >= 60 = active).
	PollIntervalSeconds int32 `json:"poll_interval_seconds"`

	// LastTestedAt holds the UTC timestamp of the last upstream credential test.
	LastTestedAt *time.Time `json:"last_tested_at,omitempty"`

	// LastError holds the redacted failure summary from the latest failed credential check.
	LastError string `json:"last_error,omitempty"`

	// CreatedAt holds the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`

	// UpdatedAt holds the UTC last-modification timestamp.
	UpdatedAt time.Time `json:"updated_at"`
}

// IntegrationUserView describes an authenticated external tracker account.
type IntegrationUserView struct {
	// ID holds the provider-native user identifier.
	ID string `json:"id"`

	// Username holds the upstream account username or display handle.
	Username string `json:"username"`

	// Email holds the optional account email address reported upstream.
	Email string `json:"email,omitempty"`

	// Color holds an optional hex avatar accent color.
	Color string `json:"color,omitempty"`
}

// IntegrationStatusOptionView describes an upstream list status option.
type IntegrationStatusOptionView struct {
	// Name holds the upstream workflow status name.
	Name string `json:"name"`

	// Type classifies the status semantic type ("open", "custom", "closed", "done").
	Type string `json:"type"`

	// Color holds an optional hex badge color.
	Color string `json:"color,omitempty"`

	// OrderIndex reflects upstream status ordering.
	OrderIndex int32 `json:"order_index"`
}

// IntegrationListView describes a selectable external tracker list and its statuses.
type IntegrationListView struct {
	// ID holds the upstream list identifier.
	ID string `json:"id"`

	// Name holds the human-readable list display name.
	Name string `json:"name"`

	// Statuses lists upstream workflow statuses configured on this list.
	Statuses []IntegrationStatusOptionView `json:"statuses,omitempty"`
}

// IntegrationFolderView describes a ClickUp folder grouping upstream lists.
type IntegrationFolderView struct {
	// ID holds the upstream folder identifier.
	ID string `json:"id"`

	// Name holds the human-readable folder display name.
	Name string `json:"name"`

	// Lists holds the lists contained inside this folder.
	Lists []IntegrationListView `json:"lists,omitempty"`
}

// IntegrationSpaceView describes a ClickUp space containing folders and folderless lists.
type IntegrationSpaceView struct {
	// ID holds the upstream space identifier.
	ID string `json:"id"`

	// Name holds the human-readable space display name.
	Name string `json:"name"`

	// Folders holds the folders inside this space.
	Folders []IntegrationFolderView `json:"folders,omitempty"`

	// FolderlessLists holds top-level lists outside folders.
	FolderlessLists []IntegrationListView `json:"folderless_lists,omitempty"`
}

// IntegrationTeamView describes an upstream ClickUp workspace/team container.
type IntegrationTeamView struct {
	// ID holds the upstream team/workspace identifier.
	ID string `json:"id"`

	// Name holds the human-readable team/workspace name.
	Name string `json:"name"`

	// Color holds an optional hex accent color.
	Color string `json:"color,omitempty"`

	// Spaces holds spaces discovered inside this team.
	Spaces []IntegrationSpaceView `json:"spaces,omitempty"`
}

// IntegrationHierarchyView bundles the authenticated upstream user and discovered tree.
type IntegrationHierarchyView struct {
	// Provider identifies the canonical external tracker provider slug.
	Provider string `json:"provider"`

	// User identifies the authenticated external account.
	User IntegrationUserView `json:"user"`

	// Teams lists discovered teams/workspaces and nested containers.
	Teams []IntegrationTeamView `json:"teams,omitempty"`
}

// IntegrationStatusMappingView renders bidirectional status translation maps.
type IntegrationStatusMappingView struct {
	// PullMap maps upstream status names to Flowsk canonical statuses.
	PullMap map[string]string `json:"pull_map,omitempty"`

	// PushMap maps Flowsk canonical statuses to upstream status names.
	PushMap map[string]string `json:"push_map,omitempty"`
}

// IntegrationSyncItemView renders one item outcome from a sync run.
type IntegrationSyncItemView struct {
	// TaskKey holds the Flowsk task key when known.
	TaskKey string `json:"task_key,omitempty"`

	// ExternalID holds the canonical external ticket ID.
	ExternalID string `json:"external_id,omitempty"`

	// ExternalURL holds the validated HTTP/HTTPS deep link upstream.
	ExternalURL string `json:"external_url,omitempty"`

	// Title holds the affected task headline.
	Title string `json:"title,omitempty"`

	// Action holds the synchronization action ("created", "updated", "pushed", "drifted", "skipped", "error").
	Action string `json:"action"`

	// Reason clarifies skips, drift alerts, or errors.
	Reason string `json:"reason,omitempty"`
}

// IntegrationSyncSummaryView renders aggregate and item-level counters from a sync run.
type IntegrationSyncSummaryView struct {
	// BindingID optionally identifies the synchronized project binding UUID.
	BindingID string `json:"binding_id,omitempty"`

	// ProjectID optionally identifies the target Flowsk project UUID.
	ProjectID string `json:"project_id,omitempty"`

	// Provider identifies the external tracker backend.
	Provider string `json:"provider,omitempty"`

	// DryRun reports whether the sync ran without committing writes.
	DryRun bool `json:"dry_run,omitempty"`

	// Fetched counts upstream tasks retrieved during the run.
	Fetched int32 `json:"fetched"`

	// Created counts new Flowsk tasks imported from upstream.
	Created int32 `json:"created"`

	// Updated counts existing Flowsk tasks updated from upstream.
	Updated int32 `json:"updated"`

	// Pushed counts Flowsk workflow status transitions pushed upstream.
	Pushed int32 `json:"pushed"`

	// Drifted counts existing Flowsk tasks flagged with upstream drift.
	Drifted int32 `json:"drifted"`

	// Skipped counts tasks skipped safely (active ClaimLease or blocker precondition).
	Skipped int32 `json:"skipped"`

	// Errors counts per-task errors encountered without aborting unaffected items.
	Errors int32 `json:"errors"`

	// QuestionRepliesSynced counts newly discovered external replies synced onto submitted questions.
	QuestionRepliesSynced int32 `json:"question_replies_synced,omitempty"`

	// Archived counts synced Flowsk tasks automatically archived due to upstream archival.
	Archived int32 `json:"archived,omitempty"`

	// StartedAt records the UTC start timestamp.
	StartedAt time.Time `json:"started_at"`

	// CompletedAt records the UTC completion timestamp.
	CompletedAt time.Time `json:"completed_at"`

	// Items lists bounded item outcomes from the sync pass.
	Items []IntegrationSyncItemView `json:"items,omitempty"`
}

// IntegrationBindingView renders a Flowsk project to external list binding.
type IntegrationBindingView struct {
	// ID identifies the binding UUID.
	ID string `json:"id"`

	// WorkspaceID identifies the owning workspace UUID.
	WorkspaceID string `json:"workspace_id"`

	// ProjectID identifies the bound Flowsk logical project UUID.
	ProjectID string `json:"project_id"`

	// ConnectionID references the parent workspace connection UUID.
	ConnectionID string `json:"connection_id"`

	// Provider identifies the external tracker backend.
	Provider string `json:"provider"`

	// ScopeKind holds "list" or "folder" binding granularity.
	ScopeKind string `json:"scope_kind,omitempty"`

	// ExternalTeamID stores the upstream team/workspace ID.
	ExternalTeamID string `json:"external_team_id,omitempty"`

	// ExternalSpaceID stores the upstream space ID.
	ExternalSpaceID string `json:"external_space_id,omitempty"`

	// ExternalSpaceName caches the upstream space name.
	ExternalSpaceName string `json:"external_space_name,omitempty"`

	// ExternalFolderID stores the optional upstream folder ID.
	ExternalFolderID string `json:"external_folder_id,omitempty"`

	// ExternalFolderName caches the optional upstream folder name.
	ExternalFolderName string `json:"external_folder_name,omitempty"`

	// ExternalListID stores the upstream list identifier.
	ExternalListID string `json:"external_list_id"`

	// ExternalListName caches the upstream list display name.
	ExternalListName string `json:"external_list_name,omitempty"`

	// SyncDirection renders "pull_only" or "two_way_status".
	SyncDirection string `json:"sync_direction"`

	// OnlyAssignedToMe restricts upstream pulls to tasks assigned to the token owner.
	OnlyAssignedToMe bool `json:"only_assigned_to_me"`

	// IncludeClosed includes closed upstream tasks during sync runs.
	IncludeClosed bool `json:"include_closed"`

	// AutoArchiveUpstream reports whether archived upstream lists/tasks auto-archive synced Flowsk tasks.
	AutoArchiveUpstream bool `json:"auto_archive_upstream,omitempty"`

	// StatusMapping carries explicit upstream<->Flowsk status translations.
	StatusMapping IntegrationStatusMappingView `json:"status_mapping"`

	// LastCursorMS stores the high-water Unix millisecond updated cursor.
	LastCursorMS int64 `json:"last_cursor_ms"`

	// LastSyncedAt holds the UTC completion timestamp of the most recent sync pass.
	LastSyncedAt *time.Time `json:"last_synced_at,omitempty"`

	// LastSyncStatus holds "idle", "ok", or "error".
	LastSyncStatus string `json:"last_sync_status"`

	// LastSyncSummary carries the most recent sync run summary when available.
	LastSyncSummary *IntegrationSyncSummaryView `json:"last_sync_summary,omitempty"`

	// LastSyncError holds the redacted error description on error.
	LastSyncError string `json:"last_sync_error,omitempty"`

	// Enabled reports whether synchronization is active on this binding.
	Enabled bool `json:"enabled"`

	// CreatedAt holds the UTC creation timestamp.
	CreatedAt time.Time `json:"created_at"`

	// UpdatedAt holds the UTC last-modification timestamp.
	UpdatedAt time.Time `json:"updated_at"`
}

// IntegrationUnbindView reports the outcome of `flowsk integration <provider> unbind`.
type IntegrationUnbindView struct {
	// WorkspaceID identifies the owning workspace UUID.
	WorkspaceID string `json:"workspace_id"`

	// Provider identifies the external tracker backend.
	Provider string `json:"provider"`

	// ProjectID identifies the unbound project UUID/reference when supplied.
	ProjectID string `json:"project_id,omitempty"`

	// BindingID identifies the removed binding UUID.
	BindingID string `json:"binding_id"`

	// ExternalListID identifies the detached external list ID when known.
	ExternalListID string `json:"external_list_id,omitempty"`

	// ExternalFolderID identifies the detached external folder ID when unbinding a folder binding.
	ExternalFolderID string `json:"external_folder_id,omitempty"`

	// Removed confirms whether the binding was removed.
	Removed bool `json:"removed"`
}

// IntegrationStatusView summarizes redacted connection health and active project bindings.
type IntegrationStatusView struct {
	// WorkspaceID identifies the queried workspace UUID or slug.
	WorkspaceID string `json:"workspace_id"`

	// Provider identifies the queried external tracker provider.
	Provider string `json:"provider"`

	// Connection carries the redacted workspace connection summary (nil when not configured).
	Connection *IntegrationConnectionView `json:"connection,omitempty"`

	// Connections lists all active redacted workspace connections for the requested provider.
	Connections []IntegrationConnectionView `json:"connections,omitempty"`

	// Bindings lists active project-to-list bindings for the requested scope.
	Bindings []IntegrationBindingView `json:"bindings"`
}

// IntegrationConnectionsListView wraps active redacted tracker connections for `flowsk integration <provider> list`.
type IntegrationConnectionsListView struct {
	// WorkspaceID identifies the queried workspace UUID or slug.
	WorkspaceID string `json:"workspace_id"`

	// Provider identifies the queried external tracker provider.
	Provider string `json:"provider"`

	// Connections lists all active redacted connections in creation order.
	Connections []IntegrationConnectionView `json:"connections"`
}

// IntegrationDeleteConnectionInput carries parameters for `flowsk integration <provider> delete`.
type IntegrationDeleteConnectionInput struct {
	// Workspace selects the target workspace slug or UUID.
	Workspace string

	// Provider selects the canonical tracker provider.
	Provider string

	// Connection selects the connection UUID or display name to delete.
	Connection string

	// Actor selects the caller handle.
	Actor string
}

// IntegrationDeleteConnectionView reports the outcome of deleting a tracker connection.
type IntegrationDeleteConnectionView struct {
	// WorkspaceID identifies the owning workspace UUID.
	WorkspaceID string `json:"workspace_id"`

	// Provider identifies the external tracker backend.
	Provider string `json:"provider"`

	// ConnectionID identifies the soft-deleted connection UUID.
	ConnectionID string `json:"connection_id"`

	// Deleted reports whether the connection was soft-deleted.
	Deleted bool `json:"deleted"`
}

// IntegrationSyncRepliesInput carries parameters for `flowsk integration <provider> sync-replies`.
type IntegrationSyncRepliesInput struct {
	// Workspace selects the target workspace slug or UUID.
	Workspace string

	// Project optionally scopes reply sync to one Flowsk project.
	Project string

	// Question optionally refreshes one submitted externally-linked Question UUID or key.
	Question string

	// Provider selects the canonical tracker provider.
	Provider string

	// ScopeKind optionally selects "list" or "folder" binding scope.
	ScopeKind string

	// Actor selects the caller handle.
	Actor string
}

// IntegrationSyncRepliesView reports threaded question reply synchronization counts.
type IntegrationSyncRepliesView struct {
	// WorkspaceID identifies the owning workspace UUID.
	WorkspaceID string `json:"workspace_id"`

	// Provider identifies the external tracker backend.
	Provider string `json:"provider"`

	// CheckedCount counts submitted externally-linked questions checked upstream.
	CheckedCount int32 `json:"checked_count"`

	// UpdatedCount counts questions whose stored reply list changed or refreshed.
	UpdatedCount int32 `json:"updated_count"`

	// NewRepliesCount counts newly observed replies added across checked questions.
	NewRepliesCount int32 `json:"new_replies_count"`

	// Questions holds updated Question views returned by the sync pass.
	Questions []QuestionView `json:"questions,omitempty"`
}

// IntegrationTestView summarizes upstream credential verification without exposing secrets.
type IntegrationTestView struct {
	// Provider identifies the tested external tracker backend.
	Provider string `json:"provider"`

	// OK indicates whether upstream credential validation succeeded.
	OK bool `json:"ok"`

	// User identifies the authenticated external user account.
	User IntegrationUserView `json:"user"`

	// Teams lists accessible upstream teams/workspaces.
	Teams []IntegrationTeamView `json:"teams,omitempty"`

	// Connection carries the refreshed redacted connection record when saved.
	Connection *IntegrationConnectionView `json:"connection,omitempty"`
}

// IntegrationTriggerSyncView reports aggregate and per-binding sync execution outcomes.
type IntegrationTriggerSyncView struct {
	// Provider identifies the synchronized external tracker backend.
	Provider string `json:"provider"`

	// Summary holds aggregate counters and sample item outcomes.
	Summary IntegrationSyncSummaryView `json:"summary"`

	// Bindings holds per-binding synchronization summaries.
	Bindings []IntegrationSyncSummaryView `json:"bindings,omitempty"`
}

// IntegrationConfigureInput carries validated CLI parameters for `flowsk integration <provider> configure`.
type IntegrationConfigureInput struct {
	// Workspace selects the target workspace slug or UUID.
	Workspace string

	// Connection optionally selects an existing connection UUID or display name to update.
	Connection string

	// CreateNew forces creating a new connection even when another connection exists for Provider.
	CreateNew bool

	// Provider selects the canonical tracker provider (for example, "clickup").
	Provider string

	// Actor selects the caller handle recorded on configuration audit logs.
	Actor string

	// DisplayName optionally updates the connection label when non-nil.
	DisplayName *string

	// APIToken supplies a write-only Personal API Token when non-empty.
	APIToken string

	// ClearAPIToken removes any persisted token when true.
	ClearAPIToken bool

	// APIBaseURL optionally updates the custom API endpoint base URL when non-nil.
	APIBaseURL *string

	// DefaultTeamID optionally updates the cached default upstream team ID when non-nil.
	DefaultTeamID *string

	// DefaultTeamName optionally updates the cached default upstream team name when non-nil.
	DefaultTeamName *string

	// Enabled optionally updates the enabled flag when non-nil (new connections default to true).
	Enabled *bool

	// PollIntervalSeconds optionally updates automatic background poll cadence when non-nil.
	PollIntervalSeconds *int32
}

// IntegrationTestInput carries parameters for `flowsk integration <provider> test`.
type IntegrationTestInput struct {
	// Workspace selects the target workspace slug or UUID.
	Workspace string

	// Connection optionally selects a saved connection UUID or display name to test.
	Connection string

	// Provider selects the canonical tracker provider.
	Provider string

	// ScopeKind optionally selects "list" or "folder" binding scope.
	ScopeKind string

	// Actor selects the caller handle.
	Actor string
}

// IntegrationDiscoverInput carries parameters for `flowsk integration <provider> discover`.
type IntegrationDiscoverInput struct {
	// Workspace selects the target workspace slug or UUID.
	Workspace string

	// Connection optionally selects a saved connection UUID or display name for discovery.
	Connection string

	// Provider selects the canonical tracker provider.
	Provider string

	// TeamID optionally restricts discovery to a single upstream team ID.
	TeamID string

	// Actor selects the caller handle.
	Actor string
}

// IntegrationBindInput carries parameters for `flowsk integration <provider> bind`.
type IntegrationBindInput struct {
	// Workspace selects the target workspace slug or UUID.
	Workspace string

	// Project selects the Flowsk logical project key, slug, or UUID.
	Project string

	// Connection optionally selects the workspace connection UUID or display name to bind.
	Connection string

	// Provider selects the canonical tracker provider.
	Provider string

	// ScopeKind optionally selects "list" or "folder" binding scope.
	ScopeKind string

	// Actor selects the caller handle.
	Actor string

	// ExternalTeamID identifies the upstream team/workspace.
	ExternalTeamID string

	// ExternalSpaceID identifies the upstream space.
	ExternalSpaceID string

	// ExternalSpaceName caches the upstream space display name.
	ExternalSpaceName string

	// ExternalFolderID optionally identifies the upstream folder.
	ExternalFolderID string

	// ExternalFolderName caches the upstream folder display name.
	ExternalFolderName string

	// ExternalListID identifies the required upstream list.
	ExternalListID string

	// ExternalListName caches the upstream list display name.
	ExternalListName string

	// SyncDirection specifies "pull_only" or "two_way_status".
	SyncDirection string

	// OnlyAssignedToMe restricts upstream pulls to tasks assigned to the authenticated user.
	OnlyAssignedToMe bool

	// IncludeClosed includes closed upstream tasks in sync queries.
	IncludeClosed bool

	// AutoArchiveUpstream optionally overrides upstream auto-archive reconciliation.
	AutoArchiveUpstream *bool

	// StatusMapping carries explicit upstream<->Flowsk status translations.
	StatusMapping IntegrationStatusMappingView

	// Enabled toggles synchronization on the binding.
	Enabled bool
}

// IntegrationUnbindInput carries parameters for `flowsk integration <provider> unbind`.
type IntegrationUnbindInput struct {
	// Workspace selects the target workspace slug or UUID.
	Workspace string

	// Project selects the Flowsk logical project key, slug, or UUID when unbinding by list ID.
	Project string

	// Provider selects the canonical tracker provider.
	Provider string

	// ExternalListID selects the bound upstream list ID within Project.
	ExternalListID string

	// ExternalFolderID selects the bound upstream folder ID within Project when unbinding a folder binding.
	ExternalFolderID string

	// BindingID directly targets a project binding UUID.
	BindingID string

	// Actor selects the caller handle.
	Actor string
}

// IntegrationSyncInput carries parameters for `flowsk integration <provider> sync`.
type IntegrationSyncInput struct {
	// Workspace selects the target workspace slug or UUID.
	Workspace string

	// Project optionally scopes synchronization to one Flowsk project.
	Project string

	// Provider selects the canonical tracker provider.
	Provider string

	// BindingID optionally targets a single binding UUID.
	BindingID string

	// Connection optionally restricts sync to bindings owned by one connection UUID or display name.
	Connection string

	// DryRun simulates synchronization without committing DB writes or upstream pushes.
	DryRun bool

	// Actor selects the caller handle.
	Actor string
}

// IntegrationClient defines the local/remote client port for managing external
// issue tracker connections, upstream hierarchy discovery, project list
// bindings, status inspection, and manual or dry-run synchronization.
type IntegrationClient interface {
	// Configure creates or updates a workspace external tracker connection with write-only credentials.
	Configure(ctx context.Context, in IntegrationConfigureInput) (IntegrationConnectionView, error)

	// ListConnections returns all active redacted tracker connections for the requested provider.
	ListConnections(ctx context.Context, workspaceRef, provider string) (IntegrationConnectionsListView, error)

	// DeleteConnection soft-deletes a specific tracker connection and cascades removal to its bindings.
	DeleteConnection(ctx context.Context, in IntegrationDeleteConnectionInput) (IntegrationDeleteConnectionView, error)

	// Test verifies stored credentials upstream without disclosing secret token material.
	Test(ctx context.Context, in IntegrationTestInput) (IntegrationTestView, error)

	// Discover inspects accessible upstream teams, spaces, folders, lists, and statuses.
	Discover(ctx context.Context, in IntegrationDiscoverInput) (IntegrationHierarchyView, error)

	// Bind attaches a Flowsk logical project to an external list with sync rules and mappings.
	Bind(ctx context.Context, in IntegrationBindInput) (IntegrationBindingView, error)

	// Unbind removes a Flowsk project-to-external-list binding by UUID or (project, list).
	Unbind(ctx context.Context, in IntegrationUnbindInput) (IntegrationUnbindView, error)

	// Status inspects redacted connection health and active project bindings.
	Status(ctx context.Context, workspaceRef, projectRef, provider string) (IntegrationStatusView, error)

	// Sync triggers immediate live or dry-run synchronization across matching enabled bindings.
	Sync(ctx context.Context, in IntegrationSyncInput) (IntegrationTriggerSyncView, error)

	// SyncReplies pulls threaded replies for submitted externally-linked questions.
	SyncReplies(ctx context.Context, in IntegrationSyncRepliesInput) (IntegrationSyncRepliesView, error)
}

// ObjectivePlanCompleter is an optional extension on ObjectiveClient allowing
// explicit completion of an objective's planning phase (`plan.completed`).
type ObjectivePlanCompleter interface {
	// CompletePlan marks planning complete on a draft or active objective.
	CompletePlan(ctx context.Context, in CompletePlanInput) (ObjectiveView, error)
}

// CompletePlanInput supplies parameters for `flowsk goal plan-complete`.
type CompletePlanInput struct {
	// Workspace is the workspace slug or UUID.
	Workspace string
	// Project is the project key, slug, or UUID.
	Project string
	// Objective is the objective slug or UUID.
	Objective string
	// Actor is the optional caller actor handle.
	Actor string
	// Note is an optional completion note attached to the plan.completed event.
	Note string
}

// WebhookConfigView holds the redacted-free per-project webhook token configuration.
type WebhookConfigView struct {
	// ProjectID is the owning logical project UUID.
	ProjectID string `json:"projectId"`
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID string `json:"workspaceId"`
	// SigningToken is the shared visible project security token.
	SigningToken string `json:"signingToken"`
	// CreatedAt is the creation timestamp.
	CreatedAt time.Time `json:"createdAt"`
	// UpdatedAt is the last modification timestamp.
	UpdatedAt time.Time `json:"updatedAt"`
}

// WebhookEventView describes one subscribable outbound webhook event type.
type WebhookEventView struct {
	// EventType is the canonical event identifier.
	EventType string `json:"eventType"`
	// Category groups related events in UI/CLI output.
	Category string `json:"category"`
	// Label is the concise display label.
	Label string `json:"label"`
	// Description explains when the event fires.
	Description string `json:"description"`
	// Featured highlights primary automation triggers.
	Featured bool `json:"featured"`
}

// WebhookView represents one project webhook subscription in CLI output.
type WebhookView struct {
	// ID is the webhook UUID.
	ID string `json:"id"`
	// WorkspaceID is the workspace UUID.
	WorkspaceID string `json:"workspaceId"`
	// ProjectID is the project UUID.
	ProjectID string `json:"projectId"`
	// Name is the operator label.
	Name string `json:"name"`
	// TargetURL is the destination HTTP/HTTPS endpoint URL.
	TargetURL string `json:"targetUrl"`
	// Events lists subscribed event types.
	Events []string `json:"events"`
	// Enabled toggles active delivery dispatch.
	Enabled bool `json:"enabled"`
	// LastDeliveryStatus reports idle, ok, or failed.
	LastDeliveryStatus string `json:"lastDeliveryStatus"`
	// LastHTTPStatus reports the latest HTTP response code.
	LastHTTPStatus int32 `json:"lastHttpStatus"`
	// LastDeliveredAt reports the latest delivery completion timestamp, if any.
	LastDeliveredAt *time.Time `json:"lastDeliveredAt,omitempty"`
	// LastError reports the latest error message, if any.
	LastError string `json:"lastError,omitempty"`
	// CreatedAt is the creation timestamp.
	CreatedAt time.Time `json:"createdAt"`
	// UpdatedAt is the last update timestamp.
	UpdatedAt time.Time `json:"updatedAt"`
}

// WebhookDeliveryView represents one outbound webhook delivery log entry in CLI output.
type WebhookDeliveryView struct {
	// ID is the delivery UUID.
	ID string `json:"id"`
	// WorkspaceID is the workspace UUID.
	WorkspaceID string `json:"workspaceId"`
	// ProjectID is the project UUID.
	ProjectID string `json:"projectId"`
	// WebhookID is the parent webhook UUID.
	WebhookID string `json:"webhookId"`
	// EventType is the emitted event identifier.
	EventType string `json:"eventType"`
	// ResourceType is the affected resource type.
	ResourceType string `json:"resourceType,omitempty"`
	// ResourceID is the affected resource identifier.
	ResourceID string `json:"resourceId,omitempty"`
	// TargetURL snapshots the destination URL.
	TargetURL string `json:"targetUrl"`
	// PayloadJSON holds the canonical serialized JSON payload body.
	PayloadJSON string `json:"payloadJson"`
	// Status is pending, delivering, succeeded, or failed.
	Status string `json:"status"`
	// AttemptCount is the number of attempts executed.
	AttemptCount int32 `json:"attemptCount"`
	// MaxAttempts is the maximum configured retry attempts.
	MaxAttempts int32 `json:"maxAttempts"`
	// HTTPStatus is the listener response code (0 if pending or transport error).
	HTTPStatus int32 `json:"httpStatus"`
	// ResponseExcerpt holds a truncated response body snippet.
	ResponseExcerpt string `json:"responseExcerpt,omitempty"`
	// ErrorMessage holds a truncated failure message.
	ErrorMessage string `json:"errorMessage,omitempty"`
	// DurationMS is the round-trip latency in milliseconds.
	DurationMS int64 `json:"durationMs"`
	// CreatedAt is the enqueue timestamp.
	CreatedAt time.Time `json:"createdAt"`
	// DeliveredAt is the completion timestamp, if completed.
	DeliveredAt *time.Time `json:"deliveredAt,omitempty"`
}

// WebhookTestResultView wraps the delivery outcome and updated webhook after Test.
type WebhookTestResultView struct {
	// Delivery is the synthetic webhook.test delivery record.
	Delivery WebhookDeliveryView `json:"delivery"`
	// Webhook is the updated webhook health snapshot.
	Webhook WebhookView `json:"webhook"`
}

// WebhookCreateInput holds CLI parameters for creating a webhook subscription.
type WebhookCreateInput struct {
	// Workspace is the workspace slug or UUID.
	Workspace string
	// Project is the project key, slug, or UUID.
	Project string
	// Actor is the optional actor handle.
	Actor string
	// Name is the display label.
	Name string
	// TargetURL is the destination HTTP/HTTPS URL.
	TargetURL string
	// Events lists subscribed event types (or ["*"]).
	Events []string
	// Enabled toggles active delivery dispatch.
	Enabled bool
}

// WebhookUpdateInput holds CLI parameters for updating a webhook subscription.
type WebhookUpdateInput struct {
	// Workspace is the workspace slug or UUID.
	Workspace string
	// Actor is the optional actor handle.
	Actor string
	// WebhookID is the target webhook UUID.
	WebhookID string
	// Name updates the label when non-nil.
	Name *string
	// TargetURL updates the destination URL when non-nil.
	TargetURL *string
	// Events replaces subscribed events when ReplaceEvents is true.
	Events []string
	// ReplaceEvents controls whether Events overwrites the current subscription list.
	ReplaceEvents bool
	// Enabled updates the active flag when non-nil.
	Enabled *bool
}

// WebhookListDeliveriesInput holds CLI parameters for listing webhook delivery logs.
type WebhookListDeliveriesInput struct {
	// Workspace is the workspace slug or UUID.
	Workspace string
	// Project is the project key, slug, or UUID.
	Project string
	// Actor is the optional actor handle.
	Actor string
	// WebhookID optionally restricts logs to one webhook UUID.
	WebhookID string
	// Limit bounds the maximum rows returned (1..100).
	Limit int32
}

// WebhookClient defines the local/remote client port for `flowsk webhook`.
type WebhookClient interface {
	// GetToken retrieves (creating lazily if missing) the project signing token config.
	GetToken(ctx context.Context, workspaceRef, projectRef, actorRef string) (WebhookConfigView, error)
	// RotateToken mints a new project signing token.
	RotateToken(ctx context.Context, workspaceRef, projectRef, actorRef string) (WebhookConfigView, error)
	// ListEvents lists supported webhook event descriptors.
	ListEvents(ctx context.Context, workspaceRef, actorRef string) ([]WebhookEventView, error)
	// List lists active webhook subscriptions for a workspace or single project.
	List(ctx context.Context, workspaceRef, projectRef, actorRef string) ([]WebhookView, error)
	// Create registers a new project webhook subscription.
	Create(ctx context.Context, in WebhookCreateInput) (WebhookView, WebhookConfigView, error)
	// Update modifies an existing project webhook subscription.
	Update(ctx context.Context, in WebhookUpdateInput) (WebhookView, error)
	// Delete soft-deletes a project webhook subscription.
	Delete(ctx context.Context, workspaceRef, actorRef, webhookID string) error
	// Test sends a synthetic webhook.test delivery immediately.
	Test(ctx context.Context, workspaceRef, actorRef, webhookID string) (WebhookTestResultView, error)
	// Deliveries lists recent delivery records for a project.
	Deliveries(ctx context.Context, in WebhookListDeliveriesInput) ([]WebhookDeliveryView, error)
	// Retry resets a failed delivery back to pending status.
	Retry(ctx context.Context, workspaceRef, actorRef, deliveryID string) (WebhookDeliveryView, error)
}

// WebhookDependency optionally provides outbound webhook operations to `flowsk webhook`.
type WebhookDependency interface {
	WebhookClient() WebhookClient
}

// IntegrationDependency optionally provides external tracker operations to `flowsk integration`.
type IntegrationDependency interface {
	IntegrationClient() IntegrationClient
}

// FormatterDependency provides the token-aware output encoder shared across
// client commands.
type FormatterDependency interface {
	OutputFormatter() OutputFormatter
}

// Dependencies aggregates all segregated CLI capability providers injected at
// root bootstrap (`cmd/flowsk/main.go`). Each subcommand constructor extracts
// only its own resolved concrete client interfaces at construction time.
type Dependencies interface {
	ServerDependency
	MCPDependency
	WorkspaceDependency
	ProjectDependency
	LocalPathDependency
	ObjectiveDependency
	TaskDependency
	QuestionDependency
	LanguageDependency
	AuditDependency
	DatabaseDependency
	FormatterDependency
}

// defaultDependencies is the zero-side-effect skeleton dependency provider used
// before concrete adapters are wired.
type defaultDependencies struct{}

// DefaultDependencies returns a safe skeleton Dependencies implementation for
// bootstrapping the full Flowsk CLI command tree without external connections.
func DefaultDependencies() Dependencies {
	return defaultDependencies{}
}

// ServerRunner returns nil until the HTTP/ConnectRPC daemon runner is wired.
func (defaultDependencies) ServerRunner() ServerRunner { return nil }

// MCPRunner returns nil until a concrete MCP server runner is wired.
func (defaultDependencies) MCPRunner() MCPRunner { return nil }

// WorkspaceClient returns nil until concrete local/remote workspace wiring is active.
func (defaultDependencies) WorkspaceClient() WorkspaceClient { return nil }

// ProjectClient returns nil until concrete local/remote project wiring is active.
func (defaultDependencies) ProjectClient() ProjectClient { return nil }

// LocalPathRegistry returns nil until the client-local JSON path registry is wired.
func (defaultDependencies) LocalPathRegistry() LocalPathRegistry { return nil }

// ObjectiveClient returns nil until concrete local/remote objective wiring is active.
func (defaultDependencies) ObjectiveClient() ObjectiveClient { return nil }

// TaskClient returns nil until concrete local/remote task wiring is active.
func (defaultDependencies) TaskClient() TaskClient { return nil }

// QuestionClient returns nil until concrete local/remote question wiring is active.
func (defaultDependencies) QuestionClient() QuestionClient { return nil }

// LanguageClient returns nil until concrete local/remote DSL wiring is active.
func (defaultDependencies) LanguageClient() LanguageClient { return nil }

// AuditClient returns nil until concrete local/remote audit wiring is active.
func (defaultDependencies) AuditClient() AuditClient { return nil }

// DatabaseAdmin returns nil until concrete Goose database administration is wired.
func (defaultDependencies) DatabaseAdmin() DatabaseAdmin { return nil }

// SnapshotAdmin returns nil until concrete SQLite volume snapshot administration is wired.
func (defaultDependencies) SnapshotAdmin() SnapshotAdmin { return nil }

// DockerManager returns nil until concrete Docker stack administration is wired.
func (defaultDependencies) DockerManager() DockerManager { return nil }

// SyncClient returns nil until concrete peer sync and instance identity wiring is active.
func (defaultDependencies) SyncClient() SyncClient { return nil }

// IntegrationClient returns nil until concrete external tracker wiring is active.
func (defaultDependencies) IntegrationClient() IntegrationClient { return nil }

// WebhookClient returns nil until concrete outbound webhook wiring is active.
func (defaultDependencies) WebhookClient() WebhookClient { return nil }

// OutputFormatter returns nil so commands fall back to the built-in CLI renderer
// when no external OutputFormatter adapter is injected.
func (defaultDependencies) OutputFormatter() OutputFormatter { return nil }
