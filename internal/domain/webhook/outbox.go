// File outbox.go implements the transactional tx.TxCommitHook evaluator that
// translates committed domain audit records into queued webhook_deliveries rows
// atomically inside the caller's database transaction, including explicit plan
// completion and last-open-question zero-transition detection.
package webhook

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/tx"
)

// OutboxHook inspects all AuditEntry records written during an audited ACID
// transaction right before commit and inserts matching `pending` delivery rows
// into `webhook_deliveries` inside the same Scope.
type OutboxHook struct {
	repo       Repository
	instanceID uuid.UUID

	mu          sync.RWMutex
	afterCommit func(enqueued int)
}

// Compile-time check ensuring *OutboxHook satisfies tx.TxCommitHook.
var _ tx.TxCommitHook = (*OutboxHook)(nil)

// NewOutboxHook constructs an OutboxHook backed by repo and optional Flowsk instanceID.
func NewOutboxHook(repo Repository, instanceID uuid.UUID, afterCommit func(enqueued int)) *OutboxHook {
	return &OutboxHook{
		repo:        repo,
		instanceID:  instanceID,
		afterCommit: afterCommit,
	}
}

// SetAfterCommit replaces the post-commit callback safely at runtime (for example,
// switching from bounded inline CLI drain to non-blocking server dispatcher wakeup).
func (h *OutboxHook) SetAfterCommit(fn func(enqueued int)) {
	if h == nil {
		return
	}
	h.mu.Lock()
	h.afterCommit = fn
	h.mu.Unlock()
}

// AfterCommit triggers the configured post-commit callback with panic recovery
// strictly after the database transaction commits and locks are released.
func (h *OutboxHook) AfterCommit(enqueued int) {
	if h == nil || enqueued <= 0 {
		return
	}
	h.mu.RLock()
	fn := h.afterCommit
	h.mu.RUnlock()
	if fn == nil {
		return
	}
	defer func() {
		_ = recover()
	}()
	fn(enqueued)
}

type pendingEvent struct {
	workspaceID  uuid.UUID
	projectID    uuid.UUID
	actorID      uuid.UUID
	eventType    EventType
	resourceType string
	resourceID   string
	occurredAt   time.Time
	data         map[string]any
}

type resolutionCandidate struct {
	workspaceID   uuid.UUID
	projectID     uuid.UUID
	actorID       uuid.UUID
	triggerAction string
	lastQuestion  map[string]any
	occurredAt    time.Time
}

type objResolutionKey struct {
	workspaceID uuid.UUID
	projectID   uuid.UUID
	objectiveID uuid.UUID
}

// Snapshot DTOs matching domain JSON marshaling without importing sibling domain packages.
type objectiveSnapshot struct {
	ID           uuid.UUID `json:"ID"`
	WorkspaceID  uuid.UUID `json:"WorkspaceID"`
	ProjectID    uuid.UUID `json:"ProjectID"`
	Kind         string    `json:"Kind"`
	Slug         string    `json:"Slug"`
	Title        string    `json:"Title"`
	Summary      string    `json:"Summary"`
	Status       string    `json:"Status"`
	PriorityRank int32     `json:"PriorityRank"`
}

type objectivePlanSnapshot struct {
	Objective      objectiveSnapshot `json:"Objective"`
	Note           string            `json:"Note"`
	PreviousStatus string            `json:"PreviousStatus"`
}

type externalReplySnapshot struct {
	ID         string    `json:"id"`
	AuthorID   string    `json:"author_id,omitempty"`
	AuthorName string    `json:"author_name,omitempty"`
	Body       string    `json:"body"`
	CreatedAt  time.Time `json:"created_at"`
	IsSelf     bool      `json:"is_self,omitempty"`
}

