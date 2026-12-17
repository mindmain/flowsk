// File docker.go implements the `flowsk docker` CLI subcommand group
// (`images`/`tags`, `install`, `status`, `start`, `stop`, `remove`) for
// discovering public GHCR Flowsk images and provisioning or managing isolated
// Docker Compose stacks under `~/.flowsk/docker/<profile>/` with automatic
// `~/.flowsk/config.yaml` profile registration.
package cli

import (
	"errors"
	"fmt"
	"net"
	"path/filepath"
	"slices"
	"strings"

	"github.com/mindmain/flowsk/internal/config"
	"github.com/spf13/cobra"
	"github.com/spf13/viper"
)

const defaultDockerImage = "ghcr.io/mindmain/flowsk"

type dockerCommandDeps interface {
	FormatterDependency
}

type dockerHandler struct {
	v         *viper.Viper
	opts      *GlobalOptions
	dockerMgr DockerManager
	formatter OutputFormatter
}

// newDockerCommand constructs `flowsk docker` (`images`, `install`, `status`,
// `start`, `stop`, `remove`) with immediate constructor dependency resolution.
func newDockerCommand(v *viper.Viper, opts *GlobalOptions, deps dockerCommandDeps) *cobra.Command {
	var (
		dockerMgr DockerManager
		formatter OutputFormatter
	)
	if deps != nil {
		formatter = deps.OutputFormatter()
		if dDep, ok := deps.(DockerDependency); ok {
			dockerMgr = dDep.DockerManager()
		}
	}

	h := &dockerHandler{
		v:         v,
		opts:      opts,
		dockerMgr: dockerMgr,
		formatter: formatter,
	}

	dockerCmd := &cobra.Command{
		Use:                        "docker",
		Short:                      "Inspect GHCR images and provision or manage local Flowsk Docker stacks",
		SuggestionsMinimumDistance: 2,
		RunE:                       subcommandGroupRunE,
		Long: `Provisions and manages isolated Flowsk Docker Compose stacks strictly inside
~/.flowsk/docker/<profile>/ (or $FLOWSK_HOME/docker/<profile>/) without ever
writing files inside user Git repositories.

Each installed stack is automatically registered as a 'kind: docker' profile
inside ~/.flowsk/config.yaml so CLI and Web UI tools can inspect or target it
immediately via --profile <name> or 'flowsk config use <name>'.`,
	}

	dockerCmd.AddCommand(
		h.newImagesSubcommand(),
		h.newInstallSubcommand(),
		h.newStatusSubcommand(),
		h.newStartSubcommand(),
		h.newStopSubcommand(),
		h.newRemoveSubcommand(),
	)
	return dockerCmd
}

func (h *dockerHandler) resolvePaths() (cfgDir, cfgFile string, err error) {
	if h.opts != nil && strings.TrimSpace(h.opts.ConfigFile) != "" {
		cfgFile = filepath.Clean(strings.TrimSpace(h.opts.ConfigFile))
		return filepath.Dir(cfgFile), cfgFile, nil
	}
	if h.v != nil {
		if used := strings.TrimSpace(h.v.ConfigFileUsed()); used != "" {
			cfgFile = filepath.Clean(used)
			return filepath.Dir(cfgFile), cfgFile, nil
		}
	}
	cfgDir, cfgFile, _, _, err = resolveClientConfigPaths(h.opts)
	return cfgDir, cfgFile, err
}

func (h *dockerHandler) newImagesSubcommand() *cobra.Command {
	var (
		imageRef           string
		includePrereleases bool
	)

	cmd := &cobra.Command{
		Use:     "images",
		Aliases: []string{"tags"},
		Short:   "List available public Flowsk tags from GHCR (ghcr.io/mindmain/flowsk)",
		Example: `  flowsk docker images
  flowsk docker images --include-prereleases --format json`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("docker images context canceled: %w", err)
			}

			cleanImage, err := validateCLIDockerImage(imageRef)
			if err != nil {
				return err
			}
			if h.dockerMgr == nil {
				return ErrNotImplemented
			}

			res, err := h.dockerMgr.ListImages(ctx, cleanImage, includePrereleases)
			if err != nil {
				return err
			}
			if strings.TrimSpace(res.Image) == "" {
				res.Image = cleanImage
			}

			_, cfgFile, cfgErr := h.resolvePaths()
			if cfgErr == nil {
				if store, loadErr := config.LoadProfileStore(cfgFile); loadErr == nil {
					usedByTag := collectDockerTagUsage(store, res.Image)
					for i := range res.Items {
						if used := usedByTag[res.Items[i].Tag]; len(used) > 0 {
							res.Items[i].UsedBy = used
						}
					}
				}
			}

			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&imageRef, "image", defaultDockerImage, "OCI container image repository to inspect (without tag)")
	flags.BoolVar(&includePrereleases, "include-prereleases", false, "Include prerelease semver tags (e.g., -rc.1, -alpha.1)")
	return cmd
}

