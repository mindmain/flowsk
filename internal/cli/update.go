// File update.go implements `flowsk update` for SHA-256-verified CLI binary
// self-updating with two-phase `--only-skill` re-execution, standalone offline
// `--only-skill` catalog refreshes, read-only `--check` release inspection, and
// managed Docker stack upgrades via `--docker [profile]`.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"time"

	"github.com/charmbracelet/lipgloss"
	"github.com/mindmain/flowsk/internal/adapter/registry"
	"github.com/mindmain/flowsk/internal/adapter/selfupdate"
	"github.com/mindmain/flowsk/internal/config"
	"github.com/mindmain/flowsk/internal/skill"
	"github.com/mindmain/flowsk/internal/version"
	"github.com/spf13/cobra"
)

const updateReexecEnvVar = "FLOWSK_UPDATE_REEXEC"

// SkillUpdateItemView summarizes refreshing Flowsk's embedded skill catalog
// (`flowsk-plan`, `flowsk-dev`, `flowsk-review`) on one installed AI provider.
type SkillUpdateItemView struct {
	// ProviderID is the canonical AI provider slug.
	ProviderID string `json:"provider_id"`

	// ProviderName is the human-readable AI provider label.
	ProviderName string `json:"provider_name"`

	// SkillPath is the target provider's `SKILL.md` catalog path pattern.
	SkillPath string `json:"skill_path"`

	// Action is "updated", "installed", or "unchanged".
	Action string `json:"action"`

	// SHA256 is the verified catalog SHA-256 digest persisted on disk.
	SHA256 string `json:"sha256"`

	// PreviousSHA256 holds the prior digest when Action is "updated".
	PreviousSHA256 string `json:"previous_sha256,omitempty"`
}

// SkillUpdateView summarizes an offline embedded skill catalog refresh performed
// by `flowsk update --only-skill` (standalone or as phase 2 of self-update).
type SkillUpdateView struct {
	// BinaryVersion is the semantic version tag of the binary that wrote the skills.
	BinaryVersion string `json:"binary_version"`

	// EmbeddedSHA256 is the SHA-256 catalog digest embedded in the executing binary.
	EmbeddedSHA256 string `json:"embedded_sha256"`

	// Status is "updated", "up_to_date", or "none_installed".
	Status string `json:"status"`

	// UpdatedCount counts installed providers whose skill files were updated or migrated.
	UpdatedCount int `json:"updated_count"`

	// UnchangedCount counts installed providers already matching EmbeddedSHA256.
	UnchangedCount int `json:"unchanged_count"`

	// Items lists per-provider refresh outcomes for already-installed providers only.
	Items []SkillUpdateItemView `json:"items"`

	// Message provides a human-readable summary of the skill refresh outcome.
	Message string `json:"message"`
}

// UpdateApplyView summarizes the combined outcome of bare `flowsk update`
// (binary self-update plus phase-2 `--only-skill` skill catalog refresh).
type UpdateApplyView struct {
	// Repo is the GitHub `owner/repo` slug inspected (default "mindmain/flowsk").
	Repo string `json:"repo"`

	// ExecPath is the resolved executable binary path inspected or replaced.
	ExecPath string `json:"exec_path,omitempty"`

	// CurrentVersion is the semantic version tag of the running binary prior to updating.
	CurrentVersion string `json:"current_version"`

	// LatestVersion is the latest or pinned GitHub release tag, if available.
	LatestVersion string `json:"latest_version,omitempty"`

	// Status is "updated", "up_to_date", "ahead", or "unpublished".
	Status string `json:"status"`

	// UpdateAvailable reports whether a newer release was available on GitHub.
	UpdateAvailable bool `json:"update_available"`

	// Updated reports whether the executable binary was replaced on disk.
	Updated bool `json:"updated"`

	// ArchiveName is the verified GoReleaser archive filename when Updated is true.
	ArchiveName string `json:"archive_name,omitempty"`

	// SHA256 is the verified lowercase hex SHA-256 digest of the downloaded archive.
	SHA256 string `json:"sha256,omitempty"`

	// ReleaseURL links to the GitHub Release page when available.
	ReleaseURL string `json:"release_url,omitempty"`

	// PublishedAt holds the UTC RFC3339 release publication timestamp when available.
	PublishedAt string `json:"published_at,omitempty"`

	// SkillRefreshedByNewBinary reports whether phase-2 skill refresh ran via re-exec of the new binary.
	SkillRefreshedByNewBinary bool `json:"skill_refreshed_by_new_binary,omitempty"`

	// SkillRefresh holds the phase-2 (or in-process drift-repair) skill refresh result, if executed.
	SkillRefresh *SkillUpdateView `json:"skill_refresh,omitempty"`

	// Message provides a human-readable summary of the overall update run.
	Message string `json:"message"`
}

// DockerUpdateView summarizes upgrading a registered `kind: docker` profile via
// `flowsk update --docker [profile]`.
type DockerUpdateView struct {
	// Profile is the Flowsk Docker profile slug upgraded.
	Profile string `json:"profile"`

	// ComposeDir is the client-local managed compose directory updated.
	ComposeDir string `json:"compose_dir"`

	// Image is the OCI container image repository.
	Image string `json:"image"`

	// PreviousTag is the OCI image tag before upgrading.
	PreviousTag string `json:"previous_tag,omitempty"`

	// NewTag is the target OCI image tag after upgrading.
	NewTag string `json:"new_tag"`

	// DBDriver is the container database backend ("sqlite" or "postgres").
	DBDriver string `json:"db_driver"`

	// SnapshotID holds the pre-upgrade SQLite snapshot ID, if captured.
	SnapshotID string `json:"snapshot_id,omitempty"`

	// InstanceID caches the permanent container UUID from `/api/ui-config`, if reachable.
	InstanceID string `json:"instance_id,omitempty"`

	// ServerURL is the HTTP base URL of the upgraded container.
	ServerURL string `json:"server_url,omitempty"`

	// AlreadyLatest reports whether PreviousTag already matched NewTag.
	AlreadyLatest bool `json:"already_latest,omitempty"`

	// DryRun reports whether `--dry-run` simulated the upgrade without mutating state.
	DryRun bool `json:"dry_run,omitempty"`

	// ConfigFile is the `~/.flowsk/config.yaml` path updated on disk.
	ConfigFile string `json:"config_file,omitempty"`

	// Status is "updated", "up_to_date", or "dry_run".
	Status string `json:"status"`

	// Message provides a human-readable summary of the Docker upgrade.
	Message string `json:"message"`
}

