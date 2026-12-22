// File client_test.go verifies the ClickUp API v2 HTTP adapter and the
// `clickuptest` mock server across auth, hierarchy hydration, pagination,
// timestamp/priority decoding, rate-limit pacing/backoff, error mapping,
// token redaction, URL validation, and context cancellation.
package clickup_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/mindmain/flowsk/internal/adapter/clickup"
	"github.com/mindmain/flowsk/internal/adapter/clickup/clickuptest"
	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tracker"
)

func TestClickUpClient_AuthAndHierarchyAndListTasksAndMutations(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := clickuptest.NewServer()
	defer srv.Close()

	client := clickup.NewClient(clickup.Config{})
	creds := tracker.Credentials{
		APIToken: clickuptest.DefaultToken,
		BaseURL:  srv.BaseURL(),
	}

	// Verify Credentials.String() redacts APIToken cleanly.
	if strings.Contains(creds.String(), clickuptest.DefaultToken) || !strings.Contains(creds.String(), "pk_...EF99") {
		t.Fatalf("expected Credentials.String() to mask token cleanly, got %q", creds.String())
	}

	// 1. VerifyCredentials uses raw Authorization header (NO "Bearer ") and resolves numeric user ID -> string.
	user, teams, err := client.VerifyCredentials(ctx, creds)
	if err != nil {
		t.Fatalf("VerifyCredentials: %v", err)
	}
	if user.ID != "101" || user.Username != "mock-member" || len(teams) != 1 || teams[0].ID != "9001" {
		t.Fatalf("unexpected user/teams: user=%+v teams=%+v", user, teams)
	}
	for _, h := range srv.AuthHeaders() {
		if h != clickuptest.DefaultToken || strings.HasPrefix(h, "Bearer ") {
			t.Fatalf("expected raw Authorization header %q, got %q", clickuptest.DefaultToken, h)
		}
	}

	// 2. DiscoverHierarchy discovers space -> folder + folderless lists and list statuses.
	hierarchy, err := client.DiscoverHierarchy(ctx, creds, "9001")
	if err != nil {
		t.Fatalf("DiscoverHierarchy: %v", err)
	}
	if len(hierarchy.Teams) != 1 || len(hierarchy.Teams[0].Spaces) != 1 {
		t.Fatalf("unexpected hierarchy: %+v", hierarchy)
	}
	sp := hierarchy.Teams[0].Spaces[0]
	if len(sp.Folders) != 1 || len(sp.Folders[0].Lists) != 1 || len(sp.FolderlessLists) != 1 {
		t.Fatalf("expected 1 folder list and 1 folderless list, got %+v", sp)
	}
	if len(sp.Folders[0].Lists[0].Statuses) != 4 {
		t.Fatalf("expected 4 statuses on list-core, got %+v", sp.Folders[0].Lists[0].Statuses)
	}

	// 3. ListTasks pagination (page=0,1), assignees[], and date_updated_gt filtering.
	srv.UpsertTask(clickuptest.MockTask{
		ID:                  "869abc3",
		ListID:              "list-core",
		Name:                "Null priority task",
		MarkdownDescription: "line1\r\nline2",
		Status:              "complete",
		StatusType:          "closed",
		Priority:            "",
		AssigneeIDs:         []string{"101"},
		UpdatedAt:           time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC),
	})
	srv.SetPageSize(1)

	allOpen, err := client.ListTasks(ctx, creds, tracker.ListTasksOptions{
		ListID:   "list-core",
		Subtasks: true,
	})
	if err != nil {
		t.Fatalf("ListTasks open paginated: %v", err)
	}
	if len(allOpen) != 2 {
		t.Fatalf("expected 2 open tasks across 2 pages, got %d", len(allOpen))
	}
	if allOpen[0].Priority != 1 || allOpen[1].Priority != 2 {
		t.Fatalf("unexpected priority mapping: %d, %d", allOpen[0].Priority, allOpen[1].Priority)
	}

	// IncludeClosed + Assignees + Incremental Cursor.
	closedAndMine, err := client.ListTasks(ctx, creds, tracker.ListTasksOptions{
		ListID:        "list-core",
		IncludeClosed: true,
		Assignees:     []string{"101"},
		DateUpdatedGT: time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC).UnixMilli(),
	})
	if err != nil || len(closedAndMine) != 1 || closedAndMine[0].ID != "869abc3" || !closedAndMine[0].Closed || closedAndMine[0].Priority != 0 {
		t.Fatalf("expected single closed null-priority task 869abc3, got %+v (err=%v)", closedAndMine, err)
	}

	// 4. UpdateTaskStatus sends ONLY {"status": ...} and never overwrites description.
	if err := client.UpdateTaskStatus(ctx, creds, "869abc1", "complete"); err != nil {
		t.Fatalf("UpdateTaskStatus: %v", err)
	}
	puts := srv.PutCalls()
	if len(puts) != 1 || len(puts[0].Fields) != 1 || puts[0].Fields["status"] != "complete" {
		t.Fatalf("expected strict status-only PUT payload, got %+v", puts)
	}

	// 5. AddComment calls POST /task/{id}/comment.
	if err := client.AddComment(ctx, creds, "869abc1", "Synced from Flowsk"); err != nil {
		t.Fatalf("AddComment: %v", err)
	}
	if len(srv.CommentCalls()) != 1 || srv.CommentCalls()[0].Text != "Synced from Flowsk" {
		t.Fatalf("unexpected comments: %+v", srv.CommentCalls())
	}
}

