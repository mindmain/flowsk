// File server.go implements a reusable, stateful, thread-safe mock ClickUp API v2
// HTTP server backed by `net/http/httptest` for unit, domain, and full-stack E2E tests.

// Package clickuptest provides a reusable, stateful, thread-safe mock ClickUp API v2
// HTTP server backed by `net/http/httptest` for unit, domain, and full-stack E2E tests.
package clickuptest

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// MockStatus models a status entry on a mock ClickUp list.
type MockStatus struct {
	// Status is the display status label (e.g. "to do", "in progress", "complete").
	Status string `json:"status"`
	// Type classifies ClickUp status semantics ("open", "custom", "closed").
	Type string `json:"type"`
	// Color is an optional hex color string.
	Color string `json:"color"`
	// OrderIndex tracks status column ordering.
	OrderIndex int32 `json:"orderindex"`
}

// MockTask represents one stateful task stored inside the mock ClickUp server.
type MockTask struct {
	// ID is the unique upstream task identifier (e.g. "869abc1").
	ID string
	// CustomID optionally stores a ClickUp custom ID.
	CustomID string
	// ListID identifies the owning list.
	ListID string
	// Name is the upstream task title.
	Name string
	// MarkdownDescription holds Markdown description text.
	MarkdownDescription string
	// Status matches a status name on the owning list.
	Status string
	// StatusType holds "open", "custom", or "closed".
	StatusType string
	// Priority maps onto ClickUp priority "1".."4" (empty for none).
	Priority string
	// URL is the ClickUp task URL (defaults to mock server link if empty).
	URL string
	// Tags lists upstream tag names.
	Tags []string
	// AssigneeIDs lists assigned upstream user ID strings.
	AssigneeIDs []string
	// CreatedAt stores UTC creation timestamp.
	CreatedAt time.Time
	// UpdatedAt stores UTC updated timestamp.
	UpdatedAt time.Time
	// Archived marks whether this task is explicitly archived on ClickUp.
	Archived bool
}

// PutStatusCall captures one `PUT /api/v2/task/{id}` invocation observed by the mock server.
type PutStatusCall struct {
	// TaskID is the upstream ClickUp task identifier updated by Flowsk.
	TaskID string
	// RawBody stores the exact JSON payload bytes received.
	RawBody string
	// Fields holds decoded top-level JSON keys so callers can assert ONLY "status" was sent.
	Fields map[string]any
}

// CommentCall captures one `POST /api/v2/task/{id}/comment` invocation.
type CommentCall struct {
	// TaskID is the upstream ClickUp task ID commented on.
	TaskID string
	// CommentID is the minted mock ClickUp comment ID returned to the caller.
	CommentID string
	// Text is the posted comment_text payload.
	Text string
	// NotifyAll records the notify_all boolean passed by the caller.
	NotifyAll bool
}

// MockCommentReply models a single threaded reply served by `GET /api/v2/comment/{id}/reply`.
type MockCommentReply struct {
	// ID is the unique reply identifier.
	ID string
	// Text is the reply body text.
	Text string
	// UserID is the numeric or string ClickUp author ID.
	UserID string
	// Username is the author display name.
	Username string
	// Email is the author email fallback.
	Email string
	// Date is the reply UTC timestamp.
	Date time.Time
}

// Server wraps an in-memory mock ClickUp API v2 `httptest.Server`.
type Server struct {
	srv *httptest.Server

	mu              sync.Mutex
	expectedToken   string
	userID          string
	username        string
	email           string
	teamID          string
	teamName        string
	spaceID         string
	spaceName       string
	folderID        string
	folderName      string
	lists             map[string]mockList
	tasks             map[string]*MockTask
	guestNoSpaces     bool
	sharedUnwrapped   bool
	sharedFolders     []MockSharedFolder
	sharedLists       []MockSharedList
	sharedTaskListIDs []string
	pageSize          int
	rateLimitBursts int
	retryAfterSec   int
	authHeaders     []string
	putCalls        []PutStatusCall
	commentSeq      int
	commentCalls    []CommentCall
	commentReplies  map[string][]MockCommentReply
}

