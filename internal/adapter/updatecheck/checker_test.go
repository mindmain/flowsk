// File checker_test.go exercises startup/periodic background update checks,
// offline and error resilience, semantic version comparisons, environment-driven
// configuration, Docker vs local deployment detection, and clean shutdown under -race.
package updatecheck_test

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mindmain/flowsk/internal/adapter/registry"
	"github.com/mindmain/flowsk/internal/adapter/updatecheck"
)

type stubFetcher struct {
	mu      sync.Mutex
	calls   int
	fn      func(ctx context.Context, call int, repo string) (registry.ReleaseInfo, error)
	callCh  chan struct{}
	lastCtx context.Context
}

func (s *stubFetcher) FetchLatestGitHubRelease(ctx context.Context, repo string) (registry.ReleaseInfo, error) {
	s.mu.Lock()
	s.calls++
	call := s.calls
	s.lastCtx = ctx
	fn := s.fn
	s.mu.Unlock()

	if s.callCh != nil {
		select {
		case s.callCh <- struct{}{}:
		default:
		}
	}

	return fn(ctx, call, repo)
}

func (s *stubFetcher) CallCount() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

func TestCheckerSemverComparisons(t *testing.T) {
	t.Parallel()

	tests := []struct {
		name          string
		current       string
		release       registry.ReleaseInfo
		mode          string
		wantAvailable bool
		wantCommands  []string
	}{
		{
			name:    "older_current_finds_update_local",
			current: "v1.1.0",
			release: registry.ReleaseInfo{
				TagName: "v1.2.0",
				HTMLURL: "https://github.com/mindmain/flowsk/releases/tag/v1.2.0",
			},
			mode:          updatecheck.DeploymentModeLocal,
			wantAvailable: true,
			wantCommands: []string{
				"flowsk update",
				"go install github.com/mindmain/flowsk/cmd/flowsk@v1.2.0",
			},
		},
		{
			name:    "older_current_finds_update_docker",
			current: "v1.1.0",
			release: registry.ReleaseInfo{
				TagName: "v1.2.0",
				HTMLURL: "https://github.com/mindmain/flowsk/releases/tag/v1.2.0",
			},
			mode:          updatecheck.DeploymentModeDocker,
			wantAvailable: true,
			wantCommands: []string{
				"flowsk update --docker",
				"docker compose pull && docker compose up -d",
			},
		},
		{
			name:    "equal_version_up_to_date",
			current: "v1.2.0",
			release: registry.ReleaseInfo{
				TagName: "v1.2.0",
				HTMLURL: "https://github.com/mindmain/flowsk/releases/tag/v1.2.0",
			},
			mode:          updatecheck.DeploymentModeLocal,
			wantAvailable: false,
		},
		{
			name:    "ahead_version_not_flagged",
			current: "v1.3.0",
			release: registry.ReleaseInfo{
				TagName: "v1.2.0",
				HTMLURL: "https://github.com/mindmain/flowsk/releases/tag/v1.2.0",
			},
			mode:          updatecheck.DeploymentModeLocal,
			wantAvailable: false,
		},
		{
			name:    "prerelease_current_upgrades_to_stable",
			current: "v1.2.0-rc.1",
			release: registry.ReleaseInfo{
				TagName: "v1.2.0",
				HTMLURL: "https://github.com/mindmain/flowsk/releases/tag/v1.2.0",
			},
			mode:          updatecheck.DeploymentModeLocal,
			wantAvailable: true,
			wantCommands: []string{
				"flowsk update",
				"go install github.com/mindmain/flowsk/cmd/flowsk@v1.2.0",
			},
		},
		{
			name:    "stable_current_does_not_downgrade_to_prerelease",
			current: "v1.2.0",
			release: registry.ReleaseInfo{
				TagName:    "v1.2.0-rc.2",
				Prerelease: true,
				HTMLURL:    "https://github.com/mindmain/flowsk/releases/tag/v1.2.0-rc.2",
			},
			mode:          updatecheck.DeploymentModeLocal,
			wantAvailable: false,
		},
		{
			name:    "unparseable_dev_build_not_flagged",
			current: "dev",
			release: registry.ReleaseInfo{
				TagName: "v1.2.0",
				HTMLURL: "https://github.com/mindmain/flowsk/releases/tag/v1.2.0",
			},
			mode:          updatecheck.DeploymentModeLocal,
			wantAvailable: false,
		},
		{
			name:    "draft_release_never_flagged",
			current: "v1.0.0",
			release: registry.ReleaseInfo{
				TagName: "v9.9.9",
				Draft:   true,
			},
			mode:          updatecheck.DeploymentModeLocal,
			wantAvailable: false,
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			fetcher := &stubFetcher{
				fn: func(_ context.Context, _ int, _ string) (registry.ReleaseInfo, error) {
					return tc.release, nil
				},
			}
			c := updatecheck.NewChecker(updatecheck.Config{
				Repo:           "mindmain/flowsk",
				CurrentVersion: tc.current,
				DeploymentMode: tc.mode,
				Fetcher:        fetcher,
			})

			st := c.CheckOnce(context.Background())
			if st.UpdateAvailable != tc.wantAvailable {
				t.Fatalf("UpdateAvailable = %t, want %t (status=%+v)", st.UpdateAvailable, tc.wantAvailable, st)
			}
			if !slices.Equal(st.UpgradeCommands, tc.wantCommands) {
				t.Fatalf("UpgradeCommands = %v, want %v", st.UpgradeCommands, tc.wantCommands)
			}
			if st.CheckedAt == "" {
				t.Fatal("expected non-empty CheckedAt timestamp")
			}
			if st.LastError != "" {
				t.Fatalf("expected empty LastError, got %q", st.LastError)
			}
		})
	}
}