func (h *dockerHandler) newInstallSubcommand() *cobra.Command {
	var (
		tag        string
		imageRef   string
		port       int
		bindHost   string
		dbDriver   string
		enableAuth bool
		authToken  string
		useProfile bool
		force      bool
		dryRun     bool
		localImage bool
		noUI       bool
		redact     bool
	)

	cmd := &cobra.Command{
		Use:   "install [name]",
		Short: "Deploy an isolated Flowsk Docker stack and auto-register its profile in ~/.flowsk/config.yaml",
		Example: `  flowsk docker install
  flowsk docker install office-pg --port 8090 --db-driver postgres --auth --use
  flowsk docker install local-dev --local-image --image flowsk --tag local`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("docker install context canceled: %w", err)
			}

			name := "docker"
			if len(args) > 0 {
				name = strings.TrimSpace(args[0])
			}
			if err := config.ValidateProfileName(name); err != nil {
				return err
			}

			cleanImage, err := validateCLIDockerImage(imageRef)
			if err != nil {
				return err
			}

			cleanTag := strings.TrimSpace(tag)
			if cleanTag != "" {
				if err := validateCLIDockerTag(cleanTag); err != nil {
					return err
				}
			}

			if port < 1 || port > 65535 {
				return fmt.Errorf("invalid --port %d: must be between 1 and 65535", port)
			}

			cleanBindHost, err := validateCLIBindHost(bindHost)
			if err != nil {
				return err
			}

			cleanDriver, err := validateDBDriver(dbDriver)
			if err != nil {
				return err
			}

			if containsCLIControlChars(authToken) {
				return errors.New("--auth-token must not contain control characters")
			}
			cleanToken := strings.TrimSpace(authToken)

			cfgDir, cfgFile, err := h.resolvePaths()
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}
			if _, exists := store.Profiles[name]; exists && !force {
				return fmt.Errorf("profile %q already exists in %s (use --force to overwrite)", name, cfgFile)
			}

			if h.dockerMgr == nil {
				return ErrNotImplemented
			}

			explicitWorkspace := ""
			if f := lookupCommandFlag(cmd, "workspace"); f != nil && f.Changed && h.opts != nil {
				explicitWorkspace = strings.TrimSpace(h.opts.Workspace)
			}

			composeDir := filepath.Join(cfgDir, "docker", name)
			res, err := h.dockerMgr.Install(ctx, DockerInstallInput{
				Profile:          name,
				Image:            cleanImage,
				Tag:              cleanTag,
				Port:             port,
				BindHost:         cleanBindHost,
				DBDriver:         cleanDriver,
				EnableAuth:       enableAuth || cleanToken != "",
				AuthToken:        cleanToken,
				DisableUI:        noUI,
				LocalImage:       localImage,
				DryRun:           dryRun,
				ComposeDir:       composeDir,
				DefaultWorkspace: explicitWorkspace,
			})
			if err != nil {
				return err
			}

			if res.Profile == "" {
				res.Profile = name
			}
			if res.Image == "" {
				res.Image = cleanImage
			}
			if res.ComposeDir == "" {
				res.ComposeDir = composeDir
			}
			if res.Port <= 0 {
				res.Port = port
			}
			if res.BindHost == "" {
				res.BindHost = cleanBindHost
			}
			if res.DBDriver == "" {
				res.DBDriver = cleanDriver
			}
			if res.StackPrefix == "" {
				res.StackPrefix = "flowsk-" + name
			}
			if res.ContainerName == "" {
				res.ContainerName = res.StackPrefix + "-server"
			}
			if res.ServerURL == "" {
				probeHost := res.BindHost
				if probeHost == "" || probeHost == "0.0.0.0" || probeHost == "::" {
					probeHost = "127.0.0.1"
				}
				res.ServerURL = "http://" + net.JoinHostPort(probeHost, fmt.Sprintf("%d", res.Port))
			}

			if dryRun {
				res.DryRun = true
				res.ConfigFile = cfgFile
				res.Active = strings.TrimSpace(store.ActiveProfile) == name
				if !useProfile && !res.Active {
					res.SwitchCommand = fmt.Sprintf("flowsk config use %s", name)
				}
				if res.HasAuth && redact {
					res.AuthToken = config.RedactedMask
				}
				return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
			}

			store, err = config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			prof := config.ProfileConfig{
				Kind:       config.ProfileKindDocker,
				InstanceID: strings.TrimSpace(res.InstanceID),
				ServerURL:  strings.TrimSpace(res.ServerURL),
				AuthToken:  strings.TrimSpace(res.AuthToken),
				Workspace:  explicitWorkspace,
				Docker: &config.DockerProfileMeta{
					Image:         res.Image,
					Tag:           res.Tag,
					ContainerName: res.ContainerName,
					StackPrefix:   res.StackPrefix,
					ComposeDir:    res.ComposeDir,
					Port:          res.Port,
					DBDriver:      res.DBDriver,
				},
			}
			store.Profiles[name] = prof
			if useProfile {
				store.ActiveProfile = name
			}
			if err := config.SaveProfileStore(cfgFile, store); err != nil {
				return err
			}

			res.Active = strings.TrimSpace(store.ActiveProfile) == name
			res.ConfigFile = cfgFile
			if !res.Active {
				res.SwitchCommand = fmt.Sprintf("flowsk config use %s", name)
			}
			if res.HasAuth && redact {
				res.AuthToken = config.RedactedMask
			}

			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, res)
		},
	}

	flags := cmd.Flags()
	flags.StringVar(&tag, "tag", "", "Specific OCI tag to deploy (defaults to latest stable semver from GHCR, or 'local' with --local-image)")
	flags.StringVar(&imageRef, "image", defaultDockerImage, "OCI container image repository (without tag)")
	flags.IntVar(&port, "port", 8080, "Host TCP port mapped to container port 8080")
	flags.StringVar(&bindHost, "bind-host", "127.0.0.1", "Host interface address for port mapping")
	flags.StringVar(&dbDriver, "db-driver", "sqlite", "Container database backend: sqlite or postgres")
	flags.BoolVar(&enableAuth, "auth", false, "Generate and enforce a random bearer FLOWSK_AUTH_TOKEN")
	flags.StringVar(&authToken, "auth-token", "", "Explicit bearer FLOWSK_AUTH_TOKEN to configure on the container")
	flags.BoolVar(&useProfile, "use", false, "Set the newly installed Docker profile as active-profile in ~/.flowsk/config.yaml")
	flags.BoolVar(&force, "force", false, "Overwrite an existing Docker profile with the same name")
	flags.BoolVar(&dryRun, "dry-run", false, "Resolve image tag and print deployment plan without writing files or invoking Docker")
	flags.BoolVar(&localImage, "local-image", false, "Skip GHCR lookup and 'docker compose pull' to use a locally built image")
	flags.BoolVar(&noUI, "no-ui", false, "Disable the embedded Angular Web UI inside the container (FLOWSK_UI=false)")
	flags.BoolVar(&redact, "redact", true, "Redact auth_token in rendered command output")
	return cmd
}