type mockList struct {
	id         string
	name       string
	folderID   string
	folderless bool
	sharedOnly bool
	archived   bool
	statuses   []MockStatus
}

// MockSharedList models a shared ClickUp list returned by `GET /team/{id}/shared`
// or `GET /folder/{id}/list` for Guest/limited-access accounts.
type MockSharedList struct {
	// ID is the unique ClickUp list identifier.
	ID string
	// Name is the display name of the shared list.
	Name string
	// Statuses lists workflow statuses served by `GET /list/{id}` (and inline when omitted).
	Statuses []MockStatus
	// Archived marks archived lists that discovery must skip.
	Archived bool
}

// MockSharedFolder models a shared ClickUp folder returned by `GET /team/{id}/shared`.
type MockSharedFolder struct {
	// ID is the unique ClickUp folder identifier.
	ID string
	// Name is the display name of the shared folder.
	Name string
	// Lists holds child lists inside the shared folder.
	Lists []MockSharedList
	// OmitInlineLists omits `lists` in `/team/{id}/shared` so callers must fetch `/folder/{id}/list`.
	OmitInlineLists bool
	// Archived marks archived folders that discovery must skip.
	Archived bool
}

// DefaultToken is the default valid Personal API Token recognized by a new mock Server.
const DefaultToken = "pk_mock_123456_ABCDEF99"

// NewServer starts a local stateful mock ClickUp v2 server seeded with realistic hierarchy and tasks.
func NewServer() *Server {
	s := &Server{
		expectedToken: DefaultToken,
		userID:        "101",
		username:      "mock-member",
		email:         "member@example.com",
		teamID:        "9001",
		teamName:      "Acme Engineering",
		spaceID:       "2001",
		spaceName:     "Product Platform",
		folderID:      "3001",
		folderName:    "Core Backend",
		lists: map[string]mockList{
			"list-core": {
				id:       "list-core",
				name:     "Flowsk Integration Backlog",
				folderID: "3001",
				statuses: defaultMockStatuses(),
			},
			"list-triage": {
				id:         "list-triage",
				name:       "Inbox Triage",
				folderless: true,
				statuses:   defaultMockStatuses(),
			},
		},
		tasks:    make(map[string]*MockTask),
		pageSize: 100,
	}
	baseTime := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	s.tasks["869abc1"] = &MockTask{
		ID:                  "869abc1",
		ListID:              "list-core",
		Name:                "Implement rate-limit retry",
		MarkdownDescription: "## Problem\nClickUp returns 429 during burst polling.",
		Status:              "to do",
		StatusType:          "open",
		Priority:            "1",
		URL:                 "https://app.clickup.com/t/869abc1",
		Tags:                []string{"backend", "api"},
		AssigneeIDs:         []string{"101"},
		CreatedAt:           baseTime,
		UpdatedAt:           baseTime.Add(5 * time.Minute),
	}
	s.tasks["869abc2"] = &MockTask{
		ID:                  "869abc2",
		ListID:              "list-core",
		Name:                "Audit webhook TLS settings",
		MarkdownDescription: "Verify strict HTTPS validation on custom endpoints.",
		Status:              "in progress",
		StatusType:          "custom",
		Priority:            "2",
		URL:                 "https://app.clickup.com/t/869abc2",
		Tags:                []string{"security"},
		AssigneeIDs:         []string{"202"},
		CreatedAt:           baseTime,
		UpdatedAt:           baseTime.Add(10 * time.Minute),
	}

	s.srv = httptest.NewServer(http.HandlerFunc(s.serveHTTP))
	return s
}

func defaultMockStatuses() []MockStatus {
	return []MockStatus{
		{Status: "to do", Type: "open", Color: "#87909e", OrderIndex: 0},
		{Status: "in progress", Type: "custom", Color: "#4194f6", OrderIndex: 1},
		{Status: "in review", Type: "custom", Color: "#a875ff", OrderIndex: 2},
		{Status: "complete", Type: "closed", Color: "#6bc950", OrderIndex: 3},
	}
}

// BaseURL returns the mock ClickUp v2 API base URL (`http://.../api/v2`).
func (s *Server) BaseURL() string {
	return s.srv.URL + "/api/v2"
}

