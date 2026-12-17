// Package registry implements pure-Go discovery of public GitHub Container
// Registry (GHCR) OCI images and GitHub Releases binary/checksum artifacts.
//
// Security & Reliability Invariants:
//   - Anonymous Pull Only: GHCR token exchange uses unauthenticated pull scope
//     (`repository:<owner>/<repo>:pull`) and never embeds or logs bearer tokens
//     in returned structs or error messages.
//   - Bounded Reads: Every HTTP response body is bounded via `io.LimitReader`
//     to guard against unbounded memory allocations on unexpected responses.
//   - Strict Validation: Image references, repository slugs, pagination links,
//     and SHA-256 checksum manifests are strictly validated prior to use.
package registry

import (
	"cmp"
	"context"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"time"

	"github.com/mindmain/flowsk/internal/version"
)

const (
	// DefaultGHCRImage is the canonical public GitHub Container Registry image reference for Flowsk.
	DefaultGHCRImage = "ghcr.io/mindmain/flowsk"

	// DefaultGHCRBase is the default OCI Distribution v2 base URL for GHCR.
	DefaultGHCRBase = "https://ghcr.io"

	// DefaultGHCRTokenBase is the default OAuth2 anonymous bearer token base URL for GHCR.
	DefaultGHCRTokenBase = "https://ghcr.io"

	// DefaultGitHubAPIBase is the default GitHub REST API base URL.
	DefaultGitHubAPIBase = "https://api.github.com"

	// DefaultChecksumsAssetName is the canonical GoReleaser SHA-256 checksum manifest filename.
	DefaultChecksumsAssetName = "checksums.txt"

	defaultHTTPTimeout = 15 * time.Second
	maxResponseBytes   = 4 << 20 // 4 MiB safety ceiling per HTTP metadata response.
	maxTagPages        = 50
)

// ErrUnpublished indicates that the requested GHCR image, manifest tag,
// GitHub repository, or GitHub release has no publicly published artifacts.
var ErrUnpublished = errors.New("registry resource unpublished or not found")

var manifestAcceptHeader = strings.Join([]string{
	"application/vnd.oci.image.index.v1+json",
	"application/vnd.oci.image.manifest.v1+json",
	"application/vnd.docker.distribution.manifest.list.v2+json",
	"application/vnd.docker.distribution.manifest.v2+json",
}, ", ")

// Config configures the registry discovery Client for GHCR OCI v2 and GitHub Releases lookups.
type Config struct {
	// HTTPClient overrides the HTTP client used for outbound requests (useful for httptest suites).
	HTTPClient *http.Client

	// GitHubAPIBase overrides DefaultGitHubAPIBase (for example, a mock GitHub API server URL).
	GitHubAPIBase string

	// GHCRBase overrides DefaultGHCRBase for OCI Distribution v2 endpoints.
	GHCRBase string

	// GHCRTokenBase overrides DefaultGHCRTokenBase for GHCR anonymous token exchange requests.
	GHCRTokenBase string

	// UserAgent overrides the User-Agent HTTP header sent on outbound registry requests.
	UserAgent string

	// Timeout bounds outbound requests when HTTPClient is nil (defaults to 15s when non-positive).
	Timeout time.Duration
}

// Client inspects public GHCR container tags/manifests and GitHub Releases/checksums.
type Client struct {
	httpClient    *http.Client
	githubAPIBase string
	ghcrBase      string
	ghcrTokenBase string
	userAgent     string
}

// ImageTagInfo describes a container image tag discovered in GHCR.
type ImageTagInfo struct {
	// Tag is the OCI tag string (for example, "v1.2.0", "v1.2", or "latest").
	Tag string

	// Digest is the OCI manifest or index digest returned in Docker-Content-Digest, if inspected.
	Digest string

	// Available reports whether the tag exists and is pullable in the registry.
	Available bool

	// IsSemver reports whether Tag parses as a valid semantic version via version.ParseSemver.
	IsSemver bool

	// IsPrerelease reports whether Tag is a semantic version carrying a prerelease identifier.
	IsPrerelease bool
}

