// File client.go implements the ClickUp API v2 HTTP client adapter for Flowsk's
// `tracker.Client` contract over Go's standard library.

// Package clickup implements the Flowsk `tracker.Client` contract against ClickUp API v2
// using exclusively Go's standard library (`net/http`, `encoding/json`) with zero external dependencies.
//
// Security & Reliability Guarantees:
//   - Raw Authorization Header: ClickUp Personal API Tokens use `Authorization: <token>` without a `Bearer ` prefix.
//   - Secret Redaction: Raw API tokens never appear in logs, error chains, or returned DTOs.
//   - Bounded Memory & Pagination: HTTP responses are capped at 16 MiB and paginated fetches cap at 50 pages.
//   - Rate-Limit Resilience: HTTP 429 responses honor `Retry-After` and `X-RateLimit-Reset` headers.
package clickup

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/http"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/mindmain/flowsk/internal/domain/errs"
	"github.com/mindmain/flowsk/internal/domain/tracker"
)

const (
	// DefaultBaseURL is the production ClickUp API v2 endpoint base URL.
	DefaultBaseURL = "https://api.clickup.com/api/v2"

	// DefaultMaxPages caps paginated task list retrieval (50 pages * 100 tasks = 5000 tasks).
	DefaultMaxPages = 50

	// defaultRequestTimeout bounds individual HTTP calls when no custom HTTPClient is provided.
	defaultRequestTimeout = 30 * time.Second

	// sharedSpaceID is the synthetic Space identifier grouping ClickUp Guest shared folders and lists.
	sharedSpaceID = "__shared__"

	// sharedSpaceName is the display name shown for ClickUp Guest shared hierarchy entries.
	sharedSpaceName = "Shared with me"

	// defaultMaxRateLimitRetries limits automatic retries on HTTP 429 rate-limit responses.
	defaultMaxRateLimitRetries = 3

	// maxResponseBytes prevents unbounded memory allocation on malformed upstream responses (16 MiB).
	maxResponseBytes = 16 << 20

	// maxRateLimitWait caps any single retry or proactive rate-limit sleep duration.
	maxRateLimitWait = 15 * time.Second

	// minRetryAfterZero is the brief pause honored when a server responds with `Retry-After: 0`.
	minRetryAfterZero = 50 * time.Millisecond

	// maxBackoffAttempt clamps exponential backoff bit shifts to prevent integer shift overflow.
	maxBackoffAttempt = 10
)

// Config configures the ClickUp API v2 HTTP client adapter.
type Config struct {
	// HTTPClient optionally supplies a custom `*http.Client` (defaults to a 30s timeout client).
	HTTPClient *http.Client

	// DefaultBaseURL optionally overrides `DefaultBaseURL` when Credentials.BaseURL is empty.
	DefaultBaseURL string

	// MaxRateLimitRetries configures retry attempts on HTTP 429 responses (0 uses default 3; <0 disables retries).
	MaxRateLimitRetries int

	// Sleep overrides the retry backoff sleep hook for deterministic unit testing.
	Sleep func(ctx context.Context, d time.Duration) error
}

// Client implements `tracker.Client` for ClickUp API v2.
type Client struct {
	httpClient          *http.Client
	defaultBaseURL      string
	maxRateLimitRetries int
	sleepFn             func(ctx context.Context, d time.Duration) error
}

var _ tracker.Client = (*Client)(nil)

// NewClient constructs a ClickUp API v2 adapter using cfg defaults where fields are omitted.
func NewClient(cfg Config) *Client {
	hc := cfg.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: defaultRequestTimeout}
	}
	base := strings.TrimSpace(cfg.DefaultBaseURL)
	if base == "" {
		base = DefaultBaseURL
	}
	retries := cfg.MaxRateLimitRetries
	if retries == 0 {
		retries = defaultMaxRateLimitRetries
	} else if retries < 0 {
		retries = 0
	}
	sleepFn := cfg.Sleep
	if sleepFn == nil {
		sleepFn = contextSleep
	}
	return &Client{
		httpClient:          hc,
		defaultBaseURL:      strings.TrimRight(base, "/"),
		maxRateLimitRetries: retries,
		sleepFn:             sleepFn,
	}
}

// Provider returns `tracker.ProviderClickUp`.
func (c *Client) Provider() tracker.ProviderKind {
	return tracker.ProviderClickUp
}

// VerifyCredentials calls `GET /user` and `GET /team` to validate creds and return the
// authenticated ClickUp user alongside accessible Workspaces/Teams.
func (c *Client) VerifyCredentials(ctx context.Context, creds tracker.Credentials) (tracker.ExternalUser, []tracker.ExternalTeam, error) {
	const op = "clickup.Client.VerifyCredentials"
	var userResp cuUserResponse
	if err := c.doJSON(ctx, op, creds, http.MethodGet, "/user", nil, &userResp); err != nil {
		return tracker.ExternalUser{}, nil, err
	}
	var teamResp cuTeamsResponse
	if err := c.doJSON(ctx, op, creds, http.MethodGet, "/team", nil, &teamResp); err != nil {
		return tracker.ExternalUser{}, nil, err
	}
	teams := make([]tracker.ExternalTeam, 0, len(teamResp.Teams))
	for _, tm := range teamResp.Teams {
		teams = append(teams, tracker.ExternalTeam{
			ID:    tm.ID.String(),
			Name:  tm.Name,
			Color: tm.Color,
		})
	}
	return tracker.ExternalUser{
		ID:       userResp.User.ID.String(),
		Username: userResp.User.Username,
		Email:    userResp.User.Email,
		Color:    userResp.User.Color,
	}, teams, nil
}

