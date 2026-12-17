// Package dockerctl provisions, inspects, upgrades, and manages isolated
// Flowsk Docker Compose stacks stored strictly under `$FLOWSK_HOME/docker/<profile>/`
// (`~/.flowsk/docker/<profile>/`) without writing any files into target Git
// repositories.
//
// Security & Reliability Invariants:
//   - Zero Target-Repo Footprint: Compose manifests (`docker-compose.yml`) and
//     `.env` secrets live exclusively inside `~/.flowsk/docker/<profile>/` with
//     `0700` directory and `0600` file permissions.
//   - Hardened Container Defaults: Generated stacks enforce `read_only: true`,
//     bounded `/tmp` `tmpfs`, `no-new-privileges:true`, loopback-first host
//     binding (`127.0.0.1`), `/healthz` healthchecks, and isolated Compose project
//     and volume prefixes (`flowsk-<profile>` / `flowsk_<profile>_data`).
//   - Injectable Side Effects: External command execution, GHCR registry lookups,
//     TCP port checks, and HTTP health/bootstrap probes are abstracted behind
//     clean interfaces for deterministic race-free unit testing.
package dockerctl

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mindmain/flowsk/internal/adapter/registry"
	"github.com/mindmain/flowsk/internal/config"
	"go.yaml.in/yaml/v3"
)

const (
	// DefaultProfile is the default profile slug used by `flowsk docker install` when omitted.
	DefaultProfile = "docker"

	// DefaultPort is the default host TCP port mapped to container HTTP port 8080.
	DefaultPort = 8080

	// DefaultBindHost is the default loopback host interface used for published container ports.
	DefaultBindHost = "127.0.0.1"

	// DefaultDBDriver is the default embedded container persistence backend ("sqlite").
	DefaultDBDriver = "sqlite"

	// DefaultWorkspace is the default tenant workspace slug seeded inside managed containers.
	DefaultWorkspace = "default"

	defaultPollTimeout  = 30 * time.Second
	defaultPollInterval = 250 * time.Millisecond
	defaultHTTPTimeout  = 3 * time.Second
	maxHTTPBodyBytes    = 1 << 20 // 1 MiB safety limit for HTTP probe responses.
)

// CommandExecutor runs external OS commands (`docker` / `docker compose`) within
// a working directory and captures stdout/stderr streams.
type CommandExecutor interface {
	// Run invokes executable name with args inside dir using optional extra env
	// entries (`KEY=VALUE`) appended to the inherited environment.
	Run(ctx context.Context, dir string, env []string, name string, args ...string) (stdout, stderr string, err error)
}

// RegistryClient discovers and verifies public Flowsk container tags in GHCR.
type RegistryClient interface {
	// ListGHCRTags lists public tags for imageRef sorted newest-first.
	ListGHCRTags(ctx context.Context, imageRef string) ([]registry.ImageTagInfo, error)

	// InspectGHCRTag checks whether tag exists for imageRef and returns its digest/availability.
	InspectGHCRTag(ctx context.Context, imageRef, tag string) (registry.ImageTagInfo, error)
}

// PortChecker verifies whether a host TCP port is free to bind before deploying a stack.
type PortChecker interface {
	// CheckPortFree returns nil if bindHost:port can be listened on, or an error if occupied.
	CheckPortFree(ctx context.Context, bindHost string, port int) error
}

// Config configures a dockerctl Manager with optional overrides for testing.
type Config struct {
	// FlowskHome overrides the base Flowsk home directory (`$FLOWSK_HOME` or `~/.flowsk`).
	FlowskHome string

	// Executor overrides external `docker` CLI invocation (defaults to exec.CommandContext).
	Executor CommandExecutor

	// Registry overrides public GHCR image discovery (defaults to registry.NewClient).
	Registry RegistryClient

	// PortChecker overrides host TCP port availability probing (defaults to net.ListenConfig).
	PortChecker PortChecker

	// HTTPClient overrides the HTTP client used for `/healthz` and `/api/ui-config` probes
	// (defaults to `&http.Client{Timeout: 3 * time.Second}`).
	HTTPClient *http.Client

	// PollTimeout bounds how long Install and Upgrade wait for `/healthz` readiness
	// (defaults to 30 seconds).
	PollTimeout time.Duration

	// PollInterval controls the delay between `/healthz` retry attempts
	// (defaults to 250 milliseconds).
	PollInterval time.Duration
}

// Manager orchestrates managed Flowsk Docker Compose stacks under `$FLOWSK_HOME/docker/<profile>/`.
type Manager struct {
	flowskHome   string
	exec         CommandExecutor
	registry     RegistryClient
	portChecker  PortChecker
	httpClient   *http.Client
	pollTimeout  time.Duration
	pollInterval time.Duration
}

// InstallOptions carries configuration parameters for provisioning a managed
// Flowsk Docker Compose stack (`flowsk docker install`).
type InstallOptions struct {
	// Profile is the validated Flowsk profile slug (defaults to "docker").
	Profile string `json:"profile"`

	// Image is the OCI image repository without tag (defaults to registry.DefaultGHCRImage).
	Image string `json:"image,omitempty"`

	// Tag selects a specific OCI tag (empty auto-resolves latest stable semver from GHCR,
	// or "local" when LocalImage is true).
	Tag string `json:"tag,omitempty"`

	// Port specifies the host TCP port bound to container port 8080 (defaults to 8080).
	Port int `json:"port"`

	// BindHost specifies the host interface IP/address for port mapping (defaults to "127.0.0.1").
	BindHost string `json:"bind_host,omitempty"`

	// DBDriver selects the container database adapter: "sqlite" (default) or "postgres".
	DBDriver string `json:"db_driver"`

	// EnableAuth requests an auto-generated random 32-byte hex FLOWSK_AUTH_TOKEN when AuthToken is empty.
	EnableAuth bool `json:"enable_auth,omitempty"`

	// AuthToken sets an explicit FLOWSK_AUTH_TOKEN on the container when non-empty.
	AuthToken string `json:"auth_token,omitempty"`

	// DisableUI disables the embedded Angular Web UI (`FLOWSK_UI=false`) when true.
	DisableUI bool `json:"disable_ui,omitempty"`

	// LocalImage skips GHCR tag lookup/verification and `docker compose pull` when true.
	LocalImage bool `json:"local_image,omitempty"`

	// DryRun resolves configuration and image tags without writing files or invoking Docker.
	DryRun bool `json:"dry_run,omitempty"`

	// ComposeDir overrides the default `<FlowskHome>/docker/<profile>` target directory when set.
	ComposeDir string `json:"compose_dir,omitempty"`

	// DefaultWorkspace sets FLOWSK_DEFAULT_WORKSPACE inside the container (defaults to "default").
	DefaultWorkspace string `json:"default_workspace,omitempty"`
}

// InstallResult summarizes a provisioned (or dry-run simulated) Flowsk Docker stack.
type InstallResult struct {
	// Profile is the validated Flowsk profile slug.
	Profile string `json:"profile"`

	// Image is the OCI image repository name.
	Image string `json:"image"`

	// Tag is the resolved OCI image tag.
	Tag string `json:"tag"`

	// ContainerName is the primary Flowsk container name (`flowsk-<profile>-server`).
	ContainerName string `json:"container_name"`

	// StackPrefix is the isolated Docker Compose project prefix (`flowsk-<profile>`).
	StackPrefix string `json:"stack_prefix"`

	// ComposeDir is the client-local directory holding `docker-compose.yml` and `.env`.
	ComposeDir string `json:"compose_dir"`

	// Port is the bound host TCP port.
	Port int `json:"port"`

	// BindHost is the host interface bound for the published port.
	BindHost string `json:"bind_host"`

	// DBDriver is the configured container database backend ("sqlite" or "postgres").
	DBDriver string `json:"db_driver"`

	// ServerURL is the reachable ConnectRPC/Web UI HTTP base URL for `config.yaml`.
	ServerURL string `json:"server_url"`

	// AuthToken holds the configured or generated bearer secret (empty when auth is disabled).
	AuthToken string `json:"auth_token,omitempty"`

	// HasAuth reports whether bearer authentication is enabled on the container.
	HasAuth bool `json:"has_auth"`

	// InstanceID caches the permanent UUID read from `/api/ui-config` when UI is enabled.
	InstanceID string `json:"instance_id,omitempty"`

	// UIEnabled reports whether the embedded Angular Web UI is enabled inside the container.
	UIEnabled bool `json:"ui_enabled"`

	// LocalImage reports whether `--local-image` mode was used (no GHCR pull).
	LocalImage bool `json:"local_image,omitempty"`

	// DryRun reports whether Install simulated provisioning without mutating disk or Docker state.
	DryRun bool `json:"dry_run,omitempty"`
}

