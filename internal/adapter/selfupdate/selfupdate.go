// Package selfupdate implements SHA-256-verified self-updating of the Flowsk CLI
// executable from public GitHub Releases (`github.com/mindmain/flowsk`).
//
// Security & Reliability Invariants:
//   - Container Runtime Guard: Refuses binary self-replacement when running
//     inside a Docker container (`/.dockerenv` or `FLOWSK_DOCKER=true`),
//     directing the operator to run `flowsk update --docker` on the host.
//   - Mandatory Integrity Gate: Downloads the GoReleaser `checksums.txt` manifest
//     and archive bytes within strict size limits (`MaxArchiveDownloadBytes`),
//     then enforces constant-time SHA-256 verification (`VerifyArchiveSHA256`)
//     BEFORE opening or extracting any archive stream.
//   - Hardened Extraction: Rejects path traversal (`..`), absolute/backslash/drive
//     paths, symlinks, hardlinks, special device nodes, and oversized entries
//     exceeding `MaxBinaryExtractBytes` via `io.LimitReader`.
//   - Atomic Replacement: Stages the verified executable in the target binary's
//     parent directory with `0755` permissions and `fsync`, then performs an
//     atomic swap (direct rename on Unix; `.old` backup swap on Windows) without
//     corrupting the running binary on permission or read-only errors.
package selfupdate

import (
	"archive/tar"
	"archive/zip"
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"syscall"
	"time"

	"github.com/mindmain/flowsk/internal/adapter/registry"
	"github.com/mindmain/flowsk/internal/version"
)

const (
	// MaxArchiveDownloadBytes bounds the maximum downloaded release archive size (128 MiB).
	MaxArchiveDownloadBytes = 128 << 20

	// MaxBinaryExtractBytes bounds the maximum decompressed executable size extracted from an archive (256 MiB).
	MaxBinaryExtractBytes = 256 << 20

	defaultDownloadTimeout = 2 * time.Minute
)

// ErrContainerUnsupported indicates that binary self-update was invoked inside
// a container runtime where the host must upgrade via `flowsk update --docker`.
var ErrContainerUnsupported = errors.New("binary self-update is disabled inside a container; run 'flowsk update --docker' on the host instead")

// Config configures a Flowsk binary self-Updater with optional overrides for
// testing, target platform selection, and container detection.
type Config struct {
	// HTTPClient overrides the HTTP client used for GitHub API, checksums, and archive downloads.
	HTTPClient *http.Client

	// GitHubAPIBase overrides the GitHub REST API base URL (defaults to registry.DefaultGitHubAPIBase).
	GitHubAPIBase string

	// UserAgent overrides the User-Agent HTTP header sent on outbound requests.
	UserAgent string

	// Timeout bounds outbound HTTP metadata and download requests when HTTPClient is nil.
	Timeout time.Duration

	// InContainer overrides automatic container detection when non-nil (useful for tests).
	InContainer *bool

	// GOOS overrides runtime.GOOS for release archive matching and extraction when non-empty.
	GOOS string

	// GOARCH overrides runtime.GOARCH for release archive matching when non-empty.
	GOARCH string

	// CurrentVersion overrides version.NormalizedTag() for version comparisons when non-empty.
	CurrentVersion string
}

// Updater checks GitHub Releases, verifies archive SHA-256 digests against
// `checksums.txt`, extracts the platform executable safely, and atomically
// replaces the local `flowsk` binary.
type Updater struct {
	regClient      *registry.Client
	downloadClient *http.Client
	userAgent      string
	inContainer    *bool
	goos           string
	goarch         string
	currentVersion string
}

