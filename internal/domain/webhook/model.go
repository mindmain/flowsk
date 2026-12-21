// Package webhook defines pure domain models, event catalog metadata, HMAC
// payload signing, transactional outbox evaluation, and background delivery
// dispatch for per-project outbound HTTP POST webhooks.
//
// Strict Architectural Boundaries:
//   - Zero Transport or Adapter Coupling: Never imports `net/http`, `connectrpc`,
//     SQL drivers, or `internal/adapter/*`. Outbound HTTP I/O is abstracted via
//     the local `HTTPPoster` interface implemented in `internal/adapter/webhookhttp`.
//   - Visible Internal Token Note: Each project shares a single `SigningToken`
//     intentionally visible inside Flowsk UI/CLI for internal listener setup.
package webhook

import (
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/errs"
)

const (
	// SigningTokenPrefix prefixes every generated per-project webhook security token.
	SigningTokenPrefix = "flw_whsec_"

	// DefaultMaxAttempts sets the default maximum dispatch attempts per delivery.
	DefaultMaxAttempts int32 = 3

	// MaxTargetURLLength caps destination webhook URL length.
	MaxTargetURLLength = 2048

	// MaxWebhookNameRunes caps webhook label length.
	MaxWebhookNameRunes = 120

	// MaxEventSubscriptions caps the number of explicit event subscriptions per webhook.
	MaxEventSubscriptions = 64

	// DefaultListDeliveriesLimit bounds delivery history queries when limit <= 0.
	DefaultListDeliveriesLimit int32 = 50

	// MaxListDeliveriesLimit caps delivery history queries.
	MaxListDeliveriesLimit int32 = 100

	// DefaultRetentionKeepCount bounds historical deliveries retained per project.
	DefaultRetentionKeepCount int32 = 200
)

// EventType enumerates canonical outbound webhook event identifiers.
type EventType string

const (
	// EventAll subscribes a webhook to every project application event.
	EventAll EventType = "*"

	// EventWebhookTest identifies a synthetic connectivity test delivery.
	EventWebhookTest EventType = "webhook.test"

	// EventPlanCompleted fires when an objective plan is marked complete or moves draft -> active.
	EventPlanCompleted EventType = "plan.completed"

	// EventGoalCreated fires when a new objective/goal is created.
	EventGoalCreated EventType = "goal.created"

	// EventGoalUpdated fires when an objective/goal is updated.
	EventGoalUpdated EventType = "goal.updated"

	// EventGoalAchieved fires when an objective/goal transitions into achieved status.
	EventGoalAchieved EventType = "goal.achieved"

	// EventGoalDropped fires when an objective/goal transitions into dropped status.
	EventGoalDropped EventType = "goal.dropped"

	// EventGoalDeleted fires when an objective/goal is soft-deleted.
	EventGoalDeleted EventType = "goal.deleted"

	// EventQuestionCreated fires when a new clarification question is created.
	EventQuestionCreated EventType = "question.created"

	// EventQuestionUpdated fires when question metadata or links are updated.
	EventQuestionUpdated EventType = "question.updated"

	// EventQuestionSubmitted fires when a question is marked externally submitted.
	EventQuestionSubmitted EventType = "question.submitted"

	// EventQuestionExternalReplyReceived fires when new replies sync from an external tracker thread.
	EventQuestionExternalReplyReceived EventType = "question.external_reply_received"

	// EventQuestionAnswered fires when a question receives an authoritative answer.
	EventQuestionAnswered EventType = "question.answered"

	// EventQuestionDismissed fires when a question is dismissed.
	EventQuestionDismissed EventType = "question.dismissed"

	// EventQuestionReopened fires when a question is reopened to open status.
	EventQuestionReopened EventType = "question.reopened"

	// EventQuestionDeleted fires when a question is soft-deleted.
	EventQuestionDeleted EventType = "question.deleted"

	// EventQuestionAllAnswered fires when a project's unresolved (open + submitted) questions drop to zero.
	EventQuestionAllAnswered EventType = "question.all_answered"

	// EventObjectiveQuestionsResolved fires when a linked objective's unresolved questions drop to zero.
	EventObjectiveQuestionsResolved EventType = "objective.questions_resolved"

	// EventTaskCreated fires when a new task is created.
	EventTaskCreated EventType = "task.created"

	// EventTaskUpdated fires when task fields or relations are updated.
	EventTaskUpdated EventType = "task.updated"

	// EventTaskStatusChanged fires when a task transitions between workflow statuses.
	EventTaskStatusChanged EventType = "task.status_changed"

	// EventTaskClaimed fires when an actor claims or renews a task lease.
	EventTaskClaimed EventType = "task.claimed"

	// EventTaskReleased fires when an actor releases or revokes a task lease.
	EventTaskReleased EventType = "task.released"

	// EventTaskCommented fires when a comment is posted on a task.
	EventTaskCommented EventType = "task.commented"

	// EventTaskDeleted fires when a task is soft-deleted.
	EventTaskDeleted EventType = "task.deleted"

	// EventProjectUpdated fires when project metadata, workflow states, or labels change.
	EventProjectUpdated EventType = "project.updated"
)