func TestClickUpClient_DiscoverHierarchy_GuestSharedFallback(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	sharedFolders := []clickuptest.MockSharedFolder{
		{
			ID:              "sf-1",
			Name:            "Client Backend",
			OmitInlineLists: true,
			Lists: []clickuptest.MockSharedList{
				{ID: "sl-folder-1", Name: "API Backlog"},
				{ID: "sl-folder-arch", Name: "Old Sprint", Archived: true},
			},
		},
		{
			ID:       "sf-arch",
			Name:     "Archived Folder",
			Archived: true,
			Lists:    []clickuptest.MockSharedList{{ID: "sl-never", Name: "Should Skip"}},
		},
	}
	sharedLists := []clickuptest.MockSharedList{
		{ID: "sl-direct-1", Name: "Direct Shared List"},
		{ID: "sl-direct-1", Name: "Duplicate Direct Shared List"},
		{ID: "sl-direct-arch", Name: "Archived Direct List", Archived: true},
	}
	sharedTaskLists := []string{"sl-task-1", "sl-direct-1"}

	for _, tc := range []struct {
		name      string
		unwrapped bool
	}{
		{name: "wrapped shared payload", unwrapped: false},
		{name: "unwrapped top-level payload", unwrapped: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := clickuptest.NewServer()
			defer srv.Close()
			srv.SetGuestSharedHierarchy(true, tc.unwrapped, sharedFolders, sharedLists, sharedTaskLists)

			client := clickup.NewClient(clickup.Config{})
			creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.BaseURL()}

			hier, err := client.DiscoverHierarchy(ctx, creds, "9001")
			if err != nil {
				t.Fatalf("DiscoverHierarchy: %v", err)
			}
			if len(hier.Teams) != 1 || len(hier.Teams[0].Spaces) != 1 {
				t.Fatalf("expected 1 team with synthetic shared space, got %+v", hier.Teams)
			}
			sp := hier.Teams[0].Spaces[0]
			if sp.ID != "__shared__" || sp.Name != "Shared with me" {
				t.Fatalf("unexpected shared space metadata: %+v", sp)
			}
			if len(sp.Folders) != 1 || sp.Folders[0].ID != "sf-1" || len(sp.Folders[0].Lists) != 1 {
				t.Fatalf("expected 1 active folder with 1 active list fetched via /folder/{id}/list, got %+v", sp.Folders)
			}
			if sp.Folders[0].Lists[0].ID != "sl-folder-1" || len(sp.Folders[0].Lists[0].Statuses) != 4 {
				t.Fatalf("expected hydrated statuses on sl-folder-1, got %+v", sp.Folders[0].Lists[0])
			}
			if len(sp.FolderlessLists) != 2 {
				t.Fatalf("expected 2 deduplicated folderless lists (direct + task-owned), got %+v", sp.FolderlessLists)
			}
			if sp.FolderlessLists[0].ID != "sl-direct-1" || len(sp.FolderlessLists[0].Statuses) != 4 {
				t.Fatalf("expected hydrated sl-direct-1, got %+v", sp.FolderlessLists[0])
			}
			if sp.FolderlessLists[1].ID != "sl-task-1" || len(sp.FolderlessLists[1].Statuses) != 4 {
				t.Fatalf("expected hydrated sl-task-1, got %+v", sp.FolderlessLists[1])
			}
		})
	}

	t.Run("member with existing space deduplicates shared lists", func(t *testing.T) {
		t.Parallel()
		srv := clickuptest.NewServer()
		defer srv.Close()
		srv.SetGuestSharedHierarchy(
			false,
			false,
			nil,
			[]clickuptest.MockSharedList{
				{ID: "list-core", Name: "Already Visible In Space"},
				{ID: "sl-extra", Name: "External Shared List"},
			},
			[]string{"list-triage"},
		)

		client := clickup.NewClient(clickup.Config{})
		creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.BaseURL()}

		hier, err := client.DiscoverHierarchy(ctx, creds, "9001")
		if err != nil {
			t.Fatalf("DiscoverHierarchy: %v", err)
		}
		if len(hier.Teams) != 1 || len(hier.Teams[0].Spaces) != 2 {
			t.Fatalf("expected member space plus shared space, got %+v", hier.Teams)
		}
		shared := hier.Teams[0].Spaces[1]
		if shared.ID != "__shared__" || len(shared.FolderlessLists) != 1 || shared.FolderlessLists[0].ID != "sl-extra" {
			t.Fatalf("expected only sl-extra in Shared with me, got %+v", shared)
		}
	})
}