// URL returns BaseURL() for convenience.
func (s *Server) URL() string {
	return s.BaseURL()
}

// Close shuts down the underlying `httptest.Server`.
func (s *Server) Close() {
	s.srv.Close()
}

// SetToken replaces the expected Personal API Token on the mock server.
func (s *Server) SetToken(token string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.expectedToken = token
}

// SetGuestSharedHierarchy configures the mock server to emulate ClickUp Guest
// visibility on `GET /team/{id}/space`, `GET /team/{id}/shared`, and `GET /folder/{id}/list`.
// Every non-empty shared list is also registered in `s.lists` so `GET /list/{id}` and
// `ListTasks` resolve it cleanly.
func (s *Server) SetGuestSharedHierarchy(
	noSpaces bool,
	unwrapped bool,
	folders []MockSharedFolder,
	lists []MockSharedList,
	taskListIDs []string,
) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.guestNoSpaces = noSpaces
	s.sharedUnwrapped = unwrapped
	s.sharedFolders = slices.Clone(folders)
	for i := range s.sharedFolders {
		s.sharedFolders[i].Lists = slices.Clone(folders[i].Lists)
		for _, l := range s.sharedFolders[i].Lists {
			if l.ID == "" {
				continue
			}
			if _, exists := s.lists[l.ID]; exists {
				continue
			}
			statuses := slices.Clone(l.Statuses)
			if len(statuses) == 0 {
				statuses = defaultMockStatuses()
			}
			s.lists[l.ID] = mockList{
				id:         l.ID,
				name:       l.Name,
				folderID:   s.sharedFolders[i].ID,
				sharedOnly: true,
				archived:   l.Archived,
				statuses:   statuses,
			}
		}
	}
	s.sharedLists = slices.Clone(lists)
	for _, l := range s.sharedLists {
		if l.ID == "" {
			continue
		}
		if _, exists := s.lists[l.ID]; exists {
			continue
		}
		statuses := slices.Clone(l.Statuses)
		if len(statuses) == 0 {
			statuses = defaultMockStatuses()
		}
		s.lists[l.ID] = mockList{
			id:         l.ID,
			name:       l.Name,
			folderless: true,
			sharedOnly: true,
			archived:   l.Archived,
			statuses:   statuses,
		}
	}
	s.sharedTaskListIDs = slices.Clone(taskListIDs)
	for _, lid := range s.sharedTaskListIDs {
		if lid == "" {
			continue
		}
		if _, exists := s.lists[lid]; !exists {
			s.lists[lid] = mockList{
				id:         lid,
				name:       "Shared Task List " + lid,
				folderless: true,
				sharedOnly: true,
				statuses:   defaultMockStatuses(),
			}
		}
	}
}

// SetPageSize overrides the maximum number of tasks returned per `GET /list/{id}/task` page.
func (s *Server) SetPageSize(n int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if n > 0 {
		s.pageSize = n
	}
}

// InjectRateLimitBursts causes the next n API requests to respond with HTTP 429 and Retry-After.
func (s *Server) InjectRateLimitBursts(count, retryAfterSec int) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.rateLimitBursts = count
	s.retryAfterSec = retryAfterSec
}

// UpsertTask adds or replaces an upstream task on the mock ClickUp server.
func (s *Server) UpsertTask(t MockTask) {
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := cloneMockTask(t)
	if cp.ListID == "" {
		cp.ListID = "list-core"
	}
	if cp.URL == "" {
		cp.URL = fmt.Sprintf("https://app.clickup.com/t/%s", cp.ID)
	}
	if cp.CreatedAt.IsZero() {
		cp.CreatedAt = time.Now().UTC()
	}
	if cp.UpdatedAt.IsZero() {
		cp.UpdatedAt = cp.CreatedAt
	}
	if cp.Status == "" {
		cp.Status = "to do"
	}
	if cp.StatusType == "" {
		cp.StatusType = inferMockStatusType(s.lists[cp.ListID].statuses, cp.Status)
	}
	s.tasks[cp.ID] = &cp
}