// ApplyInput carries parameters for executing a Flowsk CLI binary self-update.
type ApplyInput struct {
	// Repo is the GitHub `owner/name` slug to inspect (defaults to version.DefaultGitHubRepo).
	Repo string `json:"repo,omitempty"`

	// TargetVersion optionally pins a specific release tag (e.g., "v1.2.0"); empty targets latest release.
	TargetVersion string `json:"target_version,omitempty"`

	// ExecPath overrides the executable path to replace (defaults to os.Executable() with symlinks resolved).
	ExecPath string `json:"exec_path,omitempty"`

	// CurrentVersion optionally overrides the running version tag used for semver comparison.
	CurrentVersion string `json:"current_version,omitempty"`

	// Force reinstalls the target release binary even when CurrentVersion matches or is ahead.
	Force bool `json:"force,omitempty"`

	// GOOS optionally overrides runtime.GOOS for release archive selection.
	GOOS string `json:"goos,omitempty"`

	// GOARCH optionally overrides runtime.GOARCH for release archive selection.
	GOARCH string `json:"goarch,omitempty"`

	// InContainer optionally overrides container runtime detection for this Apply call.
	InContainer *bool `json:"in_container,omitempty"`
}

// ApplyResult summarizes the outcome of a binary self-update attempt.
type ApplyResult struct {
	// Repo is the canonical GitHub `owner/name` repository inspected.
	Repo string `json:"repo"`

	// ExecPath is the resolved local executable path inspected or replaced.
	ExecPath string `json:"exec_path,omitempty"`

	// CurrentVersion is the normalized running semantic version tag prior to updating.
	CurrentVersion string `json:"current_version"`

	// LatestVersion is the normalized release tag discovered on GitHub, if published.
	LatestVersion string `json:"latest_version,omitempty"`

	// Status is "updated", "up_to_date", "ahead", or "unpublished".
	Status string `json:"status"`

	// UpdateAvailable reports whether LatestVersion is newer than CurrentVersion.
	UpdateAvailable bool `json:"update_available"`

	// Updated reports whether the executable binary on disk was replaced.
	Updated bool `json:"updated"`

	// ArchiveName is the verified GoReleaser archive filename when Updated is true.
	ArchiveName string `json:"archive_name,omitempty"`

	// SHA256 is the verified lowercase 64-character hex SHA-256 digest of the archive.
	SHA256 string `json:"sha256,omitempty"`

	// ReleaseURL is the browser URL of the GitHub Release page, when available.
	ReleaseURL string `json:"release_url,omitempty"`

	// PublishedAt is the UTC RFC3339 release publication timestamp, when available.
	PublishedAt string `json:"published_at,omitempty"`

	// Message provides a human-readable summary of the self-update outcome.
	Message string `json:"message"`
}

// NewUpdater constructs an Updater with safe defaults applied for any unset Config fields.
func NewUpdater(cfg Config) *Updater {
	userAgent := strings.TrimSpace(cfg.UserAgent)
	if userAgent == "" {
		userAgent = "flowsk-selfupdate/" + version.NormalizedTag()
	}

	regClient := registry.NewClient(registry.Config{
		HTTPClient:    cfg.HTTPClient,
		GitHubAPIBase: cfg.GitHubAPIBase,
		UserAgent:     userAgent,
		Timeout:       cfg.Timeout,
	})

	downloadClient := cfg.HTTPClient
	if downloadClient == nil {
		dlTimeout := cfg.Timeout
		if dlTimeout <= 0 {
			dlTimeout = defaultDownloadTimeout
		}
		downloadClient = &http.Client{Timeout: dlTimeout}
	}

	return &Updater{
		regClient:      regClient,
		downloadClient: downloadClient,
		userAgent:      userAgent,
		inContainer:    cfg.InContainer,
		goos:           strings.TrimSpace(cfg.GOOS),
		goarch:         strings.TrimSpace(cfg.GOARCH),
		currentVersion: strings.TrimSpace(cfg.CurrentVersion),
	}
}

// IsRunningInContainer reports whether the current process appears to execute
// inside a Docker/OCI container (`/.dockerenv` exists or `FLOWSK_DOCKER=true`).
func IsRunningInContainer() bool {
	if _, err := os.Stat("/.dockerenv"); err == nil {
		return true
	}
	return strings.EqualFold(strings.TrimSpace(os.Getenv("FLOWSK_DOCKER")), "true")
}