type questionSnapshot struct {
	ID                 uuid.UUID               `json:"ID"`
	WorkspaceID        uuid.UUID               `json:"WorkspaceID"`
	ProjectID          uuid.UUID               `json:"ProjectID"`
	ObjectiveID        *uuid.UUID              `json:"ObjectiveID"`
	TaskID             *uuid.UUID              `json:"TaskID"`
	TaskIDs            []uuid.UUID             `json:"TaskIDs"`
	Identifier         string                  `json:"Identifier"`
	Title              string                  `json:"Title"`
	Context            string                  `json:"Context"`
	Status             string                  `json:"Status"`
	PriorityRank       int32                   `json:"PriorityRank"`
	AnswerMode         string                  `json:"AnswerMode"`
	Answer             string                  `json:"Answer"`
	SelectedOptionIDs  []string                `json:"SelectedOptionIDs"`
	SubmittedNote      string                  `json:"SubmittedNote"`
	ExternalProvider   string                  `json:"ExternalProvider"`
	ExternalTaskID     string                  `json:"ExternalTaskID"`
	ExternalCommentID  string                  `json:"ExternalCommentID"`
	ExternalCommentURL string                  `json:"ExternalCommentURL"`
	ExternalReplies    []externalReplySnapshot `json:"ExternalReplies"`
}

type taskSnapshot struct {
	ID          uuid.UUID  `json:"ID"`
	WorkspaceID uuid.UUID  `json:"WorkspaceID"`
	ProjectID   uuid.UUID  `json:"ProjectID"`
	ObjectiveID *uuid.UUID `json:"ObjectiveID"`
	Key         string     `json:"Key"`
	ExternalID  string     `json:"ExternalID"`
	Kind        string     `json:"Kind"`
	Title       string     `json:"Title"`
	Status      string     `json:"Status"`
	Priority    int32      `json:"Priority"`
}

type taskCommentSnapshot struct {
	ID           uuid.UUID `json:"ID"`
	WorkspaceID  uuid.UUID `json:"WorkspaceID"`
	TaskID       uuid.UUID `json:"TaskID"`
	AuthorHandle string    `json:"AuthorHandle"`
	AuthorKind   string    `json:"AuthorKind"`
	Kind         string    `json:"Kind"`
	Body         string    `json:"Body"`
}

type taskRelationSnapshot struct {
	ID           uuid.UUID `json:"ID"`
	WorkspaceID  uuid.UUID `json:"WorkspaceID"`
	SourceTaskID uuid.UUID `json:"SourceTaskID"`
	TargetTaskID uuid.UUID `json:"TargetTaskID"`
	Type         string    `json:"Type"`
	Note         string    `json:"Note"`
}

type projectIDOnlySnapshot struct {
	ID          uuid.UUID `json:"ID"`
	ProjectID   uuid.UUID `json:"ProjectID"`
	KeyPrefix   string    `json:"KeyPrefix"`
	Slug        string    `json:"Slug"`
	Name        string    `json:"Name"`
	Status      string    `json:"Status"`
	Description string    `json:"Description"`
}

type projCacheKey struct {
	wsID   uuid.UUID
	projID uuid.UUID
}