// DiscoverHierarchy retrieves teams, spaces, folders, folderless lists, and ordered workflow
// statuses for creds (narrowed to teamID when provided).
func (c *Client) DiscoverHierarchy(ctx context.Context, creds tracker.Credentials, teamID string) (tracker.ExternalHierarchy, error) {
	const op = "clickup.Client.DiscoverHierarchy"
	user, teams, err := c.VerifyCredentials(ctx, creds)
	if err != nil {
		return tracker.ExternalHierarchy{}, err
	}
	filterTeam := strings.TrimSpace(teamID)
	outTeams := make([]tracker.ExternalTeam, 0, len(teams))
	for _, tm := range teams {
		if filterTeam != "" && tm.ID != filterTeam {
			continue
		}
		var spacesResp cuSpacesResponse
		spacePath := fmt.Sprintf("/team/%s/space?archived=false", url.PathEscape(tm.ID))
		if err := c.doJSON(ctx, op, creds, http.MethodGet, spacePath, nil, &spacesResp); err != nil {
			return tracker.ExternalHierarchy{}, err
		}
		tm.Spaces = make([]tracker.ExternalSpace, 0, len(spacesResp.Spaces))
		seenFolderIDs := make(map[string]struct{})
		seenListIDs := make(map[string]struct{})
		for _, sp := range spacesResp.Spaces {
			extSpace := tracker.ExternalSpace{
				ID:   sp.ID.String(),
				Name: sp.Name,
			}
			var foldersResp cuFoldersResponse
			folderPath := fmt.Sprintf("/space/%s/folder?archived=false", url.PathEscape(extSpace.ID))
			if err := c.doJSON(ctx, op, creds, http.MethodGet, folderPath, nil, &foldersResp); err != nil {
				return tracker.ExternalHierarchy{}, err
			}
			extSpace.Folders = make([]tracker.ExternalFolder, 0, len(foldersResp.Folders))
			for _, f := range foldersResp.Folders {
				fid := strings.TrimSpace(f.ID.String())
				if fid != "" {
					seenFolderIDs[fid] = struct{}{}
				}
				lists, lErr := c.hydrateLists(ctx, creds, f.Lists)
				if lErr != nil {
					return tracker.ExternalHierarchy{}, lErr
				}
				for _, l := range lists {
					if lid := strings.TrimSpace(l.ID); lid != "" {
						seenListIDs[lid] = struct{}{}
					}
				}
				extSpace.Folders = append(extSpace.Folders, tracker.ExternalFolder{
					ID:    fid,
					Name:  f.Name,
					Lists: lists,
				})
			}

			var folderlessResp cuListsResponse
			listPath := fmt.Sprintf("/space/%s/list?archived=false", url.PathEscape(extSpace.ID))
			if err := c.doJSON(ctx, op, creds, http.MethodGet, listPath, nil, &folderlessResp); err != nil {
				return tracker.ExternalHierarchy{}, err
			}
			folderless, lErr := c.hydrateLists(ctx, creds, folderlessResp.Lists)
			if lErr != nil {
				return tracker.ExternalHierarchy{}, lErr
			}
			for _, l := range folderless {
				if lid := strings.TrimSpace(l.ID); lid != "" {
					seenListIDs[lid] = struct{}{}
				}
			}
			extSpace.FolderlessLists = folderless
			tm.Spaces = append(tm.Spaces, extSpace)
		}
		if sharedSpace, hasShared, sErr := c.discoverSharedSpace(ctx, creds, tm.ID, len(tm.Spaces) > 0, seenFolderIDs, seenListIDs); sErr != nil {
			return tracker.ExternalHierarchy{}, sErr
		} else if hasShared {
			tm.Spaces = append(tm.Spaces, sharedSpace)
		}
		outTeams = append(outTeams, tm)
	}
	return tracker.ExternalHierarchy{
		User:  user,
		Teams: outTeams,
	}, nil
}

