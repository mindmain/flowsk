// File registry_test.go exercises GHCR OCI v2 anonymous discovery, GitHub
// Releases API lookups, GoReleaser asset matching, and SHA-256 checksum parsing
// using deterministic httptest servers.
package registry_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/adapter/registry"
)

func TestListGHCRTagsAnonymousTokenPaginationAndSemverSort(t *testing.T) {
	const secretToken = "ghp_secret_anon_pull_token_do_not_leak"

	var sawTokenReq bool
	var sawPage1 bool
	var sawPage2 bool

	var srv *httptest.Server
	srv = httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodGet && r.URL.Path == "/token":
			sawTokenReq = true
			if got := r.URL.Query().Get("service"); got != "ghcr.io" {
				t.Fatalf("unexpected token service query %q", got)
			}
			if got := r.URL.Query().Get("scope"); got != "repository:mindmain/flowsk:pull" {
				t.Fatalf("unexpected token scope query %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]string{
				"token": secretToken,
			})

		case r.Method == http.MethodGet && r.URL.Path == "/v2/mindmain/flowsk/tags/list":
			if got := r.Header.Get("Authorization"); got != "Bearer "+secretToken {
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			if r.URL.Query().Get("last") == "" {
				sawPage1 = true
				w.Header().Set("Link", fmt.Sprintf(`<%s/v2/mindmain/flowsk/tags/list?last=v1.0.0&n=5>; rel="next"`, srv.URL))
				_ = json.NewEncoder(w).Encode(map[string]any{
					"name": "mindmain/flowsk",
					"tags": []string{"main", "v1.0.0-alpha.2", "v1.2.0-rc.1", "latest", "v1.0.0"},
				})
				return
			}
			sawPage2 = true
			_ = json.NewEncoder(w).Encode(map[string]any{
				"name": "mindmain/flowsk",
				"tags": []string{"v1.0.0-alpha.10", "v1.2", "v1.2.0", "edge", "v1.1.0", "latest"},
			})

		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := registry.NewClient(registry.Config{
		HTTPClient:    srv.Client(),
		GHCRBase:      srv.URL,
		GHCRTokenBase: srv.URL,
		UserAgent:     "flowsk-test/v1.0.0",
	})

	tags, err := client.ListGHCRTags(context.Background(), "")
	if err != nil {
		t.Fatalf("ListGHCRTags: %v", err)
	}
	if !sawTokenReq || !sawPage1 || !sawPage2 {
		t.Fatalf("expected token + 2 paginated requests, got token=%t p1=%t p2=%t", sawTokenReq, sawPage1, sawPage2)
	}

	wantOrder := []string{
		"v1.2.0",
		"v1.2",
		"v1.2.0-rc.1",
		"v1.1.0",
		"v1.0.0",
		"v1.0.0-alpha.10",
		"v1.0.0-alpha.2",
		"latest",
		"edge",
		"main",
	}
	if len(tags) != len(wantOrder) {
		t.Fatalf("expected %d deduplicated tags, got %d (%+v)", len(wantOrder), len(tags), tags)
	}
	for i, wantTag := range wantOrder {
		if tags[i].Tag != wantTag {
			t.Fatalf("tag[%d] = %q, want %q (all=%+v)", i, tags[i].Tag, wantTag, tags)
		}
		if !tags[i].Available {
			t.Fatalf("tag[%d] %q expected Available=true", i, tags[i].Tag)
		}
	}
	if !tags[0].IsSemver || tags[0].IsPrerelease {
		t.Fatalf("expected v1.2.0 IsSemver=true IsPrerelease=false, got %+v", tags[0])
	}
	if !tags[2].IsSemver || !tags[2].IsPrerelease {
		t.Fatalf("expected v1.2.0-rc.1 IsSemver=true IsPrerelease=true, got %+v", tags[2])
	}
	if tags[7].IsSemver || tags[7].IsPrerelease {
		t.Fatalf("expected latest IsSemver=false IsPrerelease=false, got %+v", tags[7])
	}
}

func TestListGHCRTagsCrossOriginPaginationRejected(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/token":
			_ = json.NewEncoder(w).Encode(map[string]string{"access_token": "tok"})
		case "/v2/mindmain/flowsk/tags/list":
			w.Header().Set("Link", `<https://evil.example.com/v2/mindmain/flowsk/tags/list?last=v1>; rel="next"`)
			_ = json.NewEncoder(w).Encode(map[string]any{"name": "mindmain/flowsk", "tags": []string{"v1.0.0"}})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := registry.NewClient(registry.Config{
		HTTPClient:    srv.Client(),
		GHCRBase:      srv.URL,
		GHCRTokenBase: srv.URL,
	})
	if _, err := client.ListGHCRTags(context.Background(), registry.DefaultGHCRImage); err == nil {
		t.Fatal("expected error when Link pagination points to a different origin")
	}
}

func TestInspectGHCRTagAndUnpublishedHandling(t *testing.T) {
	const secretToken = "tok_sensitive_do_not_expose"

	t.Run("available digest and missing 404 tag", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case r.Method == http.MethodGet && r.URL.Path == "/token":
				_ = json.NewEncoder(w).Encode(map[string]string{"access_token": secretToken})
			case r.Method == http.MethodHead && r.URL.Path == "/v2/mindmain/flowsk/manifests/v1.2.0":
				if got := r.Header.Get("Authorization"); got != "Bearer "+secretToken {
					w.WriteHeader(http.StatusUnauthorized)
					return
				}
				accept := r.Header.Get("Accept")
				for _, mediaType := range []string{
					"application/vnd.oci.image.index.v1+json",
					"application/vnd.oci.image.manifest.v1+json",
					"application/vnd.docker.distribution.manifest.list.v2+json",
					"application/vnd.docker.distribution.manifest.v2+json",
				} {
					if !strings.Contains(accept, mediaType) {
						t.Fatalf("HEAD manifest missing Accept media type %q (got %q)", mediaType, accept)
					}
				}
				w.Header().Set("Docker-Content-Digest", "sha256:abcdef1234567890")
				w.WriteHeader(http.StatusOK)
			case r.Method == http.MethodHead && r.URL.Path == "/v2/mindmain/flowsk/manifests/v9.9.9":
				w.WriteHeader(http.StatusNotFound)
			case r.Method == http.MethodHead && r.URL.Path == "/v2/mindmain/flowsk/manifests/v1.2.0-rc.1":
				w.WriteHeader(http.StatusUnauthorized)
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client := registry.NewClient(registry.Config{
			HTTPClient:    srv.Client(),
			GHCRBase:      srv.URL,
			GHCRTokenBase: srv.URL,
		})

		info, err := client.InspectGHCRTag(context.Background(), "ghcr.io/mindmain/flowsk", "v1.2.0")
		if err != nil {
			t.Fatalf("InspectGHCRTag(v1.2.0): %v", err)
		}
		if !info.Available || info.Digest != "sha256:abcdef1234567890" || !info.IsSemver || info.IsPrerelease {
			t.Fatalf("unexpected ImageTagInfo for v1.2.0: %+v", info)
		}

		missing, err := client.InspectGHCRTag(context.Background(), "ghcr.io/mindmain/flowsk", "v9.9.9")
		if err != nil {
			t.Fatalf("InspectGHCRTag(v9.9.9) unexpected error: %v", err)
		}
		if missing.Available || missing.Digest != "" || missing.Tag != "v9.9.9" {
			t.Fatalf("expected Available=false for 404 tag, got %+v", missing)
		}

		_, unauthErr := client.InspectGHCRTag(context.Background(), "ghcr.io/mindmain/flowsk", "v1.2.0-rc.1")
		if !errors.Is(unauthErr, registry.ErrUnpublished) {
			t.Fatalf("expected ErrUnpublished on 401 manifest check, got %v", unauthErr)
		}
		if strings.Contains(unauthErr.Error(), secretToken) {
			t.Fatalf("error leaked bearer token: %v", unauthErr)
		}
	})

	for _, status := range []int{http.StatusUnauthorized, http.StatusForbidden, http.StatusNotFound} {
		t.Run(fmt.Sprintf("token_http_%d_returns_ErrUnpublished", status), func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.WriteHeader(status)
			}))
			defer srv.Close()

			client := registry.NewClient(registry.Config{
				HTTPClient:    srv.Client(),
				GHCRBase:      srv.URL,
				GHCRTokenBase: srv.URL,
			})
			if _, err := client.ListGHCRTags(context.Background(), "ghcr.io/mindmain/flowsk"); !errors.Is(err, registry.ErrUnpublished) {
				t.Fatalf("ListGHCRTags HTTP %d: got %v, want ErrUnpublished", status, err)
			}
			if _, err := client.InspectGHCRTag(context.Background(), "ghcr.io/mindmain/flowsk", "latest"); !errors.Is(err, registry.ErrUnpublished) {
				t.Fatalf("InspectGHCRTag HTTP %d: got %v, want ErrUnpublished", status, err)
			}
		})
	}

	t.Run("invalid image refs and tags rejected", func(t *testing.T) {
		client := registry.NewClient(registry.Config{})
		for _, badRef := range []string{"ghcr.io", "ghcr.io/onlyowner", "ghcr.io//repo", "ghcr.io/owner/../repo", "ghcr.io/owner/repo:v1"} {
			if _, err := client.ListGHCRTags(context.Background(), badRef); err == nil {
				t.Fatalf("expected error for invalid imageRef %q", badRef)
			}
		}
		for _, badTag := range []string{"", " ", "../evil", "v1/2", "tag?x=1"} {
			if _, err := client.InspectGHCRTag(context.Background(), "ghcr.io/mindmain/flowsk", badTag); err == nil {
				t.Fatalf("expected error for invalid tag %q", badTag)
			}
		}
	})
}