// EventDescriptor describes one subscribable outbound webhook event type.
type EventDescriptor struct {
	// EventType is the canonical event string (for example, "plan.completed").
	EventType EventType

	// Category groups related events in the Settings UI ("automation", "goals", "questions", "tasks", "project").
	Category string

	// Label is a short human-friendly title for the event.
	Label string

	// Description explains when Flowsk dispatches this event.
	Description string

	// Featured marks key automation triggers highlighted at the top of the UI picker.
	Featured bool
}

var eventCatalog = []EventDescriptor{
	{
		EventType:   EventAll,
		Category:    "automation",
		Label:       "All Application Events (*)",
		Description: "Receive every event emitted for this project (plans, goals, questions, tasks, and project updates).",
		Featured:    true,
	},
	{
		EventType:   EventPlanCompleted,
		Category:    "automation",
		Label:       "Plan Completed",
		Description: "Fires when planning finishes on a goal (explicit Mark Plan Ready, CLI/SDK, or draft -> active).",
		Featured:    true,
	},
	{
		EventType:   EventQuestionAllAnswered,
		Category:    "automation",
		Label:       "Last Open Question Resolved (Project)",
		Description: "Fires when the project's unresolved (open + submitted) question count drops from > 0 to 0.",
		Featured:    true,
	},
	{
		EventType:   EventObjectiveQuestionsResolved,
		Category:    "automation",
		Label:       "All Goal Questions Resolved",
		Description: "Fires when all open/submitted questions linked directly or via tasks to a goal reach 0.",
		Featured:    true,
	},
	{
		EventType:   EventQuestionCreated,
		Category:    "questions",
		Label:       "Question Created",
		Description: "Fires when a new clarification question is opened in the project.",
		Featured:    true,
	},
	{
		EventType:   EventQuestionAnswered,
		Category:    "questions",
		Label:       "Question Answered",
		Description: "Fires when a clarification question receives an authoritative answer.",
		Featured:    true,
	},
	{
		EventType:   EventQuestionExternalReplyReceived,
		Category:    "questions",
		Label:       "External Question Reply Synced",
		Description: "Fires when new replies are synced from an external tracker thread (for example, ClickUp).",
		Featured:    true,
	},
	{
		EventType:   EventGoalAchieved,
		Category:    "goals",
		Label:       "Goal Achieved",
		Description: "Fires when an objective/goal closes with status achieved.",
		Featured:    true,
	},
	{
		EventType:   EventGoalCreated,
		Category:    "goals",
		Label:       "Goal Created",
		Description: "Fires when a new goal, milestone, or cycle is created.",
	},
	{
		EventType:   EventGoalUpdated,
		Category:    "goals",
		Label:       "Goal Updated",
		Description: "Fires when goal fields, priority, criteria, or non-terminal status change.",
	},
	{
		EventType:   EventGoalDropped,
		Category:    "goals",
		Label:       "Goal Dropped",
		Description: "Fires when an objective/goal closes with status dropped.",
	},
	{
		EventType:   EventGoalDeleted,
		Category:    "goals",
		Label:       "Goal Deleted",
		Description: "Fires when an objective/goal is deleted.",
	},
	{
		EventType:   EventQuestionUpdated,
		Category:    "questions",
		Label:       "Question Updated",
		Description: "Fires when a question's title, context, options, or linked tasks change.",
	},
	{
		EventType:   EventQuestionSubmitted,
		Category:    "questions",
		Label:       "Question Submitted Externally",
		Description: "Fires when a question is marked submitted awaiting external reply.",
	},
	{
		EventType:   EventQuestionDismissed,
		Category:    "questions",
		Label:       "Question Dismissed",
		Description: "Fires when a question is dismissed as obsolete or superseded.",
	},
	{
		EventType:   EventQuestionReopened,
		Category:    "questions",
		Label:       "Question Reopened",
		Description: "Fires when a submitted, answered, or dismissed question returns to open status.",
	},
	{
		EventType:   EventQuestionDeleted,
		Category:    "questions",
		Label:       "Question Deleted",
		Description: "Fires when a clarification question is deleted.",
	},
	{
		EventType:   EventTaskCreated,
		Category:    "tasks",
		Label:       "Task Created",
		Description: "Fires when a new task is created in the project.",
	},
	{
		EventType:   EventTaskUpdated,
		Category:    "tasks",
		Label:       "Task Updated",
		Description: "Fires when task details or dependency relations change.",
	},
	{
		EventType:   EventTaskStatusChanged,
		Category:    "tasks",
		Label:       "Task Status Changed",
		Description: "Fires when a task transitions between Kanban workflow columns.",
	},
	{
		EventType:   EventTaskClaimed,
		Category:    "tasks",
		Label:       "Task Claimed",
		Description: "Fires when an actor acquires or renews a task execution lease.",
	},
	{
		EventType:   EventTaskReleased,
		Category:    "tasks",
		Label:       "Task Released",
		Description: "Fires when an actor releases or revokes a task lease.",
	},
	{
		EventType:   EventTaskCommented,
		Category:    "tasks",
		Label:       "Task Comment Added",
		Description: "Fires when a comment is added to a task.",
	},
	{
		EventType:   EventTaskDeleted,
		Category:    "tasks",
		Label:       "Task Deleted",
		Description: "Fires when a task is deleted.",
	},
	{
		EventType:   EventProjectUpdated,
		Category:    "project",
		Label:       "Project Updated",
		Description: "Fires when project settings, workflow states, or labels are modified.",
	},
}