// BeforeCommit evaluates entries atomically inside scope and inserts matching
// pending webhook_deliveries rows. Projects with zero enabled webhooks short-circuit
// immediately with minimal overhead.
func (h *OutboxHook) BeforeCommit(ctx context.Context, scope tx.Scope, entries []tx.AuditEntry) (int, error) {
	if h == nil || h.repo == nil || len(entries) == 0 {
		return 0, nil
	}
	scoped := h.repo.WithScope(scope)

	webhooksCache := make(map[projCacheKey][]Webhook)
	projectCache := make(map[projCacheKey]ProjectSummary)
	actorCache := make(map[uuid.UUID]*ActorSummary)

	getWebhooks := func(wsID, projID uuid.UUID) ([]Webhook, error) {
		if wsID == uuid.Nil || projID == uuid.Nil {
			return nil, nil
		}
		key := projCacheKey{wsID: wsID, projID: projID}
		if cached, ok := webhooksCache[key]; ok {
			return cached, nil
		}
		hooks, err := scoped.ListEnabledWebhooks(ctx, wsID, projID)
		if err != nil {
			return nil, err
		}
		webhooksCache[key] = hooks
		return hooks, nil
	}

	getProject := func(wsID, projID uuid.UUID) ProjectSummary {
		key := projCacheKey{wsID: wsID, projID: projID}
		if p, ok := projectCache[key]; ok {
			return p
		}
		p, err := scoped.GetProjectSummary(ctx, wsID, projID)
		if err != nil {
			p = ProjectSummary{ID: projID.String()}
		}
		projectCache[key] = p
		return p
	}

	getActor := func(wsID, actorID uuid.UUID) *ActorSummary {
		if actorID == uuid.Nil {
			return nil
		}
		if a, ok := actorCache[actorID]; ok {
			return a
		}
		summary, err := scoped.GetActorSummary(ctx, wsID, actorID)
		if err != nil {
			actorCache[actorID] = nil
			return nil
		}
		actorCopy := summary
		actorCache[actorID] = &actorCopy
		return &actorCopy
	}

	// Pre-scan explicit objective_plan completions so draft->active updates inside
	// the same transaction do not emit a duplicate plan.completed event.
	planCompletedObjs := make(map[uuid.UUID]struct{})
	for _, entry := range entries {
		if entry.ResourceType == "objective_plan" {
			if id, err := uuid.Parse(entry.ResourceID); err == nil && id != uuid.Nil {
				planCompletedObjs[id] = struct{}{}
			}
		}
	}

	var events []pendingEvent
	projectResCandidates := make(map[projCacheKey]resolutionCandidate)
	objectiveResCandidates := make(map[objResolutionKey]resolutionCandidate)

	for _, entry := range entries {
		if shouldSkipResourceType(entry.ResourceType) {
			continue
		}
		occurredAt := entry.OccurredAt.UTC()
		if occurredAt.IsZero() {
			occurredAt = time.Now().UTC()
		}

		switch entry.ResourceType {
		case "objective_plan":
			var snap objectivePlanSnapshot
			if err := json.Unmarshal(entry.NewValues, &snap); err != nil || snap.Objective.ProjectID == uuid.Nil {
				continue
			}
			hooks, err := getWebhooks(entry.WorkspaceID, snap.Objective.ProjectID)
			if err != nil {
				return 0, err
			}
			if len(hooks) == 0 {
				continue
			}
			events = append(events, pendingEvent{
				workspaceID:  entry.WorkspaceID,
				projectID:    snap.Objective.ProjectID,
				actorID:      entry.ActorID,
				eventType:    EventPlanCompleted,
				resourceType: "objective",
				resourceID:   snap.Objective.ID.String(),
				occurredAt:   occurredAt,
				data: map[string]any{
					"objective":      objectiveData(snap.Objective),
					"previousStatus": snap.PreviousStatus,
					"note":           snap.Note,
					"source":         "explicit",
				},
			})

		case "objective":
			var oldSnap, newSnap objectiveSnapshot
			hasOld := len(entry.OldValues) > 0 && json.Unmarshal(entry.OldValues, &oldSnap) == nil
			hasNew := len(entry.NewValues) > 0 && json.Unmarshal(entry.NewValues, &newSnap) == nil
			projID := newSnap.ProjectID
			if projID == uuid.Nil {
				projID = oldSnap.ProjectID
			}
			if projID == uuid.Nil || (!hasOld && !hasNew) {
				continue
			}
			hooks, err := getWebhooks(entry.WorkspaceID, projID)
			if err != nil {
				return 0, err
			}
			if len(hooks) == 0 {
				continue
			}
			switch entry.Action {
			case tx.AuditActionCreate:
				events = append(events, pendingEvent{
					workspaceID:  entry.WorkspaceID,
					projectID:    projID,
					actorID:      entry.ActorID,
					eventType:    EventGoalCreated,
					resourceType: "objective",
					resourceID:   newSnap.ID.String(),
					occurredAt:   occurredAt,
					data:         map[string]any{"objective": objectiveData(newSnap)},
				})
			case tx.AuditActionDelete:
				target := oldSnap
				if target.ID == uuid.Nil {
					target = newSnap
				}
				events = append(events, pendingEvent{
					workspaceID:  entry.WorkspaceID,
					projectID:    projID,
					actorID:      entry.ActorID,
					eventType:    EventGoalDeleted,
					resourceType: "objective",
					resourceID:   target.ID.String(),
					occurredAt:   occurredAt,
					data:         map[string]any{"objective": objectiveData(target)},
				})
			case tx.AuditActionUpdate, tx.AuditActionTransition:
				if hasOld && hasNew && oldSnap.Status == "draft" && newSnap.Status == "active" {
					if _, already := planCompletedObjs[newSnap.ID]; !already {
						events = append(events, pendingEvent{
							workspaceID:  entry.WorkspaceID,
							projectID:    projID,
							actorID:      entry.ActorID,
							eventType:    EventPlanCompleted,
							resourceType: "objective",
							resourceID:   newSnap.ID.String(),
							occurredAt:   occurredAt,
							data: map[string]any{
								"objective":      objectiveData(newSnap),
								"previousStatus": oldSnap.Status,
								"source":         "draft_to_active",
							},
						})
					}
				}
				emittedTerminal := false
				if hasOld && hasNew && oldSnap.Status != "achieved" && newSnap.Status == "achieved" {
					emittedTerminal = true
					events = append(events, pendingEvent{
						workspaceID:  entry.WorkspaceID,
						projectID:    projID,
						actorID:      entry.ActorID,
						eventType:    EventGoalAchieved,
						resourceType: "objective",
						resourceID:   newSnap.ID.String(),
						occurredAt:   occurredAt,
						data: map[string]any{
							"objective":      objectiveData(newSnap),
							"previousStatus": oldSnap.Status,
						},
					})
				} else if hasOld && hasNew && oldSnap.Status != "dropped" && newSnap.Status == "dropped" {
					emittedTerminal = true
					events = append(events, pendingEvent{
						workspaceID:  entry.WorkspaceID,
						projectID:    projID,
						actorID:      entry.ActorID,
						eventType:    EventGoalDropped,
						resourceType: "objective",
						resourceID:   newSnap.ID.String(),
						occurredAt:   occurredAt,
						data: map[string]any{
							"objective":      objectiveData(newSnap),
							"previousStatus": oldSnap.Status,
						},
					})
				}
				if !emittedTerminal && hasNew {
					events = append(events, pendingEvent{
						workspaceID:  entry.WorkspaceID,
						projectID:    projID,
						actorID:      entry.ActorID,
						eventType:    EventGoalUpdated,
						resourceType: "objective",
						resourceID:   newSnap.ID.String(),
						occurredAt:   occurredAt,
						data: map[string]any{
							"objective":      objectiveData(newSnap),
							"previousStatus": oldSnap.Status,
						},
					})
				}
			}

		case "question":
			var oldSnap, newSnap questionSnapshot
			hasOld := len(entry.OldValues) > 0 && json.Unmarshal(entry.OldValues, &oldSnap) == nil
			hasNew := len(entry.NewValues) > 0 && json.Unmarshal(entry.NewValues, &newSnap) == nil
			projID := newSnap.ProjectID
			if projID == uuid.Nil {
				projID = oldSnap.ProjectID
			}
			if projID == uuid.Nil || (!hasOld && !hasNew) {
				continue
			}
			hooks, err := getWebhooks(entry.WorkspaceID, projID)
			if err != nil {
				return 0, err
			}
			if len(hooks) == 0 {
				continue
			}
			switch entry.Action {
			case tx.AuditActionCreate:
				events = append(events, pendingEvent{
					workspaceID:  entry.WorkspaceID,
					projectID:    projID,
					actorID:      entry.ActorID,
					eventType:    EventQuestionCreated,
					resourceType: "question",
					resourceID:   newSnap.ID.String(),
					occurredAt:   occurredAt,
					data:         map[string]any{"question": questionData(newSnap)},
				})
			case tx.AuditActionDelete:
				target := oldSnap
				if target.ID == uuid.Nil {
					target = newSnap
				}
				events = append(events, pendingEvent{
					workspaceID:  entry.WorkspaceID,
					projectID:    projID,
					actorID:      entry.ActorID,
					eventType:    EventQuestionDeleted,
					resourceType: "question",
					resourceID:   target.ID.String(),
					occurredAt:   occurredAt,
					data:         map[string]any{"question": questionData(target)},
				})
				if isUnresolvedQuestionStatus(target.Status) {
					cand := resolutionCandidate{
						workspaceID:   entry.WorkspaceID,
						projectID:     projID,
						actorID:       entry.ActorID,
						triggerAction: "deleted",
						lastQuestion:  questionData(target),
						occurredAt:    occurredAt,
					}
					projectResCandidates[projCacheKey{wsID: entry.WorkspaceID, projID: projID}] = cand
					objIDs, lErr := collectQuestionObjectiveIDs(ctx, scoped, entry.WorkspaceID, target)
					if lErr != nil {
						return 0, lErr
					}
					for _, oid := range objIDs {
						objectiveResCandidates[objResolutionKey{workspaceID: entry.WorkspaceID, projectID: projID, objectiveID: oid}] = cand
					}
				}
			case tx.AuditActionUpdate:
				newReplies := diffNewExternalReplies(oldSnap.ExternalReplies, newSnap.ExternalReplies)
				if len(newReplies) > 0 {
					events = append(events, pendingEvent{
						workspaceID:  entry.WorkspaceID,
						projectID:    projID,
						actorID:      entry.ActorID,
						eventType:    EventQuestionExternalReplyReceived,
						resourceType: "question",
						resourceID:   newSnap.ID.String(),
						occurredAt:   occurredAt,
						data: map[string]any{
							"question":   questionData(newSnap),
							"newReplies": newReplies,
						},
					})
				} else if hasNew {
					events = append(events, pendingEvent{
						workspaceID:  entry.WorkspaceID,
						projectID:    projID,
						actorID:      entry.ActorID,
						eventType:    EventQuestionUpdated,
						resourceType: "question",
						resourceID:   newSnap.ID.String(),
						occurredAt:   occurredAt,
						data:         map[string]any{"question": questionData(newSnap)},
					})
				}
			case tx.AuditActionTransition:
				if !hasNew {
					continue
				}
				evtType := EventQuestionUpdated
				triggerAction := "transitioned"
				switch newSnap.Status {
				case "submitted":
					evtType = EventQuestionSubmitted
					triggerAction = "submitted"
				case "answered":
					evtType = EventQuestionAnswered
					triggerAction = "answered"
				case "dismissed":
					evtType = EventQuestionDismissed
					triggerAction = "dismissed"
				case "open":
					evtType = EventQuestionReopened
					triggerAction = "reopened"
				}
				events = append(events, pendingEvent{
					workspaceID:  entry.WorkspaceID,
					projectID:    projID,
					actorID:      entry.ActorID,
					eventType:    evtType,
					resourceType: "question",
					resourceID:   newSnap.ID.String(),
					occurredAt:   occurredAt,
					data: map[string]any{
						"question":       questionData(newSnap),
						"previousStatus": oldSnap.Status,
					},
				})
				if isUnresolvedQuestionStatus(oldSnap.Status) && isResolvedQuestionStatus(newSnap.Status) {
					cand := resolutionCandidate{
						workspaceID:   entry.WorkspaceID,
						projectID:     projID,
						actorID:       entry.ActorID,
						triggerAction: triggerAction,
						lastQuestion:  questionData(newSnap),
						occurredAt:    occurredAt,
					}
					projectResCandidates[projCacheKey{wsID: entry.WorkspaceID, projID: projID}] = cand
					objIDs, lErr := collectQuestionObjectiveIDs(ctx, scoped, entry.WorkspaceID, newSnap)
					if lErr != nil {
						return 0, lErr
					}
					for _, oid := range objIDs {
						objectiveResCandidates[objResolutionKey{workspaceID: entry.WorkspaceID, projectID: projID, objectiveID: oid}] = cand
					}
				}
			}

		case "task":
			var oldSnap, newSnap taskSnapshot
			hasOld := len(entry.OldValues) > 0 && json.Unmarshal(entry.OldValues, &oldSnap) == nil
			hasNew := len(entry.NewValues) > 0 && json.Unmarshal(entry.NewValues, &newSnap) == nil
			projID := newSnap.ProjectID
			if projID == uuid.Nil {
				projID = oldSnap.ProjectID
			}
			if projID == uuid.Nil || (!hasOld && !hasNew) {
				continue
			}
			hooks, err := getWebhooks(entry.WorkspaceID, projID)
			if err != nil {
				return 0, err
			}
			if len(hooks) == 0 {
				continue
			}
			evtType := EventTaskUpdated
			target := newSnap
			switch entry.Action {
			case tx.AuditActionCreate:
				evtType = EventTaskCreated
			case tx.AuditActionTransition:
				evtType = EventTaskStatusChanged
			case tx.AuditActionClaim:
				evtType = EventTaskClaimed
			case tx.AuditActionRelease:
				evtType = EventTaskReleased
			case tx.AuditActionDelete:
				evtType = EventTaskDeleted
				if target.ID == uuid.Nil {
					target = oldSnap
				}
			}
			data := map[string]any{"task": taskData(target)}
			if hasOld && oldSnap.Status != "" && evtType == EventTaskStatusChanged {
				data["previousStatus"] = oldSnap.Status
				data["newStatus"] = newSnap.Status
			}
			events = append(events, pendingEvent{
				workspaceID:  entry.WorkspaceID,
				projectID:    projID,
				actorID:      entry.ActorID,
				eventType:    evtType,
				resourceType: "task",
				resourceID:   target.ID.String(),
				occurredAt:   occurredAt,
				data:         data,
			})

		case "task_comment":
			var snap taskCommentSnapshot
			if err := json.Unmarshal(entry.NewValues, &snap); err != nil || snap.TaskID == uuid.Nil {
				continue
			}
			taskSum, err := scoped.GetTaskSummary(ctx, entry.WorkspaceID, snap.TaskID)
			if err != nil {
				continue
			}
			projID, err := uuid.Parse(taskSum.ProjectID)
			if err != nil || projID == uuid.Nil {
				continue
			}
			hooks, err := getWebhooks(entry.WorkspaceID, projID)
			if err != nil {
				return 0, err
			}
			if len(hooks) == 0 {
				continue
			}
			events = append(events, pendingEvent{
				workspaceID:  entry.WorkspaceID,
				projectID:    projID,
				actorID:      entry.ActorID,
				eventType:    EventTaskCommented,
				resourceType: "task_comment",
				resourceID:   snap.ID.String(),
				occurredAt:   occurredAt,
				data: map[string]any{
					"task": taskSum,
					"comment": map[string]any{
						"id":           snap.ID.String(),
						"kind":         snap.Kind,
						"body":         TruncateRunes(snap.Body, 2000),
						"authorHandle": snap.AuthorHandle,
						"authorKind":   snap.AuthorKind,
					},
				},
			})

		case "task_relation":
			var snap taskRelationSnapshot
			raw := entry.NewValues
			if len(raw) == 0 {
				raw = entry.OldValues
			}
			if err := json.Unmarshal(raw, &snap); err != nil || snap.SourceTaskID == uuid.Nil {
				continue
			}
			taskSum, err := scoped.GetTaskSummary(ctx, entry.WorkspaceID, snap.SourceTaskID)
			if err != nil {
				continue
			}
			projID, err := uuid.Parse(taskSum.ProjectID)
			if err != nil || projID == uuid.Nil {
				continue
			}
			hooks, err := getWebhooks(entry.WorkspaceID, projID)
			if err != nil {
				return 0, err
			}
			if len(hooks) == 0 {
				continue
			}
			events = append(events, pendingEvent{
				workspaceID:  entry.WorkspaceID,
				projectID:    projID,
				actorID:      entry.ActorID,
				eventType:    EventTaskUpdated,
				resourceType: "task_relation",
				resourceID:   entry.ResourceID,
				occurredAt:   occurredAt,
				data: map[string]any{
					"task": taskSum,
					"relation": map[string]any{
						"sourceTaskId": snap.SourceTaskID.String(),
						"targetTaskId": snap.TargetTaskID.String(),
						"type":         snap.Type,
						"note":         snap.Note,
						"action":       string(entry.Action),
					},
				},
			})

		case "project", "workflow_state", "project_label", "project_binding":
			var snap projectIDOnlySnapshot
			raw := entry.NewValues
			if len(raw) == 0 {
				raw = entry.OldValues
			}
			if err := json.Unmarshal(raw, &snap); err != nil {
				continue
			}
			projID := snap.ProjectID
			if entry.ResourceType == "project" {
				projID = snap.ID
			}
			if projID == uuid.Nil {
				continue
			}
			hooks, err := getWebhooks(entry.WorkspaceID, projID)
			if err != nil {
				return 0, err
			}
			if len(hooks) == 0 {
				continue
			}
			events = append(events, pendingEvent{
				workspaceID:  entry.WorkspaceID,
				projectID:    projID,
				actorID:      entry.ActorID,
				eventType:    EventProjectUpdated,
				resourceType: entry.ResourceType,
				resourceID:   entry.ResourceID,
				occurredAt:   occurredAt,
				data: map[string]any{
					"resourceType": entry.ResourceType,
					"resourceId":   entry.ResourceID,
					"action":       string(entry.Action),
				},
			})
		}
	}

	// Evaluate project-level and objective-level last-question zero transitions.
	lockedProjects := make(map[projCacheKey]struct{})
	ensureLocked := func(wsID, projID uuid.UUID) error {
		key := projCacheKey{wsID: wsID, projID: projID}
		if _, ok := lockedProjects[key]; ok {
			return nil
		}
		if err := scoped.LockProjectConfig(ctx, wsID, projID); err != nil {
			return err
		}
		lockedProjects[key] = struct{}{}
		return nil
	}

	remainingByProject := make(map[projCacheKey]int64)
	for pKey, cand := range projectResCandidates {
		if err := ensureLocked(pKey.wsID, pKey.projID); err != nil {
			return 0, err
		}
		rem, err := scoped.CountUnresolvedQuestionsByProject(ctx, pKey.wsID, pKey.projID)
		if err != nil {
			return 0, err
		}
		remainingByProject[pKey] = rem
		if rem == 0 {
			events = append(events, pendingEvent{
				workspaceID:  pKey.wsID,
				projectID:    pKey.projID,
				actorID:      cand.actorID,
				eventType:    EventQuestionAllAnswered,
				resourceType: "project",
				resourceID:   pKey.projID.String(),
				occurredAt:   cand.occurredAt,
				data: map[string]any{
					"triggerAction":       cand.triggerAction,
					"lastQuestion":        cand.lastQuestion,
					"remainingUnresolved": int64(0),
				},
			})
		}
	}

	for oKey, cand := range objectiveResCandidates {
		pKey := projCacheKey{wsID: oKey.workspaceID, projID: oKey.projectID}
		if err := ensureLocked(pKey.wsID, pKey.projID); err != nil {
			return 0, err
		}
		remObj, err := scoped.CountUnresolvedQuestionsByObjective(ctx, oKey.workspaceID, oKey.projectID, oKey.objectiveID)
		if err != nil {
			return 0, err
		}
		if remObj == 0 {
			objSum, oErr := scoped.GetObjectiveSummary(ctx, oKey.workspaceID, oKey.objectiveID)
			if oErr != nil {
				objSum = ObjectiveSummary{
					ID:        oKey.objectiveID.String(),
					ProjectID: oKey.projectID.String(),
				}
			}
			remProj, ok := remainingByProject[pKey]
			if !ok {
				remProj, _ = scoped.CountUnresolvedQuestionsByProject(ctx, oKey.workspaceID, oKey.projectID)
				remainingByProject[pKey] = remProj
			}
			events = append(events, pendingEvent{
				workspaceID:  oKey.workspaceID,
				projectID:    oKey.projectID,
				actorID:      cand.actorID,
				eventType:    EventObjectiveQuestionsResolved,
				resourceType: "objective",
				resourceID:   oKey.objectiveID.String(),
				occurredAt:   cand.occurredAt,
				data: map[string]any{
					"objective":                  objSum,
					"triggerAction":              cand.triggerAction,
					"lastQuestion":               cand.lastQuestion,
					"remainingUnresolved":        int64(0),
					"projectRemainingUnresolved": remProj,
				},
			})
		}
	}

	if len(events) == 0 {
		return 0, nil
	}

	enqueued := 0
	for _, ev := range events {
		hooks, err := getWebhooks(ev.workspaceID, ev.projectID)
		if err != nil || len(hooks) == 0 {
			continue
		}
		proj := getProject(ev.workspaceID, ev.projectID)
		actor := getActor(ev.workspaceID, ev.actorID)
		for _, wh := range hooks {
			if !MatchesEvent(wh.Events, ev.eventType) {
				continue
			}
			deliveryID := newUUID()
			payload := EventPayload{
				Event:       string(ev.eventType),
				DeliveryID:  deliveryID.String(),
				Timestamp:   ev.occurredAt.Format(time.RFC3339Nano),
				WorkspaceID: ev.workspaceID.String(),
				Project:     proj,
				Actor:       actor,
				Data:        ev.data,
			}
			if h.instanceID != uuid.Nil {
				payload.InstanceID = h.instanceID.String()
			}
			body, err := json.Marshal(payload)
			if err != nil {
				return enqueued, err
			}
			d := Delivery{
				ID:            deliveryID,
				WorkspaceID:   ev.workspaceID,
				ProjectID:     ev.projectID,
				WebhookID:     wh.ID,
				EventType:     string(ev.eventType),
				ResourceType:  ev.resourceType,
				ResourceID:    ev.resourceID,
				TargetURL:     wh.TargetURL,
				PayloadJSON:   string(body),
				Status:        DeliveryStatusPending,
				AttemptCount:  0,
				MaxAttempts:   DefaultMaxAttempts,
				NextAttemptAt: ev.occurredAt,
				CreatedAt:     ev.occurredAt,
				UpdatedAt:     ev.occurredAt,
			}
			if _, err := scoped.InsertDelivery(ctx, d); err != nil {
				return enqueued, err
			}
			enqueued++
		}
	}

	return enqueued, nil
}