// GetTask fetches a copy of the stored upstream MockTask by ID.
func (s *Server) GetTask(id string) (MockTask, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[id]
	if !ok {
		return MockTask{}, false
	}
	return cloneMockTask(*t), true
}

// UpsertFolderList adds or updates a list inside a regular or shared folder and registers it
// in the mock server's list map so `GET /folder/{id}/list`, `GET /list/{id}`, and `GET /list/{id}/task`
// serve it immediately.
func (s *Server) UpsertFolderList(folderID string, l MockSharedList) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if strings.TrimSpace(l.ID) == "" {
		return
	}
	statuses := slices.Clone(l.Statuses)
	if len(statuses) == 0 {
		statuses = defaultMockStatuses()
	}
	isShared := false
	for i := range s.sharedFolders {
		if s.sharedFolders[i].ID != folderID {
			continue
		}
		isShared = true
		replaced := false
		for j := range s.sharedFolders[i].Lists {
			if s.sharedFolders[i].Lists[j].ID == l.ID {
				s.sharedFolders[i].Lists[j] = MockSharedList{
					ID:       l.ID,
					Name:     l.Name,
					Statuses: statuses,
					Archived: l.Archived,
				}
				replaced = true
				break
			}
		}
		if !replaced {
			s.sharedFolders[i].Lists = append(s.sharedFolders[i].Lists, MockSharedList{
				ID:       l.ID,
				Name:     l.Name,
				Statuses: statuses,
				Archived: l.Archived,
			})
		}
	}
	s.lists[l.ID] = mockList{
		id:         l.ID,
		name:       l.Name,
		folderID:   folderID,
		folderless: false,
		sharedOnly: isShared,
		archived:   l.Archived,
		statuses:   statuses,
	}
}

// SetListArchived toggles the archived state on a mock list and any matching shared-folder entry.
func (s *Server) SetListArchived(listID string, archived bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if l, ok := s.lists[listID]; ok {
		l.archived = archived
		s.lists[listID] = l
	}
	for i := range s.sharedFolders {
		for j := range s.sharedFolders[i].Lists {
			if s.sharedFolders[i].Lists[j].ID == listID {
				s.sharedFolders[i].Lists[j].Archived = archived
			}
		}
	}
}

// SetTaskArchived toggles the archived flag on a mock task and strictly advances UpdatedAt
// so incremental `date_updated_gt` queries observe the state change deterministically.
func (s *Server) SetTaskArchived(taskID string, archived bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		return
	}
	t.Archived = archived
	now := time.Now().UTC().Truncate(time.Millisecond)
	if !now.After(t.UpdatedAt) {
		now = t.UpdatedAt.Add(time.Millisecond)
	}
	t.UpdatedAt = now
}

func cloneMockTask(t MockTask) MockTask {
	cp := t
	cp.Tags = slices.Clone(t.Tags)
	cp.AssigneeIDs = slices.Clone(t.AssigneeIDs)
	return cp
}

// AuthHeaders returns a copy of all `Authorization` header values observed by the mock server.
func (s *Server) AuthHeaders() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]string, len(s.authHeaders))
	copy(out, s.authHeaders)
	return out
}

// PutCalls returns a copy of all `PUT /task/{id}` calls received by the mock server.
func (s *Server) PutCalls() []PutStatusCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]PutStatusCall, len(s.putCalls))
	copy(out, s.putCalls)
	return out
}

// CommentCalls returns a copy of all `POST /task/{id}/comment` calls received by the mock server.
func (s *Server) CommentCalls() []CommentCall {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([]CommentCall, len(s.commentCalls))
	copy(out, s.commentCalls)
	return out
}

