// File question.go implements the `flowsk question` (aliases: `q`, `questions`)
// CLI command group for raising, listing, inspecting, updating, answering,
// reopening, dismissing, and deleting project and workspace clarification questions.
package cli

import (
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/mindmain/flowsk/internal/language"
	"github.com/spf13/cobra"
)

type questionCommandDeps interface {
	QuestionDependency
	LocalPathDependency
	FormatterDependency
}

type questionHandler struct {
	opts       *GlobalOptions
	client     QuestionClient
	localPaths LocalPathRegistry
	formatter  OutputFormatter
}

// newQuestionCommand constructs `flowsk question` (aliases: `q`, `questions`)
// and its `ask`, `list`, `get`, `update`, `answer`, `reopen`, `dismiss`, and
// `delete` subcommands with immediate constructor dependency resolution.
func newQuestionCommand(opts *GlobalOptions, deps questionCommandDeps) *cobra.Command {
	var (
		client     QuestionClient
		localPaths LocalPathRegistry
		formatter  OutputFormatter
	)
	if deps != nil {
		client = deps.QuestionClient()
		localPaths = deps.LocalPathRegistry()
		formatter = deps.OutputFormatter()
	}

	h := &questionHandler{
		opts:       opts,
		client:     client,
		localPaths: localPaths,
		formatter:  formatter,
	}

	qCmd := &cobra.Command{
		Use:                        "question",
		Aliases:                    []string{"q", "questions"},
		Short:                      "Ask, inspect, answer, and resolve clarification questions linked to goals or tasks",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Manages structured clarification questions (e.g., FLW-Q1) scoped to a project
and optionally linked to a strategic goal/objective or task.

Open and answered questions appear automatically in 'flowsk goal bundle',
'flowsk project bundle', and 'flowsk task digest' so planning assumptions and
authoritative decisions persist alongside execution state.`,
	}

	qCmd.AddCommand(
		h.newAskSubcommand(),
		h.newListSubcommand(),
		h.newSearchSubcommand(),
		h.newGetSubcommand(),
		h.newUpdateSubcommand(),
		h.newLinkTaskSubcommand(),
		h.newUnlinkTaskSubcommand(),
		h.newAnswerSubcommand(),
		h.newSubmitSubcommand(),
		h.newReopenSubcommand(),
		h.newDismissSubcommand(),
		h.newDeleteSubcommand(),
	)

	return qCmd
}

func (h *questionHandler) newAskSubcommand() *cobra.Command {
	var (
		contextText string
		filePath    string
		fromStdin   bool
		objective   string
		taskRef     string
		tasksSlice  []string
		mode        string
		optionSpecs []string
		optionsJSON string
		noCustom    bool
		force       bool
		priority    int
		branch      string
		noBranch    bool
	)

	cmd := &cobra.Command{
		Use:     "ask <title>",
		Aliases: []string{"create"},
		Short:   "Raise a new open clarification question inside the active project",
		Example: `  flowsk question ask "Should token rotation support grace windows?" --objective auth-v2 --priority 1
  flowsk q ask "Which grace window?" --tasks CORE-12,CORE-13 --mode single_select --option "*60s | Keeps active sessions alive" --option "0s | Revoke immediately"
  flowsk q create "Which retention policy applies?" --task CORE-12 --file ./notes.md`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question ask context canceled: %w", err)
			}
			title := strings.TrimSpace(args[0])
			if title == "" {
				return errors.New("question title must not be empty")
			}
			if priority < 0 || priority > 4 {
				return fmt.Errorf("--priority must be between 0 and 4, got %d", priority)
			}

			parsedOpts, hasOpts, err := parseQuestionOptionsFlags(cmd, optionSpecs, optionsJSON)
			if err != nil {
				return err
			}
			normMode := ""
			if strings.TrimSpace(mode) != "" {
				normMode, err = validateQuestionAnswerMode(mode)
				if err != nil {
					return err
				}
			} else if hasOpts && len(parsedOpts) > 0 {
				normMode = "single_select"
			}

			ctxChanged := cmd.Flags().Changed("context") || contextText != ""
			fileChanged := strings.TrimSpace(filePath) != ""
			ctxBody := ""
			if ctxChanged || fileChanged || fromStdin {
				ctxBody, err = readExclusiveFlagTextInput(cmd, "context", contextText, filePath, fromStdin, "context")
				if err != nil {
					return err
				}
			}

			var allowCustomPtr *bool
			if noCustom {
				v := false
				allowCustomPtr = &v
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
			qv, err := h.client.CreateQuestion(ctx, CreateQuestionInput{
				Workspace:         ws,
				Project:           proj,
				Objective:         strings.TrimSpace(objective),
				Task:              strings.TrimSpace(taskRef),
				Tasks:             cleanStringSlice(tasksSlice),
				Title:             title,
				Context:           strings.TrimSpace(ctxBody),
				Priority:          priority,
				AnswerMode:        normMode,
				Options:           parsedOpts,
				AllowCustomAnswer: allowCustomPtr,
				Force:             force,
				GitBranch:         effBranch,
				Actor:             strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&contextText, "context", "", "Optional terse Markdown context (avoid restating options)")
	flags.StringVarP(&filePath, "file", "f", "", "Local path to a Markdown context file (read locally; path never sent to server)")
	flags.BoolVar(&fromStdin, "stdin", false, "Read Markdown context from standard input")
	flags.StringVar(&objective, "objective", "", "Optional linked goal/objective UUID, slug, or key")
	flags.StringVar(&taskRef, "task", "", "Optional linked task UUID or key (e.g. CORE-12)")
	flags.StringSliceVar(&tasksSlice, "tasks", nil, "Optional linked task UUIDs or keys (repeatable or comma-separated)")
	flags.StringVar(&mode, "mode", "", "Answer mode: text|single_select|multi_select (defaults to single_select when options are passed)")
	flags.StringArrayVar(&optionSpecs, "option", nil, `Repeatable choice: "Label" or "Label | Description" (prefix "*" marks recommended)`)
	flags.StringVar(&optionsJSON, "options-json", "", "JSON array of question option objects ([{\"id\",\"label\",\"description\",\"recommended\"}])")
	flags.BoolVar(&noCustom, "no-custom", false, "Disallow free-text custom answers or supplemental notes")
	flags.BoolVar(&force, "force", false, "Bypass soft duplicate-question detection and create anyway")
	flags.IntVar(&priority, "priority", 2, "Priority rank: 0=none, 1=urgent, 2=high, 3=medium, 4=low")
	flags.StringVar(&branch, "branch", "", "Logical Git branch to associate (defaults to active feature branch)")
	flags.BoolVar(&noBranch, "no-branch", false, "Create without associating a Git branch even when inside a feature branch")
	return cmd
}

func (h *questionHandler) newListSubcommand() *cobra.Command {
	var (
		objective string
		taskRef   string
		status    string
		query     string
		limit     int
		cursor    string
	)

	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List clarification questions in the active workspace or project",
		Example: `  flowsk question list --status open
  flowsk q ls --objective auth-v2 -q token`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question list context canceled: %w", err)
			}
			if limit <= 0 {
				return fmt.Errorf("--limit must be > 0, got %d", limit)
			}
			normStatus := ""
			if strings.TrimSpace(status) != "" {
				var err error
				normStatus, err = validateQuestionStatus(status)
				if err != nil {
					return err
				}
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			parsedQ := language.ParseSearchQuery(query)
			effBranch, unbranchedOnly, allBranches := effectiveQueryBranchScope(ctx, h.opts, parsedQ)
			res, err := h.client.ListQuestions(ctx, ListQuestionsInput{
				Workspace:      ws,
				Project:        proj,
				Objective:      strings.TrimSpace(objective),
				Task:           strings.TrimSpace(taskRef),
				Status:         normStatus,
				Query:          strings.TrimSpace(query),
				GitBranch:      effBranch,
				AllBranches:    allBranches,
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

	flags := cmd.Flags()
	flags.StringVar(&objective, "objective", "", "Filter by linked objective UUID, slug, or key")
	flags.StringVar(&taskRef, "task", "", "Filter by linked task UUID or key")
	flags.StringVar(&status, "status", "", "Filter by status: open|submitted|answered|dismissed")
	flags.StringVarP(&query, "query", "q", "", "Search across question key, title, context, and answer")
	flags.IntVar(&limit, "limit", 50, "Maximum questions to return")
	flags.StringVar(&cursor, "cursor", "", "Opaque pagination cursor")
	return cmd
}

func (h *questionHandler) newGetSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:     "get <question-id-or-key>",
		Aliases: []string{"show", "view"},
		Short:   "Inspect a question by UUID or key (e.g. FLW-Q1)",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question get context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("question identifier must not be empty")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, _ := resolveOptionalProject(ctx, h.opts, h.localPaths)
			qv, err := h.client.GetQuestion(ctx, ws, ref)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}
}

func (h *questionHandler) newSearchSubcommand() *cobra.Command {
	var (
		objective string
		taskRef   string
		status    string
		limit     int
	)

	cmd := &cobra.Command{
		Use:   "search [query...]",
		Short: "Full-text search clarification questions across open, answered, and dismissed states",
		Example: `  flowsk question search token rotation
  flowsk q search "status:answered obj:auth-v2 grace"`,
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question search context canceled: %w", err)
			}
			if limit <= 0 {
				return fmt.Errorf("--limit must be > 0, got %d", limit)
			}
			rawQuery := strings.TrimSpace(strings.Join(args, " "))
			parsed := language.ParseSearchQuery(rawQuery)

			normStatus := ""
			if strings.TrimSpace(status) != "" {
				var err error
				normStatus, err = validateQuestionStatus(status)
				if err != nil {
					return err
				}
			} else if len(parsed.QuestionStatuses) == 1 {
				normStatus = parsed.QuestionStatuses[0]
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			effBranch, unbranchedOnly, allBranches := effectiveQueryBranchScope(ctx, h.opts, parsed)
			res, err := h.client.ListQuestions(ctx, ListQuestionsInput{
				Workspace:      ws,
				Project:        proj,
				Objective:      firstNonEmptyCLI(strings.TrimSpace(objective), parsed.Objective),
				Task:           firstNonEmptyCLI(strings.TrimSpace(taskRef), parsed.Task),
				Status:         normStatus,
				Query:          strings.Join(parsed.Terms, " "),
				GitBranch:      effBranch,
				AllBranches:    allBranches,
				UnbranchedOnly: unbranchedOnly,
				Limit:          limit,
			})
			if err != nil {
				return err
			}
			if normStatus == "" && len(parsed.QuestionStatuses) > 1 || parsed.Priority != nil {
				filtered := make([]QuestionView, 0, len(res.Items))
				for _, q := range res.Items {
					if normStatus == "" && len(parsed.QuestionStatuses) > 1 {
						matched := false
						for _, st := range parsed.QuestionStatuses {
							if strings.EqualFold(st, q.Status) {
								matched = true
								break
							}
						}
						if !matched {
							continue
						}
					}
					if parsed.Priority != nil && q.Priority != int(*parsed.Priority) {
						continue
					}
					filtered = append(filtered, q)
				}
				res.Items = filtered
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&objective, "objective", "", "Filter by linked objective UUID, slug, or key")
	flags.StringVar(&taskRef, "task", "", "Filter by linked task UUID or key")
	flags.StringVar(&status, "status", "", "Optional status filter: open|submitted|answered|dismissed (searches all states by default)")
	flags.IntVar(&limit, "limit", 50, "Maximum questions to return")
	return cmd
}

func (h *questionHandler) newLinkTaskSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:     "link-task <question-id-or-key> <task-id-or-key...>",
		Aliases: []string{"link"},
		Short:   "Attach one or more additional tasks to an existing question",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question link-task context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			tasks := cleanStringSlice(args[1:])
			if ref == "" || len(tasks) == 0 {
				return errors.New("question identifier and at least one task identifier are required")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			qv, err := h.client.UpdateQuestion(ctx, UpdateQuestionInput{
				Workspace: ws,
				Project:   proj,
				Question:  ref,
				AddTasks:  tasks,
				Actor:     strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}
}

func (h *questionHandler) newUnlinkTaskSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:     "unlink-task <question-id-or-key> <task-id-or-key...>",
		Aliases: []string{"unlink"},
		Short:   "Detach one or more tasks from an existing question",
		Args:    cobra.MinimumNArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question unlink-task context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			tasks := cleanStringSlice(args[1:])
			if ref == "" || len(tasks) == 0 {
				return errors.New("question identifier and at least one task identifier are required")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			qv, err := h.client.UpdateQuestion(ctx, UpdateQuestionInput{
				Workspace:   ws,
				Project:     proj,
				Question:    ref,
				RemoveTasks: tasks,
				Actor:       strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}
}

func (h *questionHandler) newUpdateSubcommand() *cobra.Command {
	var (
		title          string
		contextText    string
		priority       int
		objective      string
		clearObjective bool
		taskRef        string
		clearTask      bool
		tasksSlice     []string
		addTasks       []string
		removeTasks    []string
		mode           string
		optionSpecs    []string
		optionsJSON    string
		allowCustom    bool
		noCustom       bool
		branch         string
		clearBranch    bool
	)

	cmd := &cobra.Command{
		Use:   "update <question-id-or-key>",
		Short: "Update question title, context, priority, answer mode, options, or linked goal/tasks",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question update context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("question identifier must not be empty")
			}
			if cmd.Flags().Changed("objective") && clearObjective {
				return errors.New("--objective and --clear-objective cannot be used together")
			}
			if cmd.Flags().Changed("task") && clearTask {
				return errors.New("--task and --clear-task cannot be used together")
			}
			if clearTask && (cmd.Flags().Changed("tasks") || len(addTasks) > 0) {
				return errors.New("--clear-task cannot be used together with --tasks or --add-task")
			}
			if allowCustom && noCustom {
				return errors.New("--allow-custom and --no-custom cannot be used together")
			}

			parsedOpts, hasOpts, err := parseQuestionOptionsFlags(cmd, optionSpecs, optionsJSON)
			if err != nil {
				return err
			}

			in := UpdateQuestionInput{
				Question: ref,
				Actor:    strings.TrimSpace(h.opts.Actor),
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
			if cmd.Flags().Changed("context") {
				v := strings.TrimSpace(contextText)
				in.Context = &v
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
			if clearObjective {
				empty := ""
				in.Objective = &empty
				changed = true
			} else if cmd.Flags().Changed("objective") {
				v := strings.TrimSpace(objective)
				in.Objective = &v
				changed = true
			}
			if clearTask {
				empty := ""
				in.Task = &empty
				changed = true
			} else if cmd.Flags().Changed("task") {
				v := strings.TrimSpace(taskRef)
				in.Task = &v
				changed = true
			}
			if cmd.Flags().Changed("tasks") {
				in.Tasks = cleanStringSlice(tasksSlice)
				in.ReplaceTasks = true
				changed = true
			}
			if cleanedAdd := cleanStringSlice(addTasks); len(cleanedAdd) > 0 {
				in.AddTasks = cleanedAdd
				changed = true
			}
			if cleanedRem := cleanStringSlice(removeTasks); len(cleanedRem) > 0 {
				in.RemoveTasks = cleanedRem
				changed = true
			}
			if cmd.Flags().Changed("mode") {
				normMode, mErr := validateQuestionAnswerMode(mode)
				if mErr != nil {
					return mErr
				}
				in.AnswerMode = &normMode
				changed = true
			}
			if hasOpts {
				in.Options = parsedOpts
				in.ReplaceOptions = true
				changed = true
			}
			if allowCustom {
				v := true
				in.AllowCustomAnswer = &v
				changed = true
			} else if noCustom {
				v := false
				in.AllowCustomAnswer = &v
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
				return errors.New("at least one question update flag must be specified")
			}

			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			in.Workspace = ws
			in.Project = proj

			qv, err := h.client.UpdateQuestion(ctx, in)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&title, "title", "", "Updated question headline")
	flags.StringVar(&contextText, "context", "", "Updated Markdown context")
	flags.IntVar(&priority, "priority", -1, "Updated priority rank (0..4)")
	flags.StringVar(&objective, "objective", "", "Reassign linked objective UUID, slug, or key")
	flags.BoolVar(&clearObjective, "clear-objective", false, "Clear the linked objective reference")
	flags.StringVar(&taskRef, "task", "", "Reassign linked task UUID or key")
	flags.BoolVar(&clearTask, "clear-task", false, "Clear all linked task references")
	flags.StringSliceVar(&tasksSlice, "tasks", nil, "Replace all linked tasks (repeatable or comma-separated)")
	flags.StringSliceVar(&addTasks, "add-task", nil, "Attach additional task UUIDs or keys")
	flags.StringSliceVar(&removeTasks, "remove-task", nil, "Detach task UUIDs or keys")
	flags.StringVar(&mode, "mode", "", "Updated answer mode: text|single_select|multi_select")
	flags.StringArrayVar(&optionSpecs, "option", nil, `Replace options: "Label" or "Label | Description" (prefix "*" marks recommended)`)
	flags.StringVar(&optionsJSON, "options-json", "", "Replace options with JSON array of option objects")
	flags.BoolVar(&allowCustom, "allow-custom", false, "Allow custom free-text answers or supplemental notes")
	flags.BoolVar(&noCustom, "no-custom", false, "Disallow custom free-text answers or supplemental notes")
	flags.StringVar(&branch, "branch", "", "Updated logical Git branch name (pass \"\" or none to clear)")
	flags.BoolVar(&clearBranch, "clear-branch", false, "Clear the associated logical Git branch")
	return cmd
}

func (h *questionHandler) newAnswerSubcommand() *cobra.Command {
	var (
		answerText  string
		filePath    string
		fromStdin   bool
		selectedIDs []string
	)

	cmd := &cobra.Command{
		Use:   "answer <question-id-or-key>",
		Short: "Record an authoritative answer for an open or answered question",
		Example: `  flowsk question answer FLW-Q1 -a "Use 15-minute sliding refresh grace windows."
  flowsk question answer FLW-Q2 --select opt_1
  flowsk question answer FLW-Q3 --select opt_1,opt_2 -a "Roll out gradually"`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question answer context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("question identifier must not be empty")
			}
			selected := cleanStringSlice(selectedIDs)
			hasTextInput := cmd.Flags().Changed("answer") || strings.TrimSpace(filePath) != "" || fromStdin
			body := ""
			if hasTextInput || len(selected) == 0 {
				var err error
				body, err = readExclusiveFlagTextInput(cmd, "answer", answerText, filePath, fromStdin, "answer")
				if err != nil {
					return err
				}
			}
			if strings.TrimSpace(body) == "" && len(selected) == 0 {
				return errors.New("answer text or --select option ID(s) required")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			qv, err := h.client.AnswerQuestion(ctx, AnswerQuestionInput{
				Workspace:         ws,
				Project:           proj,
				Question:          ref,
				Answer:            strings.TrimSpace(body),
				SelectedOptionIDs: selected,
				Actor:             strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}

	flags := cmd.Flags()
	flags.StringVarP(&answerText, "answer", "a", "", "Authoritative Markdown answer text or optional custom note")
	flags.StringVarP(&filePath, "file", "f", "", "Local path to a Markdown answer file (read locally; path never sent to server)")
	flags.BoolVar(&fromStdin, "stdin", false, "Read Markdown answer from standard input")
	flags.StringSliceVar(&selectedIDs, "select", nil, "Selected option ID(s) for single_select/multi_select questions")
	return cmd
}

func (h *questionHandler) newSubmitSubcommand() *cobra.Command {
	var (
		note          string
		pushClickUp   bool
		commentBody   string
		notifyAll     bool
		connectionRef string
	)

	cmd := &cobra.Command{
		Use:     "submit <question-id-or-key>",
		Aliases: []string{"mark-submitted"},
		Short:   "Mark a question as externally submitted (optionally posting a neutral ClickUp comment)",
		Example: `  flowsk question submit FLW-Q1 --note "Posted on ClickUp #CU-881"
  flowsk question submit FLW-Q1 --push-clickup`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question submit context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("question identifier must not be empty")
			}
			if !pushClickUp && (cmd.Flags().Changed("body") || notifyAll || cmd.Flags().Changed("connection")) {
				return errors.New("--body, --notify-all, and --connection require --push-clickup")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			qv, err := h.client.SubmitQuestion(ctx, SubmitQuestionInput{
				Workspace:   ws,
				Project:     proj,
				Question:    ref,
				Note:        strings.TrimSpace(note),
				PushClickUp: pushClickUp,
				CommentBody: strings.TrimSpace(commentBody),
				NotifyAll:   notifyAll,
				Connection:  strings.TrimSpace(connectionRef),
				Actor:       strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}

	cmd.Flags().StringVar(&note, "note", "", "Optional external tracking note (e.g., ClickUp ticket or comment reference)")
	cmd.Flags().BoolVar(&pushClickUp, "push-clickup", false, "Post a neutral comment (zero Flowsk branding) to the linked ClickUp task")
	cmd.Flags().StringVar(&commentBody, "body", "", "Optional edited neutral comment body when --push-clickup is set")
	cmd.Flags().BoolVar(&notifyAll, "notify-all", false, "Notify ClickUp task watchers when posting with --push-clickup")
	cmd.Flags().StringVar(&connectionRef, "connection", "", "Optional ClickUp connection UUID or display name for --push-clickup")
	return cmd
}

func (h *questionHandler) newReopenSubcommand() *cobra.Command {
	var note string

	cmd := &cobra.Command{
		Use:   "reopen <question-id-or-key>",
		Short: "Reopen a submitted, answered, or dismissed question",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question reopen context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("question identifier must not be empty")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			qv, err := h.client.ReopenQuestion(ctx, ReopenQuestionInput{
				Workspace: ws,
				Project:   proj,
				Question:  ref,
				Note:      strings.TrimSpace(note),
				Actor:     strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}

	cmd.Flags().StringVar(&note, "note", "", "Optional rationale appended when reopening the question")
	return cmd
}

func (h *questionHandler) newDismissSubcommand() *cobra.Command {
	var reason string

	cmd := &cobra.Command{
		Use:   "dismiss <question-id-or-key>",
		Short: "Dismiss a question as superseded or no longer needed",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question dismiss context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("question identifier must not be empty")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			qv, err := h.client.DismissQuestion(ctx, DismissQuestionInput{
				Workspace: ws,
				Project:   proj,
				Question:  ref,
				Reason:    strings.TrimSpace(reason),
				Actor:     strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}

	cmd.Flags().StringVar(&reason, "reason", "", "Optional dismissal rationale recorded on the question")
	return cmd
}

func (h *questionHandler) newDeleteSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:     "delete <question-id-or-key>",
		Aliases: []string{"rm"},
		Short:   "Soft-delete a question within the active workspace",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question delete context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("question identifier must not be empty")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			res, err := h.client.DeleteQuestion(ctx, DeleteQuestionInput{
				Workspace: ws,
				Project:   proj,
				Question:  ref,
				Actor:     strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}
}

func validateQuestionStatus(status string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(status))
	switch norm {
	case "open", "submitted", "answered", "dismissed":
		return norm, nil
	default:
		return "", fmt.Errorf("invalid question --status %q: must be open, submitted, answered, or dismissed", status)
	}
}

func validateQuestionAnswerMode(mode string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(mode))
	switch norm {
	case "text", "single_select", "multi_select":
		return norm, nil
	default:
		return "", fmt.Errorf("invalid question --mode %q: must be text, single_select, or multi_select", mode)
	}
}

// parseQuestionOptionsFlags parses mutually exclusive `--option` specs and
// `--options-json` into structured QuestionOptionView values.
func parseQuestionOptionsFlags(cmd *cobra.Command, optionSpecs []string, optionsJSON string) ([]QuestionOptionView, bool, error) {
	hasSpec := cmd.Flags().Changed("option") || len(optionSpecs) > 0
	hasJSON := cmd.Flags().Changed("options-json") || strings.TrimSpace(optionsJSON) != ""
	if hasSpec && hasJSON {
		return nil, false, errors.New("--option and --options-json cannot be used together")
	}
	if hasJSON {
		trimmed := strings.TrimSpace(optionsJSON)
		if trimmed == "" {
			return nil, true, nil
		}
		var opts []QuestionOptionView
		if err := json.Unmarshal([]byte(trimmed), &opts); err != nil {
			return nil, false, fmt.Errorf("invalid --options-json: %w", err)
		}
		return opts, true, nil
	}
	if !hasSpec {
		return nil, false, nil
	}
	out := make([]QuestionOptionView, 0, len(optionSpecs))
	for i, raw := range optionSpecs {
		s := strings.TrimSpace(raw)
		if s == "" {
			return nil, false, fmt.Errorf("--option #%d must not be empty", i+1)
		}
		recommended := false
		if strings.HasPrefix(s, "*") {
			recommended = true
			s = strings.TrimSpace(strings.TrimPrefix(s, "*"))
		}
		label, desc, _ := strings.Cut(s, "|")
		label = strings.TrimSpace(label)
		desc = strings.TrimSpace(desc)
		if label == "" {
			return nil, false, fmt.Errorf("--option #%d label must not be empty", i+1)
		}
		out = append(out, QuestionOptionView{
			Label:       label,
			Description: desc,
			Recommended: recommended,
		})
	}
	return out, true, nil
}