// newUpdateCommand constructs `flowsk update`.
func newUpdateCommand(opts *GlobalOptions, deps FormatterDependency) *cobra.Command {
	var (
		formatter OutputFormatter
		dockerMgr DockerManager
	)
	if deps != nil {
		formatter = deps.OutputFormatter()
		if d, ok := deps.(DockerDependency); ok {
			dockerMgr = d.DockerManager()
		}
	}

	var (
		checkMode     bool
		onlySkillMode bool
		dockerMode    bool
		targetVersion string
		force         bool
		localImage    bool
		dryRun        bool
		homeDir       string
		repo          string
		apiBase       string
		execPath      string
		timeout       time.Duration
	)

	cmd := &cobra.Command{
		Use:   "update [profile]",
		Short: "Self-update the Flowsk CLI, refresh installed AI skills, or upgrade a Docker stack",
		Long: `Updates Flowsk across local binaries, embedded AI skills, or managed Docker stacks:
  - Bare 'flowsk update': downloads the matching GitHub Release archive, verifies
    its SHA-256 checksum against checksums.txt before extracting, atomically
    replaces the local executable, and automatically spawns '<new-binary> update
    --only-skill' so newly embedded flowsk-{plan,dev,review} skills are installed.
  - 'flowsk update --only-skill': refreshes embedded AI skills offline strictly
    on already-installed providers (removing legacy single 'flowsk' skills).
  - 'flowsk update --check': queries GitHub Releases read-only without mutating
    the binary, AI skills, or Docker containers.
  - 'flowsk update --docker [profile]': upgrades a registered Docker profile
    from GHCR (taking a pre-upgrade SQLite snapshot when applicable) and updates
    ~/.flowsk/config.yaml.`,
		Example: `  flowsk update
  flowsk update --check --format json
  flowsk update --only-skill
  flowsk update --docker
  flowsk update --docker office-pg --version v1.2.0`,
		Args: cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			ctx := cmd.Context()
			if err := ctx.Err(); err != nil {
				return fmt.Errorf("update context canceled: %w", err)
			}

			modeCount := 0
			for _, active := range []bool{checkMode, onlySkillMode, dockerMode} {
				if active {
					modeCount++
				}
			}
			if modeCount > 1 {
				return errors.New("--check, --only-skill, and --docker are mutually exclusive")
			}

			if len(args) > 0 && !dockerMode {
				return fmt.Errorf("unexpected argument %q (positional [profile] is only supported with --docker)", args[0])
			}
			if !dockerMode && (localImage || dryRun) {
				return errors.New("--local-image and --dry-run are only supported with --docker")
			}

			cleanTargetVersion := strings.TrimSpace(targetVersion)
			if checkMode && (force || cleanTargetVersion != "") {
				return errors.New("--check cannot be combined with --force or --version")
			}
			if onlySkillMode && (force || cleanTargetVersion != "") {
				return errors.New("--only-skill operates strictly offline and cannot be combined with --force or --version")
			}

			if onlySkillMode {
				view, err := runOnlySkillUpdate(homeDir)
				if err != nil {
					return err
				}
				return renderUpdateView(cmd.OutOrStdout(), formatter, opts, view)
			}

			if dockerMode {
				if cleanTargetVersion != "" {
					if err := validateCLIDockerTag(cleanTargetVersion); err != nil {
						return err
					}
				}
				var explicitPositional string
				if len(args) > 0 {
					explicitPositional = strings.TrimSpace(args[0])
				}
				view, err := runDockerProfileUpdate(ctx, cmd, opts, dockerMgr, explicitPositional, cleanTargetVersion, force, localImage, dryRun)
				if err != nil {
					return err
				}
				return renderUpdateView(cmd.OutOrStdout(), formatter, opts, view)
			}

			cleanRepo, err := validateUpdateGitHubRepo(repo)
			if err != nil {
				return err
			}

			cleanAPIBase := strings.TrimRight(strings.TrimSpace(apiBase), "/")
			reqTimeout := timeout
			if !cmd.Flags().Changed("timeout") {
				if checkMode {
					reqTimeout = 5 * time.Second
				} else {
					reqTimeout = 60 * time.Second
				}
			} else if reqTimeout <= 0 {
				reqTimeout = 5 * time.Second
			}

			if checkMode {
				view, checkErr := checkGitHubUpdate(ctx, cleanAPIBase, cleanRepo, reqTimeout)
				if checkErr != nil {
					return checkErr
				}
				return renderPayload(cmd.OutOrStdout(), formatter, opts, view)
			}

			if cleanTargetVersion != "" {
				if err := validateUpdateReleaseTag(cleanTargetVersion); err != nil {
					return err
				}
			}

			view, err := runSelfUpdateAndSkills(ctx, cleanAPIBase, cleanRepo, cleanTargetVersion, strings.TrimSpace(execPath), homeDir, force, reqTimeout)
			if err != nil {
				return err
			}
			return renderUpdateView(cmd.OutOrStdout(), formatter, opts, view)
		},
	}

	flags := cmd.Flags()
	flags.BoolVar(&checkMode, "check", false, "Check GitHub for newer releases without modifying binaries, skills, or containers")
	flags.BoolVar(&onlySkillMode, "only-skill", false, "Refresh embedded AI skills strictly on already-installed providers (offline)")
	flags.BoolVar(&dockerMode, "docker", false, "Upgrade a registered Docker profile stack from GHCR and update config.yaml")
	flags.StringVar(&targetVersion, "version", "", "Pin a specific release tag (e.g., v1.2.0) for self-update or --docker")
	flags.BoolVar(&force, "force", false, "Force binary reinstall or Docker stack upgrade even when already at the target version")
	flags.BoolVar(&localImage, "local-image", false, "Skip GHCR lookup and 'docker compose pull' during --docker upgrade")
	flags.BoolVar(&dryRun, "dry-run", false, "Simulate --docker upgrade without mutating files or containers")
	flags.StringVar(&repo, "repo", version.DefaultGitHubRepo, "GitHub 'owner/repo' to inspect for releases")
	flags.DurationVar(&timeout, "timeout", 30*time.Second, "HTTP request timeout for GitHub API checks and release downloads")
	flags.StringVar(&apiBase, "api-base", "https://api.github.com", "GitHub REST API base URL")
	flags.StringVar(&homeDir, "home", "", "Override user home directory for AI provider skill paths")
	flags.StringVar(&execPath, "exec-path", "", "Override executable path replaced during self-update")
	_ = flags.MarkHidden("api-base")
	_ = flags.MarkHidden("home")
	_ = flags.MarkHidden("exec-path")
	return cmd
}

