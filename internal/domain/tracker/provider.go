// File provider.go defines credential structs, provider client interfaces, and the
// thread-safe runtime Registry decoupling tracker sync logic from provider adapters.

package tracker

import (
	"context"
	"fmt"
	"strings"
	"sync"

	"github.com/mindmain/flowsk/internal/domain/errs"
)

// Credentials supplies runtime authentication material for calling an external tracker API.
// Its String() and GoString() methods always redact APIToken to prevent accidental secret leaks.
type Credentials struct {
	// APIToken holds the Personal API Token required by the external tracker API.
	APIToken string `json:"-"`

	// BaseURL optionally overrides the default provider API endpoint base URL.
	BaseURL string
}

// Redacted returns a secret-free diagnostic string representing these credentials.
func (c Credentials) Redacted() string {
	return fmt.Sprintf("Credentials{token=%q, baseURL=%q}", MaskToken(c.APIToken), strings.TrimSpace(c.BaseURL))
}

// String implements fmt.Stringer without disclosing APIToken.
func (c Credentials) String() string {
	return c.Redacted()
}

// GoString implements fmt.GoStringer without disclosing APIToken.
func (c Credentials) GoString() string {
	return c.Redacted()
}

// Client abstracts communication with a single external issue tracker provider (such as ClickUp).
// Adapter implementations live outside `internal/domain/tracker` (for example, `internal/adapter/clickup`)
// so the core domain remains completely decoupled from HTTP, JSON, or third-party transports.
type Client interface {
	// Provider returns the canonical ProviderKind implemented by this client.
	Provider() ProviderKind

	// VerifyCredentials checks creds against the upstream user endpoint and returns the
	// authenticated external user plus accessible teams/workspaces.
	VerifyCredentials(ctx context.Context, creds Credentials) (ExternalUser, []ExternalTeam, error)

	// DiscoverHierarchy retrieves teams, spaces, folders, folderless lists, and list workflow statuses.
	// When teamID is non-empty, hierarchy discovery focuses on that specific team when supported.
	DiscoverHierarchy(ctx context.Context, creds Credentials, teamID string) (ExternalHierarchy, error)

	// GetList fetches metadata and ordered workflow statuses for an external list ID.
	GetList(ctx context.Context, creds Credentials, listID string) (ExternalList, error)

	// ListFolderLists retrieves active or archived lists/sprints contained inside an external folder.
	ListFolderLists(ctx context.Context, creds Credentials, folderID string, archived bool) ([]ExternalList, error)

	// ListTasks retrieves normalized tasks from an external list matching pagination and incremental filters.
	ListTasks(ctx context.Context, creds Credentials, opts ListTasksOptions) ([]ExternalTask, error)

	// UpdateTaskStatus pushes ONLY a workflow status transition to an upstream task without
	// overwriting upstream titles, descriptions, or custom fields.
	UpdateTaskStatus(ctx context.Context, creds Credentials, taskID, statusName string) error

	// AddComment appends a plain Markdown/text comment to an upstream task.
	AddComment(ctx context.Context, creds Credentials, taskID, body string) error

	// CreateTaskComment posts a top-level comment onto an upstream task and returns the created comment metadata (including its ID).
	CreateTaskComment(ctx context.Context, creds Credentials, taskID, body string, notifyAll bool) (ExternalComment, error)

	// ListCommentReplies fetches threaded replies for a top-level external comment ordered chronologically.
	ListCommentReplies(ctx context.Context, creds Credentials, commentID string) ([]ExternalCommentReply, error)
}

// Registry maps canonical ProviderKind values to runtime Client adapter implementations.
type Registry struct {
	mu      sync.RWMutex
	clients map[ProviderKind]Client
}

// NewRegistry creates a thread-safe provider client registry seeded with the supplied clients.
func NewRegistry(clients ...Client) *Registry {
	reg := &Registry{
		clients: make(map[ProviderKind]Client, len(clients)),
	}
	for _, c := range clients {
		reg.Register(c)
	}
	return reg
}

// Register binds a Client implementation under its declared Provider() key.
// Nil clients or clients with invalid Provider() keys are ignored.
func (r *Registry) Register(client Client) {
	if r == nil || client == nil || !client.Provider().IsValid() {
		return
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.clients == nil {
		r.clients = make(map[ProviderKind]Client)
	}
	r.clients[client.Provider()] = client
}

// Get resolves the configured Client adapter for provider, or returns errs.ErrNotFound.
func (r *Registry) Get(provider ProviderKind) (Client, error) {
	if r == nil {
		return nil, errs.New(errs.ErrNotFound, "tracker.Registry.Get", "tracker registry is not configured")
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	client, ok := r.clients[provider]
	if !ok || client == nil {
		return nil, errs.New(errs.ErrNotFound, "tracker.Registry.Get", fmt.Sprintf("tracker provider %q is not registered", provider))
	}
	return client, nil
}