// discoverSharedSpace queries `GET /team/{team_id}/shared` to surface folders,
// lists, and task-owning lists shared directly with Guest or limited-access
// accounts that receive zero Spaces from `GET /team/{team_id}/space`.
func (c *Client) discoverSharedSpace(
	ctx context.Context,
	creds tracker.Credentials,
	teamID string,
	hasExistingSpaces bool,
	seenFolderIDs map[string]struct{},
	seenListIDs map[string]struct{},
) (tracker.ExternalSpace, bool, error) {
	const op = "clickup.Client.discoverSharedSpace"
	var sharedResp cuSharedHierarchyResponse
	sharedPath := fmt.Sprintf("/team/%s/shared", url.PathEscape(teamID))
	if err := c.doJSON(ctx, op, creds, http.MethodGet, sharedPath, nil, &sharedResp); err != nil {
		if ctx.Err() != nil {
			return tracker.ExternalSpace{}, false, ctx.Err()
		}
		if hasExistingSpaces || errors.Is(err, errs.ErrNotFound) || errors.Is(err, errs.ErrPermissionDenied) {
			return tracker.ExternalSpace{}, false, nil
		}
		return tracker.ExternalSpace{}, false, err
	}

	payload := sharedResp.payload()
	var sharedFolders []tracker.ExternalFolder
	var sharedLists []tracker.ExternalList

	for _, f := range payload.Folders {
		fid := strings.TrimSpace(f.ID.String())
		if f.Archived || fid == "" {
			continue
		}
		if _, dup := seenFolderIDs[fid]; dup {
			continue
		}
		seenFolderIDs[fid] = struct{}{}

		rawLists := f.Lists
		if len(rawLists) == 0 {
			var folderListsResp cuListsResponse
			folderListsPath := fmt.Sprintf("/folder/%s/list?archived=false", url.PathEscape(fid))
			if err := c.doJSON(ctx, op, creds, http.MethodGet, folderListsPath, nil, &folderListsResp); err != nil {
				if ctx.Err() != nil {
					return tracker.ExternalSpace{}, false, ctx.Err()
				}
				if !errors.Is(err, errs.ErrNotFound) && !errors.Is(err, errs.ErrPermissionDenied) {
					return tracker.ExternalSpace{}, false, err
				}
			} else {
				rawLists = folderListsResp.Lists
			}
		}

		filtered := filterUnseenActiveLists(rawLists, seenListIDs)
		lists, lErr := c.hydrateListsBestEffort(ctx, creds, filtered)
		if lErr != nil {
			return tracker.ExternalSpace{}, false, lErr
		}
		for _, l := range lists {
			if lid := strings.TrimSpace(l.ID); lid != "" {
				seenListIDs[lid] = struct{}{}
			}
		}
		sharedFolders = append(sharedFolders, tracker.ExternalFolder{
			ID:    fid,
			Name:  f.Name,
			Lists: lists,
		})
	}

	filteredStandalone := filterUnseenActiveLists(payload.Lists, seenListIDs)
	standalone, lErr := c.hydrateListsBestEffort(ctx, creds, filteredStandalone)
	if lErr != nil {
		return tracker.ExternalSpace{}, false, lErr
	}
	for _, l := range standalone {
		if lid := strings.TrimSpace(l.ID); lid != "" {
			seenListIDs[lid] = struct{}{}
		}
		sharedLists = append(sharedLists, l)
	}

	for _, t := range payload.Tasks {
		lid := strings.TrimSpace(t.List.ID.String())
		if lid == "" {
			continue
		}
		if _, dup := seenListIDs[lid]; dup {
			continue
		}
		full, gErr := c.GetList(ctx, creds, lid)
		if gErr != nil {
			if ctx.Err() != nil {
				return tracker.ExternalSpace{}, false, ctx.Err()
			}
			if errors.Is(gErr, errs.ErrNotFound) || errors.Is(gErr, errs.ErrPermissionDenied) {
				seenListIDs[lid] = struct{}{}
				continue
			}
			return tracker.ExternalSpace{}, false, gErr
		}
		seenListIDs[lid] = struct{}{}
		sharedLists = append(sharedLists, full)
	}

	if len(sharedFolders) == 0 && len(sharedLists) == 0 {
		return tracker.ExternalSpace{}, false, nil
	}
	return tracker.ExternalSpace{
		ID:              sharedSpaceID,
		Name:            sharedSpaceName,
		Folders:         sharedFolders,
		FolderlessLists: sharedLists,
	}, true, nil
}

// filterUnseenActiveLists excludes archived, empty-ID, or already-seen ClickUp lists.
func filterUnseenActiveLists(raw []cuList, seenListIDs map[string]struct{}) []cuList {
	out := make([]cuList, 0, len(raw))
	localSeen := make(map[string]struct{}, len(raw))
	for _, l := range raw {
		lid := strings.TrimSpace(l.ID.String())
		if l.Archived || lid == "" {
			continue
		}
		if _, dup := seenListIDs[lid]; dup {
			continue
		}
		if _, dup := localSeen[lid]; dup {
			continue
		}
		localSeen[lid] = struct{}{}
		out = append(out, l)
	}
	return out
}

// hydrateListsBestEffort converts shared ClickUp list payloads and hydrates missing
// statuses via `GET /list/{id}`, degrading gracefully when a Guest lacks detail permission.
func (c *Client) hydrateListsBestEffort(ctx context.Context, creds tracker.Credentials, raw []cuList) ([]tracker.ExternalList, error) {
	out := make([]tracker.ExternalList, 0, len(raw))
	for _, l := range raw {
		converted := convertCUList(l)
		if len(converted.Statuses) == 0 && strings.TrimSpace(converted.ID) != "" {
			full, err := c.GetList(ctx, creds, converted.ID)
			if err != nil {
				if ctx.Err() != nil {
					return nil, ctx.Err()
				}
				if !errors.Is(err, errs.ErrNotFound) && !errors.Is(err, errs.ErrPermissionDenied) {
					return nil, err
				}
			} else {
				converted = full
			}
		}
		out = append(out, converted)
	}
	return out, nil
}

// hydrateLists converts ClickUp list payloads into domain ExternalList entries, falling back to
// `GET /list/{id}` when a parent folder/space response omits per-list workflow statuses.
func (c *Client) hydrateLists(ctx context.Context, creds tracker.Credentials, raw []cuList) ([]tracker.ExternalList, error) {
	out := make([]tracker.ExternalList, 0, len(raw))
	for _, l := range raw {
		converted := convertCUList(l)
		if len(converted.Statuses) == 0 && strings.TrimSpace(converted.ID) != "" {
			full, err := c.GetList(ctx, creds, converted.ID)
			if err != nil {
				return nil, err
			}
			converted = full
		}
		out = append(out, converted)
	}
	return out, nil
}

// GetList fetches metadata and ordered statuses for an external ClickUp List via `GET /list/{list_id}`.
func (c *Client) GetList(ctx context.Context, creds tracker.Credentials, listID string) (tracker.ExternalList, error) {
	const op = "clickup.Client.GetList"
	trimmed := strings.TrimSpace(listID)
	if trimmed == "" {
		return tracker.ExternalList{}, errs.Validation(op, "list_id is required", errs.FieldViolation{
			Field:       "list_id",
			Description: "list_id must not be empty",
		})
	}
	var resp cuList
	if err := c.doJSON(ctx, op, creds, http.MethodGet, "/list/"+url.PathEscape(trimmed), nil, &resp); err != nil {
		return tracker.ExternalList{}, err
	}
	return convertCUList(resp), nil
}

