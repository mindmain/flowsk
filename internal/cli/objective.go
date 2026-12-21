// File objective.go implements the `flowsk objective` (aliases: `obj`, `goal`,
// `goals`) CLI command group for creating, listing, inspecting, updating, and
// closing strategic goals, milestones, and timeboxed cycles in the terminal.
package cli

import (
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/spf13/cobra"
)

type objectiveCommandDeps interface {
	ObjectiveDependency
	ProjectDependency
	TaskDependency
	QuestionDependency
	LocalPathDependency
	FormatterDependency
}

type objectiveHandler struct {
	opts       *GlobalOptions
	client     ObjectiveClient
	projects   ProjectClient
	tasks      TaskClient
	questions  QuestionClient
	localPaths LocalPathRegistry
	formatter  OutputFormatter
}

// newObjectiveCommand constructs `flowsk objective` (aliases: `obj`, `goal`,
// `goals`) and its `create`, `list`, `get`, `bundle`, `update`, and `close`
// subcommands with immediate constructor dependency resolution.
func newObjectiveCommand(opts *GlobalOptions, deps objectiveCommandDeps) *cobra.Command {
	var (
		client     ObjectiveClient
		projects   ProjectClient
		tasks      TaskClient
		questions  QuestionClient
		localPaths LocalPathRegistry
		formatter  OutputFormatter
	)
	if deps != nil {
		client = deps.ObjectiveClient()
		projects = deps.ProjectClient()
		tasks = deps.TaskClient()
		questions = deps.QuestionClient()
		localPaths = deps.LocalPathRegistry()
		formatter = deps.OutputFormatter()
	}
	h := &objectiveHandler{
		opts:       opts,
		client:     client,
		projects:   projects,
		tasks:      tasks,
		questions:  questions,
		localPaths: localPaths,
		formatter:  formatter,
	}

	objCmd := &cobra.Command{
		Use:                        "objective",
		Aliases:                    []string{"obj", "goal", "goals"},
		Short:                      "Manage strategic goals, project objectives, milestones, and cycles grouping tasks",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Manages high-level goals, milestones, and cycles within a logical project and
displays live task completion progress bars in the terminal so developers and
AI agents can align daily tasks with measurable project outcomes.`,
	}

	objCmd.AddCommand(
		h.newCreateSubcommand(),
		h.newListSubcommand(),
		h.newGetSubcommand(),
		h.newBundleSubcommand(),
		h.newUpdateSubcommand(),
		h.newCloseSubcommand(),
		h.newPlanCompleteSubcommand(),
	)

	return objCmd
}

func (h *objectiveHandler) newCreateSubcommand() *cobra.Command {
	var (
		kind            string
		slug            string
		summary         string
		successCriteria []string
		priority        int
		targetDate      string
		owner           string
		branch          string
		noBranch        bool
	)

	cmd := &cobra.Command{
		Use:   "create <title>",
		Short: "Create a new strategic goal, milestone, or cycle inside the active project",
		Example: `  flowsk goal create "Zero-Copy SQLite Sync" --kind goal --slug zero-copy-sync --priority 1 --target-date 2026-12-01 --success-criteria "Zero lock contention"
  flowsk objective create "v1.0 Public Beta" --kind milestone --summary "All core CLI and RPC handlers verified"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("objective create context canceled: %w", err)
			}
			title := strings.TrimSpace(args[0])
			if title == "" {
				return errors.New("objective title must not be empty")
			}
			normKind, err := validateObjectiveKind(kind)
			if err != nil {
				return err
			}
			if priority < 0 || priority > 4 {
				return fmt.Errorf("--priority must be between 0 and 4, got %d", priority)
			}
			if err := validateOptionalDate(targetDate); err != nil {
				return err
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj, err := resolveActiveProject(ctx, h.opts, h.localPaths, "")
			if err != nil {
				return err
			}
			effBranch, err := resolveCreateBranch(ctx, cmd, h.opts, branch, noBranch)
			if err != nil {
				return err
			}
			obj, err := h.client.CreateObjective(ctx, CreateObjectiveInput{
				Workspace:       ws,
				Project:         proj,
				Title:           title,
				Kind:            normKind,
				Slug:            strings.TrimSpace(slug),
				Summary:         strings.TrimSpace(summary),
				SuccessCriteria: cleanStringSlice(successCriteria),
				Priority:        priority,
				TargetDate:      strings.TrimSpace(targetDate),
				Owner:           strings.TrimSpace(owner),
				GitBranch:       effBranch,
				Actor:           strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, obj)
		},
	}

	cmd.Flags().StringVar(&kind, "kind", "goal", "Objective classification: goal|milestone|cycle")
	cmd.Flags().StringVar(&slug, "slug", "", "Optional project-unique slug (derived from title when omitted)")
	cmd.Flags().StringVar(&summary, "summary", "", "Concise goal or milestone outcome summary")
	cmd.Flags().StringSliceVar(&successCriteria, "success-criteria", nil, "Verifiable completion criteria (repeatable)")
	cmd.Flags().IntVar(&priority, "priority", 2, "Priority rank: 0=none, 1=urgent, 2=high, 3=medium, 4=low")
	cmd.Flags().StringVar(&targetDate, "target-date", "", "Optional target date in YYYY-MM-DD format")
	cmd.Flags().StringVar(&owner, "owner", "", "Responsible actor handle")
	cmd.Flags().StringVar(&branch, "branch", "", "Logical Git branch to associate (defaults to active feature branch)")
	cmd.Flags().BoolVar(&noBranch, "no-branch", false, "Create without associating a Git branch even when inside a feature branch")
	return cmd
}