// ReleaseAsset describes a downloadable archive or checksum file attached to a GitHub Release.
type ReleaseAsset struct {
	// Name is the asset filename (for example, "flowsk_1.2.0_linux_amd64.tar.gz" or "checksums.txt").
	Name string

	// DownloadURL is the direct browser_download_url for fetching the asset bytes.
	DownloadURL string

	// Size is the asset byte size reported by GitHub.
	Size int64

	// ContentType is the MIME content type reported by GitHub, if present.
	ContentType string
}

// ReleaseInfo summarizes metadata and downloadable artifacts for a GitHub Release.
type ReleaseInfo struct {
	// Repo is the canonical "owner/name" GitHub repository slug.
	Repo string

	// TagName is the normalized release tag name (for example, "v1.2.0").
	TagName string

	// Name is the human-readable release title reported by GitHub, if provided.
	Name string

	// HTMLURL is the browser URL of the GitHub Release or fallback tag page.
	HTMLURL string

	// PublishedAt is the RFC3339 publication timestamp reported by GitHub, if available.
	PublishedAt string

	// Prerelease reports whether the release is marked as a prerelease.
	Prerelease bool

	// Draft reports whether the release is marked as a draft.
	Draft bool

	// TagsOnly is true when /releases/latest returned 404 and metadata fell back to /tags.
	TagsOnly bool

	// Assets lists all downloadable release artifacts attached to the GitHub Release.
	Assets []ReleaseAsset
}

type ghcrImageRef struct {
	Registry   string
	Owner      string
	Repository string
}

type ghcrTokenResponse struct {
	Token       string `json:"token"`
	AccessToken string `json:"access_token"`
}

type ghcrTagsListResponse struct {
	Name string   `json:"name"`
	Tags []string `json:"tags"`
}

type githubReleaseResponse struct {
	TagName     string                `json:"tag_name"`
	Name        string                `json:"name"`
	HTMLURL     string                `json:"html_url"`
	PublishedAt string                `json:"published_at"`
	Prerelease  bool                  `json:"prerelease"`
	Draft       bool                  `json:"draft"`
	Assets      []githubAssetResponse `json:"assets"`
}

type githubAssetResponse struct {
	Name               string `json:"name"`
	BrowserDownloadURL string `json:"browser_download_url"`
	Size               int64  `json:"size"`
	ContentType        string `json:"content_type"`
}

type githubTagResponse struct {
	Name string `json:"name"`
}

// NewClient constructs a registry discovery Client with GHCR and GitHub defaults
// applied for any empty Config fields.
func NewClient(cfg Config) *Client {
	githubBase := strings.TrimRight(strings.TrimSpace(cfg.GitHubAPIBase), "/")
	if githubBase == "" {
		githubBase = DefaultGitHubAPIBase
	}

	ghcrBase := strings.TrimRight(strings.TrimSpace(cfg.GHCRBase), "/")
	if ghcrBase == "" {
		ghcrBase = DefaultGHCRBase
	}

	ghcrTokenBase := strings.TrimRight(strings.TrimSpace(cfg.GHCRTokenBase), "/")
	if ghcrTokenBase == "" {
		ghcrTokenBase = DefaultGHCRTokenBase
	}

	userAgent := strings.TrimSpace(cfg.UserAgent)
	if userAgent == "" {
		userAgent = "flowsk-registry/" + version.NormalizedTag()
	}

	httpClient := cfg.HTTPClient
	if httpClient == nil {
		timeout := cfg.Timeout
		if timeout <= 0 {
			timeout = defaultHTTPTimeout
		}
		httpClient = &http.Client{Timeout: timeout}
	}

	return &Client{
		httpClient:    httpClient,
		githubAPIBase: githubBase,
		ghcrBase:      ghcrBase,
		ghcrTokenBase: ghcrTokenBase,
		userAgent:     userAgent,
	}
}

