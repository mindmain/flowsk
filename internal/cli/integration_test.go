// File integration_test.go verifies `flowsk integration clickup` command discovery,
// local Cobra flag validation, DefaultDependencies sentinel behavior, write-only
// token input (`--token-stdin`, `FLOWSK_CLICKUP_TOKEN`) with redacted outputs across
// all renderers, and dual-mode client delegation.
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type mockIntegrationClient struct {
	configureFn func(ctx context.Context, in IntegrationConfigureInput) (IntegrationConnectionView, error)
	testFn      func(ctx context.Context, in IntegrationTestInput) (IntegrationTestView, error)
	discoverFn  func(ctx context.Context, in IntegrationDiscoverInput) (IntegrationHierarchyView, error)
	bindFn      func(ctx context.Context, in IntegrationBindInput) (IntegrationBindingView, error)
	unbindFn    func(ctx context.Context, in IntegrationUnbindInput) (IntegrationUnbindView, error)
	statusFn     func(ctx context.Context, workspaceRef, projectRef, provider string) (IntegrationStatusView, error)
	syncFn       func(ctx context.Context, in IntegrationSyncInput) (IntegrationTriggerSyncView, error)
	listConnsFn  func(ctx context.Context, workspaceRef, provider string) (IntegrationConnectionsListView, error)
	deleteConnFn func(ctx context.Context, in IntegrationDeleteConnectionInput) (IntegrationDeleteConnectionView, error)
	syncReplyFn  func(ctx context.Context, in IntegrationSyncRepliesInput) (IntegrationSyncRepliesView, error)
}

func (m *mockIntegrationClient) Configure(ctx context.Context, in IntegrationConfigureInput) (IntegrationConnectionView, error) {
	if m.configureFn != nil {
		return m.configureFn(ctx, in)
	}
	return IntegrationConnectionView{}, nil
}

func (m *mockIntegrationClient) Test(ctx context.Context, in IntegrationTestInput) (IntegrationTestView, error) {
	if m.testFn != nil {
		return m.testFn(ctx, in)
	}
	return IntegrationTestView{}, nil
}

func (m *mockIntegrationClient) Discover(ctx context.Context, in IntegrationDiscoverInput) (IntegrationHierarchyView, error) {
	if m.discoverFn != nil {
		return m.discoverFn(ctx, in)
	}
	return IntegrationHierarchyView{}, nil
}

func (m *mockIntegrationClient) Bind(ctx context.Context, in IntegrationBindInput) (IntegrationBindingView, error) {
	if m.bindFn != nil {
		return m.bindFn(ctx, in)
	}
	return IntegrationBindingView{}, nil
}

func (m *mockIntegrationClient) Unbind(ctx context.Context, in IntegrationUnbindInput) (IntegrationUnbindView, error) {
	if m.unbindFn != nil {
		return m.unbindFn(ctx, in)
	}
	return IntegrationUnbindView{}, nil
}

func (m *mockIntegrationClient) Status(ctx context.Context, workspaceRef, projectRef, provider string) (IntegrationStatusView, error) {
	if m.statusFn != nil {
		return m.statusFn(ctx, workspaceRef, projectRef, provider)
	}
	return IntegrationStatusView{}, nil
}

func (m *mockIntegrationClient) Sync(ctx context.Context, in IntegrationSyncInput) (IntegrationTriggerSyncView, error) {
	if m.syncFn != nil {
		return m.syncFn(ctx, in)
	}
	return IntegrationTriggerSyncView{}, nil
}

func (m *mockIntegrationClient) ListConnections(ctx context.Context, workspaceRef, provider string) (IntegrationConnectionsListView, error) {
	if m.listConnsFn != nil {
		return m.listConnsFn(ctx, workspaceRef, provider)
	}
	return IntegrationConnectionsListView{Provider: provider}, nil
}

func (m *mockIntegrationClient) DeleteConnection(ctx context.Context, in IntegrationDeleteConnectionInput) (IntegrationDeleteConnectionView, error) {
	if m.deleteConnFn != nil {
		return m.deleteConnFn(ctx, in)
	}
	return IntegrationDeleteConnectionView{Provider: in.Provider, Deleted: true}, nil
}