func checkGitHubUpdate(ctx context.Context, apiBase, repo string, timeout time.Duration) (UpdateCheckView, error) {
	reqCtx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	client := registry.NewClient(registry.Config{
		GitHubAPIBase: apiBase,
		UserAgent:     "flowsk-cli/" + version.NormalizedTag(),
		Timeout:       timeout,
	})
	current := version.NormalizedTag()

	rel, err := client.FetchLatestGitHubRelease(reqCtx, repo)
	if err != nil {
		if errors.Is(err, registry.ErrUnpublished) {
			return UpdateCheckView{
				Repo:           repo,
				CurrentVersion: current,
				Status:         "unpublished",
				Message:        fmt.Sprintf("No public GitHub release found for github.com/%s yet (running %s).", repo, current),
			}, nil
		}
		return UpdateCheckView{}, err
	}

	latestTag := strings.TrimSpace(rel.TagName)
	htmlURL := strings.TrimSpace(rel.HTMLURL)
	if htmlURL == "" && latestTag != "" {
		htmlURL = fmt.Sprintf("https://github.com/%s/releases/tag/%s", repo, latestTag)
	}

	cmpVal, ok := version.CompareSemver(current, latestTag)
	if !ok {
		if strings.EqualFold(current, latestTag) {
			cmpVal = 0
		} else {
			cmpVal = -1
		}
	}

	switch {
	case cmpVal < 0:
		upgradeCmd := fmt.Sprintf("go install github.com/%s/cmd/flowsk@%s", repo, latestTag)
		return UpdateCheckView{
			Repo:            repo,
			CurrentVersion:  current,
			LatestVersion:   latestTag,
			Status:          "update_available",
			UpdateAvailable: true,
			ReleaseURL:      htmlURL,
			PublishedAt:     rel.PublishedAt,
			UpgradeCommand:  upgradeCmd,
			Message:         fmt.Sprintf("Newer Flowsk release %s is available (current: %s).", latestTag, current),
		}, nil
	case cmpVal > 0:
		return UpdateCheckView{
			Repo:            repo,
			CurrentVersion:  current,
			LatestVersion:   latestTag,
			Status:          "ahead",
			UpdateAvailable: false,
			ReleaseURL:      htmlURL,
			PublishedAt:     rel.PublishedAt,
			Message:         fmt.Sprintf("Running local build %s ahead of latest published release %s.", current, latestTag),
		}, nil
	default:
		return UpdateCheckView{
			Repo:            repo,
			CurrentVersion:  current,
			LatestVersion:   latestTag,
			Status:          "up_to_date",
			UpdateAvailable: false,
			ReleaseURL:      htmlURL,
			PublishedAt:     rel.PublishedAt,
			Message:         fmt.Sprintf("Flowsk %s is up to date.", current),
		}, nil
	}
}

func runOnlySkillUpdate(homeDir string) (SkillUpdateView, error) {
	statuses, err := skill.InspectAll(homeDir)
	if err != nil {
		return SkillUpdateView{}, err
	}

	expectedHash := skill.EmbeddedHash()
	items := make([]SkillUpdateItemView, 0)
	var (
		updatedCount   int
		unchangedCount int
	)

	for _, st := range statuses {
		if !st.Installed {
			continue
		}
		res, instErr := skill.InstallToProvider(st.Target)
		if instErr != nil {
			return SkillUpdateView{}, instErr
		}
		switch res.Action {
		case "updated", "installed":
			updatedCount++
		default:
			unchangedCount++
		}
		items = append(items, SkillUpdateItemView{
			ProviderID:     st.Target.ID,
			ProviderName:   st.Target.Name,
			SkillPath:      st.Target.SkillFilePath,
			Action:         res.Action,
			SHA256:         res.SHA256,
			PreviousSHA256: res.PreviousSHA256,
		})
	}

	view := SkillUpdateView{
		BinaryVersion:  version.NormalizedTag(),
		EmbeddedSHA256: expectedHash,
		UpdatedCount:   updatedCount,
		UnchangedCount: unchangedCount,
		Items:          items,
	}

	switch {
	case len(items) == 0:
		view.Status = "none_installed"
		view.Message = "No Flowsk skills are installed yet; run 'flowsk install' to configure an AI provider."
	case updatedCount > 0:
		view.Status = "updated"
		view.Message = fmt.Sprintf("Refreshed Flowsk skills (%s) on %d provider(s) (%d updated, %d unchanged).",
			skillCatalogCSV(), len(items), updatedCount, unchangedCount)
	default:
		view.Status = "up_to_date"
		view.Message = fmt.Sprintf("All %d installed Flowsk skill provider(s) are already up to date (sha256:%s).",
			len(items), skill.ShortHash(expectedHash))
	}
	return view, nil
}