func shouldSkipResourceType(rt string) bool {
	switch strings.TrimSpace(rt) {
	case "webhook",
		"webhook_config",
		"codemode_script",
		"workspace",
		"workspace_member",
		"tracker_connection",
		"tracker_project_binding":
		return true
	default:
		return false
	}
}

func isUnresolvedQuestionStatus(status string) bool {
	return status == "open" || status == "submitted"
}

func isResolvedQuestionStatus(status string) bool {
	return status == "answered" || status == "dismissed"
}

func collectQuestionObjectiveIDs(ctx context.Context, scoped Repository, wsID uuid.UUID, q questionSnapshot) ([]uuid.UUID, error) {
	seen := make(map[uuid.UUID]struct{})
	var out []uuid.UUID
	add := func(id uuid.UUID) {
		if id == uuid.Nil {
			return
		}
		if _, ok := seen[id]; ok {
			return
		}
		seen[id] = struct{}{}
		out = append(out, id)
	}
	if q.ObjectiveID != nil {
		add(*q.ObjectiveID)
	}
	if q.ID != uuid.Nil {
		fromTasks, err := scoped.ListObjectiveIDsForQuestionTasks(ctx, wsID, q.ID)
		if err != nil {
			return nil, err
		}
		for _, oid := range fromTasks {
			add(oid)
		}
	}
	return out, nil
}