func (h *dockerHandler) newStatusSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:     "status [name]",
		Short:   "Inspect container status and /healthz reachability for registered Docker profiles",
		Example: "  flowsk docker status\n  flowsk docker status office-pg",
		Args:    cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("docker status context canceled: %w", err)
			}

			explicitName := ""
			if len(args) > 0 {
				explicitName = strings.TrimSpace(args[0])
				if err := config.ValidateProfileName(explicitName); err != nil {
					return err
				}
			}
			if h.dockerMgr == nil {
				return ErrNotImplemented
			}

			cfgDir, cfgFile, err := h.resolvePaths()
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			var targetNames []string
			if explicitName != "" {
				prof, ok := store.Profiles[explicitName]
				if !ok {
					return fmt.Errorf("docker profile %q not found in %s", explicitName, cfgFile)
				}
				if !isDockerProfile(prof) {
					return fmt.Errorf("profile %q has kind %q (expected \"docker\")", explicitName, firstNonEmptyCLI(string(prof.Kind), "local"))
				}
				targetNames = []string{explicitName}
			} else {
				targetNames = listDockerProfileNames(store)
			}

			items := make([]DockerStatusItemView, 0, len(targetNames))
			for _, name := range targetNames {
				prof := store.Profiles[name]
				in := buildDockerStatusInput(cfgDir, name, prof, strings.TrimSpace(store.ActiveProfile) == name)
				st, statusErr := h.dockerMgr.Status(ctx, in)
				if statusErr != nil {
					return statusErr
				}
				items = append(items, mergeDockerStatusDefaults(st, in))
			}

			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, DockerStatusListView{
				ConfigFile: cfgFile,
				Items:      items,
			})
		},
	}
}