func runSelfUpdateAndSkills(
	ctx context.Context,
	apiBase, repo, targetVersion, execPath, homeDir string,
	force bool,
	timeout time.Duration,
) (UpdateApplyView, error) {
	updater := selfupdate.NewUpdater(selfupdate.Config{
		GitHubAPIBase: apiBase,
		UserAgent:     "flowsk-cli/" + version.NormalizedTag(),
		Timeout:       timeout,
	})

	res, err := updater.Apply(ctx, selfupdate.ApplyInput{
		Repo:          repo,
		TargetVersion: targetVersion,
		ExecPath:      execPath,
		Force:         force,
	})
	if err != nil {
		return UpdateApplyView{}, err
	}

	view := UpdateApplyView{
		Repo:            res.Repo,
		ExecPath:        res.ExecPath,
		CurrentVersion:  res.CurrentVersion,
		LatestVersion:   res.LatestVersion,
		Status:          res.Status,
		UpdateAvailable: res.UpdateAvailable,
		Updated:         res.Updated,
		ArchiveName:     res.ArchiveName,
		SHA256:          res.SHA256,
		ReleaseURL:      res.ReleaseURL,
		PublishedAt:     res.PublishedAt,
		Message:         res.Message,
	}

	if res.Status == "updated" {
		if os.Getenv(updateReexecEnvVar) == "1" {
			view.Message += " (phase-2 skill refresh skipped: recursion guard active)"
			return view, nil
		}

		reexecArgs := []string{"update", "--only-skill", "--format", "json"}
		if cleanHome := strings.TrimSpace(homeDir); cleanHome != "" {
			reexecArgs = append(reexecArgs, "--home", cleanHome)
		}

		subCmd := exec.CommandContext(ctx, res.ExecPath, reexecArgs...) // #nosec G204 -- invokes the freshly SHA-256-verified Flowsk binary with fixed arguments
		subCmd.Env = withEnvOverride(os.Environ(), updateReexecEnvVar, "1")
		var stdout, stderr bytes.Buffer
		subCmd.Stdout = &stdout
		subCmd.Stderr = &stderr

		if runErr := subCmd.Run(); runErr != nil {
			stderrNote := ""
			if s := strings.TrimSpace(stderr.String()); s != "" {
				stderrNote = " (" + singleLine(s) + ")"
			}
			return UpdateApplyView{}, fmt.Errorf(
				"binary updated to %s (%s), but phase-2 skill refresh failed: %w%s — run '%s update --only-skill' manually",
				res.LatestVersion, res.ExecPath, runErr, stderrNote, res.ExecPath,
			)
		}

		var skillRes SkillUpdateView
		if decErr := json.Unmarshal(stdout.Bytes(), &skillRes); decErr != nil {
			return UpdateApplyView{}, fmt.Errorf(
				"binary updated to %s (%s), but phase-2 skill refresh returned unexpected output: %w — run '%s update --only-skill' manually",
				res.LatestVersion, res.ExecPath, decErr, res.ExecPath,
			)
		}
		view.SkillRefreshedByNewBinary = true
		view.SkillRefresh = &skillRes
		if skillRes.Message != "" {
			view.Message = res.Message + " " + skillRes.Message
		}
		return view, nil
	}

	// Binary is already up_to_date / ahead / unpublished: still check installed providers for drifted skills.
	skillRes, hasInstalled, sErr := refreshInstalledSkillsIfDrifted(homeDir)
	if sErr != nil {
		return UpdateApplyView{}, sErr
	}
	if hasInstalled {
		view.SkillRefresh = &skillRes
		if skillRes.Status == "updated" && skillRes.Message != "" {
			view.Message = res.Message + " " + skillRes.Message
		}
	}
	return view, nil
}

func refreshInstalledSkillsIfDrifted(homeDir string) (SkillUpdateView, bool, error) {
	statuses, err := skill.InspectAll(homeDir)
	if err != nil {
		return SkillUpdateView{}, false, err
	}

	installedCount := 0
	drifted := false
	items := make([]SkillUpdateItemView, 0)
	for _, st := range statuses {
		if !st.Installed {
			continue
		}
		installedCount++
		if !st.UpToDate {
			drifted = true
		}
		items = append(items, SkillUpdateItemView{
			ProviderID:   st.Target.ID,
			ProviderName: st.Target.Name,
			SkillPath:    st.Target.SkillFilePath,
			Action:       "unchanged",
			SHA256:       st.InstalledHash,
		})
	}
	if installedCount == 0 {
		return SkillUpdateView{}, false, nil
	}
	if drifted {
		res, runErr := runOnlySkillUpdate(homeDir)
		return res, true, runErr
	}
	expectedHash := skill.EmbeddedHash()
	return SkillUpdateView{
		BinaryVersion:  version.NormalizedTag(),
		EmbeddedSHA256: expectedHash,
		Status:         "up_to_date",
		UpdatedCount:   0,
		UnchangedCount: installedCount,
		Items:          items,
		Message: fmt.Sprintf("All %d installed Flowsk skill provider(s) are already up to date (sha256:%s).",
			installedCount, skill.ShortHash(expectedHash)),
	}, true, nil
}