func (h *objectiveHandler) newListSubcommand() *cobra.Command {
	var (
		kind   string
		status string
		owner  string
		limit  int
		cursor string
	)

	cmd := &cobra.Command{
		Use:   "list",
		Short: "List goals, milestones, and cycles with task completion progress",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("objective list context canceled: %w", err)
			}
			if limit <= 0 {
				return fmt.Errorf("--limit must be > 0, got %d", limit)
			}
			normKind := ""
			if strings.TrimSpace(kind) != "" {
				var err error
				normKind, err = validateObjectiveKind(kind)
				if err != nil {
					return err
				}
			}
			normStatus := ""
			if strings.TrimSpace(status) != "" {
				var err error
				normStatus, err = validateObjectiveStatus(status)
				if err != nil {
					return err
				}
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj, err := resolveActiveProject(ctx, h.opts, h.localPaths, "")
			if err != nil {
				return err
			}
			effBranch, unbranchedOnly, _ := resolveBranchScope(ctx, h.opts)
			res, err := h.client.ListObjectives(ctx, ListObjectivesInput{
				Workspace:      ws,
				Project:        proj,
				Kind:           normKind,
				Status:         normStatus,
				Owner:          strings.TrimSpace(owner),
				GitBranch:      effBranch,
				AllBranches:    h.opts.AllBranches,
				UnbranchedOnly: unbranchedOnly,
				Limit:          limit,
				Cursor:         strings.TrimSpace(cursor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	cmd.Flags().StringVar(&kind, "kind", "", "Filter by classification: goal|milestone|cycle")
	cmd.Flags().StringVar(&status, "status", "", "Filter by status: planned|active|at_risk|achieved|dropped")
	cmd.Flags().StringVar(&owner, "owner", "", "Filter by owner actor handle")
	cmd.Flags().IntVar(&limit, "limit", 50, "Maximum objectives to return")
	cmd.Flags().StringVar(&cursor, "cursor", "", "Opaque pagination cursor")
	return cmd
}

func (h *objectiveHandler) newGetSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:     "get <objective-id-or-key>",
		Aliases: []string{"show", "view"},
		Short:   "Inspect an objective and its task completion roll-up",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("objective get context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("objective identifier must not be empty")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			obj, err := h.client.GetObjective(ctx, ws, proj, ref)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, obj)
		},
	}
}

func (h *objectiveHandler) newBundleSubcommand() *cobra.Command {
	var (
		excludeDone  bool
		noProjectDoc bool
		noComments   bool
		noQuestions  bool
	)

	cmd := &cobra.Command{
		Use:     "bundle <objective-id-or-key>",
		Aliases: []string{"doc", "dossier"},
		Short:   "Compose the complete Goal Markdown blueprint (project charter, criteria, questions, DAG table, and all task .md specs)",
		Example: `  flowsk goal bundle auth-v2
  flowsk goal doc auth-v2 --exclude-done
  flowsk goal bundle auth-v2 --format json`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("objective bundle context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("objective identifier must not be empty")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj, err := resolveActiveProject(ctx, h.opts, h.localPaths, "")
			if err != nil {
				return err
			}
			bundle, err := composeCLIGoalBundle(ctx, ws, proj, ref, cliBundleOptions{
				IncludeDone:       !excludeDone,
				IncludeProjectDoc: !noProjectDoc,
				IncludeComments:   !noComments,
				IncludeQuestions:  !noQuestions,
			}, h.projects, h.client, h.tasks, h.questions)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, bundle)
		},
	}

	cmd.Flags().BoolVar(&excludeDone, "exclude-done", false, "Omit completed and canceled tasks from the composed blueprint")
	cmd.Flags().BoolVar(&noProjectDoc, "no-project-doc", false, "Omit the project-level .md charter from the composed blueprint")
	cmd.Flags().BoolVar(&noComments, "no-comments", false, "Omit task timeline comments from the composed blueprint")
	cmd.Flags().BoolVar(&noQuestions, "no-questions", false, "Omit open and answered questions from the composed blueprint")
	return cmd
}

func (h *objectiveHandler) newUpdateSubcommand() *cobra.Command {
	var (
		title           string
		summary         string
		successCriteria []string
		status          string
		priority        int
		targetDate      string
		owner           string
		branch          string
		clearBranch     bool
	)

	cmd := &cobra.Command{
		Use:   "update <objective-id-or-key>",
		Short: "Update objective fields, status, or priority",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("objective update context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("objective identifier must not be empty")
			}
			in := UpdateObjectiveInput{
				Objective: ref,
				Actor:     strings.TrimSpace(h.opts.Actor),
			}
			changed := false
			if cmd.Flags().Changed("title") {
				v := strings.TrimSpace(title)
				if v == "" {
					return errors.New("--title must not be empty")
				}
				in.Title = &v
				changed = true
			}
			if cmd.Flags().Changed("summary") {
				v := strings.TrimSpace(summary)
				in.Summary = &v
				changed = true
			}
			if cmd.Flags().Changed("success-criteria") {
				cleaned := cleanStringSlice(successCriteria)
				if cleaned == nil {
					cleaned = []string{}
				}
				in.SuccessCriteria = &cleaned
				changed = true
			}
			if cmd.Flags().Changed("status") {
				v, err := validateObjectiveStatus(status)
				if err != nil {
					return err
				}
				in.Status = &v
				changed = true
			}
			if cmd.Flags().Changed("priority") {
				if priority < 0 || priority > 4 {
					return fmt.Errorf("--priority must be between 0 and 4, got %d", priority)
				}
				p := priority
				in.Priority = &p
				changed = true
			}
			if cmd.Flags().Changed("target-date") {
				if err := validateOptionalDate(targetDate); err != nil {
					return err
				}
				v := strings.TrimSpace(targetDate)
				in.TargetDate = &v
				changed = true
			}
			if cmd.Flags().Changed("owner") {
				v := strings.TrimSpace(owner)
				in.Owner = &v
				changed = true
			}
			branchPtr, clearFlag, branchChanged, bErr := resolveUpdateBranch(cmd, branch, clearBranch)
			if bErr != nil {
				return bErr
			}
			if branchChanged {
				in.GitBranch = branchPtr
				in.ClearGitBranch = clearFlag
				changed = true
			}
			if !changed {
				return errors.New("at least one objective field flag must be specified")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			in.Workspace = ws
			in.Project = proj

			obj, err := h.client.UpdateObjective(ctx, in)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, obj)
		},
	}

	cmd.Flags().StringVar(&title, "title", "", "Updated objective title")
	cmd.Flags().StringVar(&summary, "summary", "", "Updated objective outcome summary")
	cmd.Flags().StringSliceVar(&successCriteria, "success-criteria", nil, "Updated verifiable completion criteria (repeatable; pass \"\" to clear)")
	cmd.Flags().StringVar(&status, "status", "", "Updated status: planned|active|at_risk|achieved|dropped")
	cmd.Flags().IntVar(&priority, "priority", -1, "Updated priority rank (0..4)")
	cmd.Flags().StringVar(&targetDate, "target-date", "", "Updated YYYY-MM-DD target date")
	cmd.Flags().StringVar(&owner, "owner", "", "Updated owner actor handle")
	cmd.Flags().StringVar(&branch, "branch", "", "Updated logical Git branch name (pass \"\" or none to clear)")
	cmd.Flags().BoolVar(&clearBranch, "clear-branch", false, "Clear the associated logical Git branch")
	return cmd
}

