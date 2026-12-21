// File helpers.go provides shared client-side validation, XDG config/path
// resolution, atomic 0600 file persistence, stdin/file script loading, and
// local working-directory project resolution helpers for Flowsk CLI commands.
package cli

import (
	"context"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strconv"
	"strings"

	"github.com/mindmain/flowsk/internal/adapter/localpath"
	"github.com/mindmain/flowsk/internal/config"
	"github.com/mindmain/flowsk/internal/domain/gitref"
	"github.com/mindmain/flowsk/internal/language"
	"github.com/spf13/cobra"
	"github.com/spf13/pflag"
	"github.com/spf13/viper"
)

func defaultWorkspace(ws string) string {
	trimmed := strings.TrimSpace(ws)
	if trimmed == "" {
		return "default"
	}
	return trimmed
}

func normalizeLocalDir(rawDir string) (string, error) {
	target := strings.TrimSpace(rawDir)
	if target == "" {
		cwd, err := os.Getwd()
		if err != nil {
			return "", fmt.Errorf("resolve working directory: %w", err)
		}
		target = cwd
	}
	abs, err := filepath.Abs(target)
	if err != nil {
		return "", fmt.Errorf("resolve absolute path %q: %w", target, err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(abs); evalErr == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(abs), nil
}

// resolveActiveProject resolves the effective (workspace, project) identifiers
// from an explicit positional argument, --project / FLOWSK_PROJECT, or the
// client-only ~/.flowsk/local_paths.json binding for the current working
// directory. Host filesystem paths are never returned to callers.
func resolveActiveProject(ctx context.Context, opts *GlobalOptions, localPaths LocalPathRegistry, explicitProject string) (string, string, error) {
	ws := defaultWorkspace(opts.Workspace)
	if exp := strings.TrimSpace(explicitProject); exp != "" {
		return ws, exp, nil
	}
	if p := strings.TrimSpace(opts.Project); p != "" {
		return ws, p, nil
	}
	if localPaths == nil {
		return "", "", errors.New("project is required: pass --project, set FLOWSK_PROJECT, or bind this directory via 'flowsk project link'")
	}
	cwd, err := normalizeLocalDir("")
	if err != nil {
		return "", "", err
	}
	binding, err := localPaths.ResolveByDir(ctx, cwd)
	if err != nil {
		return "", "", fmt.Errorf("resolve project from local directory binding: %w (pass --project or run 'flowsk project link')", err)
	}
	projRef := strings.TrimSpace(binding.ProjectID)
	if projRef == "" {
		projRef = strings.TrimSpace(binding.ProjectKey)
	}
	if projRef == "" {
		return "", "", errors.New("local path binding has empty project identifier")
	}
	if bws := strings.TrimSpace(binding.WorkspaceID); bws != "" && (strings.TrimSpace(opts.Workspace) == "" || opts.Workspace == "default") {
		ws = bws
	}
	return ws, projRef, nil
}

// resolveOptionalProject attempts to resolve an ambient project from --project
// or the client-local working directory binding, returning an empty project
// string instead of an error when the current folder is unbound.
func resolveOptionalProject(ctx context.Context, opts *GlobalOptions, localPaths LocalPathRegistry) (string, string) {
	ws := defaultWorkspace(opts.Workspace)
	if p := strings.TrimSpace(opts.Project); p != "" {
		return ws, p
	}
	if localPaths == nil {
		return ws, ""
	}
	cwd, err := normalizeLocalDir("")
	if err != nil {
		return ws, ""
	}
	binding, err := localPaths.ResolveByDir(ctx, cwd)
	if err != nil {
		return ws, ""
	}
	if bws := strings.TrimSpace(binding.WorkspaceID); bws != "" && (strings.TrimSpace(opts.Workspace) == "" || opts.Workspace == "default") {
		ws = bws
	}
	projRef := strings.TrimSpace(binding.ProjectID)
	if projRef == "" {
		projRef = strings.TrimSpace(binding.ProjectKey)
	}
	return ws, projRef
}

// resolveEffectiveBranch returns the normalized active feature Git branch
// scope and whether it was auto-detected from the current working directory.
// Base branches (main, master, dev, develop, HEAD, detached) return ("", false).
// When --all-branches (or --branch all/*) is set, ("", false) is returned.
func resolveEffectiveBranch(ctx context.Context, opts *GlobalOptions) (string, bool) {
	branch, _, autoDetected := resolveBranchScope(ctx, opts)
	return branch, autoDetected
}

// resolveBranchScope resolves the full CLI branch filter scope including the
// explicit "none" / "unassigned" selector for unbranched items.
func resolveBranchScope(ctx context.Context, opts *GlobalOptions) (branch string, unbranchedOnly bool, autoDetected bool) {
	if opts == nil || opts.AllBranches {
		return "", false, false
	}
	if explicit := strings.TrimSpace(opts.Branch); explicit != "" {
		switch strings.ToLower(explicit) {
		case "all", "*":
			return "", false, false
		case "none", "unassigned":
			return "", true, false
		default:
			return gitref.EffectiveFilter(explicit), false, false
		}
	}
	cwd, err := os.Getwd()
	if err != nil || strings.TrimSpace(cwd) == "" {
		return "", false, false
	}
	info := localpath.InspectDirectoryGit(ctx, cwd)
	if !info.InsideGitRepo {
		return "", false, false
	}
	eff := gitref.EffectiveFilter(info.Head.Branch)
	return eff, false, eff != ""
}

// effectiveQueryBranchScope merges CLI global/CWD branch scoping with any
// explicit branch: / is:unbranched qualifiers present in a parsed search query.
func effectiveQueryBranchScope(ctx context.Context, opts *GlobalOptions, parsed language.SearchQuery) (branch string, unbranchedOnly bool, allBranches bool) {
	if parsed.AllBranches {
		return "", false, true
	}
	if parsed.UnbranchedOnly {
		return "", true, false
	}
	if strings.TrimSpace(parsed.Branch) != "" {
		return gitref.EffectiveFilter(parsed.Branch), false, false
	}
	effBranch, effUnbranched, _ := resolveBranchScope(ctx, opts)
	return effBranch, effUnbranched, opts != nil && opts.AllBranches
}

// resolveCreateBranch determines the GitBranch assigned when creating a goal,
// task, or question: explicit --no-branch clears, explicit --branch validates
// and normalizes, and omitting both inherits the active feature branch.
func resolveCreateBranch(ctx context.Context, cmd *cobra.Command, opts *GlobalOptions, explicitBranch string, noBranch bool) (string, error) {
	branchChanged := cmd != nil && cmd.Flags().Changed("branch")
	if branchChanged && noBranch {
		return "", errors.New("--branch and --no-branch cannot be used together")
	}
	if noBranch {
		return "", nil
	}
	if branchChanged {
		trimmed := strings.TrimSpace(explicitBranch)
		if trimmed == "" || strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "unassigned") {
			return "", nil
		}
		norm, violation := gitref.NormalizeBranch(trimmed)
		if violation != nil {
			return "", fmt.Errorf("invalid --branch %q: %s", explicitBranch, violation.Description)
		}
		return norm, nil
	}
	eff, _ := resolveEffectiveBranch(ctx, opts)
	return eff, nil
}

// resolveUpdateBranch validates --branch and --clear-branch update flags for
// goals, tasks, and questions, returning (branchPtr, clearFlag, changed, err).
func resolveUpdateBranch(cmd *cobra.Command, explicitBranch string, clearBranch bool) (*string, bool, bool, error) {
	branchChanged := cmd != nil && cmd.Flags().Changed("branch")
	if branchChanged && clearBranch {
		return nil, false, false, errors.New("--branch and --clear-branch cannot be used together")
	}
	if clearBranch {
		empty := ""
		return &empty, true, true, nil
	}
	if branchChanged {
		trimmed := strings.TrimSpace(explicitBranch)
		if trimmed == "" || strings.EqualFold(trimmed, "none") || strings.EqualFold(trimmed, "unassigned") {
			empty := ""
			return &empty, true, true, nil
		}
		norm, violation := gitref.NormalizeBranch(trimmed)
		if violation != nil {
			return nil, false, false, fmt.Errorf("invalid --branch %q: %s", explicitBranch, violation.Description)
		}
		return &norm, false, true, nil
	}
	return nil, false, false, nil
}

func resolveClientConfigPaths(opts *GlobalOptions) (string, string, string, string, error) {
	var (
		cfgFile string
		err     error
	)
	if opts != nil && strings.TrimSpace(opts.ConfigFile) != "" {
		cfgFile = filepath.Clean(strings.TrimSpace(opts.ConfigFile))
	} else {
		cfgFile, err = DefaultConfigFile()
		if err != nil {
			return "", "", "", "", err
		}
	}
	cfgDir := filepath.Dir(cfgFile)
	localPathsFile := filepath.Join(cfgDir, "local_paths.json")

	var dbFile string
	if opts != nil && strings.TrimSpace(opts.DBPath) != "" {
		dbFile = filepath.Clean(strings.TrimSpace(opts.DBPath))
	} else {
		dbFile, err = DefaultLocalDBFile()
		if err != nil {
			return "", "", "", "", err
		}
	}
	return cfgDir, cfgFile, localPathsFile, dbFile, nil
}

// writeSecureFile ensures parent directories exist with 0700 permissions and
// atomically writes content to targetPath with 0600 permissions.
func writeSecureFile(targetPath string, content []byte) error {
	cleanPath := filepath.Clean(targetPath)
	dir := filepath.Dir(cleanPath)
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return fmt.Errorf("create directory %q: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return fmt.Errorf("chmod directory %q: %w", dir, err)
	}

	tmp, err := os.CreateTemp(dir, ".flowsk-tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file in %q: %w", dir, err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(content); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, cleanPath); err != nil {
		return fmt.Errorf("rename temp file to %q: %w", cleanPath, err)
	}
	cleanup = false
	if err := os.Chmod(cleanPath, 0o600); err != nil {
		return fmt.Errorf("chmod %q: %w", cleanPath, err)
	}
	return nil
}

func persistWorkspaceInConfig(opts *GlobalOptions, workspaceSlug string) (string, error) {
	_, cfgFile, _, dbFile, err := resolveClientConfigPaths(opts)
	if err != nil {
		return "", err
	}

	store, err := config.LoadProfileStore(cfgFile)
	if err != nil {
		return "", fmt.Errorf("load existing config %q: %w", cfgFile, err)
	}

	targetProfile := ""
	if opts != nil && strings.TrimSpace(opts.Profile) != "" {
		targetProfile = strings.TrimSpace(opts.Profile)
	} else if strings.TrimSpace(store.ActiveProfile) != "" {
		targetProfile = strings.TrimSpace(store.ActiveProfile)
	}

	if targetProfile != "" {
		if prof, ok := store.Profiles[targetProfile]; ok {
			prof.Workspace = workspaceSlug
			store.Profiles[targetProfile] = prof
		} else {
			store.Workspace = workspaceSlug
		}
	} else {
		store.Workspace = workspaceSlug
		if strings.TrimSpace(store.DBPath) == "" && len(store.Profiles) == 0 {
			store.DBPath = dbFile
		}
	}

	if err := config.SaveProfileStore(cfgFile, store); err != nil {
		return "", err
	}
	return cfgFile, nil
}

func readExclusiveFlagTextInput(cmd *cobra.Command, flagName, inlineText, filePath string, fromStdin bool, kindLabel string) (string, error) {
	inlineChanged := cmd != nil && cmd.Flags().Changed(flagName)
	sources := 0
	if inlineChanged || inlineText != "" {
		sources++
	}
	if strings.TrimSpace(filePath) != "" {
		sources++
	}
	if fromStdin {
		sources++
	}
	if sources == 0 {
		return "", fmt.Errorf("%s input required: provide exactly one input flag", kindLabel)
	}
	if sources > 1 {
		return "", fmt.Errorf("ambiguous %s input: specify only one input source", kindLabel)
	}
	if inlineChanged && strings.TrimSpace(inlineText) == "" {
		return "", fmt.Errorf("%s content must not be empty", kindLabel)
	}
	var stdin io.Reader
	if cmd != nil {
		stdin = cmd.InOrStdin()
	}
	return readExclusiveTextInput(stdin, inlineText, filePath, fromStdin, kindLabel)
}

func readExclusiveTextInput(stdin io.Reader, inlineText, filePath string, fromStdin bool, kindLabel string) (string, error) {
	sources := 0
	if inlineText != "" {
		sources++
	}
	if strings.TrimSpace(filePath) != "" {
		sources++
	}
	if fromStdin {
		sources++
	}
	if sources == 0 {
		return "", fmt.Errorf("%s input required: provide exactly one input flag", kindLabel)
	}
	if sources > 1 {
		return "", fmt.Errorf("ambiguous %s input: specify only one input source", kindLabel)
	}

	var raw string
	switch {
	case inlineText != "":
		raw = inlineText
	case strings.TrimSpace(filePath) != "":
		cleanFile := filepath.Clean(strings.TrimSpace(filePath))
		data, err := os.ReadFile(cleanFile) // #nosec G304 -- explicit client-local -f/--file CLI flag; path is never sent to server
		if err != nil {
			return "", fmt.Errorf("read %s file %q: %w", kindLabel, cleanFile, err)
		}
		raw = string(data)
	case fromStdin:
		if stdin == nil {
			return "", fmt.Errorf("stdin reader unavailable for %s", kindLabel)
		}
		data, err := io.ReadAll(stdin)
		if err != nil {
			return "", fmt.Errorf("read %s from stdin: %w", kindLabel, err)
		}
		raw = string(data)
	}

	if strings.TrimSpace(raw) == "" {
		return "", fmt.Errorf("%s content must not be empty", kindLabel)
	}
	return raw, nil
}

func lookupCommandFlag(cmd *cobra.Command, flagName string) *pflag.Flag {
	if cmd == nil {
		return nil
	}
	if f := cmd.Flags().Lookup(flagName); f != nil {
		return f
	}
	if f := cmd.PersistentFlags().Lookup(flagName); f != nil {
		return f
	}
	return cmd.InheritedFlags().Lookup(flagName)
}

func viperEnvKey(flagName string) string {
	norm := strings.ToUpper(strings.ReplaceAll(strings.ReplaceAll(strings.TrimSpace(flagName), "-", "_"), ".", "_"))
	return "FLOWSK_" + norm
}

// resolveViperString resolves a command flag in strict precedence order without
// mutating the shared Viper instance via BindPFlag:
//  1. Explicit CLI flag (--<flagName>) when Changed
//  2. FLOWSK_<FLAG_UPPER> or extraEnvVars environment variables
//  3. User config.yaml entry (flagName or underscore variant) in v
//  4. Flag default value
func resolveViperString(cmd *cobra.Command, v *viper.Viper, flagName string, extraEnvVars ...string) string {
	val, _ := resolveViperStringSource(cmd, v, flagName, extraEnvVars...)
	return val
}

func resolveViperStringSource(cmd *cobra.Command, v *viper.Viper, flagName string, extraEnvVars ...string) (string, bool) {
	f := lookupCommandFlag(cmd, flagName)
	if f != nil && f.Changed {
		return f.Value.String(), true
	}
	if val := strings.TrimSpace(os.Getenv(viperEnvKey(flagName))); val != "" {
		return val, true
	}
	for _, envVar := range extraEnvVars {
		if val := strings.TrimSpace(os.Getenv(envVar)); val != "" {
			return val, true
		}
	}
	if v != nil {
		under := strings.ReplaceAll(flagName, "-", "_")
		if v.InConfig(flagName) {
			return v.GetString(flagName), true
		}
		if under != flagName && v.InConfig(under) {
			return v.GetString(under), true
		}
	}
	if f != nil {
		return f.DefValue, false
	}
	return "", false
}

// resolveViperBool resolves a boolean command flag in strict precedence order
// (explicit CLI flag > FLOWSK_<FLAG_UPPER> env > config.yaml > flag default)
// without binding flags onto the shared Viper instance.
func resolveViperBool(cmd *cobra.Command, v *viper.Viper, flagName string) bool {
	f := lookupCommandFlag(cmd, flagName)
	if f != nil && f.Changed {
		if b, err := strconv.ParseBool(f.Value.String()); err == nil {
			return b
		}
	}
	if raw := strings.TrimSpace(os.Getenv(viperEnvKey(flagName))); raw != "" {
		if b, err := strconv.ParseBool(raw); err == nil {
			return b
		}
	}
	if v != nil {
		under := strings.ReplaceAll(flagName, "-", "_")
		if v.InConfig(flagName) {
			return v.GetBool(flagName)
		}
		if under != flagName && v.InConfig(under) {
			return v.GetBool(under)
		}
	}
	if f != nil {
		if b, err := strconv.ParseBool(f.DefValue); err == nil {
			return b
		}
	}
	return false
}

func resolveDBDriverAndDSNConfig(cmd *cobra.Command, v *viper.Viper, opts *GlobalOptions, allowEmptyRemote bool) (string, string, error) {
	driver, err := validateDBDriver(resolveViperString(cmd, v, "db-driver"))
	if err != nil {
		return "", "", err
	}
	var extraEnv []string
	switch driver {
	case "postgres":
		extraEnv = []string{"FLOWSK_POSTGRES_DSN"}
	case "sqlite":
		extraEnv = []string{"FLOWSK_SQLITE_PATH"}
	}
	rawDSN, explicit := resolveViperStringSource(cmd, v, "db-dsn", extraEnv...)
	dsn := strings.TrimSpace(rawDSN)
	if !explicit && driver == "sqlite" && opts != nil && strings.TrimSpace(opts.DBPath) != "" {
		dsn = strings.TrimSpace(opts.DBPath)
	}
	if dsn == "" && (!allowEmptyRemote || opts == nil || !opts.IsRemoteMode()) {
		return "", "", errors.New("--db-dsn must not be empty")
	}
	return driver, dsn, nil
}

func validateDBDriver(driver string) (string, error) {
	norm := strings.ToLower(strings.TrimSpace(driver))
	switch norm {
	case "sqlite", "postgres":
		return norm, nil
	default:
		return "", fmt.Errorf("invalid --db-driver %q: must be sqlite or postgres", driver)
	}
}

// subcommandGroupRunE renders help when a parent command group is invoked with
// zero arguments and returns a non-zero error (with typo suggestions) when an
// unknown subcommand token is passed instead of silently exiting 0.
func subcommandGroupRunE(cmd *cobra.Command, args []string) error {
	if len(args) == 0 {
		return cmd.Help()
	}
	suggestions := cmd.SuggestionsFor(args[0])
	if len(suggestions) > 0 {
		return fmt.Errorf("unknown command %q for %q (did you mean %q?)", args[0], cmd.CommandPath(), suggestions[0])
	}
	return fmt.Errorf("unknown command %q for %q (run '%s --help' for usage)", args[0], cmd.CommandPath(), cmd.CommandPath())
}
