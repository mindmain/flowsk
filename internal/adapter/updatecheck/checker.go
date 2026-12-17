// Package updatecheck runs a non-blocking startup and periodic GitHub Release
// auto-checker for the Flowsk Web UI server, exposing thread-safe release
// metadata and environment-aware upgrade commands without violating strict browser
// Content-Security-Policy (`connect-src 'self'`) rules.
package updatecheck

import (
	"context"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mindmain/flowsk/internal/adapter/registry"
	"github.com/mindmain/flowsk/internal/version"
)

const (
	// DeploymentModeLocal indicates Flowsk is running directly on a host OS.
	DeploymentModeLocal = "local"

	// DeploymentModeDocker indicates Flowsk is running inside a Docker container.
	DeploymentModeDocker = "docker"

	// DefaultInterval is the default cadence between background release checks.
	DefaultInterval = time.Hour

	// MinInterval is the minimum production polling interval enforced for background checks.
	MinInterval = time.Minute

	// DefaultTimeout bounds each outbound GitHub release lookup.
	DefaultTimeout = 5 * time.Second
)

// ReleaseFetcher abstracts GitHub Release discovery for Checker (satisfied by *registry.Client).
type ReleaseFetcher interface {
	// FetchLatestGitHubRelease fetches the latest published release metadata for repo.
	FetchLatestGitHubRelease(ctx context.Context, repo string) (registry.ReleaseInfo, error)
}

var _ ReleaseFetcher = (*registry.Client)(nil)

// UpdateStatus captures the latest cached release check state served by `GET /api/ui-update`.
type UpdateStatus struct {
	// CurrentVersion is the normalized semantic version of the running Flowsk binary.
	CurrentVersion string `json:"currentVersion"`

	// LatestVersion is the latest published GitHub release tag, when discovered.
	LatestVersion string `json:"latestVersion,omitempty"`

	// UpdateAvailable reports whether LatestVersion is strictly newer than CurrentVersion.
	UpdateAvailable bool `json:"updateAvailable"`

	// ReleaseURL is the browser URL for viewing the latest release notes on GitHub.
	ReleaseURL string `json:"releaseUrl,omitempty"`

	// DeploymentMode identifies whether the server runs in "local" or "docker" mode.
	DeploymentMode string `json:"deploymentMode"`

	// UpgradeCommands lists copyable CLI/Docker upgrade commands when an update is available.
	UpgradeCommands []string `json:"upgradeCommands,omitempty"`

	// CheckedAt is the UTC RFC3339 timestamp of the most recent check attempt.
	CheckedAt string `json:"checkedAt,omitempty"`

	// LastError records the most recent transient check failure without discarding cached release info.
	LastError string `json:"lastError,omitempty"`

	// Disabled reports whether periodic update checking is disabled by configuration.
	Disabled bool `json:"disabled,omitempty"`
}

// Config configures a background release UpdateStatus Checker.
type Config struct {
	// Repo is the GitHub `owner/name` slug to inspect (defaults to version.DefaultGitHubRepo).
	Repo string

	// CurrentVersion overrides the running binary version tag (defaults to version.NormalizedTag()).
	CurrentVersion string

	// Interval configures how frequently Start polls for updates (defaults to DefaultInterval).
	Interval time.Duration

	// MinIntervalOverride optionally overrides MinInterval for fast deterministic unit tests.
	MinIntervalOverride time.Duration

	// Disabled disables background polling and network checks when true.
	Disabled bool

	// Timeout bounds each FetchLatestGitHubRelease request (defaults to DefaultTimeout).
	Timeout time.Duration

	// Fetcher performs release metadata lookups (defaults to registry.NewClient).
	Fetcher ReleaseFetcher

	// DeploymentMode overrides automatic local/docker detection when non-empty.
	DeploymentMode string

	// OnUpdateAvailable is invoked outside the internal lock when a check discovers a newly available update version.
	OnUpdateAvailable func(UpdateStatus)
}