func runDockerProfileUpdate(
	ctx context.Context,
	cmd *cobra.Command,
	opts *GlobalOptions,
	dockerMgr DockerManager,
	explicitPositional, targetTag string,
	force, localImage, dryRun bool,
) (DockerUpdateView, error) {
	if dockerMgr == nil {
		return DockerUpdateView{}, ErrNotImplemented
	}
	upgrader, ok := dockerMgr.(DockerUpgrader)
	if !ok {
		return DockerUpdateView{}, ErrNotImplemented
	}

	var (
		flagProfile        string
		profileFlagChanged bool
	)
	if f := lookupCommandFlag(cmd, "profile"); f != nil && f.Changed {
		profileFlagChanged = true
		flagProfile = strings.TrimSpace(f.Value.String())
	}

	explicitName := strings.TrimSpace(explicitPositional)
	if explicitName != "" && flagProfile != "" && explicitName != flagProfile {
		return DockerUpdateView{}, fmt.Errorf("conflicting profile arguments: positional %q vs --profile %q", explicitName, flagProfile)
	}
	if explicitName == "" && flagProfile != "" {
		explicitName = flagProfile
	}
	if explicitName != "" {
		if err := config.ValidateProfileName(explicitName); err != nil {
			return DockerUpdateView{}, err
		}
	}

	cfgDir, cfgFile, err := resolveUpdateConfigPaths(opts)
	if err != nil {
		return DockerUpdateView{}, err
	}
	store, err := config.LoadProfileStore(cfgFile)
	if err != nil {
		return DockerUpdateView{}, err
	}

	profileName, prof, composeDir, err := resolveDockerUpdateProfile(cfgDir, cfgFile, store, opts, explicitName, profileFlagChanged && flagProfile == "")
	if err != nil {
		return DockerUpdateView{}, err
	}

	var (
		image    string
		dbDriver string
		port     int
	)
	if prof.Docker != nil {
		image = strings.TrimSpace(prof.Docker.Image)
		dbDriver = strings.ToLower(strings.TrimSpace(prof.Docker.DBDriver))
		port = prof.Docker.Port
	}

	upRes, err := upgrader.Upgrade(ctx, DockerUpgradeInput{
		Profile:                profileName,
		ComposeDir:             composeDir,
		Image:                  image,
		NewTag:                 strings.TrimSpace(targetTag),
		DBDriver:               dbDriver,
		Port:                   port,
		AuthToken:              strings.TrimSpace(prof.AuthToken),
		TakePreUpgradeSnapshot: dbDriver == "" || dbDriver == "sqlite",
		Force:                  force,
		LocalImage:             localImage,
		DryRun:                 dryRun,
	})
	if err != nil {
		return DockerUpdateView{}, err
	}

	effectiveDryRun := dryRun || upRes.DryRun
	if !effectiveDryRun {
		latestStore, loadErr := config.LoadProfileStore(cfgFile)
		if loadErr != nil {
			return DockerUpdateView{}, loadErr
		}
		updatedProf, exists := latestStore.Profiles[profileName]
		if !exists {
			updatedProf = prof
		}
		if updatedProf.Docker == nil {
			updatedProf.Docker = &config.DockerProfileMeta{}
		}
		if strings.TrimSpace(upRes.NewTag) != "" {
			updatedProf.Docker.Tag = strings.TrimSpace(upRes.NewTag)
		}
		if strings.TrimSpace(upRes.Image) != "" {
			updatedProf.Docker.Image = strings.TrimSpace(upRes.Image)
		}
		if strings.TrimSpace(upRes.ComposeDir) != "" {
			updatedProf.Docker.ComposeDir = strings.TrimSpace(upRes.ComposeDir)
		}
		if strings.TrimSpace(upRes.DBDriver) != "" {
			updatedProf.Docker.DBDriver = strings.TrimSpace(upRes.DBDriver)
		}
		if strings.TrimSpace(upRes.InstanceID) != "" {
			updatedProf.InstanceID = strings.TrimSpace(upRes.InstanceID)
		}
		if strings.TrimSpace(upRes.ServerURL) != "" {
			updatedProf.ServerURL = strings.TrimSpace(upRes.ServerURL)
		}
		latestStore.Profiles[profileName] = updatedProf
		if err := config.SaveProfileStore(cfgFile, latestStore); err != nil {
			return DockerUpdateView{}, err
		}
	}

	resImage := firstNonEmptyCLI(upRes.Image, image, defaultDockerImage)
	resComposeDir := firstNonEmptyCLI(upRes.ComposeDir, composeDir)
	resDriver := firstNonEmptyCLI(upRes.DBDriver, dbDriver, "sqlite")
	resInstanceID := firstNonEmptyCLI(upRes.InstanceID, prof.InstanceID)
	resServerURL := firstNonEmptyCLI(upRes.ServerURL, prof.ServerURL)
	prevTag := upRes.PreviousTag
	if prevTag == "" && prof.Docker != nil {
		prevTag = strings.TrimSpace(prof.Docker.Tag)
	}

	status := "updated"
	msg := fmt.Sprintf("Upgraded Docker profile %q (%s:%s -> %s).", profileName, resImage, firstNonEmptyCLI(prevTag, "?"), upRes.NewTag)
	switch {
	case effectiveDryRun:
		status = "dry_run"
		msg = fmt.Sprintf("Dry-run upgrade plan for Docker profile %q: %s:%s -> %s.", profileName, resImage, firstNonEmptyCLI(prevTag, "?"), upRes.NewTag)
	case upRes.AlreadyLatest && !force:
		status = "up_to_date"
		msg = fmt.Sprintf("Docker profile %q is already running %s:%s.", profileName, resImage, upRes.NewTag)
	}

	return DockerUpdateView{
		Profile:       profileName,
		ComposeDir:    resComposeDir,
		Image:         resImage,
		PreviousTag:   prevTag,
		NewTag:        upRes.NewTag,
		DBDriver:      resDriver,
		SnapshotID:    upRes.SnapshotID,
		InstanceID:    resInstanceID,
		ServerURL:     resServerURL,
		AlreadyLatest: upRes.AlreadyLatest,
		DryRun:        effectiveDryRun,
		ConfigFile:    cfgFile,
		Status:        status,
		Message:       msg,
	}, nil
}

func resolveUpdateConfigPaths(opts *GlobalOptions) (cfgDir, cfgFile string, err error) {
	if opts != nil && strings.TrimSpace(opts.ConfigFile) != "" {
		cfgFile = filepath.Clean(strings.TrimSpace(opts.ConfigFile))
		return filepath.Dir(cfgFile), cfgFile, nil
	}
	cfgDir, cfgFile, _, _, err = resolveClientConfigPaths(opts)
	return cfgDir, cfgFile, err
}

func resolveDockerUpdateProfile(
	cfgDir, cfgFile string,
	store config.ProfileStore,
	opts *GlobalOptions,
	explicitName string,
	profileCleared bool,
) (name string, prof config.ProfileConfig, composeDir string, err error) {
	composeDirFor := func(profName string, p config.ProfileConfig) string {
		dir := filepath.Join(cfgDir, "docker", profName)
		if p.Docker != nil && strings.TrimSpace(p.Docker.ComposeDir) != "" {
			dir = strings.TrimSpace(p.Docker.ComposeDir)
		}
		return dir
	}

	if explicitName != "" {
		p, ok := store.Profiles[explicitName]
		if !ok {
			return "", config.ProfileConfig{}, "", fmt.Errorf("docker profile %q not found in %s", explicitName, cfgFile)
		}
		if !isDockerProfile(p) {
			return "", config.ProfileConfig{}, "", fmt.Errorf("profile %q has kind %q (expected \"docker\")",
				explicitName, firstNonEmptyCLI(string(p.Kind), "local"))
		}
		return explicitName, p, composeDirFor(explicitName, p), nil
	}

	dockerNames := listDockerProfileNames(store)
	switch len(dockerNames) {
	case 0:
		return "", config.ProfileConfig{}, "", fmt.Errorf("no Docker profiles registered in %s (run 'flowsk docker install' first)", cfgFile)
	case 1:
		chosen := dockerNames[0]
		p := store.Profiles[chosen]
		return chosen, p, composeDirFor(chosen, p), nil
	default:
		if !profileCleared {
			var candidates []string
			if opts != nil && strings.TrimSpace(opts.Profile) != "" {
				candidates = append(candidates, strings.TrimSpace(opts.Profile))
			}
			if strings.TrimSpace(store.ActiveProfile) != "" {
				candidates = append(candidates, strings.TrimSpace(store.ActiveProfile))
			}
			for _, cand := range candidates {
				if p, ok := store.Profiles[cand]; ok && isDockerProfile(p) {
					return cand, p, composeDirFor(cand, p), nil
				}
			}
		}
		return "", config.ProfileConfig{}, "", fmt.Errorf(
			"multiple Docker profiles found (%s); specify one: flowsk update --docker <profile> (or --profile <name>)",
			strings.Join(dockerNames, ", "),
		)
	}
}