func TestClickUpClient_ErrorsRateLimitAndTokenRedaction(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := clickuptest.NewServer()
	defer srv.Close()

	var sleeps []time.Duration
	client := clickup.NewClient(clickup.Config{
		MaxRateLimitRetries: 2,
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	})

	// 1. 401 invalid token -> errs.ErrUnauthenticated, never containing raw secret token.
	secretBad := "pk_secret_bad_token_XYZ9"
	_, _, err := client.VerifyCredentials(ctx, tracker.Credentials{APIToken: secretBad, BaseURL: srv.BaseURL()})
	if !errors.Is(err, errs.ErrUnauthenticated) {
		t.Fatalf("expected ErrUnauthenticated, got %v", err)
	}
	if strings.Contains(err.Error(), secretBad) {
		t.Fatalf("expected error to redact secret token, got %q", err.Error())
	}

	// 2. 404 -> errs.ErrNotFound.
	validCreds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.BaseURL()}
	if _, err := client.GetList(ctx, validCreds, "does-not-exist"); !errors.Is(err, errs.ErrNotFound) {
		t.Fatalf("expected ErrNotFound, got %v", err)
	}

	// 3. Two transient 429 bursts with Retry-After -> sleeps & succeeds on 3rd attempt.
	srv.InjectRateLimitBursts(2, 1)
	if _, _, err := client.VerifyCredentials(ctx, validCreds); err != nil {
		t.Fatalf("expected retry recovery after 2x429 bursts, got %v", err)
	}
	if len(sleeps) != 2 || sleeps[0] != time.Second || sleeps[1] != time.Second {
		t.Fatalf("expected 2x 1s Retry-After sleeps, got %+v", sleeps)
	}

	// 4. Exhausted retries -> errs.ErrUnavailable.
	srv.InjectRateLimitBursts(5, 1)
	if _, _, err := client.VerifyCredentials(ctx, validCreds); !errors.Is(err, errs.ErrUnavailable) {
		t.Fatalf("expected ErrUnavailable when 429 retries exhausted, got %v", err)
	}

	// 5. Verify MaskToken & ComputeContentHash helpers cleanly.
	if got := tracker.MaskToken("pk_123456_ABCDEF99"); got != "pk_...EF99" {
		t.Fatalf("MaskToken = %q, want pk_...EF99", got)
	}
	if got := tracker.MaskToken("short"); got != "****" {
		t.Fatalf("MaskToken(short) = %q, want ****", got)
	}
	h1 := tracker.ComputeContentHash("Title", "Line 1\r\nLine 2  ")
	h2 := tracker.ComputeContentHash("  Title ", "Line 1\nLine 2\n")
	if h1 == "" || h1 != h2 || len(h1) != 64 {
		t.Fatalf("expected deterministic CRLF/trailing-whitespace-normalized SHA-256 hashes, got h1=%q h2=%q", h1, h2)
	}

	// 6. Verify Connection.Summary() redacts raw APIToken even after JSON serialization.
	conn := tracker.Connection{
		Provider: tracker.ProviderClickUp,
		APIToken: clickuptest.DefaultToken,
		Enabled:  true,
	}
	summaryJSON, _ := json.Marshal(conn.Summary())
	if strings.Contains(string(summaryJSON), clickuptest.DefaultToken) {
		t.Fatalf("Connection.Summary leaked raw token: %s", string(summaryJSON))
	}
	if !strings.Contains(string(summaryJSON), fmt.Sprintf("%q", "pk_...EF99")) {
		t.Fatalf("expected masked hint in summary JSON: %s", string(summaryJSON))
	}
}