func (h *dockerHandler) newStartSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:   "start [name]",
		Short: "Start a stopped managed Flowsk Docker stack",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("docker start context canceled: %w", err)
			}

			explicitName := ""
			if len(args) > 0 {
				explicitName = strings.TrimSpace(args[0])
				if err := config.ValidateProfileName(explicitName); err != nil {
					return err
				}
			}
			if h.dockerMgr == nil {
				return ErrNotImplemented
			}

			cfgDir, cfgFile, err := h.resolvePaths()
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			name, prof, composeDir, err := resolveSingleDockerProfile(cfgDir, cfgFile, store, h.opts, explicitName, "start")
			if err != nil {
				return err
			}
			if err := h.dockerMgr.Start(ctx, composeDir); err != nil {
				return err
			}

			containerName := "flowsk-" + name + "-server"
			if prof.Docker != nil && strings.TrimSpace(prof.Docker.ContainerName) != "" {
				containerName = strings.TrimSpace(prof.Docker.ContainerName)
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, DockerActionView{
				Action:        "started",
				Profile:       name,
				ContainerName: containerName,
				ComposeDir:    composeDir,
				ServerURL:     strings.TrimSpace(prof.ServerURL),
				ConfigFile:    cfgFile,
			})
		},
	}
}

func (h *dockerHandler) newStopSubcommand() *cobra.Command {
	return &cobra.Command{
		Use:   "stop [name]",
		Short: "Stop a running managed Flowsk Docker stack without deleting volumes",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("docker stop context canceled: %w", err)
			}

			explicitName := ""
			if len(args) > 0 {
				explicitName = strings.TrimSpace(args[0])
				if err := config.ValidateProfileName(explicitName); err != nil {
					return err
				}
			}
			if h.dockerMgr == nil {
				return ErrNotImplemented
			}

			cfgDir, cfgFile, err := h.resolvePaths()
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			name, prof, composeDir, err := resolveSingleDockerProfile(cfgDir, cfgFile, store, h.opts, explicitName, "stop")
			if err != nil {
				return err
			}
			if err := h.dockerMgr.Stop(ctx, composeDir); err != nil {
				return err
			}

			containerName := "flowsk-" + name + "-server"
			if prof.Docker != nil && strings.TrimSpace(prof.Docker.ContainerName) != "" {
				containerName = strings.TrimSpace(prof.Docker.ContainerName)
			}
			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, DockerActionView{
				Action:        "stopped",
				Profile:       name,
				ContainerName: containerName,
				ComposeDir:    composeDir,
				ServerURL:     strings.TrimSpace(prof.ServerURL),
				ConfigFile:    cfgFile,
			})
		},
	}
}

func (h *dockerHandler) newRemoveSubcommand() *cobra.Command {
	var purgeVolumes bool

	cmd := &cobra.Command{
		Use:     "remove <name>",
		Aliases: []string{"rm", "delete"},
		Short:   "Tear down a managed Flowsk Docker stack and remove its profile from ~/.flowsk/config.yaml",
		Args:    cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("docker remove context canceled: %w", err)
			}

			name := strings.TrimSpace(args[0])
			if err := config.ValidateProfileName(name); err != nil {
				return err
			}
			if h.dockerMgr == nil {
				return ErrNotImplemented
			}

			cfgDir, cfgFile, err := h.resolvePaths()
			if err != nil {
				return err
			}
			store, err := config.LoadProfileStore(cfgFile)
			if err != nil {
				return err
			}

			prof, exists := store.Profiles[name]
			if !exists {
				return fmt.Errorf("docker profile %q not found in %s", name, cfgFile)
			}
			if !isDockerProfile(prof) {
				return fmt.Errorf("profile %q has kind %q (use 'flowsk config remove %s' for non-Docker profiles)",
					name, firstNonEmptyCLI(string(prof.Kind), "local"), name)
			}

			composeDir := filepath.Join(cfgDir, "docker", name)
			containerName := "flowsk-" + name + "-server"
			if prof.Docker != nil {
				if d := strings.TrimSpace(prof.Docker.ComposeDir); d != "" {
					composeDir = d
				}
				if c := strings.TrimSpace(prof.Docker.ContainerName); c != "" {
					containerName = c
				}
			}

			if err := h.dockerMgr.Remove(ctx, composeDir, purgeVolumes); err != nil {
				return err
			}

			delete(store.Profiles, name)
			if strings.TrimSpace(store.ActiveProfile) == name {
				store.ActiveProfile = ""
			}
			if err := config.SaveProfileStore(cfgFile, store); err != nil {
				return err
			}

			return renderPayload(cmd.OutOrStdout(), h.formatter, h.opts, DockerActionView{
				Action:        "removed",
				Profile:       name,
				ContainerName: containerName,
				ComposeDir:    composeDir,
				ServerURL:     strings.TrimSpace(prof.ServerURL),
				PurgedVolumes: purgeVolumes,
				ConfigFile:    cfgFile,
			})
		},
	}

	cmd.Flags().BoolVar(&purgeVolumes, "purge-volumes", false, "Destroy named Docker volumes ('docker compose down -v') along with containers")
	return cmd
}