func (m *mockIntegrationClient) SyncReplies(ctx context.Context, in IntegrationSyncRepliesInput) (IntegrationSyncRepliesView, error) {
	if m.syncReplyFn != nil {
		return m.syncReplyFn(ctx, in)
	}
	return IntegrationSyncRepliesView{Provider: in.Provider}, nil
}

type mockIntegrationDeps struct {
	Dependencies
	client IntegrationClient
}

func (d *mockIntegrationDeps) IntegrationClient() IntegrationClient {
	return d.client
}

func execIntegrationCLI(t *testing.T, deps Dependencies, stdin string, args ...string) (string, string, error) {
	t.Helper()
	root := NewRootCommand(deps)
	var stdout, stderr bytes.Buffer
	root.SetOut(&stdout)
	root.SetErr(&stderr)
	if stdin != "" {
		root.SetIn(strings.NewReader(stdin))
	} else {
		root.SetIn(&bytes.Buffer{})
	}
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	return stdout.String(), stderr.String(), err
}

func TestIntegrationClickUpTreeValidationAndSentinel(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))
	t.Setenv("FLOWSK_CLICKUP_TOKEN", "")

	root := NewRootCommand(DefaultDependencies())
	for _, tc := range []struct {
		args []string
		want string
	}{
		{args: []string{"integration", "clickup", "configure"}, want: "configure"},
		{args: []string{"integration", "clickup", "test"}, want: "test"},
		{args: []string{"integration", "clickup", "discover"}, want: "discover"},
		{args: []string{"integration", "clickup", "bind"}, want: "bind"},
		{args: []string{"integration", "clickup", "unbind"}, want: "unbind"},
		{args: []string{"integration", "clickup", "status"}, want: "status"},
		{args: []string{"integration", "clickup", "sync"}, want: "sync"},
		{args: []string{"integrations", "cu", "status"}, want: "status"},
	} {
		found, rem, err := root.Find(tc.args)
		if err != nil {
			t.Fatalf("root.Find(%v): %v", tc.args, err)
		}
		if len(rem) != 0 || found == nil || found.Name() != tc.want {
			t.Fatalf("root.Find(%v) = (%v, rem=%v), want %s", tc.args, found, rem, tc.want)
		}
	}

	validationErrCases := []struct {
		name  string
		stdin string
		args  []string
	}{
		{name: "enable_and_disable", args: []string{"integration", "clickup", "configure", "--enable", "--disable"}},
		{name: "token_and_stdin", stdin: "pk_secret", args: []string{"integration", "clickup", "configure", "--token", "pk_other", "--token-stdin"}},
		{name: "clear_and_token", args: []string{"integration", "clickup", "configure", "--clear-token", "--token", "pk_other"}},
		{name: "empty_stdin", stdin: "   \n", args: []string{"integration", "clickup", "configure", "--token-stdin"}},
		{name: "poll_too_short", args: []string{"integration", "clickup", "configure", "--poll-interval", "30s"}},
		{name: "poll_negative", args: []string{"integration", "clickup", "configure", "--poll-interval", "-60s"}},
		{name: "base_url_bad_scheme", args: []string{"integration", "clickup", "configure", "--base-url", "ftp://api.clickup.com/api/v2"}},
		{name: "base_url_userinfo", args: []string{"integration", "clickup", "configure", "--base-url", "https://user:secret@api.clickup.com/api/v2"}},
		{name: "base_url_query", args: []string{"integration", "clickup", "configure", "--base-url", "https://api.clickup.com/api/v2?q=1"}},
		{name: "base_url_fragment", args: []string{"integration", "clickup", "configure", "--base-url", "https://api.clickup.com/api/v2#frag"}},
		{name: "base_url_missing_host", args: []string{"integration", "clickup", "configure", "--base-url", "https://:8080/api/v2"}},
		{name: "base_url_not_url", args: []string{"integration", "clickup", "configure", "--base-url", "not-a-url"}},
		{name: "bind_missing_list", args: []string{"integration", "clickup", "bind", "--project", "CORE"}},
		{name: "bind_bad_direction", args: []string{"integration", "clickup", "bind", "--list", "lst_1", "--direction", "both"}},
		{name: "bind_bad_status_map", args: []string{"integration", "clickup", "bind", "--list", "lst_1", "--status-map", "brokenpair"}},
		{name: "bind_bad_status_target", args: []string{"integration", "clickup", "bind", "--list", "lst_1", "--status-map", "qa=invalid_state"}},
		{name: "unbind_missing_target", args: []string{"integration", "clickup", "unbind"}},
		{name: "unbind_bad_binding_uuid", args: []string{"integration", "clickup", "unbind", "--binding-id", "not-a-uuid"}},
		{name: "unbind_nil_binding_uuid", args: []string{"integration", "clickup", "unbind", "--binding-id", "00000000-0000-0000-0000-000000000000"}},
		{name: "unbind_empty_binding_with_list", args: []string{"integration", "clickup", "unbind", "--list", "lst_1", "--binding-id", ""}},
		{name: "sync_bad_binding_uuid", args: []string{"integration", "clickup", "sync", "--binding-id", "not-a-uuid"}},
		{name: "sync_nil_binding_uuid", args: []string{"integration", "clickup", "sync", "--binding-id", "00000000-0000-0000-0000-000000000000"}},
		{name: "sync_empty_binding_uuid", args: []string{"integration", "clickup", "sync", "--binding-id", ""}},
	}
	for _, tc := range validationErrCases {
		_, _, err := execIntegrationCLI(t, DefaultDependencies(), tc.stdin, tc.args...)
		if err == nil {
			t.Fatalf("%s: expected validation error, got nil", tc.name)
		}
		if errors.Is(err, ErrNotImplemented) {
			t.Fatalf("%s: flag validation ran after dependency nil check: %v", tc.name, err)
		}
	}

	sentinelCases := [][]string{
		{"integration", "clickup", "configure", "--poll-interval", "5m"},
		{"integration", "clickup", "test"},
		{"integration", "clickup", "discover"},
		{"integration", "clickup", "bind", "--project", "CORE", "--list", "lst_1", "--direction", "two_way_status"},
		{"integration", "clickup", "unbind", "--binding-id", "00000000-0000-0000-0000-000000000001"},
		{"integration", "clickup", "status"},
		{"integration", "clickup", "sync", "--dry-run"},
	}
	for _, args := range sentinelCases {
		_, _, err := execIntegrationCLI(t, DefaultDependencies(), "", args...)
		if !errors.Is(err, ErrNotImplemented) {
			t.Fatalf("%v: got err=%v, want ErrNotImplemented", args, err)
		}
	}
}