// VerifyArchiveSHA256 validates that expectedHex is a 64-character hex SHA-256
// digest and performs a constant-time comparison against the SHA-256 sum of
// archiveBytes. Always call this before extracting any archive bytes.
func VerifyArchiveSHA256(archiveBytes []byte, expectedHex string) error {
	cleanExpected := strings.ToLower(strings.TrimSpace(expectedHex))
	if len(cleanExpected) != 64 {
		return fmt.Errorf("invalid expected SHA-256 digest length (%d): expected 64 hex characters", len(cleanExpected))
	}
	if _, err := hex.DecodeString(cleanExpected); err != nil {
		return fmt.Errorf("invalid expected SHA-256 hex digest: %w", err)
	}

	sum := sha256.Sum256(archiveBytes)
	actualHex := hex.EncodeToString(sum[:])
	if subtle.ConstantTimeCompare([]byte(actualHex), []byte(cleanExpected)) != 1 {
		return fmt.Errorf("archive SHA-256 verification failed: got %s, expected %s", actualHex, cleanExpected)
	}
	return nil
}

// ExtractBinaryFromTarGz safely scans a gzipped tar archive and extracts the
// regular file matching base name binaryName (e.g., "flowsk"), rejecting path
// traversal, absolute paths, symlinks/hardlinks, special device entries, and
// payloads exceeding MaxBinaryExtractBytes.
func ExtractBinaryFromTarGz(archiveBytes []byte, binaryName string) ([]byte, error) {
	cleanBinary, err := validateExtractBinaryName(binaryName)
	if err != nil {
		return nil, err
	}

	gzr, err := gzip.NewReader(bytes.NewReader(archiveBytes))
	if err != nil {
		return nil, fmt.Errorf("open gzip stream: %w", err)
	}
	defer func() { _ = gzr.Close() }()

	tr := tar.NewReader(gzr)
	var (
		extracted []byte
		found     bool
	)

	for {
		hdr, nextErr := tr.Next()
		if errors.Is(nextErr, io.EOF) {
			break
		}
		if nextErr != nil {
			return nil, fmt.Errorf("read tar entry: %w", nextErr)
		}

		cleanEntry, pathErr := validateArchiveEntryPath(hdr.Name)
		if pathErr != nil {
			return nil, fmt.Errorf("tar.gz entry rejected: %w", pathErr)
		}

		switch hdr.Typeflag {
		case tar.TypeSymlink, tar.TypeLink:
			return nil, fmt.Errorf("refusing symlink or hardlink entry %q in tar.gz archive", hdr.Name)
		case tar.TypeChar, tar.TypeBlock, tar.TypeFifo:
			return nil, fmt.Errorf("refusing special device entry %q in tar.gz archive", hdr.Name)
		case tar.TypeDir:
			continue
		case tar.TypeReg:
		default:
			continue
		}

		if hdr.Size < 0 || hdr.Size > MaxBinaryExtractBytes {
			return nil, fmt.Errorf("tar entry %q exceeds maximum extract limit (%d bytes)", hdr.Name, MaxBinaryExtractBytes)
		}

		if path.Base(cleanEntry) != cleanBinary {
			continue
		}
		if found {
			return nil, fmt.Errorf("duplicate binary %q found in tar.gz archive", cleanBinary)
		}

		data, readErr := readBoundedAll(tr, MaxBinaryExtractBytes)
		if readErr != nil {
			return nil, fmt.Errorf("extract %q from tar.gz archive: %w", hdr.Name, readErr)
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("extracted binary %q in tar.gz archive is empty", hdr.Name)
		}
		extracted = data
		found = true
	}

	if !found {
		return nil, fmt.Errorf("binary %q not found in tar.gz archive", cleanBinary)
	}
	return extracted, nil
}