func TestFetchGitHubReleasesAndTagsFallback(t *testing.T) {
	t.Run("latest release with assets and release by tag", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if got := r.Header.Get("Accept"); got != "application/vnd.github+json" {
				t.Fatalf("unexpected GitHub Accept header %q", got)
			}
			w.Header().Set("Content-Type", "application/json")
			switch r.URL.Path {
			case "/repos/mindmain/flowsk/releases/latest":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tag_name":     "v1.2.0",
					"name":         "Flowsk v1.2.0",
					"html_url":     "https://github.com/mindmain/flowsk/releases/tag/v1.2.0",
					"published_at": "2026-12-17T10:00:00Z",
					"prerelease":   false,
					"assets": []map[string]any{
						{
							"name":                 "flowsk_1.2.0_darwin_arm64.tar.gz",
							"browser_download_url": "https://example.test/flowsk_1.2.0_darwin_arm64.tar.gz",
							"size":                 123456,
							"content_type":         "application/gzip",
						},
						{
							"name":                 "checksums.txt",
							"browser_download_url": "https://example.test/checksums.txt",
							"size":                 512,
						},
					},
				})
			case "/repos/mindmain/flowsk/releases/tags/v1.2.0-rc.1":
				_ = json.NewEncoder(w).Encode(map[string]any{
					"tag_name":     "v1.2.0-rc.1",
					"html_url":     "https://github.com/mindmain/flowsk/releases/tag/v1.2.0-rc.1",
					"published_at": "2026-12-16T08:00:00Z",
					"prerelease":   true,
					"assets": []map[string]any{
						{
							"name":                 "flowsk_1.2.0-rc.1_linux_amd64.tar.gz",
							"browser_download_url": "https://example.test/flowsk_1.2.0-rc.1_linux_amd64.tar.gz",
							"size":                 99999,
						},
					},
				})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client := registry.NewClient(registry.Config{
			HTTPClient:    srv.Client(),
			GitHubAPIBase: srv.URL,
		})

		latest, err := client.FetchLatestGitHubRelease(context.Background(), "")
		if err != nil {
			t.Fatalf("FetchLatestGitHubRelease: %v", err)
		}
		if latest.Repo != "mindmain/flowsk" || latest.TagName != "v1.2.0" || latest.Prerelease || latest.TagsOnly {
			t.Fatalf("unexpected latest release metadata: %+v", latest)
		}
		if len(latest.Assets) != 2 {
			t.Fatalf("expected 2 assets, got %d", len(latest.Assets))
		}
		if checksumAsset, ok := registry.FindChecksumsAsset(latest.Assets); !ok || checksumAsset.DownloadURL == "" {
			t.Fatalf("expected checksums.txt asset, got ok=%t asset=%+v", ok, checksumAsset)
		}

		rc, err := client.FetchGitHubReleaseByTag(context.Background(), "mindmain/flowsk", "v1.2.0-rc.1")
		if err != nil {
			t.Fatalf("FetchGitHubReleaseByTag: %v", err)
		}
		if !rc.Prerelease || rc.TagName != "v1.2.0-rc.1" || len(rc.Assets) != 1 {
			t.Fatalf("unexpected prerelease metadata: %+v", rc)
		}

		if _, missingErr := client.FetchGitHubReleaseByTag(context.Background(), "mindmain/flowsk", "v9.9.9"); !errors.Is(missingErr, registry.ErrUnpublished) {
			t.Fatalf("expected ErrUnpublished for missing release tag, got %v", missingErr)
		}
	})

	t.Run("tags fallback when /releases/latest returns 404", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch r.URL.Path {
			case "/repos/mindmain/flowsk/releases/latest":
				w.WriteHeader(http.StatusNotFound)
			case "/repos/mindmain/flowsk/tags":
				_ = json.NewEncoder(w).Encode([]map[string]string{{"name": "1.2.1"}})
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		defer srv.Close()

		client := registry.NewClient(registry.Config{
			HTTPClient:    srv.Client(),
			GitHubAPIBase: srv.URL,
		})
		rel, err := client.FetchLatestGitHubRelease(context.Background(), "mindmain/flowsk")
		if err != nil {
			t.Fatalf("FetchLatestGitHubRelease fallback: %v", err)
		}
		if rel.TagName != "v1.2.1" || !rel.TagsOnly || rel.HTMLURL != "https://github.com/mindmain/flowsk/releases/tag/v1.2.1" {
			t.Fatalf("unexpected tags fallback release: %+v", rel)
		}
	})

	t.Run("empty tags or 404 tags returns ErrUnpublished", func(t *testing.T) {
		for _, mode := range []string{"empty", "404"} {
			t.Run(mode, func(t *testing.T) {
				srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if r.URL.Path == "/repos/mindmain/flowsk/tags" && mode == "empty" {
						_, _ = w.Write([]byte("[]"))
						return
					}
					w.WriteHeader(http.StatusNotFound)
				}))
				defer srv.Close()

				client := registry.NewClient(registry.Config{
					HTTPClient:    srv.Client(),
					GitHubAPIBase: srv.URL,
				})
				if _, err := client.FetchLatestGitHubRelease(context.Background(), "mindmain/flowsk"); !errors.Is(err, registry.ErrUnpublished) {
					t.Fatalf("expected ErrUnpublished for %s tags fallback, got %v", mode, err)
				}
			})
		}
	})
}