func TestIntegrationClickUpConfigureRedactsTokenAndReadsStdinOrEnv(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))
	const rawSecret = "pk_secret_987654321_XYZ9"

	var captured IntegrationConfigureInput
	client := &mockIntegrationClient{
		configureFn: func(_ context.Context, in IntegrationConfigureInput) (IntegrationConnectionView, error) {
			captured = in
			return IntegrationConnectionView{
				ID:                  "conn-1",
				WorkspaceID:         "ws-1",
				Provider:            "clickup",
				DisplayName:         "Team ClickUp",
				HasAPIToken:         in.APIToken != "" && !in.ClearAPIToken,
				APITokenHint:        "pk_...XYZ9",
				Enabled:             in.Enabled != nil && *in.Enabled,
				PollIntervalSeconds: 300,
				CreatedAt:           time.Now().UTC(),
				UpdatedAt:           time.Now().UTC(),
			}, nil
		},
	}
	deps := &mockIntegrationDeps{Dependencies: DefaultDependencies(), client: client}

	for _, format := range []string{"json", "human", "compact"} {
		stdout, stderr, err := execIntegrationCLI(
			t, deps, rawSecret+"\n",
			"integration", "clickup", "configure",
			"--token-stdin", "--poll-interval", "5m", "--enable",
			"--format", format,
		)
		if err != nil {
			t.Fatalf("configure (%s) failed: %v", format, err)
		}
		if captured.APIToken != rawSecret {
			t.Fatalf("captured token = %q, want %q", captured.APIToken, rawSecret)
		}
		if captured.PollIntervalSeconds == nil || *captured.PollIntervalSeconds != 300 {
			t.Fatalf("captured poll = %v, want 300", captured.PollIntervalSeconds)
		}
		if captured.Enabled == nil || !*captured.Enabled {
			t.Fatalf("captured enabled = %v, want true", captured.Enabled)
		}
		if strings.Contains(stdout, rawSecret) || strings.Contains(stderr, rawSecret) {
			t.Fatalf("raw token leaked in %s output! stdout=%q stderr=%q", format, stdout, stderr)
		}
		if !strings.Contains(stdout, "pk_...XYZ9") {
			t.Fatalf("expected masked hint in %s output, got: %s", format, stdout)
		}
	}

	// Verify FLOWSK_CLICKUP_TOKEN env fallback when no local flags are provided (including with global --format).
	t.Setenv("FLOWSK_CLICKUP_TOKEN", rawSecret)
	captured = IntegrationConfigureInput{}
	stdout, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "configure", "--format", "json")
	if err != nil {
		t.Fatalf("env configure failed: %v", err)
	}
	if captured.APIToken != rawSecret {
		t.Fatalf("env fallback captured token = %q, want %q", captured.APIToken, rawSecret)
	}
	if strings.Contains(stdout, rawSecret) {
		t.Fatalf("raw env token leaked in JSON output: %s", stdout)
	}

	// Verify bare `configure` without even global flags also applies FLOWSK_CLICKUP_TOKEN.
	captured = IntegrationConfigureInput{}
	if _, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "configure"); err != nil {
		t.Fatalf("bare env configure failed: %v", err)
	}
	if captured.APIToken != rawSecret {
		t.Fatalf("bare env fallback captured token = %q, want %q", captured.APIToken, rawSecret)
	}

	// Verify partial non-token updates do NOT silently overwrite a saved token with FLOWSK_CLICKUP_TOKEN.
	for _, tc := range []struct {
		name string
		args []string
		check func(t *testing.T, in IntegrationConfigureInput)
	}{
		{
			name: "poll_interval_only",
			args: []string{"integration", "clickup", "configure", "--poll-interval", "5m", "--format", "json"},
			check: func(t *testing.T, in IntegrationConfigureInput) {
				t.Helper()
				if in.PollIntervalSeconds == nil || *in.PollIntervalSeconds != 300 {
					t.Fatalf("PollIntervalSeconds = %v, want 300", in.PollIntervalSeconds)
				}
			},
		},
		{
			name: "base_url_and_enable",
			args: []string{"integration", "clickup", "configure", "--base-url", "https://proxy.example.com/api/v2", "--enable"},
			check: func(t *testing.T, in IntegrationConfigureInput) {
				t.Helper()
				if in.APIBaseURL == nil || *in.APIBaseURL != "https://proxy.example.com/api/v2" {
					t.Fatalf("APIBaseURL = %v, want https://proxy.example.com/api/v2", in.APIBaseURL)
				}
				if in.Enabled == nil || !*in.Enabled {
					t.Fatalf("Enabled = %v, want true", in.Enabled)
				}
			},
		},
		{
			name: "clear_base_url_only",
			args: []string{"integration", "clickup", "configure", "--base-url", ""},
			check: func(t *testing.T, in IntegrationConfigureInput) {
				t.Helper()
				if in.APIBaseURL == nil || *in.APIBaseURL != "" {
					t.Fatalf("APIBaseURL = %v, want empty string", in.APIBaseURL)
				}
			},
		},
		{
			name: "display_name_only",
			args: []string{"integration", "clickup", "configure", "--display-name", "Workspace CU"},
			check: func(t *testing.T, in IntegrationConfigureInput) {
				t.Helper()
				if in.DisplayName == nil || *in.DisplayName != "Workspace CU" {
					t.Fatalf("DisplayName = %v, want Workspace CU", in.DisplayName)
				}
			},
		},
		{
			name: "disable_and_default_team",
			args: []string{"integration", "clickup", "configure", "--disable", "--default-team-id", "tm-99", "--default-team-name", "Platform"},
			check: func(t *testing.T, in IntegrationConfigureInput) {
				t.Helper()
				if in.Enabled == nil || *in.Enabled {
					t.Fatalf("Enabled = %v, want false", in.Enabled)
				}
				if in.DefaultTeamID == nil || *in.DefaultTeamID != "tm-99" {
					t.Fatalf("DefaultTeamID = %v, want tm-99", in.DefaultTeamID)
				}
				if in.DefaultTeamName == nil || *in.DefaultTeamName != "Platform" {
					t.Fatalf("DefaultTeamName = %v, want Platform", in.DefaultTeamName)
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			captured = IntegrationConfigureInput{}
			if _, _, err := execIntegrationCLI(t, deps, "", tc.args...); err != nil {
				t.Fatalf("partial configure %s failed: %v", tc.name, err)
			}
			if captured.APIToken != "" {
				t.Fatalf("%s unexpectedly picked up FLOWSK_CLICKUP_TOKEN (%q) during partial update", tc.name, captured.APIToken)
			}
			tc.check(t, captured)
		})
	}
}