// ConfigFromEnv builds a Checker Config from environment variables:
//   - `FLOWSK_GITHUB_REPO`: optional `owner/name` repository override
//   - `FLOWSK_UPDATE_CHECK_INTERVAL`: duration clamped to >= MinInterval (1m)
//   - `FLOWSK_DISABLE_UPDATE_CHECK`: disables checks when "true"
func ConfigFromEnv() Config {
	repo := strings.TrimSpace(os.Getenv("FLOWSK_GITHUB_REPO"))
	if repo == "" {
		repo = version.DefaultGitHubRepo
	}

	interval := DefaultInterval
	if rawInterval := strings.TrimSpace(os.Getenv("FLOWSK_UPDATE_CHECK_INTERVAL")); rawInterval != "" {
		if parsed, err := time.ParseDuration(rawInterval); err == nil && parsed > 0 {
			if parsed < MinInterval {
				parsed = MinInterval
			}
			interval = parsed
		}
	}

	disabled, _ := strconv.ParseBool(strings.TrimSpace(os.Getenv("FLOWSK_DISABLE_UPDATE_CHECK")))

	return Config{
		Repo:           repo,
		CurrentVersion: version.NormalizedTag(),
		Interval:       interval,
		Disabled:       disabled,
		Timeout:        DefaultTimeout,
		DeploymentMode: DetectDeploymentMode(),
	}
}

// DetectDeploymentMode reports DeploymentModeDocker when `FLOWSK_DOCKER=true` or
// `/.dockerenv` exists on disk, and DeploymentModeLocal otherwise.
func DetectDeploymentMode() string {
	return detectDeploymentMode(os.Getenv, os.Stat)
}

func detectDeploymentMode(getenv func(string) string, statFn func(string) (os.FileInfo, error)) string {
	if enabled, err := strconv.ParseBool(strings.TrimSpace(getenv("FLOWSK_DOCKER"))); err == nil && enabled {
		return DeploymentModeDocker
	}
	if _, err := statFn("/.dockerenv"); err == nil {
		return DeploymentModeDocker
	}
	return DeploymentModeLocal
}

// BuildUpgradeCommands returns environment-appropriate upgrade commands for mode
// (`local` or `docker`), repository slug, and latest release tag.
func BuildUpgradeCommands(mode, repo, latestTag string) []string {
	if strings.EqualFold(strings.TrimSpace(mode), DeploymentModeDocker) {
		return []string{
			"flowsk update --docker",
			"docker compose pull && docker compose up -d",
		}
	}

	cleanRepo := strings.Trim(strings.TrimSpace(repo), "/")
	if cleanRepo == "" {
		cleanRepo = version.DefaultGitHubRepo
	}
	cleanTag := strings.TrimSpace(latestTag)
	if cleanTag == "" {
		cleanTag = "latest"
	}
	return []string{
		"flowsk update",
		fmt.Sprintf("go install github.com/%s/cmd/flowsk@%s", cleanRepo, cleanTag),
	}
}

// Checker executes bounded startup and periodic GitHub Release checks and exposes
// a thread-safe snapshot of the latest UpdateStatus.
type Checker struct {
	repo              string
	currentVersion    string
	interval          time.Duration
	timeout           time.Duration
	disabled          bool
	deploymentMode    string
	fetcher           ReleaseFetcher
	onUpdateAvailable func(UpdateStatus)

	startOnce sync.Once
	wg        sync.WaitGroup
	checkMu   sync.Mutex

	mu     sync.RWMutex
	status UpdateStatus
}

// NewChecker constructs a Checker with safe defaults applied to any unset Config fields.
func NewChecker(cfg Config) *Checker {
	repo := strings.Trim(strings.TrimSpace(cfg.Repo), "/")
	if repo == "" {
		repo = version.DefaultGitHubRepo
	}

	currentVersion := strings.TrimSpace(cfg.CurrentVersion)
	if currentVersion == "" {
		currentVersion = version.NormalizedTag()
	}

	mode := normalizeDeploymentMode(cfg.DeploymentMode)
	if mode == "" {
		mode = DetectDeploymentMode()
	}

	timeout := cfg.Timeout
	if timeout <= 0 {
		timeout = DefaultTimeout
	}

	minInt := MinInterval
	if cfg.MinIntervalOverride > 0 {
		minInt = cfg.MinIntervalOverride
	}

	interval := cfg.Interval
	if interval <= 0 {
		interval = DefaultInterval
	}
	if interval < minInt {
		interval = minInt
	}

	fetcher := cfg.Fetcher
	if fetcher == nil {
		fetcher = registry.NewClient(registry.Config{Timeout: timeout})
	}

	return &Checker{
		repo:              repo,
		currentVersion:    currentVersion,
		interval:          interval,
		timeout:           timeout,
		disabled:          cfg.Disabled,
		deploymentMode:    mode,
		fetcher:           fetcher,
		onUpdateAvailable: cfg.OnUpdateAvailable,
		status: UpdateStatus{
			CurrentVersion: currentVersion,
			DeploymentMode: mode,
			Disabled:       cfg.Disabled,
		},
	}
}