func diffNewExternalReplies(oldReplies, newReplies []externalReplySnapshot) []externalReplySnapshot {
	if len(newReplies) == 0 {
		return nil
	}
	seen := make(map[string]struct{}, len(oldReplies))
	for _, r := range oldReplies {
		seen[r.ID] = struct{}{}
	}
	var added []externalReplySnapshot
	for _, r := range newReplies {
		if r.ID == "" {
			continue
		}
		if _, ok := seen[r.ID]; !ok {
			added = append(added, r)
		}
	}
	return added
}

func objectiveData(o objectiveSnapshot) map[string]any {
	return map[string]any{
		"id":           o.ID.String(),
		"projectId":    o.ProjectID.String(),
		"kind":         o.Kind,
		"slug":         o.Slug,
		"title":        o.Title,
		"summary":      TruncateRunes(o.Summary, 1000),
		"status":       o.Status,
		"priorityRank": o.PriorityRank,
	}
}

func questionData(q questionSnapshot) map[string]any {
	objID := ""
	if q.ObjectiveID != nil && *q.ObjectiveID != uuid.Nil {
		objID = q.ObjectiveID.String()
	}
	taskIDs := make([]string, 0, len(q.TaskIDs))
	for _, tid := range q.TaskIDs {
		if tid != uuid.Nil {
			taskIDs = append(taskIDs, tid.String())
		}
	}
	if len(taskIDs) == 0 && q.TaskID != nil && *q.TaskID != uuid.Nil {
		taskIDs = append(taskIDs, q.TaskID.String())
	}
	return map[string]any{
		"id":                 q.ID.String(),
		"key":                q.Identifier,
		"projectId":          q.ProjectID.String(),
		"objectiveId":        objID,
		"taskIds":            taskIDs,
		"title":              q.Title,
		"status":             q.Status,
		"priorityRank":       q.PriorityRank,
		"answerMode":         q.AnswerMode,
		"answer":             TruncateRunes(q.Answer, 2000),
		"selectedOptionIds":  q.SelectedOptionIDs,
		"submittedNote":      q.SubmittedNote,
		"externalProvider":   q.ExternalProvider,
		"externalTaskId":     q.ExternalTaskID,
		"externalCommentId":  q.ExternalCommentID,
		"externalCommentUrl": q.ExternalCommentURL,
	}
}

func taskData(t taskSnapshot) map[string]any {
	objID := ""
	if t.ObjectiveID != nil && *t.ObjectiveID != uuid.Nil {
		objID = t.ObjectiveID.String()
	}
	return map[string]any{
		"id":          t.ID.String(),
		"key":         t.Key,
		"externalId":  t.ExternalID,
		"projectId":   t.ProjectID.String(),
		"objectiveId": objID,
		"kind":        t.Kind,
		"title":       t.Title,
		"status":      t.Status,
		"priority":    t.Priority,
	}
}