// ListFolderLists fetches active or archived lists/sprints contained inside a ClickUp Folder
// via `GET /folder/{folder_id}/list?archived=false|true`. Active lists hydrate missing workflow
// statuses best-effort; archived lists skip per-list detail requests to preserve quota and avoid
// ClickUp 404/403 errors on archived containers.
func (c *Client) ListFolderLists(ctx context.Context, creds tracker.Credentials, folderID string, archived bool) ([]tracker.ExternalList, error) {
	const op = "clickup.Client.ListFolderLists"
	trimmed := strings.TrimSpace(folderID)
	if trimmed == "" {
		return nil, errs.Validation(op, "folder_id is required", errs.FieldViolation{
			Field:       "folder_id",
			Description: "folder_id must not be empty",
		})
	}
	path := fmt.Sprintf("/folder/%s/list?archived=%t", url.PathEscape(trimmed), archived)
	var resp cuListsResponse
	if err := c.doJSON(ctx, op, creds, http.MethodGet, path, nil, &resp); err != nil {
		return nil, err
	}
	filtered := make([]cuList, 0, len(resp.Lists))
	for _, l := range resp.Lists {
		if strings.TrimSpace(l.ID.String()) == "" || l.Archived != archived {
			continue
		}
		filtered = append(filtered, l)
	}
	if archived {
		out := make([]tracker.ExternalList, 0, len(filtered))
		for _, l := range filtered {
			out = append(out, convertCUList(l))
		}
		return out, nil
	}
	return c.hydrateListsBestEffort(ctx, creds, filtered)
}

// ListTasks retrieves normalized tasks from a ClickUp List across paginated responses,
// respecting `include_closed`, `subtasks`, `date_updated_gt`, `assignees[]`, and `MaxPages`.
func (c *Client) ListTasks(ctx context.Context, creds tracker.Credentials, opts tracker.ListTasksOptions) ([]tracker.ExternalTask, error) {
	const op = "clickup.Client.ListTasks"
	listID := strings.TrimSpace(opts.ListID)
	if listID == "" {
		return nil, errs.Validation(op, "list_id is required", errs.FieldViolation{
			Field:       "list_id",
			Description: "list_id must not be empty",
		})
	}
	maxPages := opts.MaxPages
	if maxPages <= 0 {
		maxPages = DefaultMaxPages
	}
	if maxPages > DefaultMaxPages {
		maxPages = DefaultMaxPages
	}

	var all []tracker.ExternalTask
	for page := 0; page < maxPages; page++ {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("%s: %w", op, err)
		}
		q := url.Values{}
		q.Set("page", strconv.Itoa(page))
		q.Set("include_markdown_description", "true")
		if opts.Subtasks {
			q.Set("subtasks", "true")
		}
		if opts.IncludeClosed {
			q.Set("include_closed", "true")
		}
		if opts.Archived {
			q.Set("archived", "true")
		}
		if opts.DateUpdatedGT > 0 {
			q.Set("date_updated_gt", strconv.FormatInt(opts.DateUpdatedGT, 10))
		}
		for _, a := range opts.Assignees {
			trimmed := strings.TrimSpace(a)
			if trimmed != "" {
				q.Add("assignees[]", trimmed)
			}
		}

		path := fmt.Sprintf("/list/%s/task?%s", url.PathEscape(listID), q.Encode())
		var resp cuTasksResponse
		if err := c.doJSON(ctx, op, creds, http.MethodGet, path, nil, &resp); err != nil {
			return nil, err
		}
		if len(resp.Tasks) == 0 {
			break
		}
		for _, t := range resp.Tasks {
			all = append(all, convertCUTask(t, listID, opts.Archived))
		}
		if resp.LastPage {
			break
		}
	}
	return all, nil
}

// UpdateTaskStatus calls `PUT /task/{task_id}` updating ONLY ClickUp's `status` field.
func (c *Client) UpdateTaskStatus(ctx context.Context, creds tracker.Credentials, taskID, statusName string) error {
	const op = "clickup.Client.UpdateTaskStatus"
	trimmedID := strings.TrimSpace(taskID)
	trimmedStatus := strings.TrimSpace(statusName)
	var violations []errs.FieldViolation
	if trimmedID == "" {
		violations = append(violations, errs.FieldViolation{
			Field:       "task_id",
			Description: "task_id must not be empty",
		})
	}
	if trimmedStatus == "" {
		violations = append(violations, errs.FieldViolation{
			Field:       "status",
			Description: "status must not be empty",
		})
	}
	if len(violations) > 0 {
		return errs.Validation(op, "invalid ClickUp status update parameters", violations...)
	}
	payload := struct {
		Status string `json:"status"`
	}{
		Status: trimmedStatus,
	}
	return c.doJSON(ctx, op, creds, http.MethodPut, "/task/"+url.PathEscape(trimmedID), payload, nil)
}

// AddComment posts a comment onto an upstream ClickUp task via `POST /task/{task_id}/comment`.
func (c *Client) AddComment(ctx context.Context, creds tracker.Credentials, taskID, body string) error {
	_, err := c.CreateTaskComment(ctx, creds, taskID, body, false)
	return err
}

