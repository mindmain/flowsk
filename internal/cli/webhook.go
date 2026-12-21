// File webhook.go implements the `flowsk webhook` (aliases: `webhooks`, `wh`)
// CLI command group for inspecting and rotating a project's shared visible
// webhook security token, listing the event catalog, managing webhook
// subscriptions, triggering connectivity tests, inspecting delivery history,
// and retrying failed deliveries.
package cli

import (
	"errors"
	"fmt"
	"strings"

	"github.com/google/uuid"
	"github.com/spf13/cobra"
)

type webhookCommandDeps interface {
	LocalPathDependency
	FormatterDependency
}

type webhookHandler struct {
	opts       *GlobalOptions
	client     WebhookClient
	localPaths LocalPathRegistry
	formatter  OutputFormatter
}

// newWebhookCommand constructs `flowsk webhook` (aliases: `webhooks`, `wh`)
// with immediate dependency resolution.
func newWebhookCommand(opts *GlobalOptions, deps webhookCommandDeps) *cobra.Command {
	var (
		client     WebhookClient
		localPaths LocalPathRegistry
		formatter  OutputFormatter
	)
	if deps != nil {
		localPaths = deps.LocalPathRegistry()
		formatter = deps.OutputFormatter()
		if wDep, ok := deps.(WebhookDependency); ok {
			client = wDep.WebhookClient()
		}
	}
	h := &webhookHandler{
		opts:       opts,
		client:     client,
		localPaths: localPaths,
		formatter:  formatter,
	}

	cmd := &cobra.Command{
		Use:                        "webhook",
		Aliases:                    []string{"webhooks", "wh"},
		Short:                      "Manage per-project outbound HTTP POST webhooks and shared security token",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Configures outbound HTTP POST webhooks per project in Flowsk.
Each project shares one visible security token sent in X-Flowsk-Token alongside
an HMAC-SHA256 digest in X-Flowsk-Signature-256 on every delivery.`,
		Example: `  flowsk webhook token
  flowsk webhook events
  flowsk webhook create --name "Automation" --url "https://example.com/hook" --events "plan.completed,question.all_answered"
  flowsk webhook test <webhook-id>
  flowsk webhook deliveries --limit 25`,
	}

	cmd.AddCommand(
		h.newTokenSubcommand(),
		h.newTokenRotateSubcommand(),
		h.newEventsSubcommand(),
		h.newListSubcommand(),
		h.newCreateSubcommand(),
		h.newUpdateSubcommand(),
		h.newDeleteSubcommand(),
		h.newTestSubcommand(),
		h.newDeliveriesSubcommand(),
		h.newRetrySubcommand(),
	)
	return cmd
}

func (h *webhookHandler) newTokenSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:   "token",
		Short: "Display (creating if needed) the active project's shared webhook security token",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook token context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj, err := resolveActiveProject(ctx, h.opts, h.localPaths, "")
			if err != nil {
				return err
			}
			cfg, err := h.client.GetToken(ctx, ws, proj, strings.TrimSpace(h.opts.Actor))
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, cfg)
		},
	}
}

func (h *webhookHandler) newTokenRotateSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:   "token-rotate",
		Short: "Generate a new shared webhook security token for the active project",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook token-rotate context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj, err := resolveActiveProject(ctx, h.opts, h.localPaths, "")
			if err != nil {
				return err
			}
			cfg, err := h.client.RotateToken(ctx, ws, proj, strings.TrimSpace(h.opts.Actor))
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, cfg)
		},
	}
}

func (h *webhookHandler) newEventsSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:   "events",
		Short: "List all supported outbound webhook event types",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook events context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, _ := resolveOptionalProject(ctx, h.opts, h.localPaths)
			items, err := h.client.ListEvents(ctx, ws, strings.TrimSpace(h.opts.Actor))
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, items)
		},
	}
}

func (h *webhookHandler) newListSubcommand() *cobra.Command {
	var allProjects bool
	cmd := &cobra.Command{
		Use:   "list",
		Short: "List configured outbound webhooks for the active project (or workspace with --all)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook list context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			var ws, proj string
			if allProjects {
				ws, _ = resolveOptionalProject(ctx, h.opts, h.localPaths)
			} else {
				var err error
				ws, proj, err = resolveActiveProject(ctx, h.opts, h.localPaths, "")
				if err != nil {
					return err
				}
			}
			items, err := h.client.List(ctx, ws, proj, strings.TrimSpace(h.opts.Actor))
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, items)
		},
	}
	cmd.Flags().BoolVar(&allProjects, "all", false, "List webhooks across all projects in the workspace")
	return cmd
}

func (h *webhookHandler) newCreateSubcommand() *cobra.Command {
	var (
		name     string
		target   string
		events   []string
		disabled bool
	)
	cmd := &cobra.Command{
		Use:   "create",
		Short: "Create a new outbound HTTP POST webhook for the active project",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook create context canceled: %w", err)
			}
			cleanURL := strings.TrimSpace(target)
			if cleanURL == "" {
				return errors.New("--url is required")
			}
			cleanEvents := cleanStringSlice(events)
			if len(cleanEvents) == 0 {
				return errors.New("--events is required (for example: --events \"plan.completed,question.all_answered\" or --events \"*\")")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj, err := resolveActiveProject(ctx, h.opts, h.localPaths, "")
			if err != nil {
				return err
			}
			wh, cfg, err := h.client.Create(ctx, WebhookCreateInput{
				Workspace: ws,
				Project:   proj,
				Actor:     strings.TrimSpace(h.opts.Actor),
				Name:      strings.TrimSpace(name),
				TargetURL: cleanURL,
				Events:    cleanEvents,
				Enabled:   !disabled,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, map[string]any{
				"webhook": wh,
				"config":  cfg,
			})
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "Optional display label for this webhook")
	cmd.Flags().StringVar(&target, "url", "", "Target http:// or https:// endpoint receiving POST JSON payloads")
	cmd.Flags().StringSliceVar(&events, "events", nil, "Comma-separated or repeatable event subscriptions (or '*')")
	cmd.Flags().BoolVar(&disabled, "disabled", false, "Create webhook in disabled state")
	return cmd
}

func (h *webhookHandler) newUpdateSubcommand() *cobra.Command {
	var (
		name     string
		target   string
		events   []string
		enabled  bool
		disabled bool
	)
	cmd := &cobra.Command{
		Use:   "update <webhook-id>",
		Short: "Update an existing webhook subscription",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook update context canceled: %w", err)
			}
			idStr := strings.TrimSpace(args[0])
			if _, err := uuid.Parse(idStr); err != nil {
				return fmt.Errorf("invalid webhook ID %q: expected UUID", idStr)
			}
			if enabled && disabled {
				return errors.New("cannot specify both --enabled and --disabled")
			}
			in := WebhookUpdateInput{
				Workspace: strings.TrimSpace(h.opts.Workspace),
				Actor:     strings.TrimSpace(h.opts.Actor),
				WebhookID: idStr,
			}
			if cmd.Flags().Changed("name") {
				v := strings.TrimSpace(name)
				in.Name = &v
			}
			if cmd.Flags().Changed("url") {
				v := strings.TrimSpace(target)
				in.TargetURL = &v
			}
			if cmd.Flags().Changed("events") {
				cleanEvents := cleanStringSlice(events)
				if len(cleanEvents) == 0 {
					return errors.New("--events must contain at least one event type")
				}
				in.Events = cleanEvents
				in.ReplaceEvents = true
			}
			if enabled {
				t := true
				in.Enabled = &t
			} else if disabled {
				f := false
				in.Enabled = &f
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, _ := resolveOptionalProject(ctx, h.opts, h.localPaths)
			in.Workspace = ws
			wh, err := h.client.Update(ctx, in)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, wh)
		},
	}
	cmd.Flags().StringVar(&name, "name", "", "New display label")
	cmd.Flags().StringVar(&target, "url", "", "New target http:// or https:// endpoint URL")
	cmd.Flags().StringSliceVar(&events, "events", nil, "Replacement event subscription list")
	cmd.Flags().BoolVar(&enabled, "enabled", false, "Enable this webhook")
	cmd.Flags().BoolVar(&disabled, "disabled", false, "Disable this webhook")
	return cmd
}

func (h *webhookHandler) newDeleteSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:   "delete <webhook-id>",
		Short: "Soft-delete an active webhook subscription",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook delete context canceled: %w", err)
			}
			idStr := strings.TrimSpace(args[0])
			if _, err := uuid.Parse(idStr); err != nil {
				return fmt.Errorf("invalid webhook ID %q: expected UUID", idStr)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, _ := resolveOptionalProject(ctx, h.opts, h.localPaths)
			if err := h.client.Delete(ctx, ws, strings.TrimSpace(h.opts.Actor), idStr); err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, map[string]any{
				"deletedWebhookId": idStr,
				"deleted":          true,
			})
		},
	}
}

func (h *webhookHandler) newTestSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:   "test <webhook-id>",
		Short: "Send a synthetic webhook.test POST delivery immediately",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook test context canceled: %w", err)
			}
			idStr := strings.TrimSpace(args[0])
			if _, err := uuid.Parse(idStr); err != nil {
				return fmt.Errorf("invalid webhook ID %q: expected UUID", idStr)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, _ := resolveOptionalProject(ctx, h.opts, h.localPaths)
			res, err := h.client.Test(ctx, ws, strings.TrimSpace(h.opts.Actor), idStr)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}
}

func (h *webhookHandler) newDeliveriesSubcommand() *cobra.Command {
	var (
		webhookID string
		limit     int
	)
	cmd := &cobra.Command{
		Use:   "deliveries",
		Short: "Inspect recent outbound webhook deliveries for the active project",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook deliveries context canceled: %w", err)
			}
			if limit < 1 || limit > 100 {
				return fmt.Errorf("--limit must be between 1 and 100, got %d", limit)
			}
			cleanWH := strings.TrimSpace(webhookID)
			if cleanWH != "" {
				if _, err := uuid.Parse(cleanWH); err != nil {
					return fmt.Errorf("invalid --webhook %q: expected UUID", cleanWH)
				}
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, proj, err := resolveActiveProject(ctx, h.opts, h.localPaths, "")
			if err != nil {
				return err
			}
			items, err := h.client.Deliveries(ctx, WebhookListDeliveriesInput{
				Workspace: ws,
				Project:   proj,
				Actor:     strings.TrimSpace(h.opts.Actor),
				WebhookID: cleanWH,
				Limit:     int32(limit),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, items)
		},
	}
	cmd.Flags().StringVar(&webhookID, "webhook", "", "Optional webhook UUID filter")
	cmd.Flags().IntVar(&limit, "limit", 25, "Maximum deliveries to return (1..100)")
	return cmd
}

func (h *webhookHandler) newRetrySubcommand() *cobra.Command {
	return &cobra.Command{
		Use:   "retry <delivery-id>",
		Short: "Re-queue a failed webhook delivery for immediate dispatch",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("webhook retry context canceled: %w", err)
			}
			idStr := strings.TrimSpace(args[0])
			if _, err := uuid.Parse(idStr); err != nil {
				return fmt.Errorf("invalid delivery ID %q: expected UUID", idStr)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			ws, _ := resolveOptionalProject(ctx, h.opts, h.localPaths)
			d, err := h.client.Retry(ctx, ws, strings.TrimSpace(h.opts.Actor), idStr)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, d)
		},
	}
}