// ListGHCRTags exchanges an anonymous pull bearer token and lists all public tags
// for imageRef (defaulting to DefaultGHCRImage when empty), following OCI pagination
// Link headers and sorting valid semantic versions newest-first ahead of non-semver tags.
func (c *Client) ListGHCRTags(ctx context.Context, imageRef string) ([]ImageTagInfo, error) {
	ref, err := parseGHCRImageRef(imageRef)
	if err != nil {
		return nil, err
	}

	token, err := c.fetchGHCRPullToken(ctx, ref.Repository)
	if err != nil {
		return nil, err
	}

	ghcrBaseURL, err := url.Parse(c.ghcrBase)
	if err != nil {
		return nil, fmt.Errorf("invalid GHCR base URL: %w", err)
	}

	nextURL := fmt.Sprintf("%s/v2/%s/tags/list", c.ghcrBase, ref.Repository)
	seenTags := make(map[string]struct{})
	visitedPages := make(map[string]struct{})
	var rawTags []string

	for page := 0; page < maxTagPages && nextURL != ""; page++ {
		if _, seenPage := visitedPages[nextURL]; seenPage {
			break
		}
		visitedPages[nextURL] = struct{}{}

		req, reqErr := http.NewRequestWithContext(ctx, http.MethodGet, nextURL, nil)
		if reqErr != nil {
			return nil, fmt.Errorf("build GHCR tags request: %w", reqErr)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("User-Agent", c.userAgent)

		resp, doErr := c.httpClient.Do(req)
		if doErr != nil {
			return nil, fmt.Errorf("list GHCR tags for %s: %w", ref.Repository, doErr)
		}

		body, readErr := readBoundedBody(resp.Body, maxResponseBytes)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("read GHCR tags response for %s: %w", ref.Repository, readErr)
		}

		switch resp.StatusCode {
		case http.StatusOK:
		case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
			return nil, fmt.Errorf("ghcr tags list for %s returned HTTP %d: %w", ref.Repository, resp.StatusCode, ErrUnpublished)
		default:
			return nil, fmt.Errorf("unexpected GHCR tags list HTTP status %d for %s", resp.StatusCode, ref.Repository)
		}

		var payload ghcrTagsListResponse
		if decErr := json.Unmarshal(body, &payload); decErr != nil {
			return nil, fmt.Errorf("decode GHCR tags response for %s: %w", ref.Repository, decErr)
		}

		for _, tag := range payload.Tags {
			trimmed := strings.TrimSpace(tag)
			if trimmed == "" {
				continue
			}
			if _, ok := seenTags[trimmed]; ok {
				continue
			}
			seenTags[trimmed] = struct{}{}
			rawTags = append(rawTags, trimmed)
		}

		nextLink := parseNextLinkHeader(resp.Header.Values("Link"))
		if nextLink == "" {
			nextURL = ""
			continue
		}
		resolvedNext, resolveErr := resolveSameOriginNextURL(ghcrBaseURL, nextLink)
		if resolveErr != nil {
			return nil, fmt.Errorf("resolve GHCR pagination Link for %s: %w", ref.Repository, resolveErr)
		}
		nextURL = resolvedNext
	}

	tags := make([]ImageTagInfo, 0, len(rawTags))
	for _, tag := range rawTags {
		sv, isSemver := version.ParseSemver(tag)
		tags = append(tags, ImageTagInfo{
			Tag:          tag,
			Available:    true,
			IsSemver:     isSemver,
			IsPrerelease: isSemver && sv.Prerelease != "",
		})
	}

	sortImageTags(tags)
	return tags, nil
}