// CreateTaskComment posts a top-level comment onto a ClickUp task via `POST /task/{task_id}/comment`
// and returns the created comment ID and timestamp metadata for thread tracking.
func (c *Client) CreateTaskComment(
	ctx context.Context,
	creds tracker.Credentials,
	taskID, body string,
	notifyAll bool,
) (tracker.ExternalComment, error) {
	const op = "clickup.Client.CreateTaskComment"
	trimmedID := strings.TrimSpace(taskID)
	trimmedBody := strings.TrimSpace(body)
	var violations []errs.FieldViolation
	if trimmedID == "" {
		violations = append(violations, errs.FieldViolation{
			Field:       "task_id",
			Description: "task_id must not be empty",
		})
	}
	if trimmedBody == "" {
		violations = append(violations, errs.FieldViolation{
			Field:       "body",
			Description: "comment body must not be empty",
		})
	}
	if len(violations) > 0 {
		return tracker.ExternalComment{}, errs.Validation(op, "invalid ClickUp comment parameters", violations...)
	}
	payload := struct {
		CommentText string `json:"comment_text"`
		NotifyAll   bool   `json:"notify_all"`
	}{
		CommentText: trimmedBody,
		NotifyAll:   notifyAll,
	}
	var resp struct {
		ID   cuFlexID `json:"id"`
		Date cuMillis `json:"date"`
	}
	if err := c.doJSON(ctx, op, creds, http.MethodPost, "/task/"+url.PathEscape(trimmedID)+"/comment", payload, &resp); err != nil {
		return tracker.ExternalComment{}, err
	}
	createdAt := resp.Date.Time
	if createdAt.IsZero() {
		createdAt = time.Now().UTC()
	}
	return tracker.ExternalComment{
		ID:        resp.ID.String(),
		TaskID:    trimmedID,
		Body:      trimmedBody,
		CreatedAt: createdAt.UTC(),
	}, nil
}

// ListCommentReplies fetches threaded replies for a ClickUp comment via `GET /comment/{comment_id}/reply`
// and returns them ordered chronologically ascending.
func (c *Client) ListCommentReplies(
	ctx context.Context,
	creds tracker.Credentials,
	commentID string,
) ([]tracker.ExternalCommentReply, error) {
	const op = "clickup.Client.ListCommentReplies"
	trimmedID := strings.TrimSpace(commentID)
	if trimmedID == "" {
		return nil, errs.Validation(op, "comment_id is required", errs.FieldViolation{
			Field:       "comment_id",
			Description: "comment_id must not be empty",
		})
	}
	var resp struct {
		Comments []struct {
			ID          cuFlexID `json:"id"`
			CommentText string   `json:"comment_text"`
			Comment     []struct {
				Text string `json:"text"`
			} `json:"comment"`
			User cuUser   `json:"user"`
			Date cuMillis `json:"date"`
		} `json:"comments"`
	}
	if err := c.doJSON(ctx, op, creds, http.MethodGet, "/comment/"+url.PathEscape(trimmedID)+"/reply", nil, &resp); err != nil {
		return nil, err
	}
	out := make([]tracker.ExternalCommentReply, 0, len(resp.Comments))
	for _, rc := range resp.Comments {
		body := strings.TrimSpace(rc.CommentText)
		if body == "" && len(rc.Comment) > 0 {
			var sb strings.Builder
			for _, seg := range rc.Comment {
				sb.WriteString(seg.Text)
			}
			body = strings.TrimSpace(sb.String())
		}
		authorName := strings.TrimSpace(rc.User.Username)
		if authorName == "" {
			authorName = strings.TrimSpace(rc.User.Email)
		}
		if authorName == "" {
			authorName = rc.User.ID.String()
		}
		out = append(out, tracker.ExternalCommentReply{
			ID:         rc.ID.String(),
			AuthorID:   rc.User.ID.String(),
			AuthorName: authorName,
			Body:       body,
			CreatedAt:  rc.Date.Time.UTC(),
		})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if !out[i].CreatedAt.Equal(out[j].CreatedAt) {
			return out[i].CreatedAt.Before(out[j].CreatedAt)
		}
		return out[i].ID < out[j].ID
	})
	return out, nil
}

func (c *Client) resolveBaseURL(op string, raw string) (string, error) {
	base := strings.TrimSpace(raw)
	if base == "" {
		base = c.defaultBaseURL
	}
	base = strings.TrimRight(base, "/")
	parsed, err := url.Parse(base)
	if err != nil {
		return "", errs.Validation(op, "invalid ClickUp base URL", errs.FieldViolation{
			Field:       "base_url",
			Description: "base_url must be a valid HTTP or HTTPS URL",
		})
	}
	scheme := strings.ToLower(parsed.Scheme)
	if (scheme != "http" && scheme != "https") ||
		strings.TrimSpace(parsed.Hostname()) == "" ||
		parsed.User != nil ||
		parsed.ForceQuery ||
		parsed.RawQuery != "" ||
		parsed.Fragment != "" ||
		parsed.RawFragment != "" {
		return "", errs.Validation(op, "invalid ClickUp base URL", errs.FieldViolation{
			Field:       "base_url",
			Description: "base_url must use http:// or https:// with a non-empty host and no userinfo, query, or fragment",
		})
	}
	return base, nil
}