func (s *Server) serveHTTP(w http.ResponseWriter, r *http.Request) {
	s.mu.Lock()
	auth := r.Header.Get("Authorization")
	s.authHeaders = append(s.authHeaders, auth)
	if auth == "" || auth != s.expectedToken || strings.HasPrefix(auth, "Bearer ") {
		s.mu.Unlock()
		writeJSON(w, http.StatusUnauthorized, map[string]any{
			"err":   "Token invalid",
			"ECODE": "OAUTH_025",
		})
		return
	}
	if s.rateLimitBursts > 0 {
		s.rateLimitBursts--
		retry := s.retryAfterSec
		s.mu.Unlock()
		if retry > 0 {
			w.Header().Set("Retry-After", strconv.Itoa(retry))
		}
		writeJSON(w, http.StatusTooManyRequests, map[string]any{
			"err":   "Rate limit exceeded",
			"ECODE": "RATE_LIMIT",
		})
		return
	}
	s.mu.Unlock()

	path := strings.TrimPrefix(r.URL.Path, "/api/v2")
	switch {
	case r.Method == http.MethodGet && path == "/user":
		s.handleUser(w)
	case r.Method == http.MethodGet && path == "/team":
		s.handleTeams(w)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/team/") && strings.HasSuffix(path, "/space"):
		teamID := strings.TrimSuffix(strings.TrimPrefix(path, "/team/"), "/space")
		s.handleSpaces(w, teamID)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/team/") && strings.HasSuffix(path, "/shared"):
		teamID := strings.TrimSuffix(strings.TrimPrefix(path, "/team/"), "/shared")
		s.handleSharedHierarchy(w, teamID)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/space/") && strings.HasSuffix(path, "/folder"):
		spaceID := strings.TrimSuffix(strings.TrimPrefix(path, "/space/"), "/folder")
		s.handleFolders(w, spaceID)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/folder/") && strings.HasSuffix(path, "/list"):
		folderID := strings.TrimSuffix(strings.TrimPrefix(path, "/folder/"), "/list")
		s.handleFolderLists(w, r, folderID)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/space/") && strings.HasSuffix(path, "/list"):
		spaceID := strings.TrimSuffix(strings.TrimPrefix(path, "/space/"), "/list")
		s.handleFolderlessLists(w, spaceID)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/list/") && strings.HasSuffix(path, "/task"):
		listID := strings.TrimSuffix(strings.TrimPrefix(path, "/list/"), "/task")
		s.handleListTasks(w, r, listID)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/list/") && !strings.Contains(strings.TrimPrefix(path, "/list/"), "/"):
		listID := strings.TrimPrefix(path, "/list/")
		s.handleGetList(w, listID)
	case r.Method == http.MethodPut && strings.HasPrefix(path, "/task/") && !strings.Contains(strings.TrimPrefix(path, "/task/"), "/"):
		taskID := strings.TrimPrefix(path, "/task/")
		s.handleUpdateTask(w, r, taskID)
	case r.Method == http.MethodPost && strings.HasPrefix(path, "/task/") && strings.HasSuffix(path, "/comment"):
		taskID := strings.TrimSuffix(strings.TrimPrefix(path, "/task/"), "/comment")
		s.handleAddComment(w, r, taskID)
	case r.Method == http.MethodGet && strings.HasPrefix(path, "/comment/") && strings.HasSuffix(path, "/reply"):
		commentID := strings.TrimSuffix(strings.TrimPrefix(path, "/comment/"), "/reply")
		s.handleListCommentReplies(w, commentID)
	default:
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "Not found", "ECODE": "NOT_FOUND"})
	}
}

func (s *Server) handleUser(w http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	idInt, _ := strconv.ParseInt(s.userID, 10, 64)
	writeJSON(w, http.StatusOK, map[string]any{
		"user": map[string]any{
			"id":       idInt,
			"username": s.username,
			"email":    s.email,
			"color":    "#7b68ee",
		},
	})
}

func (s *Server) handleTeams(w http.ResponseWriter) {
	s.mu.Lock()
	defer s.mu.Unlock()
	writeJSON(w, http.StatusOK, map[string]any{
		"teams": []map[string]any{
			{"id": s.teamID, "name": s.teamName, "color": "#4194f6"},
		},
	})
}

func (s *Server) handleSpaces(w http.ResponseWriter, teamID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if teamID != s.teamID {
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "Team not found"})
		return
	}
	if s.guestNoSpaces {
		writeJSON(w, http.StatusOK, map[string]any{"spaces": []map[string]any{}})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"spaces": []map[string]any{
			{"id": s.spaceID, "name": s.spaceName},
		},
	})
}