// InspectGHCRTag checks whether a specific tag exists in GHCR via an OCI HEAD manifest
// request and extracts its Docker-Content-Digest. A 404 on the manifest endpoint yields
// ImageTagInfo{Tag: tag, Available: false} with nil error, while 401/403 (or an
// unpublished repository during token exchange) returns ErrUnpublished.
func (c *Client) InspectGHCRTag(ctx context.Context, imageRef, tag string) (ImageTagInfo, error) {
	ref, err := parseGHCRImageRef(imageRef)
	if err != nil {
		return ImageTagInfo{}, err
	}

	cleanTag, err := validateTagName(tag)
	if err != nil {
		return ImageTagInfo{}, err
	}

	sv, isSemver := version.ParseSemver(cleanTag)
	isPrerelease := isSemver && sv.Prerelease != ""

	token, err := c.fetchGHCRPullToken(ctx, ref.Repository)
	if err != nil {
		return ImageTagInfo{}, err
	}

	manifestURL := fmt.Sprintf("%s/v2/%s/manifests/%s", c.ghcrBase, ref.Repository, url.PathEscape(cleanTag))
	req, err := http.NewRequestWithContext(ctx, http.MethodHead, manifestURL, nil)
	if err != nil {
		return ImageTagInfo{}, fmt.Errorf("build GHCR manifest request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Accept", manifestAcceptHeader)
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return ImageTagInfo{}, fmt.Errorf("inspect GHCR tag %s:%s: %w", ref.Repository, cleanTag, err)
	}
	_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
	_ = resp.Body.Close()

	switch resp.StatusCode {
	case http.StatusOK:
		return ImageTagInfo{
			Tag:          cleanTag,
			Digest:       strings.TrimSpace(resp.Header.Get("Docker-Content-Digest")),
			Available:    true,
			IsSemver:     isSemver,
			IsPrerelease: isPrerelease,
		}, nil
	case http.StatusNotFound:
		return ImageTagInfo{
			Tag:          cleanTag,
			Available:    false,
			IsSemver:     isSemver,
			IsPrerelease: isPrerelease,
		}, nil
	case http.StatusUnauthorized, http.StatusForbidden:
		return ImageTagInfo{}, fmt.Errorf("inspect GHCR tag %s:%s returned HTTP %d: %w", ref.Repository, cleanTag, resp.StatusCode, ErrUnpublished)
	default:
		return ImageTagInfo{}, fmt.Errorf("unexpected GHCR manifest HTTP status %d for %s:%s", resp.StatusCode, ref.Repository, cleanTag)
	}
}

// FetchLatestGitHubRelease queries GitHub Releases (/releases/latest) for repo
// (defaulting to version.DefaultGitHubRepo when empty). If /releases/latest returns 404,
// it falls back to /repos/<repo>/tags?per_page=1 and returns ErrUnpublished when no
// public releases or tags exist.
func (c *Client) FetchLatestGitHubRelease(ctx context.Context, repo string) (ReleaseInfo, error) {
	cleanRepo, err := validateGitHubRepo(repo)
	if err != nil {
		return ReleaseInfo{}, err
	}

	latestURL := fmt.Sprintf("%s/repos/%s/releases/latest", c.githubAPIBase, cleanRepo)
	body, statusCode, err := c.fetchGitHubJSON(ctx, latestURL)
	if err != nil {
		return ReleaseInfo{}, fmt.Errorf("query GitHub latest release (%s): %w", cleanRepo, err)
	}

	switch statusCode {
	case http.StatusOK:
		var rel githubReleaseResponse
		if decErr := json.Unmarshal(body, &rel); decErr != nil {
			return ReleaseInfo{}, fmt.Errorf("decode GitHub latest release (%s): %w", cleanRepo, decErr)
		}
		return mapGitHubRelease(cleanRepo, rel, false), nil

	case http.StatusNotFound:
		tagsURL := fmt.Sprintf("%s/repos/%s/tags?per_page=1", c.githubAPIBase, cleanRepo)
		tagBody, tagStatus, tagErr := c.fetchGitHubJSON(ctx, tagsURL)
		if tagErr != nil {
			return ReleaseInfo{}, fmt.Errorf("query GitHub tags fallback (%s): %w", cleanRepo, tagErr)
		}
		if tagStatus == http.StatusNotFound {
			return ReleaseInfo{}, fmt.Errorf("github repository %s has no published releases: %w", cleanRepo, ErrUnpublished)
		}
		if tagStatus != http.StatusOK {
			return ReleaseInfo{}, fmt.Errorf("unexpected GitHub tags HTTP status %d for %s", tagStatus, cleanRepo)
		}

		var tags []githubTagResponse
		if decErr := json.Unmarshal(tagBody, &tags); decErr != nil {
			return ReleaseInfo{}, fmt.Errorf("decode GitHub tags response (%s): %w", cleanRepo, decErr)
		}
		if len(tags) == 0 || strings.TrimSpace(tags[0].Name) == "" {
			return ReleaseInfo{}, fmt.Errorf("github repository %s has no published tags: %w", cleanRepo, ErrUnpublished)
		}

		tagName := normalizeTagPrefix(strings.TrimSpace(tags[0].Name))
		sv, ok := version.ParseSemver(tagName)
		return ReleaseInfo{
			Repo:       cleanRepo,
			TagName:    tagName,
			HTMLURL:    fmt.Sprintf("https://github.com/%s/releases/tag/%s", cleanRepo, tagName),
			Prerelease: ok && sv.Prerelease != "",
			TagsOnly:   true,
		}, nil

	default:
		return ReleaseInfo{}, fmt.Errorf("unexpected GitHub latest release HTTP status %d for %s", statusCode, cleanRepo)
	}
}