var subscribableEventSet = func() map[EventType]struct{} {
	m := make(map[EventType]struct{}, len(eventCatalog))
	for _, d := range eventCatalog {
		m[d.EventType] = struct{}{}
	}
	return m
}()

// EventCatalog returns a defensive copy of the ordered catalog of subscribable webhook events.
func EventCatalog() []EventDescriptor {
	out := make([]EventDescriptor, len(eventCatalog))
	copy(out, eventCatalog)
	return out
}

// ValidateEventTypes normalizes, deduplicates, and validates subscribed event strings.
// If wildcard "*" is present, the returned list is canonicalized to ["*"].
// Synthetic "webhook.test" is rejected as a persistent subscription.
func ValidateEventTypes(raw []string) ([]string, error) {
	const op = "webhook.ValidateEventTypes"
	if len(raw) == 0 {
		return nil, errs.Validation(op, "at least one event subscription is required", errs.FieldViolation{
			Field:       "events",
			Description: "events must contain at least one supported event type or '*'",
		})
	}
	if len(raw) > MaxEventSubscriptions {
		return nil, errs.Validation(op, "too many event subscriptions", errs.FieldViolation{
			Field:       "events",
			Description: fmt.Sprintf("events must not exceed %d items", MaxEventSubscriptions),
		})
	}
	seen := make(map[string]struct{}, len(raw))
	out := make([]string, 0, len(raw))
	for _, item := range raw {
		norm := strings.ToLower(strings.TrimSpace(item))
		if norm == "" {
			return nil, errs.Validation(op, "event type must not be empty", errs.FieldViolation{
				Field:       "events",
				Description: "event entries must not be empty",
			})
		}
		if norm == string(EventWebhookTest) {
			return nil, errs.Validation(op, "webhook.test cannot be persisted as a subscription", errs.FieldViolation{
				Field:       "events",
				Description: "webhook.test is emitted strictly by TestWebhook",
			})
		}
		if _, ok := subscribableEventSet[EventType(norm)]; !ok {
			return nil, errs.Validation(op, fmt.Sprintf("unsupported webhook event %q", norm), errs.FieldViolation{
				Field:       "events",
				Description: fmt.Sprintf("event %q is not in the supported catalog", norm),
			})
		}
		if norm == string(EventAll) {
			return []string{string(EventAll)}, nil
		}
		if _, exists := seen[norm]; exists {
			continue
		}
		seen[norm] = struct{}{}
		out = append(out, norm)
	}
	slices.Sort(out)
	return out, nil
}