func TestIntegrationClickUpBindUnbindDiscoverStatusSync(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))
	t.Setenv("FLOWSK_CLICKUP_TOKEN", "")

	var (
		gotBind   IntegrationBindInput
		gotUnbind IntegrationUnbindInput
		gotSync   IntegrationSyncInput
	)
	now := time.Now().UTC()
	client := &mockIntegrationClient{
		testFn: func(_ context.Context, in IntegrationTestInput) (IntegrationTestView, error) {
			return IntegrationTestView{
				Provider: in.Provider,
				OK:       true,
				User:     IntegrationUserView{ID: "u1", Username: "ada"},
				Teams:    []IntegrationTeamView{{ID: "tm1", Name: "Acme"}},
			}, nil
		},
		discoverFn: func(_ context.Context, in IntegrationDiscoverInput) (IntegrationHierarchyView, error) {
			return IntegrationHierarchyView{
				Provider: in.Provider,
				User:     IntegrationUserView{ID: "u1", Username: "ada"},
				Teams: []IntegrationTeamView{{
					ID:   "tm1",
					Name: "Acme",
					Spaces: []IntegrationSpaceView{{
						ID:   "sp1",
						Name: "Engineering",
						FolderlessLists: []IntegrationListView{{
							ID:   "lst_42",
							Name: "Sprint Backlog",
							Statuses: []IntegrationStatusOptionView{
								{Name: "to do", Type: "open"},
								{Name: "done", Type: "closed"},
							},
						}},
					}},
				}},
			}, nil
		},
		bindFn: func(_ context.Context, in IntegrationBindInput) (IntegrationBindingView, error) {
			gotBind = in
			return IntegrationBindingView{
				ID:             "bind-1",
				WorkspaceID:    "ws-1",
				ProjectID:      in.Project,
				ConnectionID:   "conn-1",
				Provider:       in.Provider,
				ExternalListID: in.ExternalListID,
				SyncDirection:  in.SyncDirection,
				StatusMapping:  in.StatusMapping,
				Enabled:        in.Enabled,
				LastSyncStatus: "idle",
				CreatedAt:      now,
				UpdatedAt:      now,
			}, nil
		},
		unbindFn: func(_ context.Context, in IntegrationUnbindInput) (IntegrationUnbindView, error) {
			gotUnbind = in
			return IntegrationUnbindView{
				WorkspaceID:    "ws-1",
				Provider:       in.Provider,
				ProjectID:      in.Project,
				BindingID:      "bind-1",
				ExternalListID: in.ExternalListID,
				Removed:        true,
			}, nil
		},
		statusFn: func(_ context.Context, _, _, provider string) (IntegrationStatusView, error) {
			return IntegrationStatusView{
				WorkspaceID: "ws-1",
				Provider:    provider,
				Connection: &IntegrationConnectionView{
					ID:                  "conn-1",
					Provider:            provider,
					HasAPIToken:         true,
					APITokenHint:        "pk_...EF99",
					Enabled:             true,
					PollIntervalSeconds: 120,
				},
				Bindings: []IntegrationBindingView{{
					ID:             "bind-1",
					ProjectID:      "CORE",
					Provider:       provider,
					ExternalListID: "lst_42",
					SyncDirection:  "two_way_status",
					LastSyncStatus: "ok",
					Enabled:        true,
				}},
			}, nil
		},
		syncFn: func(_ context.Context, in IntegrationSyncInput) (IntegrationTriggerSyncView, error) {
			gotSync = in
			return IntegrationTriggerSyncView{
				Provider: in.Provider,
				Summary: IntegrationSyncSummaryView{
					Provider: in.Provider,
					DryRun:   in.DryRun,
					Fetched:  3,
					Created:  2,
					Updated:  1,
				},
			}, nil
		},
	}
	deps := &mockIntegrationDeps{Dependencies: DefaultDependencies(), client: client}

	if stdout, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "test", "--format", "json"); err != nil {
		t.Fatalf("test cmd failed: %v", err)
	} else if !strings.Contains(stdout, `"ok": true`) {
		t.Fatalf("unexpected test output: %s", stdout)
	}

	if stdout, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "discover", "--team", "tm1", "--format", "human"); err != nil {
		t.Fatalf("discover cmd failed: %v", err)
	} else if !strings.Contains(stdout, "Sprint Backlog") || !strings.Contains(stdout, "lst_42") {
		t.Fatalf("unexpected discover output: %s", stdout)
	}

	if stdout, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "discover", "--team", "tm1", "--format", "tsv"); err != nil {
		t.Fatalf("discover tsv cmd failed: %v", err)
	} else {
		wantTSV := "clickup\ttm1\tAcme\tsp1\tEngineering\t-\t-\tlst_42\tSprint Backlog\tto do, done\n"
		if stdout != wantTSV {
			t.Fatalf("unexpected discover TSV output:\ngot:  %q\nwant: %q", stdout, wantTSV)
		}
	}

	// Verify IntegrationHierarchyView TSV rendering includes folder-nested lists as well.
	var hierTSV bytes.Buffer
	if err := renderTSV(&hierTSV, IntegrationHierarchyView{
		Provider: "clickup",
		Teams: []IntegrationTeamView{{
			ID:   "tm1",
			Name: "Acme",
			Spaces: []IntegrationSpaceView{{
				ID:   "sp1",
				Name: "Engineering",
				Folders: []IntegrationFolderView{{
					ID:   "fl1",
					Name: "Core",
					Lists: []IntegrationListView{{
						ID:   "lst_10",
						Name: "Backend\tAPI",
						Statuses: []IntegrationStatusOptionView{
							{Name: "open"},
							{Name: "closed"},
						},
					}},
				}},
			}},
		}},
	}); err != nil {
		t.Fatalf("renderTSV IntegrationHierarchyView failed: %v", err)
	}
	if wantFolderTSV := "clickup\ttm1\tAcme\tsp1\tEngineering\tfl1\tCore\tlst_10\tBackend API\topen, closed\n"; hierTSV.String() != wantFolderTSV {
		t.Fatalf("unexpected folder hierarchy TSV:\ngot:  %q\nwant: %q", hierTSV.String(), wantFolderTSV)
	}

	// Verify IntegrationStatusView TSV rendering when connection is unconfigured.
	var unconfTSV bytes.Buffer
	if err := renderTSV(&unconfTSV, IntegrationStatusView{Provider: "clickup"}); err != nil {
		t.Fatalf("renderTSV unconfigured IntegrationStatusView failed: %v", err)
	}
	if wantUnconf := "connection\tclickup\tfalse\t-\tfalse\t0\t-\t-\t0\n"; unconfTSV.String() != wantUnconf {
		t.Fatalf("unexpected unconfigured status TSV:\ngot:  %q\nwant: %q", unconfTSV.String(), wantUnconf)
	}

	// Verify bind defaults --direction to "two_way_status" per FLOWSK-Q6.
	gotBind = IntegrationBindInput{}
	if _, _, err := execIntegrationCLI(
		t, deps, "",
		"integration", "clickup", "bind",
		"--project", "CORE",
		"--list", "lst_42",
	); err != nil {
		t.Fatalf("default bind cmd failed: %v", err)
	}
	if gotBind.SyncDirection != "two_way_status" {
		t.Fatalf("default bind SyncDirection = %q, want two_way_status", gotBind.SyncDirection)
	}
	if dir, err := validateIntegrationSyncDirection(""); err != nil || dir != "two_way_status" {
		t.Fatalf("validateIntegrationSyncDirection(\"\") = (%q, %v), want (two_way_status, nil)", dir, err)
	}

	_, _, err := execIntegrationCLI(
		t, deps, "",
		"integration", "clickup", "bind",
		"--project", "CORE",
		"--list", "lst_42",
		"--list-name", "Sprint Backlog",
		"--direction", "pull_only",
		"--mine", "--include-closed",
		"--status-map", "in dev=in_progress,push:done=complete",
	)
	if err != nil {
		t.Fatalf("bind cmd failed: %v", err)
	}
	if gotBind.Project != "CORE" || gotBind.ExternalListID != "lst_42" || gotBind.SyncDirection != "pull_only" || !gotBind.OnlyAssignedToMe || !gotBind.IncludeClosed || !gotBind.Enabled {
		t.Fatalf("unexpected bind input: %+v", gotBind)
	}
	if gotBind.StatusMapping.PullMap["in dev"] != "in_progress" || gotBind.StatusMapping.PushMap["in_progress"] != "in dev" || gotBind.StatusMapping.PushMap["done"] != "complete" {
		t.Fatalf("unexpected status mapping: %+v", gotBind.StatusMapping)
	}

	if stdout, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "status", "--format", "compact"); err != nil {
		t.Fatalf("status cmd failed: %v", err)
	} else if !strings.Contains(stdout, "integration_status provider=clickup configured=true") || !strings.Contains(stdout, "scope=list target=lst_42") {
		t.Fatalf("unexpected compact status output: %s", stdout)
	}

	// Verify status --format tsv renders dedicated TSV columns and never exposes raw tokens.
	t.Setenv("FLOWSK_CLICKUP_TOKEN", "pk_never_expose_raw_secret_EF99")
	if stdout, stderr, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "status", "--format", "tsv"); err != nil {
		t.Fatalf("status tsv cmd failed: %v", err)
	} else {
		if strings.Contains(stdout, "pk_never_expose_raw_secret_EF99") || strings.Contains(stderr, "pk_never_expose_raw_secret_EF99") {
			t.Fatalf("raw token leaked in status TSV output! stdout=%q stderr=%q", stdout, stderr)
		}
		if strings.Contains(stdout, "integration_status ") {
			t.Fatalf("status TSV unexpectedly fell back to compact renderer: %q", stdout)
		}
		lines := strings.Split(strings.TrimSuffix(stdout, "\n"), "\n")
		if len(lines) != 2 {
			t.Fatalf("expected 2 TSV lines (connection + binding), got %d: %q", len(lines), stdout)
		}
		if lines[0] != "connection\tclickup\ttrue\tpk_...EF99\ttrue\t120\t-\t-\t1" {
			t.Fatalf("unexpected connection TSV line: %q", lines[0])
		}
		if lines[1] != "binding\tbind-1\tCORE\tclickup\tlst_42\t-\ttwo_way_status\ttrue\tok" {
			t.Fatalf("unexpected binding TSV line: %q", lines[1])
		}
	}
	t.Setenv("FLOWSK_CLICKUP_TOKEN", "")

	syncOut, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "sync", "--project", "CORE", "--dry-run", "--format", "json")
	if err != nil {
		t.Fatalf("sync cmd failed: %v", err)
	}
	if !gotSync.DryRun || gotSync.Project != "CORE" {
		t.Fatalf("unexpected sync input: %+v", gotSync)
	}
	var parsedSync IntegrationTriggerSyncView
	if err := json.Unmarshal([]byte(syncOut), &parsedSync); err != nil {
		t.Fatalf("unmarshal sync JSON: %v\n%s", err, syncOut)
	}
	if parsedSync.Summary.Created != 2 || !parsedSync.Summary.DryRun {
		t.Fatalf("unexpected parsed sync output: %+v", parsedSync)
	}

	if _, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "unbind", "--project", "CORE", "--list", "lst_42"); err != nil {
		t.Fatalf("unbind cmd failed: %v", err)
	}
	if gotUnbind.Project != "CORE" || gotUnbind.ExternalListID != "lst_42" {
		t.Fatalf("unexpected unbind input: %+v", gotUnbind)
	}
}