// UpgradeOptions carries parameters for upgrading an existing managed Docker stack
// to a newer OCI image tag (`flowsk update --docker`).
type UpgradeOptions struct {
	// Profile is the Flowsk Docker profile slug owning the stack.
	Profile string `json:"profile"`

	// ComposeDir is the managed compose directory containing `docker-compose.yml` and `.env`.
	ComposeDir string `json:"compose_dir"`

	// Image optionally overrides the container image repository; empty reads the current image from compose YAML.
	Image string `json:"image,omitempty"`

	// NewTag specifies the target OCI image tag; empty resolves the latest stable GHCR tag.
	NewTag string `json:"new_tag,omitempty"`

	// DBDriver optionally specifies "sqlite" or "postgres"; empty reads the stack's `.env` / compose config.
	DBDriver string `json:"db_driver,omitempty"`

	// Port optionally overrides the `/healthz` probe port; <= 0 reads `.env` / compose config (default 8080).
	Port int `json:"port,omitempty"`

	// BindHost optionally overrides the `/healthz` probe host; empty reads `.env` (default 127.0.0.1).
	BindHost string `json:"bind_host,omitempty"`

	// AuthToken optionally supplies the bearer token for probing `/api/ui-config` post-upgrade.
	AuthToken string `json:"auth_token,omitempty"`

	// TakePreUpgradeSnapshot triggers `docker compose exec -T flowsk flowsk db snapshot create --label pre-upgrade`
	// prior to upgrading when DBDriver is "sqlite".
	TakePreUpgradeSnapshot bool `json:"take_pre_upgrade_snapshot,omitempty"`

	// Force runs the upgrade (snapshot, manifest rewrite, pull, recreate, and health probe)
	// even when PreviousTag already matches the resolved target tag.
	Force bool `json:"force,omitempty"`

	// LocalImage skips GHCR registry verification and `docker compose pull` when true.
	LocalImage bool `json:"local_image,omitempty"`

	// DryRun resolves the target tag without executing snapshots, file edits, or Docker commands.
	DryRun bool `json:"dry_run,omitempty"`
}

// UpgradeResult summarizes the outcome of upgrading a managed Flowsk Docker stack.
type UpgradeResult struct {
	// Profile is the Flowsk Docker profile slug.
	Profile string `json:"profile"`

	// ComposeDir is the managed compose directory updated.
	ComposeDir string `json:"compose_dir"`

	// Image is the OCI image repository.
	Image string `json:"image"`

	// PreviousTag is the tag configured before the upgrade.
	PreviousTag string `json:"previous_tag"`

	// NewTag is the target tag configured after the upgrade.
	NewTag string `json:"new_tag"`

	// DBDriver is the active database driver ("sqlite" or "postgres").
	DBDriver string `json:"db_driver"`

	// SnapshotID holds the pre-upgrade SQLite snapshot ID when TakePreUpgradeSnapshot ran.
	SnapshotID string `json:"snapshot_id,omitempty"`

	// InstanceID caches the container's permanent UUID from `/api/ui-config`, if reachable.
	InstanceID string `json:"instance_id,omitempty"`

	// ServerURL is the HTTP base URL of the upgraded container.
	ServerURL string `json:"server_url,omitempty"`

	// AlreadyLatest reports whether PreviousTag already matched NewTag.
	AlreadyLatest bool `json:"already_latest,omitempty"`

	// DryRun reports whether Upgrade simulated without mutating state.
	DryRun bool `json:"dry_run,omitempty"`
}

// ContainerStatus represents the live Docker Compose container state and HTTP
// `/healthz` reachability of a registered Flowsk Docker profile.
type ContainerStatus struct {
	// Profile is the Flowsk profile slug.
	Profile string `json:"profile"`

	// ComposeDir is the client-local managed compose directory.
	ComposeDir string `json:"compose_dir,omitempty"`

	// Image is the configured OCI image repository.
	Image string `json:"image,omitempty"`

	// Tag is the configured OCI image tag.
	Tag string `json:"tag,omitempty"`

	// ContainerName is the primary container name (`flowsk-<profile>-server`).
	ContainerName string `json:"container_name,omitempty"`

	// StackPrefix is the Docker Compose project prefix (`flowsk-<profile>`).
	StackPrefix string `json:"stack_prefix,omitempty"`

	// State is the container state reported by Docker (`running`, `exited`, `stopped`, `missing`, etc.).
	State string `json:"state"`

	// Health is the Docker container health status (`healthy`, `starting`, `unhealthy`, etc.), if available.
	Health string `json:"health,omitempty"`

	// Running reports whether the primary Flowsk container is actively running.
	Running bool `json:"running"`

	// HealthzOK reports whether `GET <serverURL>/healthz` returned HTTP 200 OK.
	HealthzOK bool `json:"healthz_ok"`

	// ServerURL is the configured HTTP/ConnectRPC base URL.
	ServerURL string `json:"server_url,omitempty"`

	// InstanceID holds the permanent UUID reported by `/api/ui-config` when reachable.
	InstanceID string `json:"instance_id,omitempty"`

	// ServerVersion holds the binary version tag reported by `/api/ui-config` when reachable.
	ServerVersion string `json:"server_version,omitempty"`

	// DBDriver identifies the configured persistence adapter ("sqlite" or "postgres").
	DBDriver string `json:"db_driver,omitempty"`

	// Port is the mapped host TCP port.
	Port int `json:"port,omitempty"`
}

// RemoveResult summarizes tearing down and removing a managed Docker Compose stack.
type RemoveResult struct {
	// Profile is the profile slug associated with the removed directory, if known.
	Profile string `json:"profile,omitempty"`

	// ComposeDir is the managed compose directory removed from disk.
	ComposeDir string `json:"compose_dir"`

	// PurgedVolumes reports whether named Docker volumes were removed via `docker compose down -v`.
	PurgedVolumes bool `json:"purged_volumes"`

	// ComposeRemoved reports whether `ComposeDir` existed and was removed from disk.
	ComposeRemoved bool `json:"compose_removed"`
}

// NewManager constructs a dockerctl Manager with production defaults applied for
// any nil dependencies in cfg.
func NewManager(cfg Config) *Manager {
	execImpl := cfg.Executor
	if execImpl == nil {
		execImpl = execCommandExecutor{}
	}
	regImpl := cfg.Registry
	if regImpl == nil {
		regImpl = registry.NewClient(registry.Config{})
	}
	portImpl := cfg.PortChecker
	if portImpl == nil {
		portImpl = netPortChecker{}
	}
	httpImpl := cfg.HTTPClient
	if httpImpl == nil {
		httpImpl = &http.Client{Timeout: defaultHTTPTimeout}
	}
	pollTimeout := cfg.PollTimeout
	if pollTimeout <= 0 {
		pollTimeout = defaultPollTimeout
	}
	pollInterval := cfg.PollInterval
	if pollInterval <= 0 {
		pollInterval = defaultPollInterval
	}
	return &Manager{
		flowskHome:   strings.TrimSpace(cfg.FlowskHome),
		exec:         execImpl,
		registry:     regImpl,
		portChecker:  portImpl,
		httpClient:   httpImpl,
		pollTimeout:  pollTimeout,
		pollInterval: pollInterval,
	}
}

// ListImages queries GHCR for public OCI tags matching imageRef (defaulting to
// registry.DefaultGHCRImage), optionally including prerelease semver tags.
func (m *Manager) ListImages(ctx context.Context, imageRef string, includePrereleases bool) ([]registry.ImageTagInfo, error) {
	if err := ctx.Err(); err != nil {
		return nil, fmt.Errorf("list GHCR images: %w", err)
	}
	img := strings.TrimSpace(imageRef)
	if img == "" {
		img = registry.DefaultGHCRImage
	}
	cleanImage, err := validateDockerImage(img)
	if err != nil {
		return nil, err
	}

	tags, err := m.registry.ListGHCRTags(ctx, cleanImage)
	if err != nil {
		return nil, err
	}
	if includePrereleases {
		return tags, nil
	}

	filtered := make([]registry.ImageTagInfo, 0, len(tags))
	for _, t := range tags {
		if t.IsPrerelease {
			continue
		}
		filtered = append(filtered, t)
	}
	return filtered, nil
}