// MatchesEvent reports whether a webhook's subscribed event list matches evt.
func MatchesEvent(subscribed []string, evt EventType) bool {
	if evt == "" {
		return false
	}
	target := strings.ToLower(strings.TrimSpace(string(evt)))
	for _, raw := range subscribed {
		s := strings.ToLower(strings.TrimSpace(raw))
		if s == string(EventAll) || s == target {
			return true
		}
	}
	return false
}

// EncodeEventsJSON encodes a list of event type strings as compact JSON.
func EncodeEventsJSON(events []string) string {
	if len(events) == 0 {
		return "[]"
	}
	raw, err := json.Marshal(events)
	if err != nil {
		return "[]"
	}
	return string(raw)
}

// DecodeEventsJSON parses a JSON array string of event types defensively.
func DecodeEventsJSON(raw string) []string {
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || trimmed == "[]" || trimmed == "null" {
		return nil
	}
	var out []string
	if err := json.Unmarshal([]byte(trimmed), &out); err != nil {
		return nil
	}
	return out
}

// GenerateSigningToken mints a cryptographically random per-project webhook token
// prefixed with `flw_whsec_`.
func GenerateSigningToken() (string, error) {
	buf := make([]byte, 24)
	if _, err := rand.Read(buf); err != nil {
		return "", fmt.Errorf("webhook.GenerateSigningToken: %w", err)
	}
	return SigningTokenPrefix + hex.EncodeToString(buf), nil
}