func isDockerProfile(prof config.ProfileConfig) bool {
	return prof.Kind == config.ProfileKindDocker || prof.Docker != nil
}

func listDockerProfileNames(store config.ProfileStore) []string {
	names := make([]string, 0, len(store.Profiles))
	for name, prof := range store.Profiles {
		if isDockerProfile(prof) {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	return names
}

func resolveSingleDockerProfile(
	cfgDir, cfgFile string,
	store config.ProfileStore,
	opts *GlobalOptions,
	explicitName, action string,
) (name string, prof config.ProfileConfig, composeDir string, err error) {
	if explicitName != "" {
		p, ok := store.Profiles[explicitName]
		if !ok {
			return "", config.ProfileConfig{}, "", fmt.Errorf("docker profile %q not found in %s", explicitName, cfgFile)
		}
		if !isDockerProfile(p) {
			return "", config.ProfileConfig{}, "", fmt.Errorf("profile %q has kind %q (expected \"docker\")",
				explicitName, firstNonEmptyCLI(string(p.Kind), "local"))
		}
		dir := filepath.Join(cfgDir, "docker", explicitName)
		if p.Docker != nil && strings.TrimSpace(p.Docker.ComposeDir) != "" {
			dir = strings.TrimSpace(p.Docker.ComposeDir)
		}
		return explicitName, p, dir, nil
	}

	dockerNames := listDockerProfileNames(store)
	switch len(dockerNames) {
	case 0:
		return "", config.ProfileConfig{}, "", fmt.Errorf("no Docker profiles registered in %s (run 'flowsk docker install' first)", cfgFile)
	case 1:
		chosen := dockerNames[0]
		p := store.Profiles[chosen]
		dir := filepath.Join(cfgDir, "docker", chosen)
		if p.Docker != nil && strings.TrimSpace(p.Docker.ComposeDir) != "" {
			dir = strings.TrimSpace(p.Docker.ComposeDir)
		}
		return chosen, p, dir, nil
	default:
		candidates := []string{}
		if opts != nil && strings.TrimSpace(opts.Profile) != "" {
			candidates = append(candidates, strings.TrimSpace(opts.Profile))
		}
		if strings.TrimSpace(store.ActiveProfile) != "" {
			candidates = append(candidates, strings.TrimSpace(store.ActiveProfile))
		}
		for _, cand := range candidates {
			if p, ok := store.Profiles[cand]; ok && isDockerProfile(p) {
				dir := filepath.Join(cfgDir, "docker", cand)
				if p.Docker != nil && strings.TrimSpace(p.Docker.ComposeDir) != "" {
					dir = strings.TrimSpace(p.Docker.ComposeDir)
				}
				return cand, p, dir, nil
			}
		}
		return "", config.ProfileConfig{}, "", fmt.Errorf("multiple Docker profiles found (%s); specify one: flowsk docker %s <name>",
			strings.Join(dockerNames, ", "), action)
	}
}

func collectDockerTagUsage(store config.ProfileStore, imageRef string) map[string][]string {
	out := make(map[string][]string)
	targetImg := strings.ToLower(strings.Trim(strings.TrimSpace(imageRef), "/"))
	for name, prof := range store.Profiles {
		if !isDockerProfile(prof) || prof.Docker == nil {
			continue
		}
		profImg := strings.ToLower(strings.Trim(strings.TrimSpace(prof.Docker.Image), "/"))
		if profImg == "" {
			profImg = defaultDockerImage
		}
		profTag := strings.TrimSpace(prof.Docker.Tag)
		if profImg == targetImg && profTag != "" {
			out[profTag] = append(out[profTag], name)
		}
	}
	for tag := range out {
		slices.Sort(out[tag])
	}
	return out
}

func buildDockerStatusInput(cfgDir, name string, prof config.ProfileConfig, active bool) DockerStatusInput {
	in := DockerStatusInput{
		Profile:    name,
		Active:     active,
		ComposeDir: filepath.Join(cfgDir, "docker", name),
		ServerURL:  strings.TrimSpace(prof.ServerURL),
		AuthToken:  strings.TrimSpace(prof.AuthToken),
		InstanceID: strings.TrimSpace(prof.InstanceID),
	}
	if prof.Docker != nil {
		in.Image = strings.TrimSpace(prof.Docker.Image)
		in.Tag = strings.TrimSpace(prof.Docker.Tag)
		in.ContainerName = strings.TrimSpace(prof.Docker.ContainerName)
		in.StackPrefix = strings.TrimSpace(prof.Docker.StackPrefix)
		if strings.TrimSpace(prof.Docker.ComposeDir) != "" {
			in.ComposeDir = strings.TrimSpace(prof.Docker.ComposeDir)
		}
		in.Port = prof.Docker.Port
		in.DBDriver = strings.TrimSpace(prof.Docker.DBDriver)
	}
	return in
}

func mergeDockerStatusDefaults(st DockerStatusItemView, in DockerStatusInput) DockerStatusItemView {
	out := st
	out.Profile = firstNonEmptyCLI(out.Profile, in.Profile)
	out.Active = in.Active
	out.Image = firstNonEmptyCLI(out.Image, in.Image)
	out.Tag = firstNonEmptyCLI(out.Tag, in.Tag)
	out.ContainerName = firstNonEmptyCLI(out.ContainerName, in.ContainerName)
	out.StackPrefix = firstNonEmptyCLI(out.StackPrefix, in.StackPrefix)
	out.ComposeDir = firstNonEmptyCLI(out.ComposeDir, in.ComposeDir)
	if out.Port <= 0 {
		out.Port = in.Port
	}
	out.DBDriver = firstNonEmptyCLI(out.DBDriver, in.DBDriver)
	out.ServerURL = firstNonEmptyCLI(out.ServerURL, in.ServerURL)
	out.InstanceID = firstNonEmptyCLI(out.InstanceID, in.InstanceID)
	out.State = firstNonEmptyCLI(out.State, "unknown")
	return out
}

func validateCLIDockerImage(raw string) (string, error) {
	if containsCLIControlChars(raw) {
		return "", fmt.Errorf("invalid --image %q", raw)
	}
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("--image must not be empty")
	}
	if containsCLIControlOrWhitespace(trimmed) || strings.ContainsAny(trimmed, `"'`+"`"+`$#?\@`) || strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("invalid --image %q", raw)
	}
	if strings.Contains(trimmed, ":") {
		return "", fmt.Errorf("invalid --image %q: specify the image tag separately via --tag", raw)
	}
	return trimmed, nil
}

func validateCLIDockerTag(raw string) error {
	if containsCLIControlChars(raw) {
		return fmt.Errorf("invalid --tag %q", raw)
	}
	clean := strings.TrimSpace(raw)
	if clean == "" || clean == "." || clean == ".." || strings.Contains(clean, "..") ||
		containsCLIControlOrWhitespace(clean) || strings.ContainsAny(clean, `/\:@$"'`+"`"+`#?`) {
		return fmt.Errorf("invalid --tag %q", raw)
	}
	return nil
}

func validateCLIBindHost(raw string) (string, error) {
	if containsCLIControlChars(raw) {
		return "", fmt.Errorf("invalid --bind-host %q", raw)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "127.0.0.1", nil
	}
	if containsCLIControlOrWhitespace(trimmed) || strings.ContainsAny(trimmed, `/\$"'`+"`"+`#?[]`) {
		return "", fmt.Errorf("invalid --bind-host %q", raw)
	}
	if strings.Contains(trimmed, ":") && net.ParseIP(trimmed) == nil {
		return "", fmt.Errorf("invalid --bind-host %q", raw)
	}
	return trimmed, nil
}

func containsCLIControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func containsCLIControlOrWhitespace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}