func (s *Server) handleSharedHierarchy(w http.ResponseWriter, teamID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if teamID != s.teamID {
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "Team not found"})
		return
	}
	folders := make([]map[string]any, 0, len(s.sharedFolders))
	for _, f := range s.sharedFolders {
		entry := map[string]any{
			"id":       f.ID,
			"name":     f.Name,
			"archived": f.Archived,
		}
		if !f.OmitInlineLists {
			fLists := make([]map[string]any, 0, len(f.Lists))
			for _, l := range f.Lists {
				fLists = append(fLists, map[string]any{
					"id":       l.ID,
					"name":     l.Name,
					"archived": l.Archived,
				})
			}
			entry["lists"] = fLists
		}
		folders = append(folders, entry)
	}
	lists := make([]map[string]any, 0, len(s.sharedLists))
	for _, l := range s.sharedLists {
		lists = append(lists, map[string]any{
			"id":       l.ID,
			"name":     l.Name,
			"archived": l.Archived,
		})
	}
	tasks := make([]map[string]any, 0, len(s.sharedTaskListIDs))
	for i, lid := range s.sharedTaskListIDs {
		tasks = append(tasks, map[string]any{
			"id":   fmt.Sprintf("shared-task-%d", i+1),
			"name": "Shared Task",
			"list": map[string]any{"id": lid},
		})
	}
	body := map[string]any{
		"folders": folders,
		"lists":   lists,
		"tasks":   tasks,
	}
	if s.sharedUnwrapped {
		writeJSON(w, http.StatusOK, body)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"shared": body})
}

func (s *Server) handleFolderLists(w http.ResponseWriter, r *http.Request, folderID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	wantArchived := r.URL.Query().Get("archived") == "true"
	for _, f := range s.sharedFolders {
		if f.ID == folderID {
			out := make([]map[string]any, 0, len(f.Lists))
			for _, l := range f.Lists {
				if l.Archived != wantArchived {
					continue
				}
				out = append(out, map[string]any{
					"id":       l.ID,
					"name":     l.Name,
					"archived": l.Archived,
				})
			}
			writeJSON(w, http.StatusOK, map[string]any{"lists": out})
			return
		}
	}
	if folderID == s.folderID {
		var out []map[string]any
		for _, l := range s.lists {
			if !l.folderless && !l.sharedOnly && (l.folderID == "" || l.folderID == folderID) && l.archived == wantArchived {
				out = append(out, map[string]any{
					"id":       l.id,
					"name":     l.name,
					"archived": l.archived,
					"statuses": l.statuses,
				})
			}
		}
		sort.Slice(out, func(i, j int) bool {
			return out[i]["id"].(string) < out[j]["id"].(string)
		})
		writeJSON(w, http.StatusOK, map[string]any{"lists": out})
		return
	}
	writeJSON(w, http.StatusNotFound, map[string]any{"err": "Folder not found"})
}

func (s *Server) handleFolders(w http.ResponseWriter, spaceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if spaceID != s.spaceID {
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "Space not found"})
		return
	}
	var folderLists []map[string]any
	for _, l := range s.lists {
		if !l.folderless && !l.sharedOnly && !l.archived {
			folderLists = append(folderLists, map[string]any{
				"id":       l.id,
				"name":     l.name,
				"archived": l.archived,
				"statuses": l.statuses,
			})
		}
	}
	sort.Slice(folderLists, func(i, j int) bool {
		return folderLists[i]["id"].(string) < folderLists[j]["id"].(string)
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"folders": []map[string]any{
			{
				"id":    s.folderID,
				"name":  s.folderName,
				"lists": folderLists,
			},
		},
	})
}

func (s *Server) handleFolderlessLists(w http.ResponseWriter, spaceID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if spaceID != s.spaceID {
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "Space not found"})
		return
	}
	var out []map[string]any
	for _, l := range s.lists {
		if l.folderless && !l.sharedOnly {
			out = append(out, map[string]any{
				"id":       l.id,
				"name":     l.name,
				"statuses": l.statuses,
			})
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i]["id"].(string) < out[j]["id"].(string) })
	writeJSON(w, http.StatusOK, map[string]any{"lists": out})
}