// FetchGitHubReleaseByTag fetches a specific GitHub Release by tag name for repo
// (defaulting to version.DefaultGitHubRepo when empty), returning ErrUnpublished on 404.
func (c *Client) FetchGitHubReleaseByTag(ctx context.Context, repo, tag string) (ReleaseInfo, error) {
	cleanRepo, err := validateGitHubRepo(repo)
	if err != nil {
		return ReleaseInfo{}, err
	}

	cleanTag, err := validateTagName(tag)
	if err != nil {
		return ReleaseInfo{}, err
	}

	releaseURL := fmt.Sprintf("%s/repos/%s/releases/tags/%s", c.githubAPIBase, cleanRepo, url.PathEscape(cleanTag))
	body, statusCode, err := c.fetchGitHubJSON(ctx, releaseURL)
	if err != nil {
		return ReleaseInfo{}, fmt.Errorf("query GitHub release %s@%s: %w", cleanRepo, cleanTag, err)
	}

	switch statusCode {
	case http.StatusOK:
		var rel githubReleaseResponse
		if decErr := json.Unmarshal(body, &rel); decErr != nil {
			return ReleaseInfo{}, fmt.Errorf("decode GitHub release %s@%s: %w", cleanRepo, cleanTag, decErr)
		}
		return mapGitHubRelease(cleanRepo, rel, false), nil
	case http.StatusNotFound:
		return ReleaseInfo{}, fmt.Errorf("github release %s@%s not found: %w", cleanRepo, cleanTag, ErrUnpublished)
	default:
		return ReleaseInfo{}, fmt.Errorf("unexpected GitHub release HTTP status %d for %s@%s", statusCode, cleanRepo, cleanTag)
	}
}

// FetchChecksums downloads a GoReleaser checksums.txt file from checksumsURL and
// parses its SHA-256 entries via ParseChecksumsTXT.
func (c *Client) FetchChecksums(ctx context.Context, checksumsURL string) (map[string]string, error) {
	trimmedURL := strings.TrimSpace(checksumsURL)
	parsedURL, err := url.Parse(trimmedURL)
	if err != nil || (parsedURL.Scheme != "http" && parsedURL.Scheme != "https") || parsedURL.Host == "" {
		return nil, fmt.Errorf("invalid checksums URL %q: expected http(s) URL", checksumsURL)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, trimmedURL, nil)
	if err != nil {
		return nil, fmt.Errorf("build checksums request: %w", err)
	}
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, fmt.Errorf("fetch checksums manifest: %w", err)
	}

	body, readErr := readBoundedBody(resp.Body, maxResponseBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, fmt.Errorf("read checksums manifest: %w", readErr)
	}

	switch resp.StatusCode {
	case http.StatusOK:
		return ParseChecksumsTXT(string(body))
	case http.StatusNotFound:
		return nil, fmt.Errorf("checksums manifest not found: %w", ErrUnpublished)
	default:
		return nil, fmt.Errorf("unexpected checksums HTTP status %d", resp.StatusCode)
	}
}

// MatchReleaseAsset finds the GoReleaser archive matching goos and goarch inside assets
// (`flowsk_<version>_<os>_<arch>.tar.gz`, or `.zip` when goos is "windows").
func MatchReleaseAsset(assets []ReleaseAsset, goos, goarch string) (ReleaseAsset, bool) {
	osName := strings.ToLower(strings.TrimSpace(goos))
	archName := strings.ToLower(strings.TrimSpace(goarch))
	if osName == "" || archName == "" {
		return ReleaseAsset{}, false
	}

	ext := ".tar.gz"
	if osName == "windows" {
		ext = ".zip"
	}

	const prefix = "flowsk_"
	suffix := "_" + osName + "_" + archName + ext

	for _, asset := range assets {
		name := strings.TrimSpace(asset.Name)
		if !strings.HasPrefix(name, prefix) || !strings.HasSuffix(name, suffix) {
			continue
		}
		verPart := strings.TrimSuffix(strings.TrimPrefix(name, prefix), suffix)
		if strings.TrimSpace(verPart) == "" || strings.ContainsAny(verPart, "/\\") {
			continue
		}
		return asset, true
	}
	return ReleaseAsset{}, false
}