// Install validates options, checks Docker availability and TCP port freeness,
// resolves the target GHCR (or local) image tag, writes hardened `docker-compose.yml`
// and `0600` `.env` under `<FlowskHome>/docker/<profile>/`, pulls and boots the
// stack, waits for `/healthz`, and captures `InstanceID` from `/api/ui-config`.
func (m *Manager) Install(ctx context.Context, opts InstallOptions) (InstallResult, error) {
	if err := ctx.Err(); err != nil {
		return InstallResult{}, fmt.Errorf("install docker stack: %w", err)
	}

	norm, err := normalizeInstallOptions(opts)
	if err != nil {
		return InstallResult{}, err
	}

	composeDir, err := m.resolveComposeDir(norm.Profile, norm.ComposeDir)
	if err != nil {
		return InstallResult{}, err
	}

	if !norm.DryRun {
		if err := m.ensureDockerReady(ctx); err != nil {
			return InstallResult{}, err
		}
		if err := m.portChecker.CheckPortFree(ctx, norm.BindHost, norm.Port); err != nil {
			return InstallResult{}, err
		}
	}

	resolvedTag, err := m.resolveInstallTag(ctx, norm.Image, norm.Tag, norm.LocalImage, norm.DryRun)
	if err != nil {
		return InstallResult{}, err
	}
	norm.Tag = resolvedTag

	authToken := strings.TrimSpace(norm.AuthToken)
	if norm.EnableAuth && authToken == "" {
		authToken, err = generateHexSecret(32)
		if err != nil {
			return InstallResult{}, fmt.Errorf("generate FLOWSK_AUTH_TOKEN: %w", err)
		}
	}
	hasAuth := authToken != ""

	stackPrefix := stackPrefixForProfile(norm.Profile)
	containerName := stackPrefix + "-server"
	serverURL := buildServerURL(norm.BindHost, norm.Port)

	if norm.DryRun {
		return InstallResult{
			Profile:       norm.Profile,
			Image:         norm.Image,
			Tag:           norm.Tag,
			ContainerName: containerName,
			StackPrefix:   stackPrefix,
			ComposeDir:    composeDir,
			Port:          norm.Port,
			BindHost:      norm.BindHost,
			DBDriver:      norm.DBDriver,
			ServerURL:     serverURL,
			AuthToken:     authToken,
			HasAuth:       hasAuth,
			UIEnabled:     !norm.DisableUI,
			LocalImage:    norm.LocalImage,
			DryRun:        true,
		}, nil
	}

	composeYAML, err := RenderManagedComposeYAML(norm)
	if err != nil {
		return InstallResult{}, err
	}

	pgPassword := ""
	if norm.DBDriver == "postgres" {
		pgPassword, err = generateHexSecret(16)
		if err != nil {
			return InstallResult{}, fmt.Errorf("generate POSTGRES_PASSWORD: %w", err)
		}
	}
	envContent := renderManagedEnv(norm, authToken, pgPassword)

	if err := ensureDir0700(composeDir); err != nil {
		return InstallResult{}, err
	}
	composeFile := filepath.Join(composeDir, "docker-compose.yml")
	envFile := filepath.Join(composeDir, ".env")
	if err := writeSecureFile(composeFile, []byte(composeYAML)); err != nil {
		return InstallResult{}, fmt.Errorf("write %s: %w", composeFile, err)
	}
	if err := writeSecureFile(envFile, []byte(envContent)); err != nil {
		return InstallResult{}, fmt.Errorf("write %s: %w", envFile, err)
	}

	if !norm.LocalImage {
		if _, stderr, pullErr := m.exec.Run(ctx, composeDir, nil, "docker", "compose", "pull"); pullErr != nil {
			return InstallResult{}, fmt.Errorf("docker compose pull failed: %w%s", pullErr, formatStderrSuffix(stderr))
		}
	}

	if _, stderr, upErr := m.exec.Run(ctx, composeDir, nil, "docker", "compose", "up", "-d", "--wait"); upErr != nil {
		return InstallResult{}, fmt.Errorf("docker compose up failed: %w%s", upErr, formatStderrSuffix(stderr))
	}

	probeURL := buildProbeBaseURL(norm.BindHost, norm.Port)
	if err := m.pollHealthz(ctx, probeURL); err != nil {
		return InstallResult{}, err
	}

	instanceID := ""
	if !norm.DisableUI {
		if boot, bootErr := m.fetchUIBootstrap(ctx, probeURL, authToken); bootErr == nil {
			instanceID = boot.InstanceID
		}
	}

	return InstallResult{
		Profile:       norm.Profile,
		Image:         norm.Image,
		Tag:           norm.Tag,
		ContainerName: containerName,
		StackPrefix:   stackPrefix,
		ComposeDir:    composeDir,
		Port:          norm.Port,
		BindHost:      norm.BindHost,
		DBDriver:      norm.DBDriver,
		ServerURL:     serverURL,
		AuthToken:     authToken,
		HasAuth:       hasAuth,
		InstanceID:    instanceID,
		UIEnabled:     !norm.DisableUI,
		LocalImage:    norm.LocalImage,
	}, nil
}