func (c *Client) doJSON(
	ctx context.Context,
	op string,
	creds tracker.Credentials,
	method string,
	pathAndQuery string,
	reqBody any,
	dest any,
) error {
	if err := ctx.Err(); err != nil {
		return fmt.Errorf("%s: %w", op, err)
	}
	token := strings.TrimSpace(creds.APIToken)
	if token == "" {
		return errs.New(errs.ErrUnauthenticated, op, "ClickUp Personal API token is required")
	}
	baseURL, err := c.resolveBaseURL(op, creds.BaseURL)
	if err != nil {
		return err
	}
	endpoint := baseURL + pathAndQuery

	var rawReqBytes []byte
	if reqBody != nil {
		encoded, mErr := json.Marshal(reqBody)
		if mErr != nil {
			return errs.Wrap(errs.ErrValidation, op, "failed to encode ClickUp request JSON", mErr)
		}
		rawReqBytes = encoded
	}

	attempts := c.maxRateLimitRetries + 1
	for attempt := 0; attempt < attempts; attempt++ {
		if err := ctx.Err(); err != nil {
			return fmt.Errorf("%s: %w", op, err)
		}

		var bodyReader io.Reader
		if len(rawReqBytes) > 0 {
			bodyReader = bytes.NewReader(rawReqBytes)
		}
		req, rErr := http.NewRequestWithContext(ctx, method, endpoint, bodyReader)
		if rErr != nil {
			return errs.Wrap(errs.ErrValidation, op, "failed to build ClickUp HTTP request", scrubToken(rErr, token))
		}
		// ClickUp Personal API Tokens require raw `Authorization: pk_...` WITHOUT `Bearer `.
		req.Header.Set("Authorization", token)
		req.Header.Set("Accept", "application/json")
		if len(rawReqBytes) > 0 {
			req.Header.Set("Content-Type", "application/json")
		}

		resp, doErr := c.httpClient.Do(req)
		if doErr != nil {
			if ctx.Err() != nil {
				return fmt.Errorf("%s: %w", op, ctx.Err())
			}
			return errs.Wrap(errs.ErrUnavailable, op, "ClickUp API request failed", scrubToken(doErr, token))
		}

		respBytes, readErr := io.ReadAll(io.LimitReader(resp.Body, maxResponseBytes))
		_ = resp.Body.Close()
		if readErr != nil {
			return errs.Wrap(errs.ErrUnavailable, op, "failed to read ClickUp API response", scrubToken(readErr, token))
		}

		if resp.StatusCode == http.StatusTooManyRequests && attempt < attempts-1 {
			delay := parseRateLimitDelay(resp.Header, attempt, time.Now().UTC())
			if sErr := c.sleepFn(ctx, delay); sErr != nil {
				return fmt.Errorf("%s: %w", op, sErr)
			}
			continue
		}

		if resp.StatusCode < 200 || resp.StatusCode >= 300 {
			return mapHTTPError(op, resp.StatusCode, respBytes, token)
		}

		if pErr := c.paceRateLimit(ctx, resp.Header); pErr != nil {
			return fmt.Errorf("%s: %w", op, pErr)
		}

		if dest != nil && len(bytes.TrimSpace(respBytes)) > 0 {
			if uErr := json.Unmarshal(respBytes, dest); uErr != nil {
				return errs.Wrap(errs.ErrUnavailable, op, "failed to decode ClickUp API response JSON", scrubToken(uErr, token))
			}
		}
		return nil
	}

	return errs.New(errs.ErrUnavailable, op, "ClickUp API rate limit retries exhausted")
}

func mapHTTPError(op string, statusCode int, body []byte, secretToken string) error {
	detail := extractClickUpError(body, secretToken)
	switch statusCode {
	case http.StatusUnauthorized:
		if detail == "" {
			detail = "invalid or revoked ClickUp Personal API token"
		}
		return errs.New(errs.ErrUnauthenticated, op, detail)
	case http.StatusForbidden:
		if detail == "" {
			detail = "ClickUp account lacks permission for the requested resource"
		}
		return errs.New(errs.ErrPermissionDenied, op, detail)
	case http.StatusNotFound:
		if detail == "" {
			detail = "requested ClickUp resource not found"
		}
		return errs.New(errs.ErrNotFound, op, detail)
	case http.StatusTooManyRequests:
		if detail == "" {
			detail = "ClickUp API rate limit exceeded"
		}
		return errs.New(errs.ErrUnavailable, op, detail)
	case http.StatusBadRequest, http.StatusUnprocessableEntity:
		if detail == "" {
			detail = fmt.Sprintf("ClickUp API rejected request (HTTP %d)", statusCode)
		}
		return errs.Validation(op, detail)
	default:
		sentinel := errs.ErrUnavailable
		msg := fmt.Sprintf("ClickUp API returned HTTP %d", statusCode)
		if detail != "" {
			msg = fmt.Sprintf("%s: %s", msg, detail)
		}
		return errs.New(sentinel, op, msg)
	}
}

func extractClickUpError(body []byte, secretToken string) string {
	var parsed struct {
		Err   string `json:"err"`
		ECODE string `json:"ECODE"`
	}
	if err := json.Unmarshal(body, &parsed); err == nil && strings.TrimSpace(parsed.Err) != "" {
		msg := strings.TrimSpace(parsed.Err)
		if strings.TrimSpace(parsed.ECODE) != "" {
			msg = fmt.Sprintf("%s (%s)", msg, strings.TrimSpace(parsed.ECODE))
		}
		return scrubString(msg, secretToken)
	}
	raw := scrubString(strings.TrimSpace(string(body)), secretToken)
	if runes := []rune(raw); len(runes) > 200 {
		raw = string(runes[:200]) + "..."
	}
	return raw
}

func (c *Client) paceRateLimit(ctx context.Context, h http.Header) error {
	remStr := strings.TrimSpace(h.Get("X-RateLimit-Remaining"))
	if remStr == "" {
		return nil
	}
	rem, err := strconv.Atoi(remStr)
	if err != nil || rem > 0 {
		return nil
	}
	delay := parseResetHeader(h, time.Now().UTC())
	if delay > 0 && delay <= maxRateLimitWait {
		return c.sleepFn(ctx, delay)
	}
	return nil
}