// Start launches the background update checker goroutine once (idempotent via sync.Once).
// It runs an immediate CheckOnce on startup, then polls on the configured Interval until
// ctx is canceled. When Disabled is true, Start returns immediately without spawning work.
func (c *Checker) Start(ctx context.Context) {
	if ctx == nil {
		ctx = context.Background()
	}
	c.startOnce.Do(func() {
		if c.disabled || ctx.Err() != nil {
			return
		}
		c.wg.Add(1)
		go func() {
			defer c.wg.Done()
			c.CheckOnce(ctx)

			ticker := time.NewTicker(c.interval)
			defer ticker.Stop()

			for {
				select {
				case <-ctx.Done():
					return
				case <-ticker.C:
					c.CheckOnce(ctx)
				}
			}
		}()
	})
}

// Wait blocks until the background checker goroutine started by Start exits after
// context cancellation.
func (c *Checker) Wait() {
	c.wg.Wait()
}

// CheckOnce performs one bounded release check, updates the cached UpdateStatus, and
// returns a defensive copy of the resulting snapshot. Errors never clear prior valid
// LatestVersion or UpdateAvailable state.
func (c *Checker) CheckOnce(ctx context.Context) UpdateStatus {
	if c.disabled {
		return c.Status()
	}
	if ctx == nil {
		ctx = context.Background()
	}

	c.checkMu.Lock()
	defer c.checkMu.Unlock()

	checkCtx, cancel := context.WithTimeout(ctx, c.timeout)
	defer cancel()

	info, err := c.fetcher.FetchLatestGitHubRelease(checkCtx, c.repo)
	checkedAt := time.Now().UTC().Format(time.RFC3339)

	if err != nil {
		c.mu.Lock()
		c.status.CheckedAt = checkedAt
		c.status.LastError = err.Error()
		snapshot := cloneUpdateStatus(c.status)
		c.mu.Unlock()
		return snapshot
	}

	latestTag := strings.TrimSpace(info.TagName)
	releaseURL := strings.TrimSpace(info.HTMLURL)
	if releaseURL == "" && latestTag != "" {
		releaseURL = fmt.Sprintf("https://github.com/%s/releases/tag/%s", c.repo, latestTag)
	}

	cmpVal, ok := version.CompareSemver(c.currentVersion, latestTag)
	updateAvailable := !info.Draft && ok && cmpVal < 0

	var upgradeCommands []string
	if updateAvailable {
		upgradeCommands = BuildUpgradeCommands(c.deploymentMode, c.repo, latestTag)
	}

	var notifyCallback func(UpdateStatus)
	var snapshot UpdateStatus

	c.mu.Lock()
	prevAvailable := c.status.UpdateAvailable
	prevLatest := c.status.LatestVersion

	c.status.LatestVersion = latestTag
	c.status.UpdateAvailable = updateAvailable
	c.status.ReleaseURL = releaseURL
	c.status.UpgradeCommands = upgradeCommands
	c.status.CheckedAt = checkedAt
	c.status.LastError = ""

	snapshot = cloneUpdateStatus(c.status)
	if updateAvailable && c.onUpdateAvailable != nil && (!prevAvailable || prevLatest != latestTag) {
		notifyCallback = c.onUpdateAvailable
	}
	c.mu.Unlock()

	if notifyCallback != nil {
		notifyCallback(cloneUpdateStatus(snapshot))
	}

	return snapshot
}

// Status returns a thread-safe defensive copy of the current cached UpdateStatus.
func (c *Checker) Status() UpdateStatus {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return cloneUpdateStatus(c.status)
}

func cloneUpdateStatus(in UpdateStatus) UpdateStatus {
	out := in
	if in.UpgradeCommands != nil {
		out.UpgradeCommands = slices.Clone(in.UpgradeCommands)
	}
	return out
}

func normalizeDeploymentMode(raw string) string {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case DeploymentModeDocker:
		return DeploymentModeDocker
	case DeploymentModeLocal:
		return DeploymentModeLocal
	default:
		return ""
	}
}