// Upgrade updates an existing managed Flowsk Docker Compose stack to a newer
// (or specified) OCI image tag, optionally capturing a pre-upgrade SQLite
// snapshot inside the running container prior to recreating the service.
func (m *Manager) Upgrade(ctx context.Context, opts UpgradeOptions) (UpgradeResult, error) {
	if err := ctx.Err(); err != nil {
		return UpgradeResult{}, fmt.Errorf("upgrade docker stack: %w", err)
	}

	profile := strings.TrimSpace(opts.Profile)
	if profile != "" {
		if err := config.ValidateProfileName(profile); err != nil {
			return UpgradeResult{}, err
		}
	}

	composeDir, err := m.resolveExistingComposeDir(profile, opts.ComposeDir)
	if err != nil {
		return UpgradeResult{}, err
	}

	composePath := filepath.Join(composeDir, "docker-compose.yml")
	prevComposeBytes, err := os.ReadFile(composePath) // #nosec G304 -- validated managed compose directory path
	if err != nil {
		return UpgradeResult{}, fmt.Errorf("read managed compose file %q: %w", composePath, err)
	}

	envPath := filepath.Join(composeDir, ".env")
	prevEnvBytes, envReadErr := os.ReadFile(envPath) // #nosec G304 -- validated managed .env path
	if envReadErr != nil && !os.IsNotExist(envReadErr) {
		return UpgradeResult{}, fmt.Errorf("read managed env file %q: %w", envPath, envReadErr)
	}
	envVars := parseDotEnvBytes(prevEnvBytes)

	currentImage, previousTag, err := extractFlowskImageFromCompose(prevComposeBytes)
	if err != nil {
		return UpgradeResult{}, err
	}
	if strings.TrimSpace(opts.Image) != "" {
		cleanImg, imgErr := validateDockerImage(opts.Image)
		if imgErr != nil {
			return UpgradeResult{}, imgErr
		}
		currentImage = cleanImg
	} else if currentImage == "" {
		currentImage = registry.DefaultGHCRImage
	}

	dbDriver := strings.ToLower(strings.TrimSpace(opts.DBDriver))
	if dbDriver == "" {
		dbDriver = strings.ToLower(strings.TrimSpace(envVars["FLOWSK_DB_DRIVER"]))
	}
	if dbDriver == "" {
		dbDriver = DefaultDBDriver
	}
	if dbDriver != "sqlite" && dbDriver != "postgres" {
		return UpgradeResult{}, fmt.Errorf("unsupported db driver %q in docker stack (must be sqlite or postgres)", dbDriver)
	}

	port := opts.Port
	if port <= 0 {
		if rawPort := strings.TrimSpace(envVars["FLOWSK_PORT"]); rawPort != "" {
			if p, pErr := strconv.Atoi(rawPort); pErr == nil && p >= 1 && p <= 65535 {
				port = p
			}
		}
	}
	if port <= 0 {
		port = DefaultPort
	}

	bindHost := strings.TrimSpace(opts.BindHost)
	if bindHost == "" {
		bindHost = strings.TrimSpace(envVars["FLOWSK_BIND_HOST"])
	}
	if bindHost == "" {
		bindHost = DefaultBindHost
	}

	authToken := strings.TrimSpace(opts.AuthToken)
	if authToken == "" {
		authToken = strings.TrimSpace(envVars["FLOWSK_AUTH_TOKEN"])
	}

	rawNewTag := strings.TrimSpace(opts.NewTag)
	targetTag, err := m.resolveInstallTag(ctx, currentImage, rawNewTag, opts.LocalImage, opts.DryRun)
	if err != nil {
		return UpgradeResult{}, err
	}

	serverURL := buildServerURL(bindHost, port)
	alreadyLatest := previousTag != "" && previousTag == targetTag

	if opts.DryRun {
		return UpgradeResult{
			Profile:       profile,
			ComposeDir:    composeDir,
			Image:         currentImage,
			PreviousTag:   previousTag,
			NewTag:        targetTag,
			DBDriver:      dbDriver,
			ServerURL:     serverURL,
			AlreadyLatest: alreadyLatest,
			DryRun:        true,
		}, nil
	}

	if alreadyLatest && !opts.Force {
		return UpgradeResult{
			Profile:       profile,
			ComposeDir:    composeDir,
			Image:         currentImage,
			PreviousTag:   previousTag,
			NewTag:        targetTag,
			DBDriver:      dbDriver,
			ServerURL:     serverURL,
			AlreadyLatest: true,
		}, nil
	}

	if err := m.ensureDockerReady(ctx); err != nil {
		return UpgradeResult{}, err
	}

	snapshotID := ""
	if opts.TakePreUpgradeSnapshot && dbDriver == "sqlite" {
		psEntry, ok, psErr := m.inspectComposePS(ctx, composeDir)
		if psErr != nil {
			return UpgradeResult{}, psErr
		}
		if ok && strings.EqualFold(strings.TrimSpace(psEntry.State), "running") {
			stdout, stderr, snapErr := m.exec.Run(
				ctx,
				composeDir,
				nil,
				"docker", "compose", "exec", "-T", "flowsk",
				"flowsk", "db", "snapshot", "create", "--label", "pre-upgrade",
			)
			if snapErr != nil {
				return UpgradeResult{}, fmt.Errorf("create pre-upgrade SQLite snapshot: %w%s", snapErr, formatStderrSuffix(stderr))
			}
			snapshotID = parseSnapshotIDFromOutput(stdout)
		}
	}

	updatedComposeBytes, err := updateFlowskImageTagInCompose(prevComposeBytes, currentImage, targetTag)
	if err != nil {
		return UpgradeResult{}, err
	}
	updatedEnvBytes := upsertDotEnvBytes(prevEnvBytes, map[string]string{
		"FLOWSK_IMAGE": currentImage,
		"FLOWSK_TAG":   targetTag,
	})

	if err := writeSecureFile(composePath, updatedComposeBytes); err != nil {
		return UpgradeResult{}, fmt.Errorf("update %s: %w", composePath, err)
	}
	if err := writeSecureFile(envPath, updatedEnvBytes); err != nil {
		_ = writeSecureFile(composePath, prevComposeBytes)
		return UpgradeResult{}, fmt.Errorf("update %s: %w", envPath, err)
	}

	restoreFiles := func() {
		_ = writeSecureFile(composePath, prevComposeBytes)
		if envReadErr == nil {
			_ = writeSecureFile(envPath, prevEnvBytes)
		}
	}

	if !opts.LocalImage {
		if _, stderr, pullErr := m.exec.Run(ctx, composeDir, nil, "docker", "compose", "pull"); pullErr != nil {
			restoreFiles()
			return UpgradeResult{}, fmt.Errorf("docker compose pull failed: %w%s", pullErr, formatStderrSuffix(stderr))
		}
	}

	if _, stderr, upErr := m.exec.Run(ctx, composeDir, nil, "docker", "compose", "up", "-d", "--wait"); upErr != nil {
		restoreFiles()
		return UpgradeResult{}, fmt.Errorf("docker compose up failed: %w%s", upErr, formatStderrSuffix(stderr))
	}

	probeURL := buildProbeBaseURL(bindHost, port)
	if err := m.pollHealthz(ctx, probeURL); err != nil {
		return UpgradeResult{}, err
	}

	instanceID := ""
	if !strings.EqualFold(strings.TrimSpace(envVars["FLOWSK_UI"]), "false") {
		if boot, bootErr := m.fetchUIBootstrap(ctx, probeURL, authToken); bootErr == nil {
			instanceID = boot.InstanceID
		}
	}

	return UpgradeResult{
		Profile:       profile,
		ComposeDir:    composeDir,
		Image:         currentImage,
		PreviousTag:   previousTag,
		NewTag:        targetTag,
		DBDriver:      dbDriver,
		SnapshotID:    snapshotID,
		InstanceID:    instanceID,
		ServerURL:     serverURL,
		AlreadyLatest: alreadyLatest,
	}, nil
}

// Start starts an existing stopped Flowsk Docker Compose stack in composeDir.
func (m *Manager) Start(ctx context.Context, composeDir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("start docker stack: %w", err)
	}
	cleanDir, err := validateExistingComposeDir(composeDir)
	if err != nil {
		return err
	}
	if err := m.ensureDockerReady(ctx); err != nil {
		return err
	}
	if _, stderr, err := m.exec.Run(ctx, cleanDir, nil, "docker", "compose", "start"); err != nil {
		return fmt.Errorf("docker compose start failed: %w%s", err, formatStderrSuffix(stderr))
	}
	return nil
}

// Stop stops a running Flowsk Docker Compose stack in composeDir while preserving volumes.
func (m *Manager) Stop(ctx context.Context, composeDir string) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("stop docker stack: %w", err)
	}
	cleanDir, err := validateExistingComposeDir(composeDir)
	if err != nil {
		return err
	}
	if err := m.ensureDockerReady(ctx); err != nil {
		return err
	}
	if _, stderr, err := m.exec.Run(ctx, cleanDir, nil, "docker", "compose", "stop"); err != nil {
		return fmt.Errorf("docker compose stop failed: %w%s", err, formatStderrSuffix(stderr))
	}
	return nil
}

// Status inspects container runtime state via `docker compose ps -a --format json`
// and probes `<serverURL>/healthz` and `<serverURL>/api/ui-config`.
func (m *Manager) Status(ctx context.Context, profile, composeDir, serverURL, authToken string) (ContainerStatus, error) {
	if err := ctx.Err(); err != nil {
		return ContainerStatus{}, fmt.Errorf("inspect docker status: %w", err)
	}

	status := ContainerStatus{
		Profile:   strings.TrimSpace(profile),
		State:     "unknown",
		ServerURL: strings.TrimSpace(serverURL),
	}

	cleanDir := strings.TrimSpace(composeDir)
	if cleanDir != "" {
		cleanDir = filepath.Clean(cleanDir)
		status.ComposeDir = cleanDir
		composePath := filepath.Join(cleanDir, "docker-compose.yml")
		if _, statErr := os.Stat(composePath); statErr == nil {
			if err := m.ensureDockerReady(ctx); err != nil {
				return ContainerStatus{}, err
			}
			if psEntry, ok, psErr := m.inspectComposePS(ctx, cleanDir); psErr != nil {
				return ContainerStatus{}, psErr
			} else if ok {
				state := strings.ToLower(strings.TrimSpace(psEntry.State))
				if state == "" {
					state = "unknown"
				}
				status.State = state
				status.Health = strings.ToLower(strings.TrimSpace(psEntry.Health))
				status.Running = state == "running"
				if psEntry.Name != "" {
					status.ContainerName = psEntry.Name
				}
				if img, tag := splitImageTag(psEntry.Image); img != "" {
					status.Image = img
					status.Tag = tag
				}
			} else {
				status.State = "stopped"
				status.Running = false
			}
		} else if os.IsNotExist(statErr) {
			status.State = "missing"
		} else {
			return ContainerStatus{}, fmt.Errorf("inspect %q: %w", composePath, statErr)
		}
	}

	if status.ServerURL != "" {
		if m.checkHealthzOnce(ctx, status.ServerURL) {
			status.HealthzOK = true
			if status.State == "unknown" || status.State == "stopped" {
				status.State = "running"
				status.Running = true
			}
			if boot, err := m.fetchUIBootstrap(ctx, status.ServerURL, authToken); err == nil {
				if boot.InstanceID != "" {
					status.InstanceID = boot.InstanceID
				}
				if boot.ServerVersion != "" {
					status.ServerVersion = boot.ServerVersion
				}
			}
		}
	}

	return status, nil
}