// ExtractBinaryFromZip safely scans a zip archive and extracts the regular file
// matching base name binaryName (e.g., "flowsk.exe"), rejecting path traversal,
// absolute paths, symlink entries, and payloads exceeding MaxBinaryExtractBytes.
func ExtractBinaryFromZip(archiveBytes []byte, binaryName string) ([]byte, error) {
	cleanBinary, err := validateExtractBinaryName(binaryName)
	if err != nil {
		return nil, err
	}

	zr, err := zip.NewReader(bytes.NewReader(archiveBytes), int64(len(archiveBytes)))
	if err != nil {
		return nil, fmt.Errorf("open zip archive: %w", err)
	}

	var (
		extracted []byte
		found     bool
	)

	for _, f := range zr.File {
		cleanEntry, pathErr := validateArchiveEntryPath(f.Name)
		if pathErr != nil {
			return nil, fmt.Errorf("zip entry rejected: %w", pathErr)
		}
		if f.Mode()&os.ModeSymlink != 0 {
			return nil, fmt.Errorf("refusing symlink entry %q in zip archive", f.Name)
		}
		if f.FileInfo().IsDir() {
			continue
		}
		if f.UncompressedSize64 > uint64(MaxBinaryExtractBytes) {
			return nil, fmt.Errorf("zip entry %q exceeds maximum extract limit (%d bytes)", f.Name, MaxBinaryExtractBytes)
		}
		if path.Base(cleanEntry) != cleanBinary {
			continue
		}
		if found {
			return nil, fmt.Errorf("duplicate binary %q found in zip archive", cleanBinary)
		}

		rc, openErr := f.Open()
		if openErr != nil {
			return nil, fmt.Errorf("open zip entry %q: %w", f.Name, openErr)
		}
		data, readErr := readBoundedAll(rc, MaxBinaryExtractBytes)
		_ = rc.Close()
		if readErr != nil {
			return nil, fmt.Errorf("extract %q from zip archive: %w", f.Name, readErr)
		}
		if len(data) == 0 {
			return nil, fmt.Errorf("extracted binary %q in zip archive is empty", f.Name)
		}
		extracted = data
		found = true
	}

	if !found {
		return nil, fmt.Errorf("binary %q not found in zip archive", cleanBinary)
	}
	return extracted, nil
}

// ReplaceExecutableAtomic stages newBinary into a temporary file inside
// filepath.Dir(execPath) with 0755 permissions, calls fsync and close, and
// atomically replaces execPath (using a `.old` rename dance on Windows and an
// atomic os.Rename on Unix) while preserving the existing binary on failure.
func ReplaceExecutableAtomic(execPath string, newBinary []byte) error {
	cleanExec := strings.TrimSpace(execPath)
	if cleanExec == "" {
		return errors.New("executable path must not be empty")
	}
	if len(newBinary) == 0 {
		return errors.New("replacement binary payload must not be empty")
	}
	cleanExec = filepath.Clean(cleanExec)
	if fi, lerr := os.Lstat(cleanExec); lerr == nil && fi.Mode()&os.ModeSymlink != 0 {
		if resolved, evalErr := filepath.EvalSymlinks(cleanExec); evalErr == nil {
			cleanExec = filepath.Clean(resolved)
		}
	}

	dir := filepath.Dir(cleanExec)
	tmpFile, err := os.CreateTemp(dir, ".flowsk-update-*")
	if err != nil {
		return wrapReplacePermissionError(cleanExec, err)
	}
	stagedPath := tmpFile.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(stagedPath)
		}
	}()

	if err := tmpFile.Chmod(0o755); err != nil {
		_ = tmpFile.Close()
		return wrapReplacePermissionError(cleanExec, fmt.Errorf("chmod staged binary: %w", err))
	}
	if _, err := tmpFile.Write(newBinary); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("write staged binary %q: %w", stagedPath, err)
	}
	if err := tmpFile.Sync(); err != nil {
		_ = tmpFile.Close()
		return fmt.Errorf("sync staged binary %q: %w", stagedPath, err)
	}
	if err := tmpFile.Close(); err != nil {
		return fmt.Errorf("close staged binary %q: %w", stagedPath, err)
	}

	if runtime.GOOS == "windows" {
		oldPath := cleanExec + ".old"
		_ = os.Remove(oldPath)

		_, statErr := os.Stat(cleanExec)
		switch {
		case statErr == nil:
			if err := os.Rename(cleanExec, oldPath); err != nil {
				return wrapReplacePermissionError(cleanExec, err)
			}
			if err := os.Rename(stagedPath, cleanExec); err != nil {
				_ = os.Rename(oldPath, cleanExec)
				return wrapReplacePermissionError(cleanExec, err)
			}
		case os.IsNotExist(statErr):
			if err := os.Rename(stagedPath, cleanExec); err != nil {
				return wrapReplacePermissionError(cleanExec, err)
			}
		default:
			return wrapReplacePermissionError(cleanExec, statErr)
		}
		cleanup = false
		return nil
	}

	if err := os.Rename(stagedPath, cleanExec); err != nil {
		return wrapReplacePermissionError(cleanExec, err)
	}
	cleanup = false
	return nil
}