// FindChecksumsAsset locates the SHA-256 checksums manifest asset ("checksums.txt")
// inside a GitHub Release asset slice.
func FindChecksumsAsset(assets []ReleaseAsset) (ReleaseAsset, bool) {
	for _, asset := range assets {
		if strings.EqualFold(strings.TrimSpace(asset.Name), DefaultChecksumsAssetName) {
			return asset, true
		}
	}
	return ReleaseAsset{}, false
}

// ParseChecksumsTXT parses a GoReleaser SHA-256 checksums.txt manifest into a
// map of artifact filename -> lowercase 64-character hex SHA-256 digest.
func ParseChecksumsTXT(raw string) (map[string]string, error) {
	checksums := make(map[string]string)
	lines := strings.Split(strings.ReplaceAll(raw, "\r\n", "\n"), "\n")

	for lineIdx, line := range lines {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}

		fields := strings.Fields(trimmed)
		if len(fields) != 2 {
			return nil, fmt.Errorf("checksums line %d: expected '<sha256> <filename>'", lineIdx+1)
		}

		digest := strings.ToLower(fields[0])
		if !isValidSHA256Hex(digest) {
			return nil, fmt.Errorf("checksums line %d: invalid SHA-256 hex digest", lineIdx+1)
		}

		name := strings.TrimPrefix(fields[1], "*")
		name = strings.TrimPrefix(name, "./")
		if name == "" || strings.Contains(name, "..") || strings.ContainsAny(name, "/\\") {
			return nil, fmt.Errorf("checksums line %d: invalid asset filename %q", lineIdx+1, fields[1])
		}

		if existing, exists := checksums[name]; exists && existing != digest {
			return nil, fmt.Errorf("checksums line %d: conflicting SHA-256 digest for %q", lineIdx+1, name)
		}
		checksums[name] = digest
	}

	if len(checksums) == 0 {
		return nil, errors.New("checksums manifest contains no entries")
	}
	return checksums, nil
}

func (c *Client) fetchGHCRPullToken(ctx context.Context, repository string) (string, error) {
	tokenURL, err := url.Parse(c.ghcrTokenBase + "/token")
	if err != nil {
		return "", fmt.Errorf("invalid GHCR token base URL: %w", err)
	}
	query := tokenURL.Query()
	query.Set("service", "ghcr.io")
	query.Set("scope", "repository:"+repository+":pull")
	tokenURL.RawQuery = query.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, tokenURL.String(), nil)
	if err != nil {
		return "", fmt.Errorf("build GHCR token request: %w", err)
	}
	req.Header.Set("Accept", "application/json")
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("request GHCR anonymous token for %s: %w", repository, err)
	}

	body, readErr := readBoundedBody(resp.Body, maxResponseBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		return "", fmt.Errorf("read GHCR token response for %s: %w", repository, readErr)
	}

	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound:
		return "", fmt.Errorf("ghcr token endpoint returned HTTP %d for %s: %w", resp.StatusCode, repository, ErrUnpublished)
	default:
		return "", fmt.Errorf("unexpected GHCR token HTTP status %d for %s", resp.StatusCode, repository)
	}

	var payload ghcrTokenResponse
	if decErr := json.Unmarshal(body, &payload); decErr != nil {
		return "", fmt.Errorf("decode GHCR token response for %s: %w", repository, decErr)
	}

	token := strings.TrimSpace(payload.Token)
	if token == "" {
		token = strings.TrimSpace(payload.AccessToken)
	}
	if token == "" {
		return "", fmt.Errorf("ghcr token response for %s omitted bearer token: %w", repository, ErrUnpublished)
	}
	return token, nil
}

