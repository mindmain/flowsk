// File integration.go implements the `flowsk integration` (aliases: `integrations`,
// `int`) CLI command group for configuring external issue tracker connections,
// verifying credentials, discovering upstream hierarchies, binding logical projects
// to external lists, inspecting sync health, and triggering live or dry-run syncs.
//
// Security Invariant:
//   - Write-Only Credentials: `--token-stdin`, `--token`, and `FLOWSK_CLICKUP_TOKEN`
//     are never echoed back in stdout, stderr, error messages, or formatted outputs;
//     CLI responses surface only `has_api_token` and masked `api_token_hint`.
package cli

import (
	"errors"
	"fmt"
	"io"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/language"
	"github.com/spf13/cobra"
)

const clickupProviderSlug = "clickup"

type integrationCommandDeps interface {
	LocalPathDependency
	FormatterDependency
}

type integrationHandler struct {
	opts       *GlobalOptions
	client     IntegrationClient
	localPaths LocalPathRegistry
	formatter  OutputFormatter
}

// newIntegrationCommand constructs `flowsk integration` (aliases: `integrations`, `int`)
// and its provider subtrees (`clickup`) with immediate dependency resolution.
func newIntegrationCommand(opts *GlobalOptions, deps integrationCommandDeps) *cobra.Command {
	var (
		client     IntegrationClient
		localPaths LocalPathRegistry
		formatter  OutputFormatter
	)
	if deps != nil {
		localPaths = deps.LocalPathRegistry()
		formatter = deps.OutputFormatter()
		if iDep, ok := deps.(IntegrationDependency); ok {
			client = iDep.IntegrationClient()
		}
	}

	h := &integrationHandler{
		opts:       opts,
		client:     client,
		localPaths: localPaths,
		formatter:  formatter,
	}

	rootCmd := &cobra.Command{
		Use:                        "integration",
		Aliases:                    []string{"integrations", "int"},
		Short:                      "Manage external issue tracker integrations (ClickUp)",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Connects Flowsk workspaces and logical projects to external issue trackers.

Supported Providers:
  - clickup: ClickUp API v2 using Personal API Tokens (pull import preserving
    local agent specs + SHA-256 upstream drift detection, optional 2-way status push,
    and configurable background polling).`,
	}

	rootCmd.AddCommand(h.newClickUpGroupCommand())
	return rootCmd
}

func (h *integrationHandler) newClickUpGroupCommand() *cobra.Command {
	cmd := &cobra.Command{
		Use:                        "clickup",
		Aliases:                    []string{"cu"},
		Short:                      "Configure, inspect, bind, and synchronize ClickUp API v2 integrations",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Example: `  printf '%s' "$CLICKUP_TOKEN" | flowsk integration clickup configure --token-stdin --poll-interval 5m
  flowsk integration clickup test
  flowsk integration clickup discover
  flowsk integration clickup bind --project CORE --list 90123456 --direction two_way_status
  flowsk integration clickup status
  flowsk integration clickup sync --project CORE --dry-run`,
	}

	cmd.AddCommand(
		h.newClickUpConfigureCommand(),
		h.newClickUpListCommand(),
		h.newClickUpDeleteCommand(),
		h.newClickUpTestCommand(),
		h.newClickUpDiscoverCommand(),
		h.newClickUpBindCommand(),
		h.newClickUpUnbindCommand(),
		h.newClickUpStatusCommand(),
		h.newClickUpSyncCommand(),
		h.newClickUpSyncRepliesCommand(),
	)
	return cmd
}

func (h *integrationHandler) newClickUpConfigureCommand() *cobra.Command {
	var (
		token           string
		tokenStdin      bool
		clearToken      bool
		baseURL         string
		pollIntervalRaw string
		enableFlag      bool
		disableFlag     bool
		displayName     string
		defaultTeamID   string
		defaultTeamName string
		connectionRef   string
		createNew       bool
	)

	cmd := &cobra.Command{
		Use:     "configure",
		Aliases: []string{"config", "set"},
		Short:   "Save ClickUp Personal API Token, polling interval, or API endpoint overrides",
		Args:    cobra.NoArgs,
		Example: `  printf '%s' "$CLICKUP_TOKEN" | flowsk integration clickup configure --token-stdin --poll-interval 5m
  flowsk integration clickup configure --token pk_12345_secret --enable
  flowsk integration clickup configure --clear-token --disable`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup configure context canceled: %w", err)
			}

			if enableFlag && disableFlag {
				return errors.New("pass at most one of --enable or --disable")
			}
			tokenChanged := cmd.Flags().Changed("token")
			if tokenChanged && tokenStdin {
				return errors.New("pass either --token or --token-stdin, not both")
			}
			if clearToken && (tokenChanged || tokenStdin) {
				return errors.New("--clear-token cannot be combined with --token or --token-stdin")
			}

			var pollPtr *int32
			if cmd.Flags().Changed("poll-interval") {
				secs, pErr := parsePollIntervalFlag(pollIntervalRaw)
				if pErr != nil {
					return pErr
				}
				pollPtr = &secs
			}

			var baseURLPtr *string
			if cmd.Flags().Changed("base-url") {
				normURL, uErr := validateIntegrationBaseURL(baseURL)
				if uErr != nil {
					return uErr
				}
				baseURLPtr = &normURL
			}

			hasExplicitConfigFlag := hasAnyChangedFlag(cmd,
				"base-url",
				"poll-interval",
				"enable",
				"disable",
				"display-name",
				"default-team-id",
				"default-team-name",
			)

			var resolvedToken string
			switch {
			case tokenStdin:
				rawBytes, readErr := io.ReadAll(cmd.InOrStdin())
				if readErr != nil {
					return fmt.Errorf("read --token-stdin: %w", readErr)
				}
				resolvedToken = strings.TrimSpace(string(rawBytes))
				if resolvedToken == "" {
					return errors.New("no API token provided on stdin")
				}
			case tokenChanged:
				resolvedToken = strings.TrimSpace(token)
				if resolvedToken == "" {
					return errors.New("--token must not be empty (use --clear-token to remove saved token)")
				}
			case !clearToken && !hasExplicitConfigFlag:
				resolvedToken = strings.TrimSpace(os.Getenv("FLOWSK_CLICKUP_TOKEN"))
			}

			if h.client == nil {
				return ErrNotImplemented
			}

			in := IntegrationConfigureInput{
				Workspace:           defaultWorkspace(h.opts.Workspace),
				Connection:          strings.TrimSpace(connectionRef),
				CreateNew:           createNew,
				Provider:            clickupProviderSlug,
				Actor:               strings.TrimSpace(h.opts.Actor),
				APIToken:            resolvedToken,
				ClearAPIToken:       clearToken,
				PollIntervalSeconds: pollPtr,
			}
			if enableFlag {
				v := true
				in.Enabled = &v
			} else if disableFlag {
				v := false
				in.Enabled = &v
			}
			if baseURLPtr != nil {
				in.APIBaseURL = baseURLPtr
			}
			if cmd.Flags().Changed("display-name") {
				v := strings.TrimSpace(displayName)
				in.DisplayName = &v
			}
			if cmd.Flags().Changed("default-team-id") {
				v := strings.TrimSpace(defaultTeamID)
				in.DefaultTeamID = &v
			}
			if cmd.Flags().Changed("default-team-name") {
				v := strings.TrimSpace(defaultTeamName)
				in.DefaultTeamName = &v
			}

			view, err := h.client.Configure(ctx, in)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, view)
		},
	}

	cmd.Flags().StringVar(&token, "token", "", "ClickUp Personal API Token (write-only; prefers --token-stdin or FLOWSK_CLICKUP_TOKEN)")
	cmd.Flags().BoolVar(&tokenStdin, "token-stdin", false, "Read ClickUp Personal API Token cleanly from standard input")
	cmd.Flags().BoolVar(&clearToken, "clear-token", false, "Remove any previously saved ClickUp API token")
	cmd.Flags().StringVar(&baseURL, "base-url", "", "Optional ClickUp API v2 base URL override (https://... or http://...)")
	cmd.Flags().StringVar(&pollIntervalRaw, "poll-interval", "", "Automatic background poll cadence (e.g. 60s, 5m, 300, or 0 to disable)")
	cmd.Flags().BoolVar(&enableFlag, "enable", false, "Enable ClickUp synchronization and background polling")
	cmd.Flags().BoolVar(&disableFlag, "disable", false, "Pause ClickUp synchronization and background polling")
	cmd.Flags().StringVar(&displayName, "display-name", "", "Optional display label for this workspace ClickUp connection")
	cmd.Flags().StringVar(&defaultTeamID, "default-team-id", "", "Optional default ClickUp workspace/team ID")
	cmd.Flags().StringVar(&defaultTeamName, "default-team-name", "", "Optional default ClickUp workspace/team display name")
	cmd.Flags().StringVar(&connectionRef, "connection", "", "Optional existing ClickUp connection UUID or display name to update")
	cmd.Flags().BoolVar(&createNew, "new", false, "Create a new ClickUp connection even if one already exists in this workspace")
	return cmd
}

func (h *integrationHandler) newClickUpListCommand() *cobra.Command {
	return &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls-connections", "connections"},
		Short:   "List all active ClickUp connections configured in the workspace",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup list context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			view, err := h.client.ListConnections(ctx, defaultWorkspace(h.opts.Workspace), clickupProviderSlug)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, view)
		},
	}
}

func (h *integrationHandler) newClickUpDeleteCommand() *cobra.Command {
	var connectionRef string

	cmd := &cobra.Command{
		Use:     "delete",
		Aliases: []string{"rm-connection"},
		Short:   "Soft-delete a ClickUp connection and cascade removal to its project bindings",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup delete context canceled: %w", err)
			}
			ref := strings.TrimSpace(connectionRef)
			if ref == "" {
				return errors.New("--connection is required")
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			res, err := h.client.DeleteConnection(ctx, IntegrationDeleteConnectionInput{
				Workspace:  defaultWorkspace(h.opts.Workspace),
				Provider:   clickupProviderSlug,
				Connection: ref,
				Actor:      strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	cmd.Flags().StringVar(&connectionRef, "connection", "", "Required ClickUp connection UUID or display name to delete")
	return cmd
}

func (h *integrationHandler) newClickUpTestCommand() *cobra.Command {
	var connectionRef string

	cmd := &cobra.Command{
		Use:   "test",
		Short: "Verify saved ClickUp credentials against the upstream API",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup test context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			res, err := h.client.Test(ctx, IntegrationTestInput{
				Workspace:  defaultWorkspace(h.opts.Workspace),
				Connection: strings.TrimSpace(connectionRef),
				Provider:   clickupProviderSlug,
				Actor:      strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	cmd.Flags().StringVar(&connectionRef, "connection", "", "Optional ClickUp connection UUID or display name to test")
	return cmd
}

func (h *integrationHandler) newClickUpDiscoverCommand() *cobra.Command {
	var (
		teamID        string
		connectionRef string
	)

	cmd := &cobra.Command{
		Use:     "discover",
		Aliases: []string{"ls", "tree"},
		Short:   "Discover accessible ClickUp teams, spaces, folders, lists, and statuses",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup discover context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			hierarchy, err := h.client.Discover(ctx, IntegrationDiscoverInput{
				Workspace:  defaultWorkspace(h.opts.Workspace),
				Connection: strings.TrimSpace(connectionRef),
				Provider:   clickupProviderSlug,
				TeamID:     strings.TrimSpace(teamID),
				Actor:      strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, hierarchy)
		},
	}

	cmd.Flags().StringVar(&teamID, "team", "", "Optional ClickUp team/workspace ID filter")
	cmd.Flags().StringVar(&connectionRef, "connection", "", "Optional ClickUp connection UUID or display name")
	return cmd
}

func (h *integrationHandler) newClickUpBindCommand() *cobra.Command {
	var (
		projectRef     string
		listID         string
		listName       string
		teamID         string
		spaceID        string
		spaceName      string
		folderID       string
		folderName     string
		allLists       bool
		direction      string
		onlyMine       bool
		includeClosed  bool
		autoArchive    bool
		statusMapPairs []string
		disabled       bool
		connectionRef  string
	)

	cmd := &cobra.Command{
		Use:   "bind",
		Short: "Bind a Flowsk project to a ClickUp List or auto-tracked Folder (Sprints)",
		Args:  cobra.NoArgs,
		Example: `  flowsk integration clickup bind --project CORE --list 90123456 --direction two_way_status
  flowsk integration clickup bind --project CORE --folder 901517287697 --folder-name "Sprints" --auto-archive
  flowsk integration clickup bind --project CORE --list 90123456 --mine --include-closed --status-map "in dev=in_progress,qa=in_review"`,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup bind context canceled: %w", err)
			}
			normListID := strings.TrimSpace(listID)
			normFolderID := strings.TrimSpace(folderID)
			scopeKind := "list"
			if allLists {
				if normFolderID == "" {
					return errors.New("--all-lists requires --folder")
				}
				scopeKind = "folder"
				normListID = ""
			} else if normListID == "" {
				if normFolderID == "" {
					return errors.New("pass either --list or --folder")
				}
				scopeKind = "folder"
			}
			var autoArchivePtr *bool
			if cmd.Flags().Changed("auto-archive") {
				v := autoArchive
				autoArchivePtr = &v
			} else if scopeKind == "folder" {
				v := true
				autoArchivePtr = &v
			}
			normDir, dErr := validateIntegrationSyncDirection(direction)
			if dErr != nil {
				return dErr
			}
			mapping, mErr := parseIntegrationStatusMapFlags(statusMapPairs)
			if mErr != nil {
				return mErr
			}
			if h.client == nil {
				return ErrNotImplemented
			}

			ws, proj, err := resolveActiveProject(ctx, h.opts, h.localPaths, projectRef)
			if err != nil {
				return err
			}
			binding, err := h.client.Bind(ctx, IntegrationBindInput{
				Workspace:           ws,
				Project:             proj,
				Connection:          strings.TrimSpace(connectionRef),
				Provider:            clickupProviderSlug,
				ScopeKind:           scopeKind,
				Actor:               strings.TrimSpace(h.opts.Actor),
				ExternalTeamID:      strings.TrimSpace(teamID),
				ExternalSpaceID:     strings.TrimSpace(spaceID),
				ExternalSpaceName:   strings.TrimSpace(spaceName),
				ExternalFolderID:    normFolderID,
				ExternalFolderName:  strings.TrimSpace(folderName),
				ExternalListID:      normListID,
				ExternalListName:    strings.TrimSpace(listName),
				SyncDirection:       normDir,
				OnlyAssignedToMe:    onlyMine,
				IncludeClosed:       includeClosed,
				AutoArchiveUpstream: autoArchivePtr,
				StatusMapping:       mapping,
				Enabled:             !disabled,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, binding)
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Target Flowsk logical project key, slug, or UUID (defaults to -p / cwd binding)")
	cmd.Flags().StringVar(&listID, "list", "", "Upstream ClickUp List ID (required unless --folder is provided)")
	cmd.Flags().StringVar(&listName, "list-name", "", "Optional cached ClickUp List display name")
	cmd.Flags().StringVar(&teamID, "team", "", "Optional upstream ClickUp team/workspace ID")
	cmd.Flags().StringVar(&spaceID, "space", "", "Optional upstream ClickUp Space ID")
	cmd.Flags().StringVar(&spaceName, "space-name", "", "Optional cached ClickUp Space display name")
	cmd.Flags().StringVar(&folderID, "folder", "", "Upstream ClickUp Folder ID (auto-tracks all Sprints/Lists when --list is omitted or --all-lists is set)")
	cmd.Flags().StringVar(&folderName, "folder-name", "", "Optional cached ClickUp Folder display name")
	cmd.Flags().BoolVar(&allLists, "all-lists", false, "Bind all current and future lists/sprints inside --folder")
	cmd.Flags().BoolVar(&autoArchive, "auto-archive", true, "Automatically archive synced Flowsk tasks when their ClickUp list or task is archived")
	cmd.Flags().StringVar(&direction, "direction", "two_way_status", "Sync direction mode: two_way_status or pull_only")
	cmd.Flags().BoolVar(&onlyMine, "mine", false, "Import only ClickUp tasks assigned to the authenticated user")
	cmd.Flags().BoolVar(&includeClosed, "include-closed", false, "Include closed/completed ClickUp tasks during pulls")
	cmd.Flags().StringSliceVar(&statusMapPairs, "status-map", nil, "Comma-separated status rules (upstream=flowsk, pull:upstream=flowsk, or push:flowsk=upstream)")
	cmd.Flags().BoolVar(&disabled, "disabled", false, "Create or update the binding in a paused/disabled state")
	cmd.Flags().StringVar(&connectionRef, "connection", "", "Optional ClickUp connection UUID or display name to bind")
	return cmd
}

func (h *integrationHandler) newClickUpUnbindCommand() *cobra.Command {
	var (
		projectRef string
		listID     string
		folderID   string
		bindingID  string
	)

	cmd := &cobra.Command{
		Use:     "unbind",
		Aliases: []string{"rm", "remove"},
		Short:   "Detach a Flowsk project from a bound ClickUp List or Folder",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup unbind context canceled: %w", err)
			}
			normListID := strings.TrimSpace(listID)
			normFolderID := strings.TrimSpace(folderID)
			normBindingID := strings.TrimSpace(bindingID)
			if normListID == "" && normFolderID == "" && normBindingID == "" {
				return errors.New("pass one of --list, --folder, or --binding-id")
			}
			if cmd.Flags().Changed("binding-id") || normBindingID != "" {
				if err := validateIntegrationBindingUUID(normBindingID); err != nil {
					return err
				}
			}
			if h.client == nil {
				return ErrNotImplemented
			}

			ws := defaultWorkspace(h.opts.Workspace)
			proj := ""
			if normBindingID == "" {
				var err error
				ws, proj, err = resolveActiveProject(ctx, h.opts, h.localPaths, projectRef)
				if err != nil {
					return err
				}
			}
			res, err := h.client.Unbind(ctx, IntegrationUnbindInput{
				Workspace:        ws,
				Project:          proj,
				Provider:         clickupProviderSlug,
				ExternalListID:   normListID,
				ExternalFolderID: normFolderID,
				BindingID:        normBindingID,
				Actor:            strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Target Flowsk logical project key, slug, or UUID when unbinding by --list or --folder")
	cmd.Flags().StringVar(&listID, "list", "", "Bound ClickUp List ID to detach")
	cmd.Flags().StringVar(&folderID, "folder", "", "Bound ClickUp Folder ID to detach")
	cmd.Flags().StringVar(&bindingID, "binding-id", "", "Explicit project binding UUID to remove")
	return cmd
}

func (h *integrationHandler) newClickUpStatusCommand() *cobra.Command {
	var projectRef string

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Show redacted ClickUp connection health and configured project bindings",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup status context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			proj := firstNonEmptyCLI(strings.TrimSpace(projectRef), strings.TrimSpace(h.opts.Project))
			view, err := h.client.Status(ctx, defaultWorkspace(h.opts.Workspace), proj, clickupProviderSlug)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, view)
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Optional Flowsk project key, slug, or UUID to filter bindings")
	return cmd
}

func (h *integrationHandler) newClickUpSyncCommand() *cobra.Command {
	var (
		projectRef    string
		bindingID     string
		connectionRef string
		dryRun        bool
	)

	cmd := &cobra.Command{
		Use:   "sync",
		Short: "Synchronize ClickUp lists into Flowsk (and optionally push Flowsk statuses upstream)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup sync context canceled: %w", err)
			}
			normBindingID := strings.TrimSpace(bindingID)
			if cmd.Flags().Changed("binding-id") || normBindingID != "" {
				if err := validateIntegrationBindingUUID(normBindingID); err != nil {
					return err
				}
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			proj := firstNonEmptyCLI(strings.TrimSpace(projectRef), strings.TrimSpace(h.opts.Project))
			res, err := h.client.Sync(ctx, IntegrationSyncInput{
				Workspace:  defaultWorkspace(h.opts.Workspace),
				Project:    proj,
				Provider:   clickupProviderSlug,
				BindingID:  normBindingID,
				Connection: strings.TrimSpace(connectionRef),
				DryRun:     dryRun,
				Actor:      strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Optional Flowsk project key, slug, or UUID scope")
	cmd.Flags().StringVar(&bindingID, "binding-id", "", "Optional specific binding UUID to synchronize")
	cmd.Flags().StringVar(&connectionRef, "connection", "", "Optional ClickUp connection UUID or display name filter")
	cmd.Flags().BoolVar(&dryRun, "dry-run", false, "Preview sync counts without committing DB writes or upstream status updates")
	return cmd
}

func (h *integrationHandler) newClickUpSyncRepliesCommand() *cobra.Command {
	var (
		projectRef  string
		questionRef string
	)

	cmd := &cobra.Command{
		Use:   "sync-replies",
		Short: "Pull threaded ClickUp replies for submitted externally-linked questions",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("integration clickup sync-replies context canceled: %w", err)
			}
			if h.client == nil {
				return ErrNotImplemented
			}
			proj := firstNonEmptyCLI(strings.TrimSpace(projectRef), strings.TrimSpace(h.opts.Project))
			res, err := h.client.SyncReplies(ctx, IntegrationSyncRepliesInput{
				Workspace: defaultWorkspace(h.opts.Workspace),
				Project:   proj,
				Question:  strings.TrimSpace(questionRef),
				Provider:  clickupProviderSlug,
				Actor:     strings.TrimSpace(h.opts.Actor),
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	cmd.Flags().StringVar(&projectRef, "project", "", "Optional Flowsk project key, slug, or UUID filter")
	cmd.Flags().StringVar(&questionRef, "question", "", "Optional specific question UUID or compact key to refresh")
	return cmd
}

func parsePollIntervalFlag(raw string) (int32, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return 0, errors.New("--poll-interval cannot be empty")
	}
	var secs int64
	if i, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		secs = i
	} else {
		d, dErr := time.ParseDuration(trimmed)
		if dErr != nil {
			return 0, fmt.Errorf("invalid --poll-interval %q: expected seconds or duration (e.g. 60s, 5m, 0)", raw)
		}
		if d < 0 || d%time.Second != 0 {
			return 0, fmt.Errorf("invalid --poll-interval %q: must be a whole non-negative number of seconds", raw)
		}
		secs = int64(d / time.Second)
	}
	if secs < 0 {
		return 0, fmt.Errorf("invalid --poll-interval %q: must be >= 0", raw)
	}
	if secs != 0 && secs < 60 {
		return 0, fmt.Errorf("invalid --poll-interval %q: automatic polling must be >= 60s or 0 to disable", raw)
	}
	if secs > 86400 {
		return 0, fmt.Errorf("invalid --poll-interval %q: maximum supported interval is 86400s", raw)
	}
	return int32(secs), nil
}

func hasAnyChangedFlag(cmd *cobra.Command, names ...string) bool {
	if cmd == nil {
		return false
	}
	flags := cmd.Flags()
	for _, name := range names {
		if flags.Changed(name) {
			return true
		}
	}
	return false
}

func validateIntegrationBaseURL(raw string) (string, error) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", nil
	}
	for _, r := range trimmed {
		if r < 0x20 || r == 0x7f {
			return "", fmt.Errorf("invalid --base-url %q: must not contain control characters", raw)
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", fmt.Errorf("invalid --base-url %q: %w", raw, err)
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") ||
		strings.TrimSpace(parsed.Hostname()) == "" ||
		parsed.User != nil ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" ||
		parsed.RawFragment != "" ||
		strings.Contains(trimmed, "#") {
		return "", fmt.Errorf("invalid --base-url %q: must use http:// or https:// with a non-empty host and no userinfo, query, or fragment", raw)
	}
	return trimmed, nil
}

func validateIntegrationBindingUUID(raw string) error {
	parsed, err := uuid.Parse(strings.TrimSpace(raw))
	if err != nil || parsed == uuid.Nil {
		return fmt.Errorf("invalid --binding-id %q: must be a valid non-nil UUID", raw)
	}
	return nil
}

func validateIntegrationSyncDirection(raw string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(raw))
	if norm == "" {
		return "two_way_status", nil
	}
	switch norm {
	case "pull_only", "two_way_status":
		return norm, nil
	default:
		return "", fmt.Errorf("invalid --direction %q: must be pull_only or two_way_status", raw)
	}
}

func parseIntegrationStatusMapFlags(pairs []string) (IntegrationStatusMappingView, error) {
	var out IntegrationStatusMappingView
	for _, entry := range pairs {
		trimmed := strings.TrimSpace(entry)
		if trimmed == "" {
			continue
		}
		mode := ""
		rest := trimmed
		lower := strings.ToLower(trimmed)
		switch {
		case strings.HasPrefix(lower, "pull:"):
			mode = "pull"
			rest = strings.TrimSpace(trimmed[len("pull:"):])
		case strings.HasPrefix(lower, "push:"):
			mode = "push"
			rest = strings.TrimSpace(trimmed[len("push:"):])
		}

		left, right, ok := strings.Cut(rest, "=")
		if !ok {
			return IntegrationStatusMappingView{}, fmt.Errorf("invalid --status-map entry %q: expected k=v", entry)
		}
		k := strings.TrimSpace(left)
		v := strings.TrimSpace(right)
		if k == "" || v == "" {
			return IntegrationStatusMappingView{}, fmt.Errorf("invalid --status-map entry %q: key and value must be non-empty", entry)
		}

		if mode == "push" {
			canonical, valid := language.NormalizeStatusToken(k)
			if !valid {
				return IntegrationStatusMappingView{}, fmt.Errorf("invalid Flowsk status %q in --status-map %q", k, entry)
			}
			if out.PushMap == nil {
				out.PushMap = make(map[string]string)
			}
			out.PushMap[string(canonical)] = v
			continue
		}

		canonical, valid := language.NormalizeStatusToken(v)
		if !valid {
			return IntegrationStatusMappingView{}, fmt.Errorf("invalid Flowsk target status %q in --status-map %q", v, entry)
		}
		if out.PullMap == nil {
			out.PullMap = make(map[string]string)
		}
		out.PullMap[strings.ToLower(k)] = string(canonical)
		if mode == "" {
			if out.PushMap == nil {
				out.PushMap = make(map[string]string)
			}
			if _, exists := out.PushMap[string(canonical)]; !exists {
				out.PushMap[string(canonical)] = k
			}
		}
	}
	return out, nil
}