func parseResetHeader(h http.Header, now time.Time) time.Duration {
	reset := strings.TrimSpace(h.Get("X-RateLimit-Reset"))
	if reset == "" {
		return 0
	}
	val, err := strconv.ParseInt(reset, 10, 64)
	if err != nil || val <= 0 {
		return 0
	}
	var resetTime time.Time
	if val > 1e12 {
		resetTime = time.UnixMilli(val)
	} else {
		resetTime = time.Unix(val, 0)
	}
	d := resetTime.Sub(now)
	if d <= 0 {
		return 0
	}
	return d
}

func parseRateLimitDelay(h http.Header, attempt int, now time.Time) time.Duration {
	if ra := strings.TrimSpace(h.Get("Retry-After")); ra != "" {
		if secs, err := strconv.Atoi(ra); err == nil && secs >= 0 {
			if secs == 0 {
				return minRetryAfterZero
			}
			if secs >= int(maxRateLimitWait/time.Second) {
				return maxRateLimitWait
			}
			return time.Duration(secs) * time.Second
		}
		if t, err := http.ParseTime(ra); err == nil {
			if d := t.Sub(now); d > 0 {
				if d > maxRateLimitWait {
					d = maxRateLimitWait
				}
				return d
			}
		}
	}
	if d := parseResetHeader(h, now); d > 0 {
		if d > maxRateLimitWait {
			d = maxRateLimitWait
		}
		return d
	}
	if attempt < 0 {
		attempt = 0
	}
	d := 250 * time.Millisecond * time.Duration(1<<min(attempt, maxBackoffAttempt))
	if d > 5*time.Second {
		d = 5 * time.Second
	}
	return d
}

func contextSleep(ctx context.Context, d time.Duration) error {
	if d <= 0 {
		return nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

func scrubToken(err error, secretToken string) error {
	if err == nil {
		return nil
	}
	msg := scrubString(err.Error(), secretToken)
	if msg == err.Error() {
		return err
	}
	return errors.New(msg)
}

func scrubString(s, secretToken string) string {
	trimmed := strings.TrimSpace(secretToken)
	if trimmed == "" || !strings.Contains(s, trimmed) {
		return s
	}
	return strings.ReplaceAll(s, trimmed, "[REDACTED]")
}

// --- ClickUp JSON Wire DTOs & Resilient Unmarshalers ---

type cuFlexID string

func (f *cuFlexID) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" {
		*f = ""
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		*f = cuFlexID(strings.TrimSpace(s))
		return nil
	}
	var num json.Number
	if err := json.Unmarshal(data, &num); err == nil {
		*f = cuFlexID(num.String())
		return nil
	}
	*f = cuFlexID(trimmed)
	return nil
}

func (f cuFlexID) String() string {
	return string(f)
}

type cuMillis struct {
	Time time.Time
}

func (m *cuMillis) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" || trimmed == `""` {
		m.Time = time.Time{}
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		s = strings.TrimSpace(s)
		if s == "" {
			m.Time = time.Time{}
			return nil
		}
		trimmed = s
	}
	if ms, err := strconv.ParseInt(trimmed, 10, 64); err == nil {
		if ms <= 0 {
			m.Time = time.Time{}
			return nil
		}
		m.Time = time.UnixMilli(ms).UTC()
		return nil
	}
	if f, err := strconv.ParseFloat(trimmed, 64); err == nil && !math.IsNaN(f) && !math.IsInf(f, 0) {
		ms := int64(f)
		if ms <= 0 {
			m.Time = time.Time{}
			return nil
		}
		m.Time = time.UnixMilli(ms).UTC()
		return nil
	}
	return fmt.Errorf("invalid ClickUp millisecond timestamp %q", string(data))
}

type cuPriority struct {
	Value int32
}

func (p *cuPriority) UnmarshalJSON(data []byte) error {
	trimmed := strings.TrimSpace(string(data))
	if trimmed == "" || trimmed == "null" || trimmed == "{}" {
		p.Value = 0
		return nil
	}
	if strings.HasPrefix(trimmed, `"`) {
		var s string
		if err := json.Unmarshal(data, &s); err != nil {
			return err
		}
		p.Value = mapPriorityToken(s)
		return nil
	}
	if strings.HasPrefix(trimmed, "{") {
		var obj struct {
			ID       cuFlexID `json:"id"`
			Priority string   `json:"priority"`
		}
		if err := json.Unmarshal(data, &obj); err != nil {
			return err
		}
		if v := mapPriorityToken(obj.ID.String()); v > 0 {
			p.Value = v
			return nil
		}
		p.Value = mapPriorityToken(obj.Priority)
		return nil
	}
	p.Value = mapPriorityToken(trimmed)
	return nil
}

func mapPriorityToken(raw string) int32 {
	switch strings.ToLower(strings.TrimSpace(raw)) {
	case "1", "urgent":
		return 1
	case "2", "high":
		return 2
	case "3", "normal", "medium":
		return 3
	case "4", "low":
		return 4
	default:
		return 0
	}
}

type cuUserResponse struct {
	User cuUser `json:"user"`
}

type cuUser struct {
	ID       cuFlexID `json:"id"`
	Username string   `json:"username"`
	Email    string   `json:"email"`
	Color    string   `json:"color"`
}

type cuTeamsResponse struct {
	Teams []cuTeam `json:"teams"`
}

type cuTeam struct {
	ID    cuFlexID `json:"id"`
	Name  string   `json:"name"`
	Color string   `json:"color"`
}

type cuSpacesResponse struct {
	Spaces []cuSpace `json:"spaces"`
}

type cuSpace struct {
	ID   cuFlexID `json:"id"`
	Name string   `json:"name"`
}

type cuFoldersResponse struct {
	Folders []cuFolder `json:"folders"`
}

type cuFolder struct {
	ID       cuFlexID `json:"id"`
	Name     string   `json:"name"`
	Archived bool     `json:"archived"`
	Lists    []cuList `json:"lists"`
}