func validateUpdateGitHubRepo(raw string) (string, error) {
	if containsCLIControlChars(raw) {
		return "", fmt.Errorf("invalid --repo %q: expected 'owner/name'", raw)
	}
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid --repo %q: expected 'owner/name'", raw)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || containsCLIControlOrWhitespace(seg) {
			return "", fmt.Errorf("invalid --repo %q: expected 'owner/name'", raw)
		}
	}
	return parts[0] + "/" + parts[1], nil
}

func validateUpdateReleaseTag(raw string) error {
	if containsCLIControlChars(raw) {
		return fmt.Errorf("invalid --version %q", raw)
	}
	clean := strings.TrimSpace(raw)
	if clean == "" || clean == "." || clean == ".." || strings.Contains(clean, "..") ||
		containsCLIControlOrWhitespace(clean) || strings.ContainsAny(clean, `/\?#`) {
		return fmt.Errorf("invalid --version %q", raw)
	}
	return nil
}

func withEnvOverride(environ []string, key, value string) []string {
	prefix := key + "="
	out := make([]string, 0, len(environ)+1)
	for _, entry := range environ {
		if strings.HasPrefix(entry, prefix) {
			continue
		}
		out = append(out, entry)
	}
	return append(out, prefix+value)
}

func renderUpdateView(w io.Writer, formatter OutputFormatter, opts *GlobalOptions, payload any) error {
	format := FormatAuto
	maxTokens := 0
	if opts != nil {
		format = opts.Format
		maxTokens = opts.MaxTokens
	}
	resolved := ResolveOutputFormat(w, format)
	if formatter != nil {
		return formatter.Format(w, resolved, maxTokens, payload)
	}

	var buf bytes.Buffer
	var err error
	switch resolved {
	case FormatJSON:
		err = renderJSON(&buf, payload)
	case FormatJSONL:
		err = renderUpdateJSONL(&buf, payload)
	case FormatTSV:
		err = renderUpdateTSV(&buf, payload)
	case FormatCompact:
		err = renderUpdateCompact(&buf, payload)
	case FormatMarkdown:
		err = renderUpdateMarkdown(&buf, payload)
	case FormatHuman:
		err = renderUpdateHuman(&buf, payload)
	default:
		return fmt.Errorf("unsupported output format %q", format)
	}
	if err != nil {
		return err
	}

	out := enforceTokenBudget(buf.String(), maxTokens, resolved)
	_, err = io.WriteString(w, out)
	return err
}

func renderUpdateJSONL(w io.Writer, payload any) error {
	if v, ok := payload.(SkillUpdateView); ok && len(v.Items) > 0 {
		for _, item := range v.Items {
			data, err := json.Marshal(item)
			if err != nil {
				return err
			}
			if _, err := fmt.Fprintf(w, "%s\n", data); err != nil {
				return err
			}
		}
		return nil
	}
	data, err := json.Marshal(payload)
	if err != nil {
		return err
	}
	_, err = fmt.Fprintf(w, "%s\n", data)
	return err
}

func renderUpdateCompact(w io.Writer, payload any) error {
	switch v := payload.(type) {
	case UpdateApplyView:
		skillStatus := "none"
		if v.SkillRefresh != nil {
			skillStatus = v.SkillRefresh.Status
		}
		_, _ = fmt.Fprintf(w, "update status=%s current=%s latest=%s updated=%t skills=%s",
			v.Status, v.CurrentVersion, firstNonEmptyCLI(v.LatestVersion, "-"), v.Updated, skillStatus)
		if v.SHA256 != "" {
			_, _ = fmt.Fprintf(w, " sha256=%s", skill.ShortHash(v.SHA256))
		}
		_, _ = fmt.Fprintln(w)
		if v.SkillRefresh != nil {
			for _, it := range v.SkillRefresh.Items {
				_, _ = fmt.Fprintf(w, "  skill %s action=%s sha256=%s path=%s\n",
					it.ProviderID, it.Action, skill.ShortHash(it.SHA256), it.SkillPath)
			}
		}
		return nil

	case SkillUpdateView:
		if len(v.Items) == 0 {
			_, err := fmt.Fprintf(w, "update_skill status=%s message=%q\n", v.Status, v.Message)
			return err
		}
		_, _ = fmt.Fprintf(w, "update_skill status=%s version=%s sha256=%s updated=%d unchanged=%d\n",
			v.Status, v.BinaryVersion, skill.ShortHash(v.EmbeddedSHA256), v.UpdatedCount, v.UnchangedCount)
		for _, it := range v.Items {
			_, _ = fmt.Fprintf(w, "  skill %s action=%s sha256=%s path=%s\n",
				it.ProviderID, it.Action, skill.ShortHash(it.SHA256), it.SkillPath)
		}
		return nil

	case DockerUpdateView:
		_, err := fmt.Fprintf(w, "docker_update profile=%s status=%s image=%s prev=%s new=%s db=%s snapshot=%s instance_id=%s dry_run=%t\n",
			v.Profile,
			v.Status,
			v.Image,
			firstNonEmptyCLI(v.PreviousTag, "-"),
			v.NewTag,
			firstNonEmptyCLI(v.DBDriver, "-"),
			firstNonEmptyCLI(v.SnapshotID, "-"),
			shortConfigInstanceID(v.InstanceID),
			v.DryRun,
		)
		return err

	default:
		return renderCompact(w, payload)
	}
}

func renderUpdateTSV(w io.Writer, payload any) error {
	switch v := payload.(type) {
	case UpdateApplyView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%t\t%s\t%s\n",
			v.Status, v.Repo, v.CurrentVersion, firstNonEmptyCLI(v.LatestVersion, "-"),
			v.Updated, firstNonEmptyCLI(v.ExecPath, "-"), firstNonEmptyCLI(v.SHA256, "-"))
		return err

	case SkillUpdateView:
		if len(v.Items) == 0 {
			_, err := fmt.Fprintf(w, "%s\t-\t-\t%s\n", v.Status, v.Message)
			return err
		}
		for _, it := range v.Items {
			_, _ = fmt.Fprintf(w, "%s\t%s\t%s\t%s\n", it.ProviderID, it.Action, it.SHA256, it.SkillPath)
		}
		return nil

	case DockerUpdateView:
		_, err := fmt.Fprintf(w, "%s\t%s\t%s\t%s\t%s\t%s\t%s\t%s\t%t\n",
			v.Profile, v.Status, v.Image, firstNonEmptyCLI(v.PreviousTag, "-"), v.NewTag,
			firstNonEmptyCLI(v.DBDriver, "-"), firstNonEmptyCLI(v.SnapshotID, "-"),
			firstNonEmptyCLI(v.ServerURL, "-"), v.DryRun)
		return err

	default:
		return renderTSV(w, payload)
	}
}