func TestCheckerOfflineAndErrorResiliencePreservesPriorSuccess(t *testing.T) {
	t.Parallel()

	var failNext atomic.Bool
	fetcher := &stubFetcher{
		fn: func(_ context.Context, call int, _ string) (registry.ReleaseInfo, error) {
			if failNext.Load() {
				if call == 2 {
					return registry.ReleaseInfo{}, registry.ErrUnpublished
				}
				return registry.ReleaseInfo{}, errors.New("dial tcp: network unreachable")
			}
			return registry.ReleaseInfo{
				TagName: "v2.0.0",
				HTMLURL: "https://github.com/mindmain/flowsk/releases/tag/v2.0.0",
			}, nil
		},
	}

	c := updatecheck.NewChecker(updatecheck.Config{
		Repo:           "mindmain/flowsk",
		CurrentVersion: "v1.0.0",
		DeploymentMode: updatecheck.DeploymentModeLocal,
		Fetcher:        fetcher,
	})

	first := c.CheckOnce(context.Background())
	if !first.UpdateAvailable || first.LatestVersion != "v2.0.0" || first.LastError != "" {
		t.Fatalf("unexpected initial success status: %+v", first)
	}

	// Simulate transient registry unpublished / network outage; prior LatestVersion and UpdateAvailable must remain intact.
	failNext.Store(true)
	second := c.CheckOnce(context.Background())
	if !second.UpdateAvailable || second.LatestVersion != "v2.0.0" {
		t.Fatalf("error check cleared prior release state: %+v", second)
	}
	if second.LastError == "" || second.CheckedAt == "" {
		t.Fatalf("expected LastError and CheckedAt on failed check: %+v", second)
	}
	if len(second.UpgradeCommands) != 2 {
		t.Fatalf("expected UpgradeCommands preserved on transient error, got %v", second.UpgradeCommands)
	}

	// Subsequent recovery clears LastError.
	failNext.Store(false)
	third := c.CheckOnce(context.Background())
	if third.LastError != "" || !third.UpdateAvailable || third.LatestVersion != "v2.0.0" {
		t.Fatalf("expected clean recovery after outage, got %+v", third)
	}
}