func (s *Server) handleGetList(w http.ResponseWriter, listID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	l, ok := s.lists[listID]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "List not found"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"id":       l.id,
		"name":     l.name,
		"archived": l.archived,
		"statuses": l.statuses,
	})
}

func (s *Server) handleListTasks(w http.ResponseWriter, r *http.Request, listID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.lists[listID]; !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "List not found"})
		return
	}
	q := r.URL.Query()
	includeClosed := q.Get("include_closed") == "true"
	wantArchived := q.Get("archived") == "true"
	dateGT, _ := strconv.ParseInt(q.Get("date_updated_gt"), 10, 64)
	page := 0
	if pageStr := strings.TrimSpace(q.Get("page")); pageStr != "" {
		parsedPage, err := strconv.Atoi(pageStr)
		if err != nil || parsedPage < 0 {
			writeJSON(w, http.StatusBadRequest, map[string]any{"err": "Invalid page parameter"})
			return
		}
		page = parsedPage
	}
	assigneeFilter := make(map[string]struct{})
	for _, a := range q["assignees[]"] {
		assigneeFilter[a] = struct{}{}
	}

	var matched []*MockTask
	for _, t := range s.tasks {
		if t.ListID != listID {
			continue
		}
		if t.Archived != wantArchived {
			continue
		}
		if !includeClosed && !wantArchived && (strings.EqualFold(t.StatusType, "closed") || strings.EqualFold(t.StatusType, "done")) {
			continue
		}
		if dateGT > 0 && t.UpdatedAt.UnixMilli() <= dateGT {
			continue
		}
		if len(assigneeFilter) > 0 && !intersects(t.AssigneeIDs, assigneeFilter) {
			continue
		}
		matched = append(matched, t)
	}
	sort.Slice(matched, func(i, j int) bool {
		if !matched[i].UpdatedAt.Equal(matched[j].UpdatedAt) {
			return matched[i].UpdatedAt.Before(matched[j].UpdatedAt)
		}
		return matched[i].ID < matched[j].ID
	})

	if page > 0 && page > len(matched)/s.pageSize {
		writeJSON(w, http.StatusOK, map[string]any{"tasks": []any{}, "last_page": true})
		return
	}
	start := page * s.pageSize
	if start >= len(matched) {
		writeJSON(w, http.StatusOK, map[string]any{"tasks": []any{}, "last_page": true})
		return
	}
	end := start + s.pageSize
	lastPage := false
	if end >= len(matched) {
		end = len(matched)
		lastPage = true
	}

	wireTasks := make([]map[string]any, 0, end-start)
	for _, t := range matched[start:end] {
		var prio any
		if t.Priority != "" {
			prio = map[string]any{"id": t.Priority, "priority": t.Priority}
		}
		tags := make([]map[string]any, 0, len(t.Tags))
		for _, tg := range t.Tags {
			tags = append(tags, map[string]any{"name": tg})
		}
		assignees := make([]map[string]any, 0, len(t.AssigneeIDs))
		for _, a := range t.AssigneeIDs {
			assignees = append(assignees, map[string]any{"id": a})
		}
		item := map[string]any{
			"id":                   t.ID,
			"name":                 t.Name,
			"description":          t.MarkdownDescription,
			"markdown_description": t.MarkdownDescription,
			"url":                  t.URL,
			"archived":             t.Archived,
			"status": map[string]any{
				"status": t.Status,
				"type":   t.StatusType,
			},
			"priority":     prio,
			"date_created": strconv.FormatInt(t.CreatedAt.UnixMilli(), 10),
			"date_updated": strconv.FormatInt(t.UpdatedAt.UnixMilli(), 10),
			"list":         map[string]any{"id": t.ListID},
			"tags":         tags,
			"assignees":    assignees,
		}
		if t.CustomID != "" {
			item["custom_id"] = t.CustomID
		}
		wireTasks = append(wireTasks, item)
	}
	writeJSON(w, http.StatusOK, map[string]any{"tasks": wireTasks, "last_page": lastPage})
}