// Remove tears down the managed Docker Compose stack (`docker compose down` or
// `docker compose down -v` when purgeVolumes is true) and deletes composeDir.
func (m *Manager) Remove(ctx context.Context, composeDir string, purgeVolumes bool) (RemoveResult, error) {
	if err := ctx.Err(); err != nil {
		return RemoveResult{}, fmt.Errorf("remove docker stack: %w", err)
	}
	trimmed := strings.TrimSpace(composeDir)
	if trimmed == "" {
		return RemoveResult{}, errors.New("compose directory must not be empty")
	}
	cleanDir := filepath.Clean(trimmed)
	if cleanDir == "/" || cleanDir == "." || filepath.Dir(cleanDir) == cleanDir {
		return RemoveResult{}, fmt.Errorf("refusing to remove unsafe directory %q", cleanDir)
	}

	info, statErr := os.Stat(cleanDir)
	if os.IsNotExist(statErr) {
		return RemoveResult{
			Profile:        filepath.Base(cleanDir),
			ComposeDir:     cleanDir,
			PurgedVolumes:  purgeVolumes,
			ComposeRemoved: false,
		}, nil
	}
	if statErr != nil {
		return RemoveResult{}, fmt.Errorf("inspect compose directory %q: %w", cleanDir, statErr)
	}
	if !info.IsDir() {
		return RemoveResult{}, fmt.Errorf("compose path %q is not a directory", cleanDir)
	}

	composePath := filepath.Join(cleanDir, "docker-compose.yml")
	_, composeErr := os.Stat(composePath)
	hasCompose := composeErr == nil
	if composeErr != nil && !os.IsNotExist(composeErr) {
		return RemoveResult{}, fmt.Errorf("inspect %q: %w", composePath, composeErr)
	}
	if !hasCompose && filepath.Base(filepath.Dir(cleanDir)) != "docker" {
		return RemoveResult{}, fmt.Errorf("directory %q does not contain docker-compose.yml", cleanDir)
	}

	if hasCompose {
		if err := m.ensureDockerReady(ctx); err != nil {
			return RemoveResult{}, err
		}
		args := []string{"compose", "down"}
		if purgeVolumes {
			args = append(args, "-v")
		}
		if _, stderr, downErr := m.exec.Run(ctx, cleanDir, nil, "docker", args...); downErr != nil {
			return RemoveResult{}, fmt.Errorf("docker compose down failed: %w%s", downErr, formatStderrSuffix(stderr))
		}
	}

	if err := os.RemoveAll(cleanDir); err != nil {
		return RemoveResult{}, fmt.Errorf("remove compose directory %q: %w", cleanDir, err)
	}

	return RemoveResult{
		Profile:        filepath.Base(cleanDir),
		ComposeDir:     cleanDir,
		PurgedVolumes:  purgeVolumes,
		ComposeRemoved: true,
	}, nil
}