func TestClickUpClient_ExtractErrorRedactsBeforeRuneTruncation(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	secretToken := "pk_secret_crossing_boundary_987654"
	cases := []struct {
		name           string
		body           string
		wantTruncated  bool
		wantSubstring  string
		forbidPrefix   string
		wantExactRunes int
	}{
		{
			name:          "secret token spanning byte and rune 200 is fully redacted",
			body:          strings.Repeat("a", 190) + secretToken + strings.Repeat("b", 25),
			wantTruncated: true,
			wantSubstring: "[REDACTED]",
			forbidPrefix:  "pk_secret",
		},
		{
			name:          "multibyte UTF-8 prefix before secret token crossing rune 200",
			body:          strings.Repeat("日", 190) + secretToken + "tail",
			wantTruncated: true,
			wantSubstring: "[REDACTED]",
			forbidPrefix:  "pk_secret",
		},
		{
			name:          "secret token starting at rune 193 redacts completely even if marker truncates",
			body:          strings.Repeat("日", 193) + secretToken + "tail",
			wantTruncated: true,
			wantSubstring: "[REDACT...",
			forbidPrefix:  "pk_secret",
		},
		{
			name:           "multibyte UTF-8 runes around boundary 200 are not split mid-rune",
			body:           strings.Repeat("é", 198) + "🚀🎉🔥🌟",
			wantTruncated:  true,
			wantSubstring:  strings.Repeat("é", 198) + "🚀🎉...",
			wantExactRunes: 203,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(http.StatusInternalServerError)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := clickup.NewClient(clickup.Config{})
			creds := tracker.Credentials{APIToken: secretToken, BaseURL: srv.URL}
			_, err := client.GetList(ctx, creds, "list-1")
			if err == nil {
				t.Fatalf("expected error from HTTP 500")
			}
			msg := err.Error()
			if !utf8.ValidString(msg) {
				t.Fatalf("expected valid UTF-8 error message, got %q", msg)
			}
			if strings.Contains(msg, secretToken) {
				t.Fatalf("error leaked secret token: %q", msg)
			}
			if tc.forbidPrefix != "" && strings.Contains(msg, tc.forbidPrefix) {
				t.Fatalf("error leaked secret token prefix %q: %q", tc.forbidPrefix, msg)
			}
			if tc.wantSubstring != "" && !strings.Contains(msg, tc.wantSubstring) {
				t.Fatalf("expected error %q to contain %q", msg, tc.wantSubstring)
			}
			if tc.wantTruncated && !strings.HasSuffix(msg, "...") {
				t.Fatalf("expected truncated error suffix '...', got %q", msg)
			}
			if tc.wantExactRunes > 0 {
				const prefix = "clickup.Client.GetList: ClickUp API returned HTTP 500: "
				trimmed := strings.TrimPrefix(msg, prefix)
				if got := utf8.RuneCountInString(trimmed); got != tc.wantExactRunes {
					t.Fatalf("expected %d runes in detail %q, got %d", tc.wantExactRunes, trimmed, got)
				}
			}
		})
	}
}

func TestClickUpClient_ProactiveRateLimitRemainingPacingOn200(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var reqCount atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := reqCount.Add(1)
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Query().Get("page") {
		case "0":
			w.Header().Set("X-RateLimit-Remaining", "0")
			resetSec := time.Now().UTC().Truncate(time.Second).Add(3 * time.Second).Unix()
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetSec, 10))
			_, _ = w.Write([]byte(`{"tasks":[{"id":"t1","name":"Page 0","status":{"status":"to do","type":"open"}}],"last_page":false}`))
		case "1":
			w.Header().Set("X-RateLimit-Remaining", "0")
			resetMs := time.Now().UTC().Add(1500 * time.Millisecond).UnixMilli()
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetMs, 10))
			_, _ = w.Write([]byte(`{"tasks":[{"id":"t2","name":"Page 1","status":{"status":"to do","type":"open"}}],"last_page":false}`))
		case "2":
			w.Header().Set("X-RateLimit-Remaining", "98")
			resetSec := time.Now().UTC().Truncate(time.Second).Add(3 * time.Second).Unix()
			w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetSec, 10))
			_, _ = w.Write([]byte(`{"tasks":[{"id":"t3","name":"Page 2","status":{"status":"to do","type":"open"}}],"last_page":true}`))
		default:
			t.Errorf("unexpected request #%d: %s", n, r.URL.String())
			w.WriteHeader(http.StatusBadRequest)
		}
	}))
	defer srv.Close()

	var sleeps []time.Duration
	client := clickup.NewClient(clickup.Config{
		Sleep: func(_ context.Context, d time.Duration) error {
			sleeps = append(sleeps, d)
			return nil
		},
	})
	creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.URL}
	tasks, err := client.ListTasks(ctx, creds, tracker.ListTasksOptions{ListID: "list-1"})
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 3 {
		t.Fatalf("expected 3 paginated tasks, got %d", len(tasks))
	}
	if len(sleeps) != 2 {
		t.Fatalf("expected proactive sleeps on page 0 and page 1 (200 OK with X-RateLimit-Remaining=0), got %+v", sleeps)
	}
	for i, d := range sleeps {
		if d <= 0 || d > 15*time.Second {
			t.Fatalf("sleep[%d] out of expected (0, 15s] range: %v", i, d)
		}
	}
}