type cuListsResponse struct {
	Lists []cuList `json:"lists"`
}

type cuList struct {
	ID       cuFlexID   `json:"id"`
	Name     string     `json:"name"`
	Archived bool       `json:"archived"`
	Statuses []cuStatus `json:"statuses"`
}

// cuSharedPayload models the shared tasks, lists, and folders returned by
// ClickUp's `GET /team/{team_id}/shared` endpoint.
type cuSharedPayload struct {
	Tasks   []cuTask   `json:"tasks"`
	Lists   []cuList   `json:"lists"`
	Folders []cuFolder `json:"folders"`
}

// cuSharedHierarchyResponse supports both ClickUp's wrapped `{"shared": {...}}`
// payload shape and unwrapped top-level `{"tasks": ..., "lists": ..., "folders": ...}` replies.
type cuSharedHierarchyResponse struct {
	Shared  *cuSharedPayload `json:"shared"`
	Tasks   []cuTask         `json:"tasks"`
	Lists   []cuList         `json:"lists"`
	Folders []cuFolder       `json:"folders"`
}

func (r cuSharedHierarchyResponse) payload() cuSharedPayload {
	if r.Shared != nil {
		return *r.Shared
	}
	return cuSharedPayload{
		Tasks:   r.Tasks,
		Lists:   r.Lists,
		Folders: r.Folders,
	}
}

type cuStatus struct {
	Status     string `json:"status"`
	Type       string `json:"type"`
	Color      string `json:"color"`
	OrderIndex int32  `json:"orderindex"`
}

type cuTasksResponse struct {
	Tasks    []cuTask `json:"tasks"`
	LastPage bool     `json:"last_page"`
}

type cuTask struct {
	ID                  string     `json:"id"`
	CustomID            *string    `json:"custom_id"`
	Name                string     `json:"name"`
	Description         string     `json:"description"`
	MarkdownDescription string     `json:"markdown_description"`
	TextContent         string     `json:"text_content"`
	URL                 string     `json:"url"`
	Archived            bool       `json:"archived"`
	Status              cuStatus   `json:"status"`
	Priority            cuPriority `json:"priority"`
	Parent              *string    `json:"parent"`
	DateCreated         cuMillis   `json:"date_created"`
	DateUpdated         cuMillis   `json:"date_updated"`
	DateClosed          cuMillis   `json:"date_closed"`
	List                struct {
		ID cuFlexID `json:"id"`
	} `json:"list"`
	Tags []struct {
		Name string `json:"name"`
	} `json:"tags"`
	Assignees []struct {
		ID cuFlexID `json:"id"`
	} `json:"assignees"`
}

func convertCUList(in cuList) tracker.ExternalList {
	statuses := make([]tracker.ExternalStatusOption, 0, len(in.Statuses))
	for _, st := range in.Statuses {
		statuses = append(statuses, tracker.ExternalStatusOption{
			Name:       st.Status,
			Type:       st.Type,
			Color:      st.Color,
			OrderIndex: st.OrderIndex,
		})
	}
	return tracker.ExternalList{
		ID:       in.ID.String(),
		Name:     in.Name,
		Statuses: statuses,
		Archived: in.Archived,
	}
}

func convertCUTask(t cuTask, fallbackListID string, forceArchived bool) tracker.ExternalTask {
	desc := strings.TrimSpace(t.MarkdownDescription)
	if desc == "" {
		desc = strings.TrimSpace(t.Description)
	}
	if desc == "" {
		desc = strings.TrimSpace(t.TextContent)
	}
	listID := strings.TrimSpace(t.List.ID.String())
	if listID == "" {
		listID = fallbackListID
	}
	tags := make([]string, 0, len(t.Tags))
	for _, tag := range t.Tags {
		if trimmed := strings.TrimSpace(tag.Name); trimmed != "" {
			tags = append(tags, trimmed)
		}
	}
	assignees := make([]string, 0, len(t.Assignees))
	for _, a := range t.Assignees {
		if trimmed := strings.TrimSpace(a.ID.String()); trimmed != "" {
			assignees = append(assignees, trimmed)
		}
	}
	var customID, parentID string
	if t.CustomID != nil {
		customID = strings.TrimSpace(*t.CustomID)
	}
	if t.Parent != nil {
		parentID = strings.TrimSpace(*t.Parent)
	}
	closed := strings.EqualFold(t.Status.Type, "closed") ||
		strings.EqualFold(t.Status.Type, "done") ||
		!t.DateClosed.Time.IsZero()
	updated := t.DateUpdated.Time
	if updated.IsZero() {
		updated = t.DateCreated.Time
	}
	return tracker.ExternalTask{
		ID:          strings.TrimSpace(t.ID),
		CustomID:    customID,
		Name:        t.Name,
		Description: desc,
		URL:         safeHTTPURL(t.URL),
		StatusName:  t.Status.Status,
		StatusType:  strings.ToLower(strings.TrimSpace(t.Status.Type)),
		ListID:      listID,
		ParentID:    parentID,
		Priority:    t.Priority.Value,
		Tags:        tags,
		AssigneeIDs: assignees,
		CreatedAt:   t.DateCreated.Time,
		UpdatedAt:   updated,
		Closed:      closed,
		Archived:    t.Archived || forceArchived,
	}
}

func safeHTTPURL(raw string) string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" {
		return ""
	}
	u, err := url.Parse(trimmed)
	if err != nil {
		return ""
	}
	scheme := strings.ToLower(u.Scheme)
	if (scheme != "http" && scheme != "https") || strings.TrimSpace(u.Host) == "" {
		return ""
	}
	return trimmed
}