// SignPayload returns the lowercase hex HMAC-SHA256 signature prefixed with "sha256=".
func SignPayload(signingToken string, body []byte) string {
	mac := hmac.New(sha256.New, []byte(signingToken))
	_, _ = mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// ValidateTargetURL checks that raw is a clean http:// or https:// endpoint URL
// with a non-empty host, no embedded whitespace/control characters, and bounded length.
func ValidateTargetURL(raw string) (string, error) {
	const op = "webhook.ValidateTargetURL"
	trimmed := strings.TrimSpace(raw)
	if trimmed == "" || len(trimmed) > MaxTargetURLLength {
		return "", errs.Validation(op, "invalid webhook target URL", errs.FieldViolation{
			Field:       "target_url",
			Description: fmt.Sprintf("target_url must be between 1 and %d characters", MaxTargetURLLength),
		})
	}
	for _, r := range trimmed {
		if unicode.IsControl(r) || unicode.IsSpace(r) {
			return "", errs.Validation(op, "webhook target URL must not contain whitespace or control characters", errs.FieldViolation{
				Field:       "target_url",
				Description: "target_url must not contain whitespace or control characters",
			})
		}
	}
	parsed, err := url.Parse(trimmed)
	if err != nil {
		return "", errs.Validation(op, "malformed webhook target URL", errs.FieldViolation{
			Field:       "target_url",
			Description: fmt.Sprintf("invalid URL syntax: %v", err),
		})
	}
	scheme := strings.ToLower(strings.TrimSpace(parsed.Scheme))
	if scheme != "http" && scheme != "https" {
		return "", errs.Validation(op, "unsupported webhook URL scheme", errs.FieldViolation{
			Field:       "target_url",
			Description: "target_url scheme must be http or https",
		})
	}
	if strings.TrimSpace(parsed.Host) == "" {
		return "", errs.Validation(op, "webhook target URL host is required", errs.FieldViolation{
			Field:       "target_url",
			Description: "target_url must include a non-empty host",
		})
	}
	return trimmed, nil
}

// DeliveryStatus enumerates the persisted lifecycle states of one webhook delivery row.
type DeliveryStatus string

const (
	// DeliveryStatusPending indicates the delivery is queued for dispatch.
	DeliveryStatusPending DeliveryStatus = "pending"

	// DeliveryStatusDelivering indicates a worker currently holds the delivery claim.
	DeliveryStatusDelivering DeliveryStatus = "delivering"

	// DeliveryStatusSucceeded indicates the listener responded with HTTP 2xx.
	DeliveryStatusSucceeded DeliveryStatus = "succeeded"

	// DeliveryStatusFailed indicates retries were exhausted or a permanent error occurred.
	DeliveryStatusFailed DeliveryStatus = "failed"
)

// Valid reports whether s is a valid DeliveryStatus constant.
func (s DeliveryStatus) Valid() bool {
	switch s {
	case DeliveryStatusPending, DeliveryStatusDelivering, DeliveryStatusSucceeded, DeliveryStatusFailed:
		return true
	default:
		return false
	}
}

// ProjectConfig stores the shared visible signing token for a single project.
type ProjectConfig struct {
	// ProjectID is the owning logical project UUID.
	ProjectID uuid.UUID

	// WorkspaceID is the owning tenant workspace UUID.
	WorkspaceID uuid.UUID

	// SigningToken is the shared project security token intentionally visible to operators.
	SigningToken string

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time

	// UpdatedAt is the UTC last modification timestamp.
	UpdatedAt time.Time
}

// Clone returns a value copy of ProjectConfig.
func (c ProjectConfig) Clone() ProjectConfig {
	return c
}

// Webhook represents a single outbound HTTP POST webhook subscription for a project.
type Webhook struct {
	// ID is the immutable primary UUID of the subscription.
	ID uuid.UUID

	// WorkspaceID is the owning tenant workspace UUID.
	WorkspaceID uuid.UUID

	// ProjectID is the owning logical project UUID.
	ProjectID uuid.UUID

	// Name is an operator-friendly display label.
	Name string

	// TargetURL is the validated http/https POST destination URL.
	TargetURL string

	// Events lists subscribed event types (or ["*"] for all events).
	Events []string

	// Enabled controls whether new events enqueue deliveries for this webhook.
	Enabled bool

	// LastDeliveryStatus summarizes the latest outcome ("idle", "ok", or "failed").
	LastDeliveryStatus string

	// LastHTTPStatus records the HTTP status code of the latest attempt.
	LastHTTPStatus int32

	// LastDeliveredAt records when the latest delivery completed, if any.
	LastDeliveredAt *time.Time

	// LastError records the truncated diagnostic error from the latest failure.
	LastError string

	// CreatedAt is the UTC creation timestamp.
	CreatedAt time.Time

	// UpdatedAt is the UTC last modification timestamp.
	UpdatedAt time.Time

	// DeletedAt marks soft deletion when non-nil.
	DeletedAt *time.Time
}

// Clone returns a deep copy of Webhook with copied slices and time pointers.
func (w Webhook) Clone() Webhook {
	out := w
	if len(w.Events) > 0 {
		out.Events = make([]string, len(w.Events))
		copy(out.Events, w.Events)
	}
	if w.LastDeliveredAt != nil {
		t := w.LastDeliveredAt.UTC()
		out.LastDeliveredAt = &t
	}
	if w.DeletedAt != nil {
		d := w.DeletedAt.UTC()
		out.DeletedAt = &d
	}
	return out
}

// Delivery represents one persisted outbox entry and historical delivery attempt log.
type Delivery struct {
	// ID is the unique delivery UUID (sent in X-Flowsk-Delivery).
	ID uuid.UUID

	// WorkspaceID is the owning tenant workspace UUID.
	WorkspaceID uuid.UUID

	// ProjectID is the owning logical project UUID.
	ProjectID uuid.UUID

	// WebhookID is the target webhook subscription UUID.
	WebhookID uuid.UUID

	// EventType identifies the emitted event (for example, "question.all_answered").
	EventType string

	// ResourceType identifies the primary mutated entity type.
	ResourceType string

	// ResourceID identifies the primary mutated entity ID.
	ResourceID string

	// TargetURL snapshots the destination URL at enqueue time.
	TargetURL string

	// PayloadJSON holds the canonical UTF-8 JSON body sent to TargetURL.
	PayloadJSON string

	// Status tracks pending, delivering, succeeded, or failed state.
	Status DeliveryStatus

	// AttemptCount records total HTTP attempts executed.
	AttemptCount int32

	// MaxAttempts caps automatic retries.
	MaxAttempts int32

	// NextAttemptAt schedules the next pending dispatch attempt in UTC.
	NextAttemptAt time.Time

	// HTTPStatus records the listener HTTP status code (0 if none or network error).
	HTTPStatus int32

	// ResponseExcerpt stores a truncated UTF-8 safe excerpt of the response body.
	ResponseExcerpt string

	// ErrorMessage stores a concise failure message on transport or HTTP error.
	ErrorMessage string

	// DurationMS records the latest HTTP round-trip latency in milliseconds.
	DurationMS int64

	// CreatedAt is the UTC enqueue timestamp.
	CreatedAt time.Time

	// UpdatedAt is the UTC last modification timestamp.
	UpdatedAt time.Time

	// DeliveredAt records completion time once succeeded or permanently failed.
	DeliveredAt *time.Time
}

// Clone returns a deep copy of Delivery.
func (d Delivery) Clone() Delivery {
	out := d
	if d.DeliveredAt != nil {
		t := d.DeliveredAt.UTC()
		out.DeliveredAt = &t
	}
	return out
}

// ProjectSummary provides compact project identity embedded inside webhook payloads.
type ProjectSummary struct {
	// ID is the project UUID.
	ID string `json:"id"`
	// Key is the uppercase project key prefix (for example, "FLOWSK").
	Key string `json:"key"`
	// Slug is the workspace-unique project slug.
	Slug string `json:"slug"`
	// Name is the project display name.
	Name string `json:"name"`
}

// ActorSummary provides compact principal attribution embedded inside webhook payloads.
type ActorSummary struct {
	// ID is the actor UUID.
	ID string `json:"id"`
	// Handle is the actor handle (for example, "mind" or "claude").
	Handle string `json:"handle"`
	// Kind classifies the actor as "human" or "agent".
	Kind string `json:"kind"`
	// DisplayName is the actor display name.
	DisplayName string `json:"displayName,omitempty"`
}

// ObjectiveSummary provides compact objective fields for webhook payloads and enrichment.
type ObjectiveSummary struct {
	// ID is the objective UUID.
	ID string `json:"id"`
	// ProjectID is the owning project UUID.
	ProjectID string `json:"projectId"`
	// Slug is the project-unique objective slug.
	Slug string `json:"slug,omitempty"`
	// Title is the concise objective title.
	Title string `json:"title"`
	// Kind classifies the objective as goal, milestone, or cycle.
	Kind string `json:"kind"`
	// Status is the current lifecycle status.
	Status string `json:"status"`
}

// TaskSummary provides compact task fields for webhook payloads and enrichment.
type TaskSummary struct {
	// ID is the task UUID.
	ID string `json:"id"`
	// ProjectID is the owning project UUID.
	ProjectID string `json:"projectId"`
	// Key is the compact task identifier (for example, "FLOWSK-42").
	Key string `json:"key"`
	// Title is the concise task title.
	Title string `json:"title"`
	// Status is the canonical workflow status slug.
	Status string `json:"status"`
	// ObjectiveID optionally identifies the owning objective UUID.
	ObjectiveID *uuid.UUID `json:"-"`
}

// EventPayload is the canonical JSON envelope posted to every outbound webhook endpoint.
type EventPayload struct {
	// Event identifies the webhook event type.
	Event string `json:"event"`
	// DeliveryID matches the X-Flowsk-Delivery header and webhook_deliveries.id.
	DeliveryID string `json:"deliveryId"`
	// Timestamp is the RFC3339Nano UTC timestamp when the event occurred.
	Timestamp string `json:"timestamp"`
	// InstanceID optionally identifies the originating Flowsk database node UUID.
	InstanceID string `json:"instanceId,omitempty"`
	// WorkspaceID is the owning workspace UUID.
	WorkspaceID string `json:"workspaceId"`
	// Project identifies the owning Flowsk project.
	Project ProjectSummary `json:"project"`
	// Actor optionally identifies the human or agent principal responsible.
	Actor *ActorSummary `json:"actor,omitempty"`
	// Data holds event-specific structured JSON fields.
	Data map[string]any `json:"data"`
}

// CreateWebhookInput carries parameters for creating a new project webhook subscription.
type CreateWebhookInput struct {
	// WorkspaceID is the mandatory owning workspace UUID.
	WorkspaceID uuid.UUID
	// ProjectID is the target logical project UUID.
	ProjectID uuid.UUID
	// Name is an optional operator-friendly display name.
	Name string
	// TargetURL is the destination HTTP or HTTPS URL.
	TargetURL string
	// Events specifies subscribed event types (or ["*"]).
	Events []string
	// Enabled toggles active delivery dispatch.
	Enabled bool
}

// UpdateWebhookInput carries partial updates for an existing webhook subscription.
type UpdateWebhookInput struct {
	// WorkspaceID is the mandatory owning workspace UUID.
	WorkspaceID uuid.UUID
	// WebhookID identifies the webhook to mutate.
	WebhookID uuid.UUID
	// Name updates the display label when non-nil.
	Name *string
	// TargetURL updates the destination URL when non-nil.
	TargetURL *string
	// Events replaces subscribed events when ReplaceEvents is true.
	Events []string
	// ReplaceEvents controls whether Events overwrites the current subscription list.
	ReplaceEvents bool
	// Enabled updates the active flag when non-nil.
	Enabled *bool
}

// ListDeliveriesFilter constrains delivery history queries.
type ListDeliveriesFilter struct {
	// WorkspaceID is the mandatory owning workspace UUID.
	WorkspaceID uuid.UUID
	// ProjectID is the owning project UUID.
	ProjectID uuid.UUID
	// WebhookID optionally filters results to a single webhook subscription.
	WebhookID *uuid.UUID
	// Limit bounds the maximum number of returned rows (1..100).
	Limit int32
}

// TruncateRunes trims s to at most maxRunes UTF-8 runes without splitting multibyte sequences.
func TruncateRunes(s string, maxRunes int) string {
	if maxRunes <= 0 {
		return ""
	}
	if utf8.RuneCountInString(s) <= maxRunes {
		return s
	}
	runes := []rune(s)
	return string(runes[:maxRunes])
}

// BuildHeaders constructs the canonical outbound HTTP header map for a webhook delivery.
func BuildHeaders(eventType, deliveryID string, timestampUnix int64, projectKey, signingToken string, body []byte) map[string]string {
	return map[string]string{
		"Content-Type":           "application/json; charset=utf-8",
		"User-Agent":             "Flowsk-Webhook/1.0",
		"X-Flowsk-Event":         eventType,
		"X-Flowsk-Delivery":      deliveryID,
		"X-Flowsk-Timestamp":     fmt.Sprintf("%d", timestampUnix),
		"X-Flowsk-Project":       projectKey,
		"X-Flowsk-Token":         signingToken,
		"X-Flowsk-Signature-256": SignPayload(signingToken, body),
	}
}