func TestClickUpClient_RateLimit429HeadersAndClamping(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	t.Run("X-RateLimit-Reset Unix seconds and HTTP-date Retry-After", func(t *testing.T) {
		t.Parallel()
		var attempt atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			switch attempt.Add(1) {
			case 1:
				resetSec := time.Now().UTC().Truncate(time.Second).Add(3 * time.Second).Unix()
				w.Header().Set("X-RateLimit-Reset", strconv.FormatInt(resetSec, 10))
				w.WriteHeader(http.StatusTooManyRequests)
			case 2:
				retryAt := time.Now().UTC().Truncate(time.Second).Add(4 * time.Second).Format(http.TimeFormat)
				w.Header().Set("Retry-After", retryAt)
				w.WriteHeader(http.StatusTooManyRequests)
			case 3:
				w.Header().Set("Retry-After", "0")
				w.WriteHeader(http.StatusTooManyRequests)
			default:
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"id":"l1","name":"Core","statuses":[]}`))
			}
		}))
		defer srv.Close()

		var sleeps []time.Duration
		client := clickup.NewClient(clickup.Config{
			MaxRateLimitRetries: 3,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			},
		})
		creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.URL}
		lst, err := client.GetList(ctx, creds, "l1")
		if err != nil {
			t.Fatalf("GetList: %v", err)
		}
		if lst.ID != "l1" || len(sleeps) != 3 {
			t.Fatalf("unexpected list=%+v sleeps=%+v", lst, sleeps)
		}
		if sleeps[0] <= time.Second || sleeps[0] > 15*time.Second {
			t.Fatalf("expected X-RateLimit-Reset sleep in (1s, 15s], got %v", sleeps[0])
		}
		if sleeps[1] <= time.Second || sleeps[1] > 15*time.Second {
			t.Fatalf("expected HTTP-date Retry-After sleep in (1s, 15s], got %v", sleeps[1])
		}
		if sleeps[2] != 50*time.Millisecond {
			t.Fatalf("expected Retry-After: 0 sleep == 50ms, got %v", sleeps[2])
		}
	})

	t.Run("huge MaxRateLimitRetries clamps exponential backoff shift without overflow", func(t *testing.T) {
		t.Parallel()
		var attempt atomic.Int32
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			if attempt.Add(1) <= 15 {
				w.WriteHeader(http.StatusTooManyRequests)
				return
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"id":"l1","name":"Core","statuses":[]}`))
		}))
		defer srv.Close()

		var sleeps []time.Duration
		client := clickup.NewClient(clickup.Config{
			MaxRateLimitRetries: 25,
			Sleep: func(_ context.Context, d time.Duration) error {
				sleeps = append(sleeps, d)
				return nil
			},
		})
		creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.URL}
		if _, err := client.GetList(ctx, creds, "l1"); err != nil {
			t.Fatalf("GetList: %v", err)
		}
		if len(sleeps) != 15 {
			t.Fatalf("expected 15 backoff sleeps, got %d", len(sleeps))
		}
		for i, d := range sleeps {
			if d <= 0 || d > 5*time.Second {
				t.Fatalf("sleep[%d] invalid/overflowed: %v", i, d)
			}
		}
		if sleeps[14] != 5*time.Second {
			t.Fatalf("expected clamped max exponential backoff 5s at attempt 14, got %v", sleeps[14])
		}
	})
}

func TestClickUpClient_HTTPErrorMappings403And400(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	cases := []struct {
		name       string
		statusCode int
		body       string
		wantErr    error
		wantDetail string
	}{
		{
			name:       "403 maps to ErrPermissionDenied",
			statusCode: http.StatusForbidden,
			body:       `{"err":"Team access forbidden","ECODE":"OAUTH_027"}`,
			wantErr:    errs.ErrPermissionDenied,
			wantDetail: "Team access forbidden (OAUTH_027)",
		},
		{
			name:       "400 maps to ErrValidation",
			statusCode: http.StatusBadRequest,
			body:       `{"err":"Invalid status name","ECODE":"CRTSK_001"}`,
			wantErr:    errs.ErrValidation,
			wantDetail: "Invalid status name (CRTSK_001)",
		},
		{
			name:       "422 maps to ErrValidation",
			statusCode: http.StatusUnprocessableEntity,
			body:       ``,
			wantErr:    errs.ErrValidation,
			wantDetail: "HTTP 422",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(tc.statusCode)
				_, _ = w.Write([]byte(tc.body))
			}))
			defer srv.Close()

			client := clickup.NewClient(clickup.Config{})
			creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.URL}
			_, err := client.GetList(ctx, creds, "l1")
			if !errors.Is(err, tc.wantErr) {
				t.Fatalf("expected %v, got %v", tc.wantErr, err)
			}
			if !strings.Contains(err.Error(), tc.wantDetail) {
				t.Fatalf("expected error %q to contain %q", err.Error(), tc.wantDetail)
			}
		})
	}
}