// Apply checks GitHub Releases for a newer (or pinned TargetVersion) Flowsk
// release, downloads checksums.txt and the matching platform archive, enforces
// constant-time SHA-256 verification BEFORE extraction, and atomically replaces
// the local executable.
func (u *Updater) Apply(ctx context.Context, in ApplyInput) (ApplyResult, error) {
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return ApplyResult{}, fmt.Errorf("self-update canceled: %w", err)
	}

	inContainer := IsRunningInContainer()
	if in.InContainer != nil {
		inContainer = *in.InContainer
	} else if u != nil && u.inContainer != nil {
		inContainer = *u.inContainer
	}
	if inContainer {
		return ApplyResult{}, ErrContainerUnsupported
	}

	repo := strings.Trim(strings.TrimSpace(in.Repo), "/")
	if repo == "" {
		repo = version.DefaultGitHubRepo
	}

	current := strings.TrimSpace(in.CurrentVersion)
	if current == "" && u != nil {
		current = u.currentVersion
	}
	if current == "" {
		current = version.NormalizedTag()
	} else {
		current = normalizeVersionTag(current)
	}

	execPath, err := resolveTargetExecPath(in.ExecPath)
	if err != nil {
		return ApplyResult{}, err
	}

	var rel registry.ReleaseInfo
	targetTag := strings.TrimSpace(in.TargetVersion)
	if targetTag != "" {
		rel, err = u.fetchReleaseByTagWithVFallback(ctx, repo, targetTag)
	} else {
		rel, err = u.regClient.FetchLatestGitHubRelease(ctx, repo)
	}
	if err != nil {
		if errors.Is(err, registry.ErrUnpublished) {
			return ApplyResult{
				Repo:            repo,
				ExecPath:        execPath,
				CurrentVersion:  current,
				LatestVersion:   targetTag,
				Status:          "unpublished",
				UpdateAvailable: false,
				Updated:         false,
				Message:         fmt.Sprintf("No public GitHub release found for github.com/%s yet (running %s).", repo, current),
			}, nil
		}
		return ApplyResult{}, err
	}

	latest := normalizeVersionTag(rel.TagName)
	cmpVal, ok := version.CompareSemver(current, latest)
	if !ok {
		if strings.EqualFold(current, latest) {
			cmpVal = 0
		} else {
			cmpVal = -1
		}
	}

	if !in.Force {
		switch {
		case cmpVal == 0:
			return ApplyResult{
				Repo:            repo,
				ExecPath:        execPath,
				CurrentVersion:  current,
				LatestVersion:   latest,
				Status:          "up_to_date",
				UpdateAvailable: false,
				Updated:         false,
				ReleaseURL:      rel.HTMLURL,
				PublishedAt:     rel.PublishedAt,
				Message:         fmt.Sprintf("Flowsk %s is already up to date.", current),
			}, nil
		case cmpVal > 0:
			return ApplyResult{
				Repo:            repo,
				ExecPath:        execPath,
				CurrentVersion:  current,
				LatestVersion:   latest,
				Status:          "ahead",
				UpdateAvailable: false,
				Updated:         false,
				ReleaseURL:      rel.HTMLURL,
				PublishedAt:     rel.PublishedAt,
				Message:         fmt.Sprintf("Running local build %s ahead of latest published release %s.", current, latest),
			}, nil
		}
	}

	if rel.TagsOnly || len(rel.Assets) == 0 {
		return ApplyResult{}, fmt.Errorf(
			"release %s@%s has no prebuilt binary assets (tags-only); upgrade via 'go install github.com/%s/cmd/flowsk@%s'",
			repo, latest, repo, latest,
		)
	}

	goos := firstNonEmptyString(in.GOOS, u.goos, runtime.GOOS)
	goarch := firstNonEmptyString(in.GOARCH, u.goarch, runtime.GOARCH)

	asset, ok := registry.MatchReleaseAsset(rel.Assets, goos, goarch)
	if !ok {
		return ApplyResult{}, fmt.Errorf("release %s@%s does not contain a binary archive for %s/%s", repo, latest, goos, goarch)
	}

	checksumsAsset, ok := registry.FindChecksumsAsset(rel.Assets)
	if !ok {
		return ApplyResult{}, fmt.Errorf("release %s@%s is missing %s checksum manifest (refusing unverified binary update)", repo, latest, registry.DefaultChecksumsAssetName)
	}

	checksums, err := u.regClient.FetchChecksums(ctx, checksumsAsset.DownloadURL)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("fetch release checksums for %s@%s: %w", repo, latest, err)
	}
	expectedHex, ok := checksums[asset.Name]
	if !ok {
		return ApplyResult{}, fmt.Errorf("checksums manifest for %s@%s does not include %q", repo, latest, asset.Name)
	}

	archiveBytes, err := u.downloadArchive(ctx, asset.DownloadURL)
	if err != nil {
		return ApplyResult{}, fmt.Errorf("download release archive %q: %w", asset.Name, err)
	}

	// Mandatory integrity verification BEFORE parsing or extracting any archive content.
	if err := VerifyArchiveSHA256(archiveBytes, expectedHex); err != nil {
		return ApplyResult{}, fmt.Errorf("verify archive %q for %s@%s: %w", asset.Name, repo, latest, err)
	}

	binaryName := "flowsk"
	if strings.EqualFold(goos, "windows") {
		binaryName = "flowsk.exe"
	}

	var binBytes []byte
	if strings.HasSuffix(strings.ToLower(asset.Name), ".zip") {
		binBytes, err = ExtractBinaryFromZip(archiveBytes, binaryName)
	} else {
		binBytes, err = ExtractBinaryFromTarGz(archiveBytes, binaryName)
	}
	if err != nil {
		return ApplyResult{}, err
	}

	if err := ReplaceExecutableAtomic(execPath, binBytes); err != nil {
		return ApplyResult{}, err
	}

	return ApplyResult{
		Repo:            repo,
		ExecPath:        execPath,
		CurrentVersion:  current,
		LatestVersion:   latest,
		Status:          "updated",
		UpdateAvailable: true,
		Updated:         true,
		ArchiveName:     asset.Name,
		SHA256:          expectedHex,
		ReleaseURL:      rel.HTMLURL,
		PublishedAt:     rel.PublishedAt,
		Message:         fmt.Sprintf("Updated Flowsk binary %s -> %s (%s).", current, latest, execPath),
	}, nil
}