func TestIntegrationClickUpMultiConnectionAndSyncRepliesCLI(t *testing.T) {
	t.Parallel()
	var (
		gotCfg       IntegrationConfigureInput
		gotDel       IntegrationDeleteConnectionInput
		gotSyncReply IntegrationSyncRepliesInput
		gotBind      IntegrationBindInput
	)
	client := &mockIntegrationClient{
		configureFn: func(_ context.Context, in IntegrationConfigureInput) (IntegrationConnectionView, error) {
			gotCfg = in
			return IntegrationConnectionView{ID: "conn-2", Provider: "clickup", DisplayName: "Client B", Enabled: true, HasAPIToken: true, APITokenHint: "pk_...BBBB"}, nil
		},
		listConnsFn: func(_ context.Context, _, provider string) (IntegrationConnectionsListView, error) {
			return IntegrationConnectionsListView{
				Provider: provider,
				Connections: []IntegrationConnectionView{
					{ID: "conn-1", Provider: "clickup", DisplayName: "Client A", Enabled: true, HasAPIToken: true, APITokenHint: "pk_...AAAA"},
					{ID: "conn-2", Provider: "clickup", DisplayName: "Client B", Enabled: true, HasAPIToken: true, APITokenHint: "pk_...BBBB"},
				},
			}, nil
		},
		bindFn: func(_ context.Context, in IntegrationBindInput) (IntegrationBindingView, error) {
			gotBind = in
			return IntegrationBindingView{ID: "bind-2", ProjectID: in.Project, ConnectionID: "conn-2", Provider: "clickup", ExternalListID: in.ExternalListID, Enabled: true}, nil
		},
		deleteConnFn: func(_ context.Context, in IntegrationDeleteConnectionInput) (IntegrationDeleteConnectionView, error) {
			gotDel = in
			return IntegrationDeleteConnectionView{Provider: in.Provider, ConnectionID: "conn-2", Deleted: true}, nil
		},
		syncReplyFn: func(_ context.Context, in IntegrationSyncRepliesInput) (IntegrationSyncRepliesView, error) {
			gotSyncReply = in
			return IntegrationSyncRepliesView{Provider: in.Provider, CheckedCount: 2, UpdatedCount: 1, NewRepliesCount: 3}, nil
		},
	}
	deps := &mockIntegrationDeps{Dependencies: DefaultDependencies(), client: client}

	if stdout, _, err := execIntegrationCLI(t, deps, "pk_secret_bbbb", "integration", "clickup", "configure", "--new", "--display-name", "Client B", "--token-stdin", "--format", "compact"); err != nil {
		t.Fatalf("configure --new failed: %v", err)
	} else if !gotCfg.CreateNew || !strings.Contains(stdout, `name="Client B"`) || strings.Contains(stdout, "pk_secret_bbbb") {
		t.Fatalf("unexpected configure --new outcome: in=%+v out=%q", gotCfg, stdout)
	}

	if stdout, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "list", "--format", "compact"); err != nil {
		t.Fatalf("list failed: %v", err)
	} else if !strings.Contains(stdout, "count=2") || !strings.Contains(stdout, "conn-2") {
		t.Fatalf("unexpected list output: %q", stdout)
	}

	if _, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "bind", "--project", "CORE", "--list", "lst_99", "--connection", "Client B"); err != nil {
		t.Fatalf("bind --connection failed: %v", err)
	}
	if gotBind.Connection != "Client B" {
		t.Fatalf("expected bind Connection='Client B', got %+v", gotBind)
	}

	if stdout, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "sync-replies", "--project", "CORE", "--question", "CORE-Q1", "--format", "compact"); err != nil {
		t.Fatalf("sync-replies failed: %v", err)
	} else if gotSyncReply.Project != "CORE" || gotSyncReply.Question != "CORE-Q1" || !strings.Contains(stdout, "new_replies=3") {
		t.Fatalf("unexpected sync-replies result: in=%+v out=%q", gotSyncReply, stdout)
	}

	if stdout, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "delete", "--connection", "conn-2", "--format", "compact"); err != nil {
		t.Fatalf("delete failed: %v", err)
	} else if gotDel.Connection != "conn-2" || !strings.Contains(stdout, "deleted=true") {
		t.Fatalf("unexpected delete result: in=%+v out=%q", gotDel, stdout)
	}

	if _, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "bind", "--project", "CORE", "--folder", "fld_901", "--folder-name", "Sprints"); err != nil {
		t.Fatalf("bind --folder failed: %v", err)
	}
	if gotBind.ScopeKind != "folder" || gotBind.ExternalFolderID != "fld_901" || gotBind.ExternalListID != "" || gotBind.AutoArchiveUpstream == nil || !*gotBind.AutoArchiveUpstream {
		t.Fatalf("unexpected folder bind input: %+v", gotBind)
	}
	if _, _, err := execIntegrationCLI(t, deps, "", "integration", "clickup", "bind", "--project", "CORE", "--folder", "fld_901", "--auto-archive=false"); err != nil {
		t.Fatalf("bind --folder --auto-archive=false failed: %v", err)
	}
	if gotBind.AutoArchiveUpstream == nil || *gotBind.AutoArchiveUpstream {
		t.Fatalf("expected AutoArchiveUpstream=false, got %+v", gotBind)
	}
}