// RenderManagedComposeYAML renders an isolated, security-hardened
// `docker-compose.yml` manifest for a managed Flowsk Docker stack.
func RenderManagedComposeYAML(opts InstallOptions) (string, error) {
	norm, err := normalizeInstallOptions(opts)
	if err != nil {
		return "", err
	}
	tag := norm.Tag
	if tag == "" {
		if norm.LocalImage {
			tag = "local"
		} else {
			tag = "latest"
		}
	}

	stackPrefix := stackPrefixForProfile(norm.Profile)
	containerName := stackPrefix + "-server"
	pgContainerName := stackPrefix + "-postgres"
	flowskVolName := volumeNameForProfile(norm.Profile, "data")
	pgVolName := volumeNameForProfile(norm.Profile, "postgres_data")

	uiDefault := "true"
	if norm.DisableUI {
		uiDefault = "false"
	}

	dsnDefault := "/data/flowsk/flowsk.db"
	if norm.DBDriver == "postgres" {
		dsnDefault = "postgres://${POSTGRES_USER:-flowsk}:${POSTGRES_PASSWORD:-flowsk}@postgres:5432/${POSTGRES_DB:-flowsk}?sslmode=disable"
	}

	portSpec := fmt.Sprintf("${FLOWSK_BIND_HOST:-%s}:${FLOWSK_PORT:-%d}:8080", norm.BindHost, norm.Port)
	if net.ParseIP(norm.BindHost) != nil && strings.Contains(norm.BindHost, ":") {
		portSpec = fmt.Sprintf("[${FLOWSK_BIND_HOST:-%s}]:${FLOWSK_PORT:-%d}:8080", norm.BindHost, norm.Port)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by Flowsk (profile: %s)\n", norm.Profile)
	fmt.Fprintf(&b, "name: %s\n\n", stackPrefix)
	b.WriteString("services:\n")
	b.WriteString("  flowsk:\n")
	fmt.Fprintf(&b, "    image: %s:%s\n", norm.Image, tag)
	fmt.Fprintf(&b, "    container_name: %s\n", containerName)
	b.WriteString("    restart: unless-stopped\n")
	if norm.DBDriver == "postgres" {
		b.WriteString("    depends_on:\n")
		b.WriteString("      postgres:\n")
		b.WriteString("        condition: service_healthy\n")
	}
	b.WriteString("    ports:\n")
	fmt.Fprintf(&b, "      - %q\n", portSpec)
	b.WriteString("    healthcheck:\n")
	b.WriteString("      test: [\"CMD-SHELL\", \"wget -qO- http://127.0.0.1:8080/healthz >/dev/null 2>&1 || exit 1\"]\n")
	b.WriteString("      interval: 3s\n")
	b.WriteString("      timeout: 3s\n")
	b.WriteString("      retries: 20\n")
	b.WriteString("      start_period: 5s\n")
	b.WriteString("    environment:\n")
	b.WriteString("      FLOWSK_LISTEN: \":8080\"\n")
	b.WriteString("      FLOWSK_HTTP_ADDR: \":8080\"\n")
	fmt.Fprintf(&b, "      FLOWSK_UI: \"${FLOWSK_UI:-%s}\"\n", uiDefault)
	b.WriteString("      FLOWSK_HOME: \"/data/flowsk\"\n")
	b.WriteString("      FLOWSK_LOG_LEVEL: \"${FLOWSK_LOG_LEVEL:-info}\"\n")
	b.WriteString("      FLOWSK_LOG_FORMAT: \"${FLOWSK_LOG_FORMAT:-json}\"\n")
	b.WriteString("      FLOWSK_AUTH_TOKEN: \"${FLOWSK_AUTH_TOKEN:-}\"\n")
	fmt.Fprintf(&b, "      FLOWSK_DEFAULT_WORKSPACE: \"${FLOWSK_DEFAULT_WORKSPACE:-%s}\"\n", norm.DefaultWorkspace)
	b.WriteString("      FLOWSK_AUTO_MIGRATE: \"${FLOWSK_AUTO_MIGRATE:-true}\"\n")
	fmt.Fprintf(&b, "      FLOWSK_DB_DRIVER: \"${FLOWSK_DB_DRIVER:-%s}\"\n", norm.DBDriver)
	fmt.Fprintf(&b, "      FLOWSK_DB_DSN: \"${FLOWSK_DB_DSN:-%s}\"\n", dsnDefault)
	b.WriteString("      FLOWSK_VOLUME_DIR: \"/data/flowsk\"\n")
	b.WriteString("      FLOWSK_SQLITE_PATH: \"/data/flowsk/flowsk.db\"\n")
	b.WriteString("      FLOWSK_SQLITE_BUSY_TIMEOUT_MS: \"${FLOWSK_SQLITE_BUSY_TIMEOUT_MS:-5000}\"\n")
	b.WriteString("      FLOWSK_VOLUME_SNAPSHOT_RETENTION: \"${FLOWSK_VOLUME_SNAPSHOT_RETENTION:-10}\"\n")
	b.WriteString("      FLOWSK_DOCKER: \"true\"\n")
	b.WriteString("    volumes:\n")
	b.WriteString("      - flowsk_data:/data/flowsk\n")
	b.WriteString("    read_only: true\n")
	b.WriteString("    tmpfs:\n")
	b.WriteString("      - /tmp:mode=1777,size=64m\n")
	b.WriteString("    security_opt:\n")
	b.WriteString("      - no-new-privileges:true\n")

	if norm.DBDriver == "postgres" {
		b.WriteString("\n  postgres:\n")
		b.WriteString("    image: postgres:17-alpine\n")
		fmt.Fprintf(&b, "    container_name: %s\n", pgContainerName)
		b.WriteString("    restart: unless-stopped\n")
		b.WriteString("    environment:\n")
		b.WriteString("      POSTGRES_USER: \"${POSTGRES_USER:-flowsk}\"\n")
		b.WriteString("      POSTGRES_PASSWORD: \"${POSTGRES_PASSWORD:-flowsk}\"\n")
		b.WriteString("      POSTGRES_DB: \"${POSTGRES_DB:-flowsk}\"\n")
		b.WriteString("    volumes:\n")
		b.WriteString("      - postgres_data:/var/lib/postgresql/data\n")
		b.WriteString("    healthcheck:\n")
		b.WriteString("      test: [\"CMD-SHELL\", \"pg_isready -U ${POSTGRES_USER:-flowsk} -d ${POSTGRES_DB:-flowsk}\"]\n")
		b.WriteString("      interval: 5s\n")
		b.WriteString("      timeout: 3s\n")
		b.WriteString("      retries: 10\n")
		b.WriteString("      start_period: 5s\n")
		b.WriteString("    security_opt:\n")
		b.WriteString("      - no-new-privileges:true\n")
	}

	b.WriteString("\nvolumes:\n")
	b.WriteString("  flowsk_data:\n")
	fmt.Fprintf(&b, "    name: %s\n", flowskVolName)
	if norm.DBDriver == "postgres" {
		b.WriteString("  postgres_data:\n")
		fmt.Fprintf(&b, "    name: %s\n", pgVolName)
	}

	return b.String(), nil
}

type execCommandExecutor struct{}

func (execCommandExecutor) Run(ctx context.Context, dir string, env []string, name string, args ...string) (string, string, error) {
	if err := ctx.Err(); err != nil {
		return "", "", err
	}
	cmd := exec.CommandContext(ctx, name, args...) // #nosec G204 -- invokes fixed docker CLI commands with validated arguments
	if strings.TrimSpace(dir) != "" {
		cmd.Dir = filepath.Clean(dir)
	}
	if len(env) > 0 {
		cmd.Env = append(os.Environ(), env...)
	}
	var stdout, stderr bytes.Buffer
	cmd.Stdout = &stdout
	cmd.Stderr = &stderr
	err := cmd.Run()
	return stdout.String(), stderr.String(), err
}

type netPortChecker struct{}

func (netPortChecker) CheckPortFree(ctx context.Context, bindHost string, port int) error {
	host := strings.TrimSpace(bindHost)
	if host == "" || host == "0.0.0.0" || host == "::" || host == "::0" {
		host = DefaultBindHost
	}
	addr := net.JoinHostPort(host, strconv.Itoa(port))
	var lc net.ListenConfig
	ln, err := lc.Listen(ctx, "tcp", addr)
	if err != nil {
		return fmt.Errorf("host TCP port %s is unavailable or already in use: %w", addr, err)
	}
	_ = ln.Close()
	return nil
}

func (m *Manager) ensureDockerReady(ctx context.Context) error {
	_, stderr, err := m.exec.Run(ctx, "", nil, "docker", "info")
	if err != nil {
		if errors.Is(err, exec.ErrNotFound) {
			return fmt.Errorf("docker CLI not found in PATH (install Docker Desktop or Docker Engine first): %w", err)
		}
		return fmt.Errorf("docker daemon is unreachable (start Docker Desktop / dockerd first): %w%s", err, formatStderrSuffix(stderr))
	}
	return nil
}

func (m *Manager) resolveComposeDir(profile, override string) (string, error) {
	if trimmed := strings.TrimSpace(override); trimmed != "" {
		return filepath.Clean(trimmed), nil
	}
	home := m.flowskHome
	if home == "" {
		var err error
		home, err = defaultFlowskHome()
		if err != nil {
			return "", err
		}
	}
	return filepath.Join(home, "docker", profile), nil
}

func (m *Manager) resolveExistingComposeDir(profile, override string) (string, error) {
	if strings.TrimSpace(override) != "" {
		return validateExistingComposeDir(override)
	}
	if profile == "" {
		return "", errors.New("profile or compose directory is required")
	}
	dir, err := m.resolveComposeDir(profile, "")
	if err != nil {
		return "", err
	}
	return validateExistingComposeDir(dir)
}

func validateExistingComposeDir(composeDir string) (string, error) {
	trimmed := strings.TrimSpace(composeDir)
	if trimmed == "" {
		return "", errors.New("compose directory must not be empty")
	}
	cleanDir := filepath.Clean(trimmed)
	composeFile := filepath.Join(cleanDir, "docker-compose.yml")
	if _, err := os.Stat(composeFile); err != nil {
		if os.IsNotExist(err) {
			return "", fmt.Errorf("managed compose file not found at %q", composeFile)
		}
		return "", fmt.Errorf("inspect compose file %q: %w", composeFile, err)
	}
	return cleanDir, nil
}

func (m *Manager) resolveInstallTag(ctx context.Context, image, requestedTag string, localImage, dryRun bool) (string, error) {
	tag := strings.TrimSpace(requestedTag)
	if tag == "" {
		if localImage {
			return "local", nil
		}
		tags, err := m.registry.ListGHCRTags(ctx, image)
		if err != nil {
			if errors.Is(err, registry.ErrUnpublished) {
				return "", fmt.Errorf("no public Docker image is published at %s yet (publish a release or pass --local-image to use a local build): %w", image, err)
			}
			return "", fmt.Errorf("list GHCR tags for %s: %w", image, err)
		}
		for _, t := range tags {
			if t.Available && t.IsSemver && !t.IsPrerelease {
				return t.Tag, nil
			}
		}
		if len(tags) > 0 && strings.TrimSpace(tags[0].Tag) != "" {
			return strings.TrimSpace(tags[0].Tag), nil
		}
		return "latest", nil
	}

	cleanTag, err := validateDockerTag(tag)
	if err != nil {
		return "", err
	}
	if localImage || dryRun {
		return cleanTag, nil
	}

	info, err := m.registry.InspectGHCRTag(ctx, image, cleanTag)
	if err != nil {
		if errors.Is(err, registry.ErrUnpublished) {
			return "", fmt.Errorf("GHCR repository %s has no published image yet or tag %q is inaccessible (pass --local-image to use a local build): %w", image, cleanTag, err)
		}
		return "", fmt.Errorf("inspect GHCR tag %s:%s: %w", image, cleanTag, err)
	}
	if !info.Available {
		return "", fmt.Errorf("docker image %s:%s was not found in GHCR (run 'flowsk docker images' to inspect available tags or pass --local-image)", image, cleanTag)
	}
	return cleanTag, nil
}

func (m *Manager) pollHealthz(ctx context.Context, baseURL string) error {
	pollCtx, cancel := context.WithTimeout(ctx, m.pollTimeout)
	defer cancel()

	var lastErr error
	for {
		ok, err := m.probeHealthz(pollCtx, baseURL)
		if ok {
			return nil
		}
		if err != nil {
			lastErr = err
		}

		timer := time.NewTimer(m.pollInterval)
		select {
		case <-pollCtx.Done():
			timer.Stop()
			if lastErr != nil {
				return fmt.Errorf("timed out waiting for container %s/healthz: %w (last error: %v)", baseURL, pollCtx.Err(), lastErr)
			}
			return fmt.Errorf("timed out waiting for container %s/healthz: %w", baseURL, pollCtx.Err())
		case <-timer.C:
		}
	}
}

func (m *Manager) checkHealthzOnce(ctx context.Context, baseURL string) bool {
	probeCtx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()
	ok, _ := m.probeHealthz(probeCtx, strings.TrimRight(baseURL, "/"))
	return ok
}

func (m *Manager) probeHealthz(ctx context.Context, baseURL string) (bool, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/healthz", nil)
	if err != nil {
		return false, err
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return false, err
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()
	if resp.StatusCode == http.StatusOK {
		return true, nil
	}
	return false, fmt.Errorf("HTTP %d", resp.StatusCode)
}

type uiBootstrapPayload struct {
	InstanceID    string `json:"instanceId"`
	ServerVersion string `json:"serverVersion"`
}

func (m *Manager) fetchUIBootstrap(ctx context.Context, baseURL, authToken string) (uiBootstrapPayload, error) {
	probeCtx, cancel := context.WithTimeout(ctx, defaultHTTPTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(probeCtx, http.MethodGet, strings.TrimRight(baseURL, "/")+"/api/ui-config", nil)
	if err != nil {
		return uiBootstrapPayload{}, err
	}
	if tok := strings.TrimSpace(authToken); tok != "" {
		req.Header.Set("Authorization", "Bearer "+tok)
	}
	resp, err := m.httpClient.Do(req)
	if err != nil {
		return uiBootstrapPayload{}, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return uiBootstrapPayload{}, fmt.Errorf("GET /api/ui-config returned HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHTTPBodyBytes))
	if err != nil {
		return uiBootstrapPayload{}, err
	}
	var payload uiBootstrapPayload
	if err := json.Unmarshal(body, &payload); err != nil {
		return uiBootstrapPayload{}, err
	}
	payload.InstanceID = strings.TrimSpace(payload.InstanceID)
	payload.ServerVersion = strings.TrimSpace(payload.ServerVersion)
	return payload, nil
}

func normalizeInstallOptions(opts InstallOptions) (InstallOptions, error) {
	out := opts

	out.Profile = strings.TrimSpace(out.Profile)
	if out.Profile == "" {
		out.Profile = DefaultProfile
	}
	if err := config.ValidateProfileName(out.Profile); err != nil {
		return InstallOptions{}, err
	}

	if strings.TrimSpace(out.Image) == "" {
		out.Image = registry.DefaultGHCRImage
	}
	cleanImg, err := validateDockerImage(out.Image)
	if err != nil {
		return InstallOptions{}, err
	}
	out.Image = cleanImg

	if strings.TrimSpace(out.Tag) != "" {
		cleanTag, tagErr := validateDockerTag(out.Tag)
		if tagErr != nil {
			return InstallOptions{}, tagErr
		}
		out.Tag = cleanTag
	}

	if out.Port == 0 {
		out.Port = DefaultPort
	}
	if out.Port < 1 || out.Port > 65535 {
		return InstallOptions{}, fmt.Errorf("invalid port %d: must be between 1 and 65535", out.Port)
	}

	cleanHost, err := validateBindHost(out.BindHost)
	if err != nil {
		return InstallOptions{}, err
	}
	out.BindHost = cleanHost

	driver := strings.ToLower(strings.TrimSpace(out.DBDriver))
	if driver == "" {
		driver = DefaultDBDriver
	}
	if driver != "sqlite" && driver != "postgres" {
		return InstallOptions{}, fmt.Errorf("invalid db-driver %q: must be sqlite or postgres", out.DBDriver)
	}
	out.DBDriver = driver

	if containsControlChars(opts.AuthToken) {
		return InstallOptions{}, errors.New("auth-token must not contain control characters")
	}
	out.AuthToken = strings.TrimSpace(opts.AuthToken)

	if containsControlChars(opts.DefaultWorkspace) {
		return InstallOptions{}, fmt.Errorf("invalid default workspace %q", opts.DefaultWorkspace)
	}
	ws := strings.TrimSpace(out.DefaultWorkspace)
	if ws == "" {
		ws = DefaultWorkspace
	}
	if strings.ContainsAny(ws, " \t\r\n\"'$") {
		return InstallOptions{}, fmt.Errorf("invalid default workspace %q", opts.DefaultWorkspace)
	}
	out.DefaultWorkspace = ws

	return out, nil
}

func validateDockerImage(raw string) (string, error) {
	if containsControlChars(raw) {
		return "", fmt.Errorf("invalid docker image reference %q", raw)
	}
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		return "", errors.New("docker image reference must not be empty")
	}
	if containsControlOrWhitespace(trimmed) || strings.ContainsAny(trimmed, `"'`+"`"+`$#?\@`) || strings.Contains(trimmed, "..") {
		return "", fmt.Errorf("invalid docker image reference %q", raw)
	}
	if strings.Contains(trimmed, ":") {
		return "", fmt.Errorf("invalid docker image reference %q: specify the tag separately with --tag", raw)
	}
	return trimmed, nil
}

func validateDockerTag(raw string) (string, error) {
	if containsControlChars(raw) {
		return "", fmt.Errorf("invalid docker image tag %q", raw)
	}
	clean := strings.TrimSpace(raw)
	if clean == "" || clean == "." || clean == ".." || strings.Contains(clean, "..") ||
		containsControlOrWhitespace(clean) || strings.ContainsAny(clean, `/\:@$"'`+"`"+`#?`) {
		return "", fmt.Errorf("invalid docker image tag %q", raw)
	}
	return clean, nil
}

func validateBindHost(raw string) (string, error) {
	if containsControlChars(raw) {
		return "", fmt.Errorf("invalid bind-host %q", raw)
	}
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return DefaultBindHost, nil
	}
	if containsControlOrWhitespace(trimmed) || strings.ContainsAny(trimmed, `/\$"'`+"`"+`#?[]`) {
		return "", fmt.Errorf("invalid bind-host %q", raw)
	}
	if strings.Contains(trimmed, ":") && net.ParseIP(trimmed) == nil {
		return "", fmt.Errorf("invalid bind-host %q", raw)
	}
	return trimmed, nil
}

func containsControlChars(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func containsControlOrWhitespace(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] <= 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func stackPrefixForProfile(profile string) string {
	return "flowsk-" + profile
}

func volumeNameForProfile(profile, suffix string) string {
	return "flowsk_" + profile + "_" + suffix
}

func buildServerURL(bindHost string, port int) string {
	return "http://" + buildProbeHostPort(bindHost, port)
}

func buildProbeBaseURL(bindHost string, port int) string {
	return "http://" + buildProbeHostPort(bindHost, port)
}

func buildProbeHostPort(bindHost string, port int) string {
	host := strings.TrimSpace(bindHost)
	if host == "" || host == "0.0.0.0" || host == "::" || host == "::0" {
		host = DefaultBindHost
	}
	return net.JoinHostPort(host, strconv.Itoa(port))
}

func renderManagedEnv(opts InstallOptions, authToken, pgPassword string) string {
	uiVal := "true"
	if opts.DisableUI {
		uiVal = "false"
	}
	dsn := "/data/flowsk/flowsk.db"
	if opts.DBDriver == "postgres" {
		dsn = fmt.Sprintf("postgres://flowsk:%s@postgres:5432/flowsk?sslmode=disable", pgPassword)
	}

	var b strings.Builder
	fmt.Fprintf(&b, "# Managed by Flowsk (profile: %s)\n", opts.Profile)
	fmt.Fprintf(&b, "FLOWSK_STACK_PREFIX=%s\n", stackPrefixForProfile(opts.Profile))
	fmt.Fprintf(&b, "FLOWSK_IMAGE=%s\n", opts.Image)
	fmt.Fprintf(&b, "FLOWSK_TAG=%s\n", opts.Tag)
	fmt.Fprintf(&b, "FLOWSK_BIND_HOST=%s\n", opts.BindHost)
	fmt.Fprintf(&b, "FLOWSK_PORT=%d\n", opts.Port)
	fmt.Fprintf(&b, "FLOWSK_UI=%s\n", uiVal)
	fmt.Fprintf(&b, "FLOWSK_DEFAULT_WORKSPACE=%s\n", opts.DefaultWorkspace)
	fmt.Fprintf(&b, "FLOWSK_DB_DRIVER=%s\n", opts.DBDriver)
	fmt.Fprintf(&b, "FLOWSK_DB_DSN=%s\n", dsn)
	fmt.Fprintf(&b, "FLOWSK_AUTH_TOKEN=%s\n", authToken)
	b.WriteString("FLOWSK_DOCKER=true\n")
	if opts.DBDriver == "postgres" {
		b.WriteString("POSTGRES_USER=flowsk\n")
		fmt.Fprintf(&b, "POSTGRES_PASSWORD=%s\n", pgPassword)
		b.WriteString("POSTGRES_DB=flowsk\n")
	}
	return b.String()
}

func parseDotEnvBytes(data []byte) map[string]string {
	out := make(map[string]string)
	lines := strings.Split(strings.ReplaceAll(string(data), "\r\n", "\n"), "\n")
	for _, raw := range lines {
		trimmed := strings.TrimSpace(raw)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		k, v, ok := strings.Cut(trimmed, "=")
		if !ok {
			continue
		}
		key := strings.TrimSpace(k)
		val := strings.TrimSpace(v)
		if len(val) >= 2 && ((val[0] == '"' && val[len(val)-1] == '"') || (val[0] == '\'' && val[len(val)-1] == '\'')) {
			val = val[1 : len(val)-1]
		}
		if key != "" {
			out[key] = val
		}
	}
	return out
}

func upsertDotEnvBytes(existing []byte, updates map[string]string) []byte {
	seen := make(map[string]bool, len(updates))
	rawLines := strings.Split(strings.ReplaceAll(string(existing), "\r\n", "\n"), "\n")
	if len(rawLines) > 0 && rawLines[len(rawLines)-1] == "" {
		rawLines = rawLines[:len(rawLines)-1]
	}

	outLines := make([]string, 0, len(rawLines)+len(updates))
	for _, line := range rawLines {
		trimmed := strings.TrimSpace(line)
		if trimmed != "" && !strings.HasPrefix(trimmed, "#") {
			if k, _, ok := strings.Cut(trimmed, "="); ok {
				key := strings.TrimSpace(k)
				if newVal, match := updates[key]; match {
					outLines = append(outLines, key+"="+newVal)
					seen[key] = true
					continue
				}
			}
		}
		outLines = append(outLines, line)
	}

	missingKeys := make([]string, 0, len(updates))
	for k := range updates {
		if !seen[k] {
			missingKeys = append(missingKeys, k)
		}
	}
	slices.Sort(missingKeys)
	for _, k := range missingKeys {
		outLines = append(outLines, k+"="+updates[k])
	}

	if len(outLines) == 0 {
		return nil
	}
	return []byte(strings.Join(outLines, "\n") + "\n")
}

func extractFlowskImageFromCompose(data []byte) (string, string, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return "", "", fmt.Errorf("parse docker-compose.yml: %w", err)
	}
	imageNode, err := locateFlowskImageNode(&doc)
	if err != nil {
		return "", "", err
	}
	img, tag := splitImageTag(imageNode.Value)
	return img, tag, nil
}

func updateFlowskImageTagInCompose(data []byte, image, newTag string) ([]byte, error) {
	var doc yaml.Node
	if err := yaml.Unmarshal(data, &doc); err != nil {
		return nil, fmt.Errorf("parse docker-compose.yml: %w", err)
	}
	imageNode, err := locateFlowskImageNode(&doc)
	if err != nil {
		return nil, err
	}
	if image == "" {
		existingImg, _ := splitImageTag(imageNode.Value)
		image = existingImg
	}
	if image == "" {
		image = registry.DefaultGHCRImage
	}
	imageNode.Value = image + ":" + newTag
	imageNode.Style = 0

	var buf bytes.Buffer
	enc := yaml.NewEncoder(&buf)
	enc.SetIndent(2)
	if err := enc.Encode(&doc); err != nil {
		_ = enc.Close()
		return nil, fmt.Errorf("encode updated docker-compose.yml: %w", err)
	}
	if err := enc.Close(); err != nil {
		return nil, fmt.Errorf("finalize docker-compose.yml encoder: %w", err)
	}
	return buf.Bytes(), nil
}

func locateFlowskImageNode(doc *yaml.Node) (*yaml.Node, error) {
	if doc == nil || len(doc.Content) == 0 {
		return nil, errors.New("docker-compose.yml is empty")
	}
	root := doc.Content[0]
	servicesNode := lookupYAMLMapValue(root, "services")
	if servicesNode == nil {
		return nil, errors.New("docker-compose.yml missing top-level 'services' mapping")
	}
	flowskNode := lookupYAMLMapValue(servicesNode, "flowsk")
	if flowskNode == nil {
		return nil, errors.New("docker-compose.yml missing 'services.flowsk' service")
	}
	imageNode := lookupYAMLMapValue(flowskNode, "image")
	if imageNode == nil || imageNode.Kind != yaml.ScalarNode {
		return nil, errors.New("docker-compose.yml missing 'services.flowsk.image'")
	}
	return imageNode, nil
}

func lookupYAMLMapValue(mapping *yaml.Node, key string) *yaml.Node {
	if mapping == nil || mapping.Kind != yaml.MappingNode {
		return nil
	}
	for i := 0; i+1 < len(mapping.Content); i += 2 {
		if mapping.Content[i].Value == key {
			return mapping.Content[i+1]
		}
	}
	return nil
}

func splitImageTag(raw string) (string, string) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return "", ""
	}
	lastSlash := strings.LastIndexByte(trimmed, '/')
	lastColon := strings.LastIndexByte(trimmed, ':')
	if lastColon > lastSlash {
		return trimmed[:lastColon], trimmed[lastColon+1:]
	}
	return trimmed, ""
}

func (m *Manager) inspectComposePS(ctx context.Context, composeDir string) (composePSEntry, bool, error) {
	stdout, stderr, psErr := m.exec.Run(ctx, composeDir, nil, "docker", "compose", "ps", "-a", "--format", "json")
	if psErr != nil {
		return composePSEntry{}, false, fmt.Errorf("docker compose ps failed: %w%s", psErr, formatStderrSuffix(stderr))
	}
	entry, ok := parseComposePSJSON(stdout)
	return entry, ok, nil
}

type composePSEntry struct {
	Name    string `json:"Name"`
	Service string `json:"Service"`
	State   string `json:"State"`
	Health  string `json:"Health"`
	Image   string `json:"Image"`
}

func parseComposePSJSON(raw string) (composePSEntry, bool) {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return composePSEntry{}, false
	}

	var entries []composePSEntry
	if strings.HasPrefix(trimmed, "[") {
		if err := json.Unmarshal([]byte(trimmed), &entries); err == nil {
			return selectFlowskComposeEntry(entries)
		}
	}

	for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		var item composePSEntry
		if err := json.Unmarshal([]byte(line), &item); err == nil {
			entries = append(entries, item)
		}
	}
	return selectFlowskComposeEntry(entries)
}