func TestClickUpClient_NumericTimestampsZeroDateClosedAndPriorities(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"tasks": [
				{
					"id": "t-zero-str",
					"name": "Normal priority open task",
					"status": {"status": "to do", "type": "open"},
					"priority": {"id": "3", "priority": "normal"},
					"date_created": 1734345600000,
					"date_updated": 1734349200000,
					"date_closed": "0",
					"list": {"id": "l1"}
				},
				{
					"id": "t-zero-num",
					"name": "Low priority open task",
					"status": {"status": "in progress", "type": "custom"},
					"priority": {"id": "4", "priority": "low"},
					"date_created": "1734345600000",
					"date_updated": 0,
					"date_closed": 0,
					"list": {"id": "l1"}
				},
				{
					"id": "t-closed-num",
					"name": "Closed by numeric date_closed",
					"status": {"status": "to do", "type": "open"},
					"priority": "3",
					"date_created": 1734345600000,
					"date_updated": 1734349200000,
					"date_closed": 1734352800000,
					"list": {"id": "l1"}
				}
			],
			"last_page": true
		}`))
	}))
	defer srv.Close()

	client := clickup.NewClient(clickup.Config{})
	creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.URL}
	tasks, err := client.ListTasks(ctx, creds, tracker.ListTasksOptions{ListID: "l1"})
	if err != nil {
		t.Fatalf("ListTasks: %v", err)
	}
	if len(tasks) != 3 {
		t.Fatalf("expected 3 tasks, got %d", len(tasks))
	}

	wantCreated := time.UnixMilli(1734345600000).UTC()
	wantUpdated := time.UnixMilli(1734349200000).UTC()

	if tasks[0].Priority != 3 || tasks[0].Closed || !tasks[0].CreatedAt.Equal(wantCreated) || !tasks[0].UpdatedAt.Equal(wantUpdated) {
		t.Fatalf("unexpected task[0]: %+v", tasks[0])
	}
	if tasks[1].Priority != 4 || tasks[1].Closed || !tasks[1].CreatedAt.Equal(wantCreated) || !tasks[1].UpdatedAt.Equal(wantCreated) {
		t.Fatalf("unexpected task[1]: %+v", tasks[1])
	}
	if tasks[2].Priority != 3 || !tasks[2].Closed {
		t.Fatalf("unexpected task[2]: %+v", tasks[2])
	}
}

func TestClickUpClient_InvalidBaseURLRejected(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var hits atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		hits.Add(1)
		w.WriteHeader(http.StatusOK)
	}))
	defer srv.Close()

	client := clickup.NewClient(clickup.Config{})
	invalidURLs := []string{
		srv.URL + "?query=1",
		srv.URL + "?",
		srv.URL + "#fragment",
		"https://user:secret@api.clickup.com/api/v2",
		"https://user@api.clickup.com/api/v2",
		"https://:8080/api/v2",
		"ftp://api.clickup.com/api/v2",
	}

	for _, rawURL := range invalidURLs {
		_, _, err := client.VerifyCredentials(ctx, tracker.Credentials{
			APIToken: clickuptest.DefaultToken,
			BaseURL:  rawURL,
		})
		if !errors.Is(err, errs.ErrValidation) {
			t.Fatalf("BaseURL %q: expected ErrValidation, got %v", rawURL, err)
		}
	}
	if hits.Load() != 0 {
		t.Fatalf("expected 0 HTTP requests for invalid BaseURLs, got %d", hits.Load())
	}
}

func TestClickUpClient_ContextCancellationDuringPaginationAndRetryBackoff(t *testing.T) {
	t.Parallel()

	t.Run("context canceled between ListTasks pages", func(t *testing.T) {
		t.Parallel()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		var pages []string
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			page := r.URL.Query().Get("page")
			pages = append(pages, page)
			if page == "0" {
				cancel()
			}
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"tasks":[{"id":"t1","name":"First","status":{"status":"to do","type":"open"}}],"last_page":false}`))
		}))
		defer srv.Close()

		client := clickup.NewClient(clickup.Config{})
		creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.URL}
		_, err := client.ListTasks(ctx, creds, tracker.ListTasksOptions{ListID: "l1"})
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if !slices.Equal(pages, []string{"0"}) {
			t.Fatalf("expected pagination to abort after page 0, fetched pages=%v", pages)
		}
	})

	t.Run("context deadline exceeded during default 429 backoff sleep", func(t *testing.T) {
		t.Parallel()
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("Retry-After", "10")
			w.WriteHeader(http.StatusTooManyRequests)
		}))
		defer srv.Close()

		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Millisecond)
		defer cancel()

		client := clickup.NewClient(clickup.Config{MaxRateLimitRetries: 2})
		creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.URL}
		_, err := client.GetList(ctx, creds, "l1")
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("expected context.DeadlineExceeded during backoff sleep, got %v", err)
		}
	})
}