func (s *Server) handleUpdateTask(w http.ResponseWriter, r *http.Request, taskID string) {
	rawBytes, err := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	if err != nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"err": "Failed to read request body"})
		return
	}
	var fields map[string]any
	if err := json.Unmarshal(rawBytes, &fields); err != nil || fields == nil {
		writeJSON(w, http.StatusBadRequest, map[string]any{"err": "Invalid JSON body"})
		return
	}

	s.mu.Lock()
	defer s.mu.Unlock()
	t, ok := s.tasks[taskID]
	if !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "Task not found"})
		return
	}
	if statusVal, hasStatus := fields["status"].(string); hasStatus && strings.TrimSpace(statusVal) != "" {
		t.Status = strings.TrimSpace(statusVal)
		t.StatusType = inferMockStatusType(s.lists[t.ListID].statuses, t.Status)
		t.UpdatedAt = time.Now().UTC().Truncate(time.Millisecond)
	}
	s.putCalls = append(s.putCalls, PutStatusCall{
		TaskID:  taskID,
		RawBody: string(rawBytes),
		Fields:  fields,
	})
	writeJSON(w, http.StatusOK, map[string]any{"id": t.ID, "status": map[string]any{"status": t.Status}})
}

// AddCommentReply appends a threaded reply returned by `GET /api/v2/comment/{commentID}/reply`.
func (s *Server) AddCommentReply(commentID string, reply MockCommentReply) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.commentReplies == nil {
		s.commentReplies = make(map[string][]MockCommentReply)
	}
	if reply.Date.IsZero() {
		reply.Date = time.Now().UTC().Truncate(time.Millisecond)
	}
	if strings.TrimSpace(reply.ID) == "" {
		reply.ID = fmt.Sprintf("reply-%d", len(s.commentReplies[commentID])+1)
	}
	s.commentReplies[commentID] = append(s.commentReplies[commentID], reply)
}

func (s *Server) handleAddComment(w http.ResponseWriter, r *http.Request, taskID string) {
	var body struct {
		CommentText string `json:"comment_text"`
		NotifyAll   bool   `json:"notify_all"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil || strings.TrimSpace(body.CommentText) == "" {
		writeJSON(w, http.StatusBadRequest, map[string]any{"err": "comment_text required"})
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.tasks[taskID]; !ok {
		writeJSON(w, http.StatusNotFound, map[string]any{"err": "Task not found"})
		return
	}
	s.commentSeq++
	commentID := fmt.Sprintf("cu-comment-%d", s.commentSeq)
	s.commentCalls = append(s.commentCalls, CommentCall{
		TaskID:    taskID,
		CommentID: commentID,
		Text:      body.CommentText,
		NotifyAll: body.NotifyAll,
	})
	writeJSON(w, http.StatusOK, map[string]any{
		"id":   commentID,
		"date": strconv.FormatInt(time.Now().UTC().UnixMilli(), 10),
	})
}

func (s *Server) handleListCommentReplies(w http.ResponseWriter, commentID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	replies := s.commentReplies[commentID]
	out := make([]map[string]any, 0, len(replies))
	for _, rep := range replies {
		out = append(out, map[string]any{
			"id":           rep.ID,
			"comment_text": rep.Text,
			"date":         strconv.FormatInt(rep.Date.UTC().UnixMilli(), 10),
			"user": map[string]any{
				"id":       rep.UserID,
				"username": rep.Username,
				"email":    rep.Email,
			},
		})
	}
	writeJSON(w, http.StatusOK, map[string]any{"comments": out})
}

func inferMockStatusType(statuses []MockStatus, name string) string {
	for _, st := range statuses {
		if strings.EqualFold(st.Status, name) {
			return st.Type
		}
	}
	if strings.EqualFold(name, "complete") || strings.EqualFold(name, "closed") || strings.EqualFold(name, "done") {
		return "closed"
	}
	return "custom"
}

func intersects(list []string, filter map[string]struct{}) bool {
	for _, item := range list {
		if _, ok := filter[item]; ok {
			return true
		}
	}
	return false
}

func writeJSON(w http.ResponseWriter, code int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(v)
}
