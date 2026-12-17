// File config.go implements the `flowsk config` CLI subcommands (`init`, `show`,
// `paths`, `add`, `set`, `use`, `list`, `remove`) managing user-scoped
// `~/.flowsk/config.yaml` multi-instance profiles and local path files.
package cli

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mindmain/flowsk/internal/config"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

// newConfigCommand constructs `flowsk config` (`init`, `show`, `paths`, `add`,
// `set`, `use`, `list`, `remove`) for managing strictly user-level client
// configuration under ~/.flowsk/.
func newConfigCommand(v *viper.Viper, opts *GlobalOptions, deps FormatterDependency) *cobra.Command {
	var (
		formatter  OutputFormatter
		syncClient SyncClient
	)
	if deps != nil {
		formatter = deps.OutputFormatter()
		if sDep, ok := deps.(SyncDependency); ok {
			syncClient = sDep.SyncClient()
		}
	}

	cfgCmd := &cobra.Command{
		Use:                        "config",
		Short:                      "Initialize, inspect, and manage user-level ~/.flowsk multi-profile configuration and paths",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Manages self-contained Flowsk settings, multi-instance profiles, and storage in
~/.flowsk/config.yaml, ~/.flowsk/local_paths.json, and ~/.flowsk/flowsk.db (or $FLOWSK_HOME).

Zero Repository Footprint & Durable Home Memory:
  Flowsk never creates or reads config files inside target Git repositories, and
  all tasks, goals, and configuration remain preserved in ~/.flowsk even if the
  flowsk binary is uninstalled.`,
	}

	cfgCmd.AddCommand(
		newConfigInitSubcommand(opts, formatter),
		newConfigShowSubcommand(v, opts, formatter, syncClient),
		newConfigPathsSubcommand(opts, formatter),
		newConfigAddSubcommand(opts, formatter),
		newConfigSetSubcommand(opts, formatter),
		newConfigUseSubcommand(opts, formatter),
		newConfigListSubcommand(opts, formatter),
		newConfigRemoveSubcommand(opts, formatter),
	)
	return cfgCmd
}

func newConfigInitSubcommand(opts *GlobalOptions, formatter OutputFormatter) *cobra.Command {
	var force bool
	cmd := &cobra.Command{
		Use:   "init",
		Short: "Create default ~/.flowsk/config.yaml and local_paths.json on this machine",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cmd.Context().Err(); err != nil {
				return fmt.Errorf("config init context canceled: %w", err)
			}
			_, cfgFile, lpFile, dbFile, err := resolveClientConfigPaths(opts)
			if err != nil {
				return err
			}

			overwritten := false
			if _, statErr := os.Stat(cfgFile); statErr == nil {
				if !force {
					return fmt.Errorf("config file %q already exists (use --force to overwrite)", cfgFile)
				}
				overwritten = true
			} else if !os.IsNotExist(statErr) {
				return fmt.Errorf("inspect config file %q: %w", cfgFile, statErr)
			}

			store := config.ProfileStore{
				Workspace: defaultWorkspace(opts.Workspace),
				DBPath:    dbFile,
				Actor:     strings.TrimSpace(opts.Actor),
				Format:    string(FormatAuto),
			}
			if err := config.SaveProfileStore(cfgFile, store); err != nil {
				return err
			}
			if _, statErr := os.Stat(lpFile); os.IsNotExist(statErr) {
				if err := writeSecureFile(lpFile, []byte("{\n  \"bindings\": []\n}\n")); err != nil {
					return err
				}
			}

			return renderPayload(cmd.OutOrStdout(), formatter, opts, ConfigInitView{
				ConfigFile:     cfgFile,
				LocalPathsFile: lpFile,
				Overwritten:    overwritten,
			})
		},
	}
	cmd.Flags().BoolVar(&force, "force", false, "Overwrite existing ~/.flowsk/config.yaml if present")
	return cmd
}

func newConfigShowSubcommand(v *viper.Viper, opts *GlobalOptions, formatter OutputFormatter, syncClient SyncClient) *cobra.Command {
	var redact bool
	cmd := &cobra.Command{
		Use:   "show",
		Short: "Display effective merged configuration (flags + FLOWSK_* env + active profile + ~/.flowsk/config.yaml)",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cmd.Context().Err(); err != nil {
				return fmt.Errorf("config show context canceled: %w", err)
			}
			_, cfgFile, lpFile, dbFile, err := resolveClientConfigPaths(opts)
			if err != nil {
				return err
			}
			if v != nil {
				if used := strings.TrimSpace(v.ConfigFileUsed()); used != "" {
					cfgFile = used
				}
			}

			mode := "local"
			if opts.IsRemoteMode() {
				mode = "remote"
			}
			token := opts.AuthToken
			if token != "" && redact {
				token = "***REDACTED***"
			}

			profileName := strings.TrimSpace(opts.Profile)
			instanceID := ""
			if profileName != "" {
				if store, loadErr := config.LoadProfileStore(cfgFile); loadErr == nil {
					if prof, ok := store.Profiles[profileName]; ok {
						instanceID = strings.TrimSpace(prof.InstanceID)
					}
				}
			}
			if syncClient != nil {
				probeCtx, cancelProbe := context.WithTimeout(cmd.Context(), 2*time.Second)
				info, infoErr := syncClient.GetInstanceInfo(probeCtx, SyncEndpointRef{}, "")
				cancelProbe()
				if infoErr == nil && strings.TrimSpace(info.InstanceID) != "" {
					instanceID = strings.TrimSpace(info.InstanceID)
				}
			}

			return renderPayload(cmd.OutOrStdout(), formatter, opts, ConfigShowView{
				Mode:           mode,
				Profile:        profileName,
				InstanceID:     instanceID,
				ConfigFile:     cfgFile,
				LocalPathsFile: lpFile,
				DBPath:         dbFile,
				ServerURL:      opts.ServerURL,
				AuthToken:      token,
				Workspace:      defaultWorkspace(opts.Workspace),
				Project:        opts.Project,
				Actor:          opts.Actor,
				Format:         string(opts.Format),
				MaxTokens:      opts.MaxTokens,
			})
		},
	}
	cmd.Flags().BoolVar(&redact, "redact", true, "Redact credentials and tokens in displayed configuration")
	return cmd
}

func newConfigPathsSubcommand(opts *GlobalOptions, formatter OutputFormatter) *cobra.Command {
	return &cobra.Command{
		Use:   "paths",
		Short: "Print resolved user-level paths for config.yaml and local_paths.json",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cmd.Context().Err(); err != nil {
				return fmt.Errorf("config paths context canceled: %w", err)
			}
			cfgDir, cfgFile, lpFile, dbFile, err := resolveClientConfigPaths(opts)
			if err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), formatter, opts, ConfigPathsView{
				ConfigDir:      cfgDir,
				ConfigFile:     cfgFile,
				LocalPathsFile: lpFile,
				LocalDBFile:    dbFile,
			})
		},
	}
}

func newConfigAddSubcommand(opts *GlobalOptions, formatter OutputFormatter) *cobra.Command {
	var (
		rawKind    string
		serverURL  string
		dbPath     string
		authToken  string
		workspace  string
		project    string
		actor      string
		formatStr  string
		maxTokens  int
		instanceID string
		activate   bool
		redact     bool
	)

	cmd := &cobra.Command{
		Use:   "add <name>",
		Short: "Register a named local, docker, or remote Flowsk profile in ~/.flowsk/config.yaml",
		Example: `  flowsk config add office --kind remote --server-url https://flowsk.example.com --auth-token tok_123 --use
  flowsk config add work-local --kind local --db-path ~/.flowsk/work.db --workspace engineering`,
		Args: cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cmd.Context().Err(); err != nil {
				return fmt.Errorf("config add context canceled: %w", err)
			}

			name := strings.TrimSpace(args[0])
			if err := config.ValidateProfileName(name); err != nil {
				return err
			}

			_, cfgFile, _, _, err := resolveClientConfigPaths(opts)
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}
			if _, exists := store.Profiles[name]; exists {
				return fmt.Errorf("profile %q already exists in %s", name, cfgFile)
			}

			trimmedURL := strings.TrimSpace(serverURL)
			var kind config.ProfileKind
			if strings.TrimSpace(rawKind) == "" {
				if trimmedURL != "" {
					kind = config.ProfileKindRemote
				} else {
					kind = config.ProfileKindLocal
				}
			} else {
				kind = config.ProfileKind(strings.ToLower(strings.TrimSpace(rawKind)))
				if !kind.Valid() {
					return fmt.Errorf("invalid --kind %q: must be local, docker, or remote", rawKind)
				}
			}

			normalizedURL := ""
			switch kind {
			case config.ProfileKindLocal:
				if trimmedURL != "" {
					return errors.New("--server-url is not valid for kind \"local\"; use --kind remote or --kind docker")
				}
			case config.ProfileKindDocker, config.ProfileKindRemote:
				if trimmedURL == "" {
					return fmt.Errorf("--server-url is required for kind %q", kind)
				}
				var urlErr error
				normalizedURL, urlErr = config.ValidateServerURL(trimmedURL)
				if urlErr != nil {
					return urlErr
				}
			}

			resolvedDBPath := ""
			if cmd.Flags().Changed("db-path") {
				resolvedDBPath = strings.TrimSpace(dbPath)
			} else if kind == config.ProfileKindLocal {
				defaultDB, dbErr := DefaultLocalDBFile()
				if dbErr != nil {
					return dbErr
				}
				resolvedDBPath = defaultDB
			}

			resolvedFormat := ""
			if cmd.Flags().Changed("format") {
				resolvedFormat = strings.ToLower(strings.TrimSpace(formatStr))
				if resolvedFormat != "" && !OutputFormat(resolvedFormat).Valid() {
					return fmt.Errorf("invalid --format %q: must be one of auto, human, compact, tsv, jsonl, json, md, markdown", formatStr)
				}
			}

			resolvedMaxTokens := 0
			if cmd.Flags().Changed("max-tokens") {
				if maxTokens < 0 {
					return fmt.Errorf("invalid --max-tokens %d: must be >= 0", maxTokens)
				}
				resolvedMaxTokens = maxTokens
			}

			prof := config.ProfileConfig{
				Kind:       kind,
				InstanceID: strings.TrimSpace(instanceID),
				DBPath:     resolvedDBPath,
				ServerURL:  normalizedURL,
				AuthToken:  strings.TrimSpace(authToken),
				Workspace:  strings.TrimSpace(workspace),
				Project:    strings.TrimSpace(project),
				Actor:      strings.TrimSpace(actor),
				Format:     resolvedFormat,
				MaxTokens:  resolvedMaxTokens,
			}
			store.Profiles[name] = prof
			if activate {
				store.ActiveProfile = name
			}

			if err := config.SaveProfileStore(cfgFile, store); err != nil {
				return err
			}

			return renderPayload(cmd.OutOrStdout(), formatter, opts, buildConfigProfileView(
				"added",
				name,
				prof,
				store.ActiveProfile == name,
				cfgFile,
				redact,
			))
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&rawKind, "kind", "", "Profile topology: local, docker, or remote (defaults to remote when --server-url is set, else local)")
	flags.StringVar(&serverURL, "server-url", "", "Remote or Docker Flowsk ConnectRPC server URL (required for docker/remote)")
	flags.StringVar(&dbPath, "db-path", "", "Local SQLite database path (defaults to ~/.flowsk/flowsk.db for local profiles)")
	flags.StringVar(&authToken, "auth-token", "", "Optional bearer token for remote or Docker instances")
	flags.StringVar(&workspace, "workspace", "", "Default tenant workspace slug or UUID for this profile")
	flags.StringVar(&project, "project", "", "Default logical project key or UUID for this profile")
	flags.StringVar(&actor, "actor", "", "Default human or AI agent actor handle for this profile")
	flags.StringVar(&formatStr, "format", string(FormatAuto), "Default CLI output format for this profile")
	flags.IntVar(&maxTokens, "max-tokens", 0, "Default max token ceiling for this profile (0 = unlimited)")
	flags.StringVar(&instanceID, "instance-id", "", "Optional cached permanent Flowsk instance UUID")
	flags.BoolVar(&activate, "use", false, "Set this profile as active-profile immediately")
	flags.BoolVar(&redact, "redact", true, "Redact auth_token in command output")

	return cmd
}

func newConfigSetSubcommand(opts *GlobalOptions, formatter OutputFormatter) *cobra.Command {
	var redact bool
	cmd := &cobra.Command{
		Use:   "set <key> <value>",
		Short: "Update a configuration key on the target/active profile or top-level config",
		Example: `  flowsk config set workspace engineering
  flowsk config set server-url https://flowsk.example.com --profile office
  flowsk config set auth-token "" --profile office`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cmd.Context().Err(); err != nil {
				return fmt.Errorf("config set context canceled: %w", err)
			}

			rawKey := args[0]
			normKey := normalizeConfigKey(rawKey)
			val := strings.TrimSpace(args[1])

			_, cfgFile, _, _, err := resolveClientConfigPaths(opts)
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			targetProfile := strings.TrimSpace(opts.Profile)
			if targetProfile == "" {
				if f := lookupCommandFlag(cmd, "profile"); f == nil || !f.Changed {
					targetProfile = strings.TrimSpace(store.ActiveProfile)
				}
			}

			if targetProfile != "" {
				prof, exists := store.Profiles[targetProfile]
				if !exists {
					return fmt.Errorf("profile %q not found in %s", targetProfile, cfgFile)
				}
				updated, setErr := applyProfileConfigKeyUpdate(prof, rawKey, normKey, val)
				if setErr != nil {
					return setErr
				}
				store.Profiles[targetProfile] = updated
				if err := config.SaveProfileStore(cfgFile, store); err != nil {
					return err
				}
				return renderPayload(cmd.OutOrStdout(), formatter, opts, buildConfigProfileView(
					"updated",
					targetProfile,
					updated,
					store.ActiveProfile == targetProfile,
					cfgFile,
					redact,
				))
			}

			if err := applyTopLevelConfigKeyUpdate(&store, rawKey, normKey, val); err != nil {
				return err
			}
			if err := config.SaveProfileStore(cfgFile, store); err != nil {
				return err
			}

			legacyKind := config.ProfileKindLocal
			if strings.TrimSpace(store.ServerURL) != "" {
				legacyKind = config.ProfileKindRemote
			}
			legacyProf := config.ProfileConfig{
				Kind:      legacyKind,
				DBPath:    store.DBPath,
				ServerURL: store.ServerURL,
				AuthToken: store.AuthToken,
				Workspace: store.Workspace,
				Project:   store.Project,
				Actor:     store.Actor,
				Format:    store.Format,
				MaxTokens: store.MaxTokens,
			}
			return renderPayload(cmd.OutOrStdout(), formatter, opts, buildConfigProfileView(
				"updated",
				"",
				legacyProf,
				false,
				cfgFile,
				redact,
			))
		},
	}
	cmd.Flags().BoolVar(&redact, "redact", true, "Redact auth_token in command output")
	return cmd
}

func newConfigUseSubcommand(opts *GlobalOptions, formatter OutputFormatter) *cobra.Command {
	var (
		clearActive bool
		redact      bool
	)
	cmd := &cobra.Command{
		Use:   "use [<name>]",
		Short: "Switch active-profile in ~/.flowsk/config.yaml (or --clear / 'local' for default local mode)",
		Example: `  flowsk config use office
  flowsk config use local
  flowsk config use --clear`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cmd.Context().Err(); err != nil {
				return fmt.Errorf("config use context canceled: %w", err)
			}

			_, cfgFile, _, dbFile, err := resolveClientConfigPaths(opts)
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			if clearActive {
				if len(args) > 0 {
					return errors.New("cannot specify a profile name together with --clear")
				}
				store.ActiveProfile = ""
				if err := config.SaveProfileStore(cfgFile, store); err != nil {
					return err
				}
				return renderPayload(cmd.OutOrStdout(), formatter, opts, buildClearedProfileView(store, dbFile, cfgFile, redact))
			}

			if len(args) == 0 {
				return errors.New("profile name is required (or pass --clear to revert to default local mode)")
			}
			name := strings.TrimSpace(args[0])
			if name == "" {
				return errors.New("profile name must not be empty")
			}

			prof, exists := store.Profiles[name]
			if !exists {
				if name == "local" {
					store.ActiveProfile = ""
					if err := config.SaveProfileStore(cfgFile, store); err != nil {
						return err
					}
					return renderPayload(cmd.OutOrStdout(), formatter, opts, buildClearedProfileView(store, dbFile, cfgFile, redact))
				}
				return fmt.Errorf("profile %q not found in %s", name, cfgFile)
			}

			store.ActiveProfile = name
			if err := config.SaveProfileStore(cfgFile, store); err != nil {
				return err
			}
			return renderPayload(cmd.OutOrStdout(), formatter, opts, buildConfigProfileView(
				"activated",
				name,
				prof,
				true,
				cfgFile,
				redact,
			))
		},
	}
	cmd.Flags().BoolVar(&clearActive, "clear", false, "Clear active-profile and revert to default local mode")
	cmd.Flags().BoolVar(&redact, "redact", true, "Redact auth_token in command output")
	return cmd
}

func newConfigListSubcommand(opts *GlobalOptions, formatter OutputFormatter) *cobra.Command {
	var redact bool
	cmd := &cobra.Command{
		Use:     "list",
		Aliases: []string{"ls"},
		Short:   "List all named profiles registered in ~/.flowsk/config.yaml",
		Args:    cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := cmd.Context().Err(); err != nil {
				return fmt.Errorf("config list context canceled: %w", err)
			}
			_, cfgFile, _, _, err := resolveClientConfigPaths(opts)
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			names := make([]string, 0, len(store.Profiles))
			for name := range store.Profiles {
				names = append(names, name)
			}
			slices.Sort(names)

			items := make([]ConfigProfileView, 0, len(names))
			for _, name := range names {
				items = append(items, buildConfigProfileView(
					"",
					name,
					store.Profiles[name],
					strings.TrimSpace(store.ActiveProfile) == name,
					cfgFile,
					redact,
				))
			}

			return renderPayload(cmd.OutOrStdout(), formatter, opts, ConfigProfileListView{
				ConfigFile:    cfgFile,
				ActiveProfile: strings.TrimSpace(store.ActiveProfile),
				Items:         items,
			})
		},
	}
	cmd.Flags().BoolVar(&redact, "redact", true, "Redact credentials and tokens in listed profiles")
	return cmd
}

func newConfigRemoveSubcommand(opts *GlobalOptions, formatter OutputFormatter) *cobra.Command {
	var redact bool
	cmd := &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm", "delete"},
		Short:   "Remove a named profile from ~/.flowsk/config.yaml without deleting databases or Docker volumes",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := cmd.Context().Err(); err != nil {
				return fmt.Errorf("config remove context canceled: %w", err)
			}
			name := strings.TrimSpace(args[0])
			if name == "" {
				return errors.New("profile name must not be empty")
			}

			_, cfgFile, _, _, err := resolveClientConfigPaths(opts)
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			prof, exists := store.Profiles[name]
			if !exists {
				return fmt.Errorf("profile %q not found in %s", name, cfgFile)
			}

			delete(store.Profiles, name)
			if strings.TrimSpace(store.ActiveProfile) == name {
				store.ActiveProfile = ""
			}
			if err := config.SaveProfileStore(cfgFile, store); err != nil {
				return err
			}

			return renderPayload(cmd.OutOrStdout(), formatter, opts, buildConfigProfileView(
				"removed",
				name,
				prof,
				false,
				cfgFile,
				redact,
			))
		},
	}
	cmd.Flags().BoolVar(&redact, "redact", true, "Redact auth_token in command output")
	return cmd
}

func normalizeConfigKey(raw string) string {
	return strings.ReplaceAll(strings.ToLower(strings.TrimSpace(raw)), "_", "-")
}

func applyProfileConfigKeyUpdate(prof config.ProfileConfig, rawKey, normKey, val string) (config.ProfileConfig, error) {
	out := prof
	switch normKey {
	case "kind":
		k := config.ProfileKind(strings.ToLower(val))
		if !k.Valid() {
			return config.ProfileConfig{}, fmt.Errorf("invalid kind %q: must be local, docker, or remote", val)
		}
		out.Kind = k
	case "instance-id":
		out.InstanceID = val
	case "db-path":
		out.DBPath = val
	case "server-url":
		if val == "" {
			if out.Kind == config.ProfileKindDocker || out.Kind == config.ProfileKindRemote {
				return config.ProfileConfig{}, fmt.Errorf("server-url cannot be empty for profile kind %q", out.Kind)
			}
			out.ServerURL = ""
		} else {
			if out.Kind == config.ProfileKindLocal {
				return config.ProfileConfig{}, errors.New("cannot set server-url on a \"local\" profile; update kind to \"remote\" or \"docker\" first")
			}
			normalized, err := config.ValidateServerURL(val)
			if err != nil {
				return config.ProfileConfig{}, err
			}
			out.ServerURL = normalized
		}
	case "auth-token":
		out.AuthToken = val
	case "workspace":
		out.Workspace = val
	case "project":
		out.Project = val
	case "actor":
		out.Actor = val
	case "format":
		fmtVal := strings.ToLower(val)
		if fmtVal != "" && !OutputFormat(fmtVal).Valid() {
			return config.ProfileConfig{}, fmt.Errorf("invalid format %q: must be one of auto, human, compact, tsv, jsonl, json, md, markdown", val)
		}
		out.Format = fmtVal
	case "max-tokens":
		parsed, err := strconv.Atoi(val)
		if err != nil || parsed < 0 {
			return config.ProfileConfig{}, fmt.Errorf("invalid max-tokens %q: must be a non-negative integer", val)
		}
		out.MaxTokens = parsed
	case "docker.image", "docker.tag", "docker.container-name", "docker.stack-prefix", "docker.compose-dir", "docker.port", "docker.db-driver":
		if out.Docker == nil {
			out.Docker = &config.DockerProfileMeta{}
		} else {
			copied := *out.Docker
			out.Docker = &copied
		}
		switch normKey {
		case "docker.image":
			out.Docker.Image = val
		case "docker.tag":
			out.Docker.Tag = val
		case "docker.container-name":
			out.Docker.ContainerName = val
		case "docker.stack-prefix":
			out.Docker.StackPrefix = val
		case "docker.compose-dir":
			out.Docker.ComposeDir = val
		case "docker.port":
			port, err := strconv.Atoi(val)
			if err != nil || port < 0 || port > 65535 {
				return config.ProfileConfig{}, fmt.Errorf("invalid docker.port %q: must be between 0 and 65535", val)
			}
			out.Docker.Port = port
		case "docker.db-driver":
			if val != "" && val != "sqlite" && val != "postgres" {
				return config.ProfileConfig{}, fmt.Errorf("invalid docker.db-driver %q: must be sqlite or postgres", val)
			}
			out.Docker.DBDriver = val
		}
	default:
		return config.ProfileConfig{}, fmt.Errorf("unknown configuration key %q", rawKey)
	}
	return out, nil
}

func applyTopLevelConfigKeyUpdate(store *config.ProfileStore, rawKey, normKey, val string) error {
	switch normKey {
	case "workspace":
		store.Workspace = val
	case "db-path":
		store.DBPath = val
	case "server-url":
		if val == "" {
			store.ServerURL = ""
		} else {
			normalized, err := config.ValidateServerURL(val)
			if err != nil {
				return err
			}
			store.ServerURL = normalized
		}
	case "auth-token":
		store.AuthToken = val
	case "project":
		store.Project = val
	case "actor":
		store.Actor = val
	case "format":
		fmtVal := strings.ToLower(val)
		if fmtVal != "" && !OutputFormat(fmtVal).Valid() {
			return fmt.Errorf("invalid format %q: must be one of auto, human, compact, tsv, jsonl, json, md, markdown", val)
		}
		store.Format = fmtVal
	case "max-tokens":
		parsed, err := strconv.Atoi(val)
		if err != nil || parsed < 0 {
			return fmt.Errorf("invalid max-tokens %q: must be a non-negative integer", val)
		}
		store.MaxTokens = parsed
	case "active-profile":
		if val != "" {
			if _, ok := store.Profiles[val]; !ok {
				return fmt.Errorf("profile %q not found in config.yaml", val)
			}
		}
		store.ActiveProfile = val
	case "kind", "instance-id":
		return fmt.Errorf("configuration key %q applies only to a named profile (pass --profile <name> or activate a profile first)", rawKey)
	default:
		return fmt.Errorf("unknown configuration key %q", rawKey)
	}
	return nil
}

func buildConfigProfileView(action, name string, prof config.ProfileConfig, active bool, cfgFile string, redact bool) ConfigProfileView {
	token := strings.TrimSpace(prof.AuthToken)
	hasAuth := token != ""
	if hasAuth && redact {
		token = "***REDACTED***"
	}
	kind := string(prof.Kind)
	if kind == "" {
		switch {
		case prof.Docker != nil:
			kind = string(config.ProfileKindDocker)
		case strings.TrimSpace(prof.ServerURL) != "":
			kind = string(config.ProfileKindRemote)
		default:
			kind = string(config.ProfileKindLocal)
		}
	}
	return ConfigProfileView{
		Action:     action,
		Name:       name,
		Kind:       kind,
		Active:     active,
		InstanceID: strings.TrimSpace(prof.InstanceID),
		DBPath:     strings.TrimSpace(prof.DBPath),
		ServerURL:  strings.TrimSpace(prof.ServerURL),
		AuthToken:  token,
		HasAuth:    hasAuth,
		Workspace:  strings.TrimSpace(prof.Workspace),
		Project:    strings.TrimSpace(prof.Project),
		Actor:      strings.TrimSpace(prof.Actor),
		Format:     strings.TrimSpace(prof.Format),
		MaxTokens:  prof.MaxTokens,
		Docker:     prof.Docker,
		ConfigFile: cfgFile,
	}
}

func buildClearedProfileView(store config.ProfileStore, dbFile, cfgFile string, redact bool) ConfigProfileView {
	kind := config.ProfileKindLocal
	if strings.TrimSpace(store.ServerURL) != "" {
		kind = config.ProfileKindRemote
	}
	prof := config.ProfileConfig{
		Kind:      kind,
		DBPath:    firstNonEmptyCLI(store.DBPath, dbFile),
		ServerURL: store.ServerURL,
		AuthToken: store.AuthToken,
		Workspace: defaultWorkspace(store.Workspace),
		Project:   store.Project,
		Actor:     store.Actor,
		Format:    firstNonEmptyCLI(store.Format, string(FormatAuto)),
		MaxTokens: store.MaxTokens,
	}
	return buildConfigProfileView("cleared", "local", prof, false, cfgFile, redact)
}