func selectFlowskComposeEntry(entries []composePSEntry) (composePSEntry, bool) {
	if len(entries) == 0 {
		return composePSEntry{}, false
	}
	for _, e := range entries {
		if strings.EqualFold(strings.TrimSpace(e.Service), "flowsk") {
			return e, true
		}
	}
	return entries[0], true
}

func parseSnapshotIDFromOutput(stdout string) string {
	trimmed := strings.TrimSpace(stdout)
	if trimmed == "" {
		return ""
	}

	if strings.HasPrefix(trimmed, "{") {
		var js struct {
			ID string `json:"id"`
		}
		if err := json.Unmarshal([]byte(trimmed), &js); err == nil && strings.TrimSpace(js.ID) != "" {
			return strings.TrimSpace(js.ID)
		}
	}

	for _, line := range strings.Split(strings.ReplaceAll(trimmed, "\r\n", "\n"), "\n") {
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if strings.HasPrefix(line, "Snapshot:") {
			return strings.TrimSpace(strings.TrimPrefix(line, "Snapshot:"))
		}
		fields := strings.Fields(line)
		if len(fields) >= 2 && fields[0] == "snapshot" {
			return fields[1]
		}
	}

	fields := strings.Fields(trimmed)
	if len(fields) == 1 {
		return fields[0]
	}
	return ""
}