func (c *Client) fetchGitHubJSON(ctx context.Context, targetURL string) ([]byte, int, error) {
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, targetURL, nil)
	if err != nil {
		return nil, 0, err
	}
	req.Header.Set("Accept", "application/vnd.github+json")
	req.Header.Set("User-Agent", c.userAgent)

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return nil, 0, err
	}

	body, readErr := readBoundedBody(resp.Body, maxResponseBytes)
	_ = resp.Body.Close()
	if readErr != nil {
		return nil, resp.StatusCode, readErr
	}
	return body, resp.StatusCode, nil
}

func mapGitHubRelease(repo string, rel githubReleaseResponse, tagsOnly bool) ReleaseInfo {
	tagName := normalizeTagPrefix(strings.TrimSpace(rel.TagName))
	htmlURL := strings.TrimSpace(rel.HTMLURL)
	if htmlURL == "" && tagName != "" {
		htmlURL = fmt.Sprintf("https://github.com/%s/releases/tag/%s", repo, tagName)
	}

	assets := make([]ReleaseAsset, 0, len(rel.Assets))
	for _, a := range rel.Assets {
		name := strings.TrimSpace(a.Name)
		if name == "" {
			continue
		}
		assets = append(assets, ReleaseAsset{
			Name:        name,
			DownloadURL: strings.TrimSpace(a.BrowserDownloadURL),
			Size:        a.Size,
			ContentType: strings.TrimSpace(a.ContentType),
		})
	}

	return ReleaseInfo{
		Repo:        repo,
		TagName:     tagName,
		Name:        strings.TrimSpace(rel.Name),
		HTMLURL:     htmlURL,
		PublishedAt: strings.TrimSpace(rel.PublishedAt),
		Prerelease:  rel.Prerelease,
		Draft:       rel.Draft,
		TagsOnly:    tagsOnly,
		Assets:      assets,
	}
}

func parseGHCRImageRef(raw string) (ghcrImageRef, error) {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		trimmed = DefaultGHCRImage
	}

	parts := strings.Split(trimmed, "/")
	if len(parts) < 3 {
		return ghcrImageRef{}, fmt.Errorf("invalid GHCR image reference %q: expected '<registry>/<owner>/<repo>'", raw)
	}

	registry := strings.TrimSpace(parts[0])
	if registry == "" || strings.ContainsAny(registry, " \t\r\n?#\\") {
		return ghcrImageRef{}, fmt.Errorf("invalid GHCR image registry in %q", raw)
	}

	repoSegments := make([]string, 0, len(parts)-1)
	for _, seg := range parts[1:] {
		cleanSeg := strings.TrimSpace(seg)
		if cleanSeg == "" || cleanSeg == "." || cleanSeg == ".." || strings.ContainsAny(cleanSeg, " \t\r\n?#&:@\\") {
			return ghcrImageRef{}, fmt.Errorf("invalid GHCR repository path segment %q in %q", seg, raw)
		}
		repoSegments = append(repoSegments, strings.ToLower(cleanSeg))
	}

	owner := repoSegments[0]
	repository := strings.Join(repoSegments, "/")
	if owner == "" || len(repoSegments) < 2 {
		return ghcrImageRef{}, fmt.Errorf("invalid GHCR image reference %q: owner and repository must be non-empty", raw)
	}

	return ghcrImageRef{
		Registry:   registry,
		Owner:      owner,
		Repository: repository,
	}, nil
}

func validateGitHubRepo(raw string) (string, error) {
	trimmed := strings.Trim(strings.TrimSpace(raw), "/")
	if trimmed == "" {
		trimmed = version.DefaultGitHubRepo
	}
	parts := strings.Split(trimmed, "/")
	if len(parts) != 2 {
		return "", fmt.Errorf("invalid GitHub repository %q: expected 'owner/name'", raw)
	}
	for _, seg := range parts {
		if seg == "" || seg == "." || seg == ".." || strings.ContainsAny(seg, " \t\r\n?#&:@\\") {
			return "", fmt.Errorf("invalid GitHub repository %q: expected 'owner/name'", raw)
		}
	}
	return parts[0] + "/" + parts[1], nil
}