func (h *objectiveHandler) newCloseSubcommand() *cobra.Command {
	var (
		resolution string
		note       string
	)

	cmd := &cobra.Command{
		Use:   "close <objective-id-or-key>",
		Short: "Close an objective as completed, canceled, or superseded",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("objective close context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("objective identifier must not be empty")
			}
			normRes := strings.ToLower(strings.TrimSpace(resolution))
			switch normRes {
			case "completed", "achieved", "canceled", "cancelled", "superseded", "dropped":
			default:
				return fmt.Errorf("invalid --resolution %q: must be completed, canceled, or superseded", resolution)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			obj, err := h.client.CloseObjective(ctx, CloseObjectiveInput{
				Workspace:  ws,
				Project:    proj,
				Objective:  ref,
				Resolution: normRes,
				Note:       strings.TrimSpace(note),
				Actor:      strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, obj)
		},
	}

	cmd.Flags().StringVar(&resolution, "resolution", "completed", "Closure resolution: completed|canceled|superseded")
	cmd.Flags().StringVar(&note, "note", "", "Audit summary recorded on objective closure")
	return cmd
}

func (h *objectiveHandler) newPlanCompleteSubcommand() *cobra.Command {
	var note string

	cmd := &cobra.Command{
		Use:     "plan-complete <objective-id-or-slug>",
		Aliases: []string{"complete-plan", "plan-ready"},
		Short:   "Mark planning complete for a draft or active goal (emits plan.completed webhook)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("objective plan-complete context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("objective identifier or slug must not be empty")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			completer, ok := h.client.(ObjectivePlanCompleter)
			if !ok {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			obj, err := completer.CompletePlan(ctx, CompletePlanInput{
				Workspace: ws,
				Project:   proj,
				Objective: ref,
				Actor:     strings.TrimSpace(h.opts.Actor),
				Note:      strings.TrimSpace(note),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, obj)
		},
	}

	cmd.Flags().StringVar(&note, "note", "", "Optional handoff note attached to the plan.completed event")
	return cmd
}

func validateObjectiveKind(kind string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(kind))
	switch norm {
	case "goal", "milestone", "cycle":
		return norm, nil
	default:
		return "", fmt.Errorf("invalid objective --kind %q: must be goal, milestone, or cycle", kind)
	}
}

func validateObjectiveStatus(status string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(status))
	switch norm {
	case "planned", "draft", "active", "at_risk", "at-risk", "achieved", "completed", "done", "dropped", "canceled", "cancelled", "superseded":
		return norm, nil
	default:
		return "", fmt.Errorf("invalid objective --status %q: must be planned, active, at_risk, achieved, or dropped", status)
	}
}

func validateOptionalDate(raw string) error {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return nil
	}
	if _, err := time.Parse(time.DateOnly, trimmed); err != nil {
		return fmt.Errorf("invalid --target-date %q: expected YYYY-MM-DD", raw)
	}
	return nil
}