func TestClickUpClient_HydrateListsFallbackToGetList(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	var getListCalls []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/user":
			_, _ = w.Write([]byte(`{"user":{"id":101,"username":"u","email":"u@example.com"}}`))
		case "/team":
			_, _ = w.Write([]byte(`{"teams":[{"id":"9001","name":"Acme"}]}`))
		case "/team/9001/space":
			_, _ = w.Write([]byte(`{"spaces":[{"id":"2001","name":"Platform"}]}`))
		case "/space/2001/folder":
			_, _ = w.Write([]byte(`{"folders":[{"id":"3001","name":"Core","lists":[{"id":"list-folder","name":"Folder List","statuses":[]}]}]}`))
		case "/space/2001/list":
			_, _ = w.Write([]byte(`{"lists":[{"id":"list-folderless","name":"Folderless List"}]}`))
		case "/list/list-folder":
			getListCalls = append(getListCalls, "list-folder")
			_, _ = w.Write([]byte(`{"id":"list-folder","name":"Folder List","statuses":[{"status":"to do","type":"open","orderindex":0},{"status":"complete","type":"closed","orderindex":1}]}`))
		case "/list/list-folderless":
			getListCalls = append(getListCalls, "list-folderless")
			_, _ = w.Write([]byte(`{"id":"list-folderless","name":"Folderless List","statuses":[{"status":"backlog","type":"open","orderindex":0}]}`))
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	client := clickup.NewClient(clickup.Config{})
	creds := tracker.Credentials{APIToken: clickuptest.DefaultToken, BaseURL: srv.URL}
	hierarchy, err := client.DiscoverHierarchy(ctx, creds, "9001")
	if err != nil {
		t.Fatalf("DiscoverHierarchy: %v", err)
	}
	sp := hierarchy.Teams[0].Spaces[0]
	if len(sp.Folders[0].Lists[0].Statuses) != 2 {
		t.Fatalf("expected hydrated folder list statuses, got %+v", sp.Folders[0].Lists[0])
	}
	if len(sp.FolderlessLists[0].Statuses) != 1 || sp.FolderlessLists[0].Statuses[0].Name != "backlog" {
		t.Fatalf("expected hydrated folderless list statuses, got %+v", sp.FolderlessLists[0])
	}
	if !slices.Equal(getListCalls, []string{"list-folder", "list-folderless"}) {
		t.Fatalf("expected GET /list/{id} fallback calls [list-folder list-folderless], got %v", getListCalls)
	}
}

func TestClickUpTestServer_DeepCloneRawBodyAndNegativePageGuard(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := clickuptest.NewServer()
	defer srv.Close()

	tags := []string{"alpha", "beta"}
	assignees := []string{"101", "202"}
	srv.UpsertTask(clickuptest.MockTask{
		ID:          "869clone",
		Name:        "Clone test",
		Tags:        tags,
		AssigneeIDs: assignees,
	})
	tags[0] = "mutated-caller"
	assignees[0] = "999"

	got, ok := srv.GetTask("869clone")
	if !ok {
		t.Fatalf("expected 869clone to exist")
	}
	if !slices.Equal(got.Tags, []string{"alpha", "beta"}) || !slices.Equal(got.AssigneeIDs, []string{"101", "202"}) {
		t.Fatalf("expected UpsertTask to deep-clone slices, got tags=%v assignees=%v", got.Tags, got.AssigneeIDs)
	}
	got.Tags[1] = "mutated-getter"
	got.AssigneeIDs[1] = "888"

	gotAgain, ok := srv.GetTask("869clone")
	if !ok || !slices.Equal(gotAgain.Tags, []string{"alpha", "beta"}) || !slices.Equal(gotAgain.AssigneeIDs, []string{"101", "202"}) {
		t.Fatalf("expected GetTask to deep-clone slices, got tags=%v assignees=%v", gotAgain.Tags, gotAgain.AssigneeIDs)
	}

	// Verify RawBody preserves exact incoming wire JSON bytes (including whitespace/key formatting).
	const rawJSON = `{ "status" : "complete" }`
	req, err := http.NewRequestWithContext(ctx, http.MethodPut, srv.BaseURL()+"/task/869clone", strings.NewReader(rawJSON))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", clickuptest.DefaultToken)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("PUT failed: %v", err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("expected 200 OK, got %d", resp.StatusCode)
	}
	puts := srv.PutCalls()
	if len(puts) != 1 || puts[0].RawBody != rawJSON {
		t.Fatalf("expected exact RawBody %q, got %+v", rawJSON, puts)
	}

	// Verify negative page query parameter returns HTTP 400 rather than panicking.
	badReq, err := http.NewRequestWithContext(ctx, http.MethodGet, srv.BaseURL()+"/list/list-core/task?page=-1", nil)
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	badReq.Header.Set("Authorization", clickuptest.DefaultToken)
	badResp, err := http.DefaultClient.Do(badReq)
	if err != nil {
		t.Fatalf("GET negative page failed: %v", err)
	}
	bodyBytes, _ := io.ReadAll(badResp.Body)
	_ = badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("expected 400 Bad Request for negative page, got %d (%s)", badResp.StatusCode, string(bodyBytes))
	}
}