func generateHexSecret(numBytes int) (string, error) {
	buf := make([]byte, numBytes)
	if _, err := rand.Read(buf); err != nil {
		return "", err
	}
	return hex.EncodeToString(buf), nil
}

func defaultFlowskHome() (string, error) {
	if fh := strings.TrimSpace(os.Getenv("FLOWSK_HOME")); fh != "" {
		return filepath.Clean(fh), nil
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return "", fmt.Errorf("resolve user home directory: %w", err)
	}
	return filepath.Join(home, ".flowsk"), nil
}

func ensureDir0700(dir string) error {
	cleanDir := filepath.Clean(dir)
	if err := os.MkdirAll(cleanDir, 0o700); err != nil {
		return fmt.Errorf("create directory %q: %w", cleanDir, err)
	}
	if err := os.Chmod(cleanDir, 0o700); err != nil {
		return fmt.Errorf("chmod directory %q: %w", cleanDir, err)
	}
	return nil
}

func writeSecureFile(targetPath string, content []byte) error {
	cleanPath := filepath.Clean(targetPath)
	dir := filepath.Dir(cleanPath)
	if err := ensureDir0700(dir); err != nil {
		return err
	}

	tmp, err := os.CreateTemp(dir, ".flowsk-docker-*")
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

func formatStderrSuffix(stderr string) string {
	trimmed := strings.TrimSpace(stderr)
	if trimmed == "" {
		return ""
	}
	return " (" + trimmed + ")"
}