func validateTagName(raw string) (string, error) {
	clean := strings.TrimSpace(raw)
	if clean == "" || clean == "." || clean == ".." || strings.Contains(clean, "..") || strings.ContainsAny(clean, "/\\ \t\r\n?#") {
		return "", fmt.Errorf("invalid image or release tag %q", raw)
	}
	return clean, nil
}

func normalizeTagPrefix(tag string) string {
	if tag == "" {
		return ""
	}
	if strings.HasPrefix(tag, "v") || strings.HasPrefix(tag, "V") {
		return "v" + tag[1:]
	}
	return "v" + tag
}

func sortImageTags(tags []ImageTagInfo) {
	slices.SortFunc(tags, func(a, b ImageTagInfo) int {
		if a.IsSemver != b.IsSemver {
			if a.IsSemver {
				return -1
			}
			return 1
		}
		if a.IsSemver && b.IsSemver {
			if c, ok := version.CompareSemver(a.Tag, b.Tag); ok && c != 0 {
				return -c // Newest semantic version first.
			}
			// Deterministic tie-breaker for equivalent versions (for example, v1.2.0 before v1.2).
			if c := cmp.Compare(strings.Count(b.Tag, "."), strings.Count(a.Tag, ".")); c != 0 {
				return c
			}
			aHasV := strings.HasPrefix(a.Tag, "v") || strings.HasPrefix(a.Tag, "V")
			bHasV := strings.HasPrefix(b.Tag, "v") || strings.HasPrefix(b.Tag, "V")
			if aHasV != bHasV {
				if aHasV {
					return -1
				}
				return 1
			}
			return cmp.Compare(a.Tag, b.Tag)
		}

		// Non-semver tags sort deterministically after semver, keeping "latest" first among them.
		if a.Tag == "latest" && b.Tag != "latest" {
			return -1
		}
		if b.Tag == "latest" && a.Tag != "latest" {
			return 1
		}
		return cmp.Compare(a.Tag, b.Tag)
	})
}

func parseNextLinkHeader(headerValues []string) string {
	for _, header := range headerValues {
		rest := strings.TrimSpace(header)
		for rest != "" {
			start := strings.IndexByte(rest, '<')
			if start < 0 {
				break
			}
			end := strings.IndexByte(rest[start+1:], '>')
			if end < 0 {
				break
			}
			linkURI := strings.TrimSpace(rest[start+1 : start+1+end])
			after := rest[start+1+end+1:]

			// Split before the next link entry outside angle brackets.
			paramsPart := after
			nextEntryStart := strings.IndexByte(after, ',')
			if nextEntryStart >= 0 {
				paramsPart = after[:nextEntryStart]
				rest = strings.TrimSpace(after[nextEntryStart+1:])
			} else {
				rest = ""
			}

			if linkHasRelNext(paramsPart) && linkURI != "" {
				return linkURI
			}
		}
	}
	return ""
}

func linkHasRelNext(params string) bool {
	for _, param := range strings.Split(params, ";") {
		kv := strings.SplitN(strings.TrimSpace(param), "=", 2)
		if len(kv) != 2 {
			continue
		}
		if !strings.EqualFold(strings.TrimSpace(kv[0]), "rel") {
			continue
		}
		val := strings.Trim(strings.TrimSpace(kv[1]), `"'`)
		for _, token := range strings.Fields(val) {
			if strings.EqualFold(token, "next") {
				return true
			}
		}
	}
	return false
}

func resolveSameOriginNextURL(base *url.URL, nextLink string) (string, error) {
	parsed, err := url.Parse(strings.TrimSpace(nextLink))
	if err != nil {
		return "", err
	}
	resolved := base.ResolveReference(parsed)
	if resolved.Scheme != base.Scheme || !strings.EqualFold(resolved.Host, base.Host) {
		return "", fmt.Errorf("refusing cross-origin pagination URL host %q", resolved.Host)
	}
	return resolved.String(), nil
}

func readBoundedBody(r io.Reader, limit int64) ([]byte, error) {
	data, err := io.ReadAll(io.LimitReader(r, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("response body exceeds %d bytes limit", limit)
	}
	return data, nil
}

func isValidSHA256Hex(digest string) bool {
	if len(digest) != 64 {
		return false
	}
	_, err := hex.DecodeString(digest)
	return err == nil
}