func TestClickUpClient_CreateTaskCommentAndListReplies(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := clickuptest.NewServer()
	defer srv.Close()

	client := clickup.NewClient(clickup.Config{})
	creds := tracker.Credentials{
		APIToken: clickuptest.DefaultToken,
		BaseURL:  srv.BaseURL(),
	}

	created, err := client.CreateTaskComment(ctx, creds, "869abc1", "Can we confirm VAT rounding?", true)
	if err != nil {
		t.Fatalf("CreateTaskComment: %v", err)
	}
	if created.ID == "" {
		t.Fatalf("expected deterministic comment ID, got %+v", created)
	}
	calls := srv.CommentCalls()
	if len(calls) != 1 || calls[0].TaskID != "869abc1" || calls[0].CommentID != created.ID || !calls[0].NotifyAll {
		t.Fatalf("unexpected comment calls: %+v", calls)
	}

	t1 := time.Date(2026, 12, 21, 14, 0, 0, 0, time.UTC)
	t2 := time.Date(2026, 12, 21, 14, 5, 0, 0, time.UTC)
	srv.AddCommentReply(created.ID, clickuptest.MockCommentReply{
		ID:       "reply-2",
		UserID:   "202",
		Username: "Client Bob",
		Text:     "Second reply",
		Date:     t2,
	})
	srv.AddCommentReply(created.ID, clickuptest.MockCommentReply{
		ID:       "reply-1",
		UserID:   "101",
		Username: "Owner Alice",
		Text:     "First reply",
		Date:     t1,
	})

	replies, err := client.ListCommentReplies(ctx, creds, created.ID)
	if err != nil {
		t.Fatalf("ListCommentReplies: %v", err)
	}
	if len(replies) != 2 {
		t.Fatalf("expected 2 replies, got %+v", replies)
	}
	if replies[0].ID != "reply-1" || replies[0].Body != "First reply" || replies[0].AuthorID != "101" {
		t.Fatalf("unexpected first reply: %+v", replies[0])
	}
	if replies[1].ID != "reply-2" || replies[1].Body != "Second reply" || replies[1].AuthorName != "Client Bob" {
		t.Fatalf("unexpected second reply: %+v", replies[1])
	}
}

func TestClickUpClient_ListFolderListsAndArchivedTasks(t *testing.T) {
	t.Parallel()
	ctx := context.Background()

	srv := clickuptest.NewServer()
	defer srv.Close()

	srv.SetGuestSharedHierarchy(true, false, []clickuptest.MockSharedFolder{
		{
			ID:              "folder-sprints",
			Name:            "Project Sprints",
			OmitInlineLists: true,
			Lists: []clickuptest.MockSharedList{
				{ID: "sp-active", Name: "Sprint 2"},
				{ID: "sp-archived", Name: "Sprint 1", Archived: true},
			},
		},
	}, nil, nil)
	srv.UpsertFolderList("3001", clickuptest.MockSharedList{
		ID:       "list-reg-archived",
		Name:     "Old Sprint",
		Archived: true,
	})
	srv.UpsertTask(clickuptest.MockTask{
		ID:     "task-active",
		ListID: "sp-active",
		Name:   "Active task",
		Status: "to do",
	})
	srv.UpsertTask(clickuptest.MockTask{
		ID:       "task-arch",
		ListID:   "sp-active",
		Name:     "Archived task",
		Status:   "complete",
		Archived: true,
	})

	client := clickup.NewClient(clickup.Config{})
	creds := tracker.Credentials{
		APIToken: clickuptest.DefaultToken,
		BaseURL:  srv.BaseURL(),
	}

	activeLists, err := client.ListFolderLists(ctx, creds, "folder-sprints", false)
	if err != nil {
		t.Fatalf("ListFolderLists(false): %v", err)
	}
	if len(activeLists) != 1 || activeLists[0].ID != "sp-active" || activeLists[0].Archived || len(activeLists[0].Statuses) == 0 {
		t.Fatalf("unexpected active shared folder lists: %+v", activeLists)
	}

	archivedLists, err := client.ListFolderLists(ctx, creds, "folder-sprints", true)
	if err != nil {
		t.Fatalf("ListFolderLists(true): %v", err)
	}
	if len(archivedLists) != 1 || archivedLists[0].ID != "sp-archived" || !archivedLists[0].Archived {
		t.Fatalf("unexpected archived shared folder lists: %+v", archivedLists)
	}

	regActive, err := client.ListFolderLists(ctx, creds, "3001", false)
	if err != nil || len(regActive) != 1 || regActive[0].ID != "list-core" {
		t.Fatalf("unexpected regular active folder lists: %+v (err=%v)", regActive, err)
	}
	regArchived, err := client.ListFolderLists(ctx, creds, "3001", true)
	if err != nil || len(regArchived) != 1 || regArchived[0].ID != "list-reg-archived" || !regArchived[0].Archived {
		t.Fatalf("unexpected regular archived folder lists: %+v (err=%v)", regArchived, err)
	}

	activeTasks, err := client.ListTasks(ctx, creds, tracker.ListTasksOptions{ListID: "sp-active", IncludeClosed: true, Archived: false})
	if err != nil || len(activeTasks) != 1 || activeTasks[0].ID != "task-active" || activeTasks[0].Archived {
		t.Fatalf("unexpected active tasks: %+v (err=%v)", activeTasks, err)
	}
	archivedTasks, err := client.ListTasks(ctx, creds, tracker.ListTasksOptions{ListID: "sp-active", IncludeClosed: true, Archived: true})
	if err != nil || len(archivedTasks) != 1 || archivedTasks[0].ID != "task-arch" || !archivedTasks[0].Archived {
		t.Fatalf("unexpected archived tasks: %+v (err=%v)", archivedTasks, err)
	}
}