func TestMatchReleaseAssetMatrixAndChecksums(t *testing.T) {
	assets := []registry.ReleaseAsset{
		{Name: "checksums.txt", DownloadURL: "https://example.test/checksums.txt"},
		{Name: "flowsk_1.2.0_linux_amd64.tar.gz.sig", DownloadURL: "https://example.test/sig"},
		{Name: "flowsk_1.2.0_linux_amd64.tar.gz", DownloadURL: "https://example.test/linux_amd64"},
		{Name: "flowsk_1.2.0_linux_arm64.tar.gz", DownloadURL: "https://example.test/linux_arm64"},
		{Name: "flowsk_1.2.0_darwin_amd64.tar.gz", DownloadURL: "https://example.test/darwin_amd64"},
		{Name: "flowsk_1.2.0_darwin_arm64.tar.gz", DownloadURL: "https://example.test/darwin_arm64"},
		{Name: "flowsk_1.2.0_windows_amd64.zip", DownloadURL: "https://example.test/windows_amd64"},
		{Name: "flowsk_1.2.0_windows_arm64.zip", DownloadURL: "https://example.test/windows_arm64"},
	}

	matrix := []struct {
		goos   string
		goarch string
		want   string
	}{
		{"linux", "amd64", "flowsk_1.2.0_linux_amd64.tar.gz"},
		{"linux", "arm64", "flowsk_1.2.0_linux_arm64.tar.gz"},
		{"darwin", "amd64", "flowsk_1.2.0_darwin_amd64.tar.gz"},
		{"darwin", "arm64", "flowsk_1.2.0_darwin_arm64.tar.gz"},
		{"windows", "amd64", "flowsk_1.2.0_windows_amd64.zip"},
		{"windows", "arm64", "flowsk_1.2.0_windows_arm64.zip"},
	}

	for _, tc := range matrix {
		got, ok := registry.MatchReleaseAsset(assets, tc.goos, tc.goarch)
		if !ok || got.Name != tc.want {
			t.Fatalf("MatchReleaseAsset(%s, %s) = (%+v, %t), want %q", tc.goos, tc.goarch, got, ok, tc.want)
		}
	}

	if _, ok := registry.MatchReleaseAsset(assets, "freebsd", "amd64"); ok {
		t.Fatal("expected freebsd/amd64 to not match any release asset")
	}
	if _, ok := registry.MatchReleaseAsset(assets, "", "amd64"); ok {
		t.Fatal("expected empty goos to return false")
	}

	sumA := strings.Repeat("a", 64)
	sumB := strings.Repeat("B", 64)
	rawChecksums := "# GoReleaser checksums\r\n" +
		sumA + "  flowsk_1.2.0_linux_amd64.tar.gz\r\n" +
		sumB + " *./flowsk_1.2.0_windows_amd64.zip\n\n"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/checksums.txt":
			_, _ = w.Write([]byte(rawChecksums))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := registry.NewClient(registry.Config{HTTPClient: srv.Client()})
	parsed, err := client.FetchChecksums(context.Background(), srv.URL+"/checksums.txt")
	if err != nil {
		t.Fatalf("FetchChecksums: %v", err)
	}
	if parsed["flowsk_1.2.0_linux_amd64.tar.gz"] != sumA {
		t.Fatalf("unexpected linux checksum: %+v", parsed)
	}
	if parsed["flowsk_1.2.0_windows_amd64.zip"] != strings.ToLower(sumB) {
		t.Fatalf("expected lowercase hex checksum for windows asset, got %+v", parsed)
	}

	if _, missingErr := client.FetchChecksums(context.Background(), srv.URL+"/missing.txt"); !errors.Is(missingErr, registry.ErrUnpublished) {
		t.Fatalf("expected ErrUnpublished for 404 checksums, got %v", missingErr)
	}

	for _, invalid := range []string{
		"",
		"   \n# comment only\n",
		"nothex  flowsk.tar.gz",
		strings.Repeat("a", 63) + "  flowsk.tar.gz",
		strings.Repeat("a", 64) + "  ../escape.tar.gz",
		strings.Repeat("a", 64) + "  flowsk.tar.gz\n" + strings.Repeat("b", 64) + "  flowsk.tar.gz",
		"onlyonefield",
	} {
		if _, err := registry.ParseChecksumsTXT(invalid); err == nil {
			t.Fatalf("expected ParseChecksumsTXT error for input %q", invalid)
		}
	}
}