func renderUpdateMarkdown(w io.Writer, payload any) error {
	switch v := payload.(type) {
	case UpdateApplyView:
		_, _ = fmt.Fprintf(w, "## Flowsk Update (`%s`)\n\n", escapeCLITableCell(v.Repo))
		_, _ = fmt.Fprintf(w, "- **Status**: `%s` | **Current**: `%s` | **Latest**: `%s` | **Updated**: `%t`\n",
			escapeCLITableCell(v.Status),
			escapeCLITableCell(v.CurrentVersion),
			escapeCLITableCell(firstNonEmptyCLI(v.LatestVersion, "-")),
			v.Updated,
		)
		if v.ExecPath != "" {
			_, _ = fmt.Fprintf(w, "- **Binary**: `%s`\n", escapeCLITableCell(v.ExecPath))
		}
		if v.SHA256 != "" {
			_, _ = fmt.Fprintf(w, "- **Archive**: `%s` (`sha256:%s`)\n", escapeCLITableCell(v.ArchiveName), escapeCLITableCell(v.SHA256))
		}
		if v.SkillRefresh != nil {
			_, _ = fmt.Fprintf(w, "\n### Skills Refresh (`%s`)\n\n%s\n",
				escapeCLITableCell(v.SkillRefresh.Status), escapeCLITableCell(v.SkillRefresh.Message))
		}
		return nil

	case SkillUpdateView:
		_, _ = fmt.Fprintf(w, "## Flowsk Skill Update (`%s`)\n\n", escapeCLITableCell(v.BinaryVersion))
		_, _ = fmt.Fprintf(w, "- **Status**: `%s` | **Expected SHA-256**: `%s`\n",
			escapeCLITableCell(v.Status), escapeCLITableCell(v.EmbeddedSHA256))
		if len(v.Items) == 0 {
			_, _ = fmt.Fprintf(w, "\n%s\n", v.Message)
			return nil
		}
		_, _ = fmt.Fprintln(w, "\n| Provider | Action | SHA-256 | Path |")
		_, _ = fmt.Fprintln(w, "| :--- | :--- | :--- | :--- |")
		for _, it := range v.Items {
			_, _ = fmt.Fprintf(w, "| %s | `%s` | `%s` | `%s` |\n",
				escapeCLITableCell(it.ProviderName),
				escapeCLITableCell(it.Action),
				escapeCLITableCell(skill.ShortHash(it.SHA256)),
				escapeCLITableCell(it.SkillPath),
			)
		}
		return nil

	case DockerUpdateView:
		_, _ = fmt.Fprintf(w, "## Docker Update: `%s`\n\n", escapeCLITableCell(v.Profile))
		_, _ = fmt.Fprintf(w, "- **Status**: `%s` | **Image**: `%s` (`%s` → `%s`)\n",
			escapeCLITableCell(v.Status),
			escapeCLITableCell(v.Image),
			escapeCLITableCell(firstNonEmptyCLI(v.PreviousTag, "-")),
			escapeCLITableCell(v.NewTag),
		)
		_, _ = fmt.Fprintf(w, "- **DB Driver**: `%s` | **Dry Run**: `%t`\n",
			escapeCLITableCell(firstNonEmptyCLI(v.DBDriver, "-")), v.DryRun)
		if v.SnapshotID != "" {
			_, _ = fmt.Fprintf(w, "- **Pre-Upgrade Snapshot**: `%s`\n", escapeCLITableCell(v.SnapshotID))
		}
		if v.ServerURL != "" {
			_, _ = fmt.Fprintf(w, "- **Server URL**: `%s`\n", escapeCLITableCell(v.ServerURL))
		}
		if v.ConfigFile != "" {
			_, _ = fmt.Fprintf(w, "- **Config File**: `%s`\n", escapeCLITableCell(v.ConfigFile))
		}
		return nil

	default:
		return renderMarkdownAt(w, payload, time.Now().UTC())
	}
}

func renderUpdateHuman(w io.Writer, payload any) error {
	switch v := payload.(type) {
	case UpdateApplyView:
		return renderHumanUpdateApply(w, v)
	case SkillUpdateView:
		return renderHumanSkillUpdate(w, v)
	case DockerUpdateView:
		return renderHumanDockerUpdate(w, v)
	default:
		return renderHuman(w, payload)
	}
}

func renderHumanUpdateCheck(w io.Writer, v UpdateCheckView) error {
	header := lipgloss.JoinHorizontal(
		lipgloss.Center,
		tuiTitleBadgeStyle.Render("FLOWSK UPDATE"),
		"  ",
		tuiSubtitleStyle.Render("github.com/"+v.Repo),
	)

	var b strings.Builder
	b.WriteString(header + "\n\n")

	switch v.Status {
	case "update_available":
		fmt.Fprintf(&b, "  %s  %s → %s\n", tuiWarnStyle.Render("↻ UPDATE AVAILABLE"), v.CurrentVersion, tuiOKStyle.Render(v.LatestVersion))
		if v.ReleaseURL != "" {
			fmt.Fprintf(&b, "  Release:  %s\n", tuiMutedStyle.Render(v.ReleaseURL))
		}
		if v.UpgradeCommand != "" {
			releaseHint := fmt.Sprintf("https://github.com/%s/releases/latest", v.Repo)
			if v.ReleaseURL != "" {
				releaseHint = v.ReleaseURL
			}
			fmt.Fprintf(&b, "\n  Upgrade options:\n    %s\n    %s\n    %s (from source checkout)\n    Download binary: %s\n  Then refresh AI skills:\n    %s",
				tuiInfoStyle.Render("flowsk update"),
				tuiInfoStyle.Render(v.UpgradeCommand),
				tuiInfoStyle.Render("task install"),
				tuiMutedStyle.Render(releaseHint),
				tuiInfoStyle.Render("flowsk update --only-skill"),
			)
		}
	case "up_to_date":
		fmt.Fprintf(&b, "  %s  %s\n", tuiOKStyle.Render("✓ UP TO DATE"), v.Message)
	case "ahead":
		fmt.Fprintf(&b, "  %s  %s\n", tuiInfoStyle.Render("• LOCAL AHEAD"), v.Message)
	default:
		fmt.Fprintf(&b, "  %s  %s", tuiInfoStyle.Render("• UNPUBLISHED"), v.Message)
	}

	_, err := io.WriteString(w, tuiCardStyle.Render(strings.TrimRight(b.String(), "\n"))+"\n")
	return err
}

