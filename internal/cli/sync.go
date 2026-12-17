// File sync.go implements the `flowsk sync` CLI subcommand group
// (`status`, `diff`, `import`) for comparing canonical instance fingerprints,
// previewing entity/Markdown diffs, and executing one-shot atomic full-mirror
// peer replication across local SQLite, Docker, and remote Flowsk instances.
package cli

import (
	"errors"
	"fmt"
	"io"
	"os"
	"strings"

	"github.com/spf13/cobra"
)

// syncInputIsTTY reports whether r is an interactive terminal character device.
// Overridden strictly in unit tests via package cli.
var syncInputIsTTY = isInteractiveInput

type syncCommandDeps interface {
	FormatterDependency
}

type syncHandler struct {
	opts       *GlobalOptions
	syncClient SyncClient
	formatter  OutputFormatter
}

// newSyncCommand constructs `flowsk sync` (`status`, `diff`, `import`) with
// immediate constructor dependency resolution.
func newSyncCommand(opts *GlobalOptions, deps syncCommandDeps) *cobra.Command {
	var (
		syncClient SyncClient
		formatter  OutputFormatter
	)
	if deps != nil {
		formatter = deps.OutputFormatter()
		if sDep, ok := deps.(SyncDependency); ok {
			syncClient = sDep.SyncClient()
		}
	}

	h := &syncHandler{
		opts:       opts,
		syncClient: syncClient,
		formatter:  formatter,
	}

	syncCmd := &cobra.Command{
		Use:                        "sync",
		Short:                      "Compare and one-shot mirror data across Flowsk instances",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Performs manual, one-shot peer-to-peer synchronization between any two Flowsk
instances (local SQLite files, registered profiles in ~/.flowsk/config.yaml,
Docker containers, or remote HTTP/HTTPS ConnectRPC servers).

Scope & Safety Invariants:
  - Full-Instance Mirror: Replicates workspaces, actors, projects, bindings,
    workflow states, labels, objectives, tasks, task_labels, task_relations,
    task_comments, questions, and extended mdstore .md documents (or one single
    workspace when --workspace <slug> is provided).
  - Local State Never Overwritten: Target's permanent instance_id, local
    audit_logs, dsl_execution_batches, local_paths.json, and config.yaml remain
    strictly local.
  - Safety Guards: Rejects self-sync, takes an automatic pre-sync SQLite
    snapshot on existing local SQLite targets, and requires confirmation before
    mirroring deletions.`,
	}

	syncCmd.AddCommand(
		h.newStatusSubcommand(),
		h.newDiffSubcommand(),
		h.newImportSubcommand(),
	)
	return syncCmd
}

func (h *syncHandler) newStatusSubcommand() *cobra.Command {
	var (
		fromRef       string
		toRef         string
		workspaceSlug string
		fromToken     string
		toToken       string
	)

	cmd := &cobra.Command{
		Use:   "status",
		Short: "Compare canonical SHA-256 fingerprints and entity counts between two instances",
		Example: `  flowsk sync status --from docker
  flowsk sync status --from ~/.flowsk/backup.db --to office
  flowsk sync status --from https://flowsk.example.com --from-token tok_123 --workspace acme`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("sync status context canceled: %w", err)
			}

			cleanFrom, cleanTo, cleanWS, cleanFromTok, cleanToTok, err := validateSyncCommonFlags(fromRef, toRef, workspaceSlug, fromToken, toToken)
			if err != nil {
				return err
			}
			if h.syncClient == nil {
				return ErrNotImplemented
			}

			res, err := h.syncClient.Status(ctx, SyncStatusInput{
				From:          SyncEndpointRef{Ref: cleanFrom, AuthToken: cleanFromTok},
				To:            SyncEndpointRef{Ref: cleanTo, AuthToken: cleanToTok},
				WorkspaceSlug: cleanWS,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	bindSyncCommonFlags(cmd, &fromRef, &toRef, &workspaceSlug, &fromToken, &toToken)
	return cmd
}

func (h *syncHandler) newDiffSubcommand() *cobra.Command {
	var (
		fromRef       string
		toRef         string
		workspaceSlug string
		fromToken     string
		toToken       string
	)

	cmd := &cobra.Command{
		Use:   "diff",
		Short: "Preview exact +created, ~updated, and -deleted entities without mutating either peer",
		Example: `  flowsk sync diff --from docker
  flowsk sync diff --from office --workspace acme --format json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("sync diff context canceled: %w", err)
			}

			cleanFrom, cleanTo, cleanWS, cleanFromTok, cleanToTok, err := validateSyncCommonFlags(fromRef, toRef, workspaceSlug, fromToken, toToken)
			if err != nil {
				return err
			}
			if h.syncClient == nil {
				return ErrNotImplemented
			}

			res, err := h.syncClient.Diff(ctx, SyncDiffInput{
				From:          SyncEndpointRef{Ref: cleanFrom, AuthToken: cleanFromTok},
				To:            SyncEndpointRef{Ref: cleanTo, AuthToken: cleanToTok},
				WorkspaceSlug: cleanWS,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	bindSyncCommonFlags(cmd, &fromRef, &toRef, &workspaceSlug, &fromToken, &toToken)
	return cmd
}

func (h *syncHandler) newImportSubcommand() *cobra.Command {
	var (
		fromRef       string
		toRef         string
		workspaceSlug string
		fromToken     string
		toToken       string
		dryRun        bool
		assumeYes     bool
	)

	cmd := &cobra.Command{
		Use:   "import",
		Short: "Atomically mirror a source instance onto a target instance (create, update, delete)",
		Example: `  flowsk sync import --from docker --dry-run
  flowsk sync import --from docker --yes
  flowsk sync import --from ~/.flowsk/local.db --to office --workspace acme --yes`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("sync import context canceled: %w", err)
			}

			cleanFrom, cleanTo, cleanWS, cleanFromTok, cleanToTok, err := validateSyncCommonFlags(fromRef, toRef, workspaceSlug, fromToken, toToken)
			if err != nil {
				return err
			}
			if h.syncClient == nil {
				return ErrNotImplemented
			}

			fromEndpoint := SyncEndpointRef{Ref: cleanFrom, AuthToken: cleanFromTok}
			toEndpoint := SyncEndpointRef{Ref: cleanTo, AuthToken: cleanToTok}

			if !dryRun && !assumeYes {
				diffView, diffErr := h.syncClient.Diff(ctx, SyncDiffInput{
					From:          fromEndpoint,
					To:            toEndpoint,
					WorkspaceSlug: cleanWS,
				})
				if diffErr != nil {
					return diffErr
				}
				if diffView.Diff.Deleted > 0 {
					if !syncInputIsTTY(cmd.InOrStdin()) {
						return fmt.Errorf(
							"sync import would delete %d item(s) on target; inspect with 'flowsk sync diff' or '--dry-run', and re-run with '--yes' to confirm",
							diffView.Diff.Deleted,
						)
					}
					_, _ = fmt.Fprintf(
						cmd.ErrOrStderr(),
						"Sync import (%s -> %s) will apply +%d created / ~%d updated / -%d deleted item(s) on target. Continue? [y/N]: ",
						diffView.SourceEndpoint,
						diffView.TargetEndpoint,
						diffView.Diff.Created,
						diffView.Diff.Updated,
						diffView.Diff.Deleted,
					)
					confirmed, promptErr := readYesConfirmation(cmd.InOrStdin())
					if promptErr != nil {
						return promptErr
					}
					if !confirmed {
						return errors.New("sync import canceled (target deletions were not confirmed)")
					}
				}
			}

			res, err := h.syncClient.Import(ctx, SyncImportInput{
				From:          fromEndpoint,
				To:            toEndpoint,
				WorkspaceSlug: cleanWS,
				DryRun:        dryRun,
			})
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	bindSyncCommonFlags(cmd, &fromRef, &toRef, &workspaceSlug, &fromToken, &toToken)
	flags := cmd.Flags()
	flags.BoolVar(&dryRun, "dry-run", false, "Preview diff and projected fingerprint inside a rolled-back transaction without snapshots or persistence")
	flags.BoolVarP(&assumeYes, "yes", "y", false, "Confirm target deletions non-interactively without prompting")
	return cmd
}

func bindSyncCommonFlags(cmd *cobra.Command, fromRef, toRef, workspaceSlug, fromToken, toToken *string) {
	flags := cmd.Flags()
	flags.StringVar(fromRef, "from", "", "Source endpoint (named profile in config.yaml, http(s):// URL, or local SQLite .db path) [required]")
	flags.StringVar(toRef, "to", "", "Target endpoint (defaults to the active CLI profile/target)")
	flags.StringVar(workspaceSlug, "workspace", "", "Optional workspace slug restricting sync strictly to one workspace")
	flags.StringVar(fromToken, "from-token", "", "Optional bearer auth token override for --from")
	flags.StringVar(toToken, "to-token", "", "Optional bearer auth token override for --to")
}

func validateSyncCommonFlags(fromRef, toRef, workspaceSlug, fromToken, toToken string) (string, string, string, string, string, error) {
	cleanFrom := strings.TrimSpace(fromRef)
	if cleanFrom == "" {
		return "", "", "", "", "", errors.New("--from is required (profile name, http(s):// URL, or local SQLite .db path)")
	}
	if containsCLIControlChars(cleanFrom) {
		return "", "", "", "", "", errors.New("--from must not contain control characters")
	}

	cleanTo := strings.TrimSpace(toRef)
	if containsCLIControlChars(cleanTo) {
		return "", "", "", "", "", errors.New("--to must not contain control characters")
	}

	cleanWS := strings.TrimSpace(workspaceSlug)
	if cleanWS != "" {
		if len(cleanWS) > 64 || strings.ContainsAny(cleanWS, `/\`) || strings.Contains(cleanWS, "..") || containsCLIControlChars(cleanWS) {
			return "", "", "", "", "", fmt.Errorf("invalid --workspace %q: must be a valid slug up to 64 characters without path separators", workspaceSlug)
		}
	}

	if containsCLIControlChars(fromToken) {
		return "", "", "", "", "", errors.New("--from-token must not contain control characters")
	}
	if containsCLIControlChars(toToken) {
		return "", "", "", "", "", errors.New("--to-token must not contain control characters")
	}
	return cleanFrom, cleanTo, cleanWS, strings.TrimSpace(fromToken), strings.TrimSpace(toToken), nil
}

func isInteractiveInput(r io.Reader) bool {
	f, ok := r.(*os.File)
	if !ok || f == nil {
		return false
	}
	info, err := f.Stat()
	if err != nil {
		return false
	}
	return (info.Mode() & os.ModeCharDevice) != 0
}