func (u *Updater) fetchReleaseByTagWithVFallback(ctx context.Context, repo, rawTag string) (registry.ReleaseInfo, error) {
	rel, err := u.regClient.FetchGitHubReleaseByTag(ctx, repo, rawTag)
	if err != nil && errors.Is(err, registry.ErrUnpublished) {
		trimmed := strings.TrimSpace(rawTag)
		if trimmed != "" && !strings.HasPrefix(trimmed, "v") && !strings.HasPrefix(trimmed, "V") {
			if alt, altErr := u.regClient.FetchGitHubReleaseByTag(ctx, repo, "v"+trimmed); altErr == nil {
				return alt, nil
			}
		}
	}
	return rel, err
}

func (u *Updater) downloadArchive(ctx context.Context, downloadURL string) ([]byte, error) {
	trimmed := strings.TrimSpace(downloadURL)
	parsed, err := url.Parse(trimmed)
	if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
		return nil, fmt.Errorf("invalid archive download URL %q: expected http(s) URL", downloadURL)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmed, nil)
	if err != nil {
		return nil, fmt.Errorf("build archive request: %w", err)
	}
	req.Header.Set("User-Agent", u.userAgent)

	resp, err := u.downloadClient.Do(req)
	if err != nil {
		return nil, err
	}
	defer func() { _ = resp.Body.Close() }()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		return nil, fmt.Errorf("unexpected archive HTTP status %d", resp.StatusCode)
	}

	return readBoundedAll(resp.Body, MaxArchiveDownloadBytes)
}