func renderHumanUpdateApply(w io.Writer, v UpdateApplyView) error {
	header := lipgloss.JoinHorizontal(
		lipgloss.Center,
		tuiTitleBadgeStyle.Render("FLOWSK UPDATE"),
		"  ",
		tuiSubtitleStyle.Render("github.com/"+v.Repo),
	)

	var b strings.Builder
	b.WriteString(header + "\n\n")

	switch v.Status {
	case "updated":
		fmt.Fprintf(&b, "  %s  %s → %s\n", tuiOKStyle.Render("✓ UPDATED"), v.CurrentVersion, tuiOKStyle.Render(v.LatestVersion))
		if v.ExecPath != "" {
			fmt.Fprintf(&b, "  Binary:   %s\n", tuiMutedStyle.Render(v.ExecPath))
		}
		if v.ArchiveName != "" {
			fmt.Fprintf(&b, "  Archive:  %s\n", tuiMutedStyle.Render(v.ArchiveName))
		}
		if v.SHA256 != "" {
			fmt.Fprintf(&b, "  SHA-256:  %s\n", tuiMutedStyle.Render(v.SHA256))
		}
		if v.ReleaseURL != "" {
			fmt.Fprintf(&b, "  Release:  %s\n", tuiMutedStyle.Render(v.ReleaseURL))
		}
	case "up_to_date":
		fmt.Fprintf(&b, "  %s  %s\n", tuiOKStyle.Render("✓ UP TO DATE"), v.Message)
	case "ahead":
		fmt.Fprintf(&b, "  %s  %s\n", tuiInfoStyle.Render("• LOCAL AHEAD"), v.Message)
	default:
		fmt.Fprintf(&b, "  %s  %s\n", tuiInfoStyle.Render("• UNPUBLISHED"), v.Message)
	}

	if v.SkillRefresh != nil {
		modeHint := "in-process"
		if v.SkillRefreshedByNewBinary {
			modeHint = "re-exec via new binary"
		}
		fmt.Fprintf(&b, "\n  Skills (%s • sha256:%s): %s\n",
			modeHint, skill.ShortHash(v.SkillRefresh.EmbeddedSHA256), v.SkillRefresh.Message)
		for _, it := range v.SkillRefresh.Items {
			fmt.Fprintf(&b, "    %s  %-28s  %s\n", renderInstallActionBadge(it.Action), it.ProviderName, tuiMutedStyle.Render(it.SkillPath))
		}
	}

	_, err := io.WriteString(w, tuiCardStyle.Render(strings.TrimRight(b.String(), "\n"))+"\n")
	return err
}

func renderHumanSkillUpdate(w io.Writer, v SkillUpdateView) error {
	header := lipgloss.JoinHorizontal(
		lipgloss.Center,
		tuiTitleBadgeStyle.Render("FLOWSK SKILL UPDATE"),
		"  ",
		tuiSubtitleStyle.Render(fmt.Sprintf("%s • sha256:%s", v.BinaryVersion, skill.ShortHash(v.EmbeddedSHA256))),
	)

	var b strings.Builder
	b.WriteString(header + "\n\n")

	if len(v.Items) == 0 {
		fmt.Fprintf(&b, "  %s  %s\n", tuiInfoStyle.Render("• NONE INSTALLED"), v.Message)
	} else {
		fmt.Fprintf(&b, "Skills Summary (%s): %d updated • %d already up-to-date\n",
			skillCatalogCSV(), v.UpdatedCount, v.UnchangedCount)
		for _, it := range v.Items {
			fmt.Fprintf(&b, "  %s  %-28s  %s\n", renderInstallActionBadge(it.Action), it.ProviderName, tuiMutedStyle.Render(it.SkillPath))
		}
	}

	_, err := io.WriteString(w, tuiCardStyle.Render(strings.TrimRight(b.String(), "\n"))+"\n")
	return err
}

func renderHumanDockerUpdate(w io.Writer, v DockerUpdateView) error {
	header := lipgloss.JoinHorizontal(
		lipgloss.Center,
		tuiTitleBadgeStyle.Render("FLOWSK DOCKER UPDATE"),
		"  ",
		tuiSubtitleStyle.Render("profile:"+v.Profile),
	)

	var b strings.Builder
	b.WriteString(header + "\n\n")

	switch {
	case v.DryRun:
		fmt.Fprintf(&b, "  %s  %s: %s → %s\n",
			tuiInfoStyle.Render("• DRY-RUN"), v.Image, firstNonEmptyCLI(v.PreviousTag, "?"), tuiInfoStyle.Render(v.NewTag))
	case v.Status == "up_to_date" || (v.Status == "" && v.AlreadyLatest):
		fmt.Fprintf(&b, "  %s  %s:%s\n",
			tuiOKStyle.Render("✓ UP TO DATE"), v.Image, tuiOKStyle.Render(v.NewTag))
	default:
		fmt.Fprintf(&b, "  %s  %s: %s → %s\n",
			tuiOKStyle.Render("✓ UPDATED"), v.Image, firstNonEmptyCLI(v.PreviousTag, "?"), tuiOKStyle.Render(v.NewTag))
	}

	fmt.Fprintf(&b, "  Compose Dir:  %s\n", tuiMutedStyle.Render(v.ComposeDir))
	fmt.Fprintf(&b, "  DB Driver:    %s\n", tuiMutedStyle.Render(firstNonEmptyCLI(v.DBDriver, "sqlite")))
	if v.SnapshotID != "" {
		fmt.Fprintf(&b, "  Snapshot:     %s\n", tuiOKStyle.Render(v.SnapshotID))
	}
	if v.ServerURL != "" {
		fmt.Fprintf(&b, "  Server URL:   %s\n", tuiMutedStyle.Render(v.ServerURL))
	}
	if v.InstanceID != "" {
		fmt.Fprintf(&b, "  Instance ID:  %s\n", tuiMutedStyle.Render(v.InstanceID))
	}
	if v.ConfigFile != "" {
		fmt.Fprintf(&b, "  Config File:  %s\n", tuiMutedStyle.Render(v.ConfigFile))
	}

	_, err := io.WriteString(w, tuiCardStyle.Render(strings.TrimRight(b.String(), "\n"))+"\n")
	return err
}
