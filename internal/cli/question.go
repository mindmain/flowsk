// File question.go implements the `flowsk question` (aliases: `q`, `questions`)
// CLI command group for raising, listing, inspecting, updating, answering,
// reopening, dismissing, and deleting project and workspace clarification questions.
package cli

import (
	"errors"
	"fmt"
	"strings"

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
		h.newGetSubcommand(),
		h.newUpdateSubcommand(),
		h.newAnswerSubcommand(),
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
		priority    int
	)

	cmd := &cobra.Command{
		Use:     "ask <title>",
		Aliases: []string{"create"},
		Short:   "Raise a new open clarification question inside the active project",
		Example: `  flowsk question ask "Should token rotation support grace windows?" --objective auth-v2 --priority 1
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

			ctxChanged := cmd.Flags().Changed("context") || contextText != ""
			fileChanged := strings.TrimSpace(filePath) != ""
			ctxBody := ""
			if ctxChanged || fileChanged || fromStdin {
				var err error
				ctxBody, err = readExclusiveFlagTextInput(cmd, "context", contextText, filePath, fromStdin, "context")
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
			qv, err := h.client.CreateQuestion(ctx, CreateQuestionInput{
				Workspace: ws,
				Project:   proj,
				Objective: strings.TrimSpace(objective),
				Task:      strings.TrimSpace(taskRef),
				Title:     title,
				Context:   strings.TrimSpace(ctxBody),
				Priority:  priority,
				Actor:     strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&contextText, "context", "", "Optional Markdown background details and candidate options")
	flags.StringVarP(&filePath, "file", "f", "", "Local path to a Markdown context file (read locally; path never sent to server)")
	flags.BoolVar(&fromStdin, "stdin", false, "Read Markdown context from standard input")
	flags.StringVar(&objective, "objective", "", "Optional linked goal/objective UUID, slug, or key")
	flags.StringVar(&taskRef, "task", "", "Optional linked task UUID or key (e.g. CORE-12)")
	flags.IntVar(&priority, "priority", 2, "Priority rank: 0=none, 1=urgent, 2=high, 3=medium, 4=low")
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
			res, err := h.client.ListQuestions(ctx, ListQuestionsInput{
				Workspace: ws,
				Project:   proj,
				Objective: strings.TrimSpace(objective),
				Task:      strings.TrimSpace(taskRef),
				Status:    normStatus,
				Query:     strings.TrimSpace(query),
				Limit:     limit,
				Cursor:    strings.TrimSpace(cursor),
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
	flags.StringVar(&status, "status", "", "Filter by status: open|answered|dismissed")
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

func (h *questionHandler) newUpdateSubcommand() *cobra.Command {
	var (
		title          string
		contextText    string
		priority       int
		objective      string
		clearObjective bool
		taskRef        string
		clearTask      bool
	)

	cmd := &cobra.Command{
		Use:   "update <question-id-or-key>",
		Short: "Update question title, context, priority, or linked goal/task",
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
	flags.BoolVar(&clearTask, "clear-task", false, "Clear the linked task reference")
	return cmd
}

func (h *questionHandler) newAnswerSubcommand() *cobra.Command {
	var (
		answerText string
		filePath   string
		fromStdin  bool
	)

	cmd := &cobra.Command{
		Use:     "answer <question-id-or-key>",
		Short:   "Record an authoritative answer for an open or answered question",
		Example: `  flowsk question answer FLW-Q1 -a "Use 15-minute sliding refresh grace windows."`,
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("question answer context canceled: %w", err)
			}
			ref := strings.TrimSpace(args[0])
			if ref == "" {
				return errors.New("question identifier must not be empty")
			}
			body, err := readExclusiveFlagTextInput(cmd, "answer", answerText, filePath, fromStdin, "answer")
			if err != nil {
				return err
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj := resolveOptionalProject(ctx, h.opts, h.localPaths)
			qv, err := h.client.AnswerQuestion(ctx, AnswerQuestionInput{
				Workspace: ws,
				Project:   proj,
				Question:  ref,
				Answer:    strings.TrimSpace(body),
				Actor:     strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, qv)
		},
	}

	flags := cmd.Flags()
	flags.StringVarP(&answerText, "answer", "a", "", "Authoritative Markdown answer text")
	flags.StringVarP(&filePath, "file", "f", "", "Local path to a Markdown answer file (read locally; path never sent to server)")
	flags.BoolVar(&fromStdin, "stdin", false, "Read Markdown answer from standard input")
	return cmd
}

func (h *questionHandler) newReopenSubcommand() *cobra.Command {
	var note string

	cmd := &cobra.Command{
		Use:   "reopen <question-id-or-key>",
		Short: "Reopen an answered or dismissed question",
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
	case "open", "answered", "dismissed":
		return norm, nil
	default:
		return "", fmt.Errorf("invalid question --status %q: must be open, answered, or dismissed", status)
	}
}