func resolveTargetExecPath(rawExecPath string) (string, error) {
	trimmed := strings.TrimSpace(rawExecPath)
	if trimmed != "" {
		clean := filepath.Clean(trimmed)
		if fi, err := os.Lstat(clean); err == nil && fi.Mode()&os.ModeSymlink != 0 {
			if resolved, evalErr := filepath.EvalSymlinks(clean); evalErr == nil {
				return filepath.Clean(resolved), nil
			}
		}
		return clean, nil
	}

	exe, err := os.Executable()
	if err != nil {
		return "", fmt.Errorf("resolve current executable path: %w", err)
	}
	if resolved, evalErr := filepath.EvalSymlinks(exe); evalErr == nil {
		return filepath.Clean(resolved), nil
	}
	return filepath.Clean(exe), nil
}

func validateExtractBinaryName(name string) (string, error) {
	trimmed := strings.TrimSpace(name)
	if trimmed == "" || trimmed == "." || trimmed == ".." || strings.ContainsAny(trimmed, "/\\") {
		return "", fmt.Errorf("invalid target binary name %q", name)
	}
	return trimmed, nil
}

func validateArchiveEntryPath(raw string) (string, error) {
	if raw == "" || strings.ContainsRune(raw, '\x00') {
		return "", fmt.Errorf("empty or NUL archive entry path %q", raw)
	}
	if strings.Contains(raw, "\\") {
		return "", fmt.Errorf("backslash not allowed in archive entry %q", raw)
	}
	if strings.HasPrefix(raw, "/") || (len(raw) >= 2 && raw[1] == ':') {
		return "", fmt.Errorf("absolute path not allowed in archive entry %q", raw)
	}
	if slices.Contains(strings.Split(raw, "/"), "..") {
		return "", fmt.Errorf("path traversal not allowed in archive entry %q", raw)
	}
	clean := path.Clean(raw)
	if clean == ".." || strings.HasPrefix(clean, "../") || strings.HasPrefix(clean, "/") {
		return "", fmt.Errorf("path traversal not allowed in archive entry %q", raw)
	}
	return clean, nil
}

func readBoundedAll(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("payload exceeds maximum allowed size (%d bytes)", limit)
	}
	return data, nil
}

func wrapReplacePermissionError(execPath string, err error) error {
	if err == nil {
		return nil
	}
	if errors.Is(err, os.ErrPermission) || errors.Is(err, syscall.EACCES) || errors.Is(err, syscall.EPERM) || errors.Is(err, syscall.EROFS) {
		if errors.Is(err, syscall.EROFS) {
			return fmt.Errorf(
				"cannot replace executable %q (%w): filesystem is read-only; if inside a container run 'flowsk update --docker' on the host, or reinstall via 'go install github.com/mindmain/flowsk/cmd/flowsk@latest' (existing binary left untouched)",
				execPath, err,
			)
		}
		return fmt.Errorf(
			"cannot replace executable %q (%w): check file/directory write permissions, run with elevated privileges (e.g. 'sudo flowsk update'), or reinstall via 'go install github.com/mindmain/flowsk/cmd/flowsk@latest' (existing binary left untouched)",
			execPath, err,
		)
	}
	return fmt.Errorf("replace executable %q: %w", execPath, err)
}

func normalizeVersionTag(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	if strings.HasPrefix(trimmed, "v") || strings.HasPrefix(trimmed, "V") {
		return "v" + trimmed[1:]
	}
	return "v" + trimmed
}

func firstNonEmptyString(values ...string) string {
	for _, v := range values {
		if trimmed := strings.TrimSpace(v); trimmed != "" {
			return trimmed
		}
	}
	return ""
}