func TestCheckerStartPeriodicRefreshCallbackAndCleanShutdown(t *testing.T) {
	t.Parallel()

	callCh := make(chan struct{}, 10)
	fetcher := &stubFetcher{
		callCh: callCh,
		fn: func(_ context.Context, call int, _ string) (registry.ReleaseInfo, error) {
			if call == 1 {
				return registry.ReleaseInfo{TagName: "v1.0.0"}, nil
			}
			return registry.ReleaseInfo{
				TagName: "v1.5.0",
				HTMLURL: "https://github.com/mindmain/flowsk/releases/tag/v1.5.0",
			}, nil
		},
	}

	var callbackMu sync.Mutex
	var notified []updatecheck.UpdateStatus

	c := updatecheck.NewChecker(updatecheck.Config{
		Repo:                "mindmain/flowsk",
		CurrentVersion:      "v1.0.0",
		Interval:            15 * time.Millisecond,
		MinIntervalOverride: 10 * time.Millisecond,
		DeploymentMode:      updatecheck.DeploymentModeLocal,
		Fetcher:             fetcher,
		OnUpdateAvailable: func(st updatecheck.UpdateStatus) {
			callbackMu.Lock()
			notified = append(notified, st)
			callbackMu.Unlock()
		},
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	// Calling Start twice must be idempotent.
	c.Start(ctx)
	c.Start(ctx)

	// Wait for at least 3 checks (1 immediate + 2 periodic ticks).
	for i := range 3 {
		select {
		case <-callCh:
		case <-time.After(2 * time.Second):
			t.Fatalf("timed out waiting for check #%d", i+1)
		}
	}

	cancel()
	done := make(chan struct{})
	go func() {
		c.Wait()
		close(done)
	}()

	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Checker.Wait did not finish promptly after context cancel")
	}

	st := c.Status()
	if !st.UpdateAvailable || st.LatestVersion != "v1.5.0" {
		t.Fatalf("unexpected final status after periodic refresh: %+v", st)
	}

	// Verify defensive clone of UpgradeCommands slice.
	st.UpgradeCommands[0] = "mutated"
	if c.Status().UpgradeCommands[0] == "mutated" {
		t.Fatal("Status() leaked mutable UpgradeCommands slice backing array")
	}

	callbackMu.Lock()
	defer callbackMu.Unlock()
	if len(notified) != 1 || notified[0].LatestVersion != "v1.5.0" {
		t.Fatalf("expected OnUpdateAvailable once for v1.5.0 discovery, got %+v", notified)
	}
}

func TestCheckerDisabledSkipsNetworkAndGoroutine(t *testing.T) {
	t.Parallel()

	fetcher := &stubFetcher{
		fn: func(_ context.Context, _ int, _ string) (registry.ReleaseInfo, error) {
			t.Fatal("disabled checker must never call fetcher")
			return registry.ReleaseInfo{}, nil
		},
	}

	c := updatecheck.NewChecker(updatecheck.Config{
		CurrentVersion: "v1.0.0",
		Disabled:       true,
		Fetcher:        fetcher,
	})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	c.Start(ctx)
	st := c.CheckOnce(ctx)
	cancel()
	c.Wait()

	if fetcher.CallCount() != 0 {
		t.Fatalf("expected 0 fetcher calls when disabled, got %d", fetcher.CallCount())
	}
	if !st.Disabled || st.UpdateAvailable {
		t.Fatalf("unexpected disabled status: %+v", st)
	}
}

func TestCheckerBoundsTimeoutWithSlowRegistryServer(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-r.Context().Done():
			return
		case <-time.After(500 * time.Millisecond):
			w.WriteHeader(http.StatusOK)
		}
	}))
	defer srv.Close()

	regClient := registry.NewClient(registry.Config{
		GitHubAPIBase: srv.URL,
		Timeout:       2 * time.Second,
	})

	c := updatecheck.NewChecker(updatecheck.Config{
		CurrentVersion: "v1.0.0",
		Timeout:        50 * time.Millisecond,
		Fetcher:        regClient,
	})

	start := time.Now()
	st := c.CheckOnce(context.Background())
	elapsed := time.Since(start)

	if st.LastError == "" {
		t.Fatalf("expected timeout error recorded in LastError, got %+v", st)
	}
	if elapsed >= 400*time.Millisecond {
		t.Fatalf("expected bounded 50ms check timeout, took %v", elapsed)
	}
}

func TestConfigFromEnvAndDetectDeploymentMode(t *testing.T) {
	t.Setenv("FLOWSK_UPDATE_CHECK_INTERVAL", "5s")
	t.Setenv("FLOWSK_DISABLE_UPDATE_CHECK", "true")
	t.Setenv("FLOWSK_GITHUB_REPO", "custom/flowsk-fork")
	t.Setenv("FLOWSK_DOCKER", "true")

	cfg := updatecheck.ConfigFromEnv()
	if cfg.Interval != updatecheck.MinInterval {
		t.Fatalf("Interval = %v, want clamped %v", cfg.Interval, updatecheck.MinInterval)
	}
	if !cfg.Disabled {
		t.Fatal("expected Disabled=true when FLOWSK_DISABLE_UPDATE_CHECK=true")
	}
	if cfg.Repo != "custom/flowsk-fork" {
		t.Fatalf("Repo = %q, want custom/flowsk-fork", cfg.Repo)
	}
	if cfg.DeploymentMode != updatecheck.DeploymentModeDocker {
		t.Fatalf("DeploymentMode = %q, want docker", cfg.DeploymentMode)
	}

	t.Setenv("FLOWSK_DOCKER", "false")
	if _, err := os.Stat("/.dockerenv"); err != nil {
		if got := updatecheck.DetectDeploymentMode(); got != updatecheck.DeploymentModeLocal {
			t.Fatalf("DetectDeploymentMode() = %q, want local", got)
		}
	}
}
