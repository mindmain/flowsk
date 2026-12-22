/**
 * Canonical domain models, view projections, real-time stream contracts, and
 * ConnectRPC wire DTOs for Flowsk Web.
 * Zero host filesystem paths are modeled or transmitted.
 */

export type TaskStatus =
  | 'backlog'
  | 'ready'
  | 'in_progress'
  | 'in_review'
  | 'blocked'
  | 'done'
  | 'cancelled'
  | 'archived';

export type TaskKind = 'TASK_KIND_TASK' | 'TASK_KIND_BUG' | 'TASK_KIND_FEATURE' | 'TASK_KIND_ISSUE' | 'TASK_KIND_EPIC';

export type TaskPriority =
  | 'TASK_PRIORITY_URGENT'
  | 'TASK_PRIORITY_HIGH'
  | 'TASK_PRIORITY_MEDIUM'
  | 'TASK_PRIORITY_LOW'
  | 'TASK_PRIORITY_NONE';

export type ObjectiveKind = 'goal' | 'milestone' | 'cycle';

export type ObjectiveStatus = 'planned' | 'active' | 'at_risk' | 'achieved' | 'dropped';

export type ViewMode = 'kanban' | 'grid';

export type ScopeTab = 'board' | 'goals' | 'questions' | 'backlog' | 'all' | 'archived' | 'settings';

export type QuestionStatus = 'open' | 'submitted' | 'answered' | 'dismissed';

export type QuestionAnswerMode = 'text' | 'single_select' | 'multi_select';

export interface QuestionOptionModel {
  readonly id: string;
  readonly label: string;
  readonly description: string;
  readonly recommended: boolean;
}

export type StreamConnectionState = 'connecting' | 'live' | 'reconnecting' | 'paused';

export interface LiveStreamEventModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly actorId: string;
  readonly actorHandle?: string;
  readonly actorKind?: string;
  readonly action: string;
  readonly resourceType: string;
  readonly resourceId: string;
  readonly occurredAt: string;
}

export interface RuntimeBootstrapConfig {
  readonly instanceId?: string;
  readonly serverVersion?: string;
  readonly workspaceId?: string;
  readonly workspaceSlug: string;
  readonly projectSlug?: string;
  readonly gitBranch?: string;
  readonly actorId?: string;
  readonly actorHandle?: string;
  readonly authRequired?: boolean;
  readonly authenticated?: boolean;
}

export interface UpdateStatusModel {
  readonly currentVersion: string;
  readonly latestVersion?: string;
  readonly updateAvailable: boolean;
  readonly releaseUrl?: string;
  readonly deploymentMode?: 'local' | 'docker' | string;
  readonly upgradeCommands?: readonly string[];
  readonly checkedAt?: string;
  readonly lastError?: string;
  readonly disabled?: boolean;
}

export type UiProfileKind = 'local' | 'docker' | 'remote' | string;

/** Sanitized instance profile descriptor returned by `GET /api/ui-profiles`. */
export interface UiProfileSummaryModel {
  readonly name: string;
  readonly kind: UiProfileKind;
  readonly serverUrl?: string;
  readonly instanceId?: string;
  readonly workspace?: string;
  readonly active: boolean;
  readonly hasAuth: boolean;
}

/** Response payload for `GET /api/ui-profiles`. */
export interface UiProfilesStateModel {
  readonly switchingEnabled: boolean;
  readonly activeProfile: string;
  readonly profiles: readonly UiProfileSummaryModel[];
}

/** Response payload returned by `POST /api/ui-profiles/select`. */
export interface UiProfileSelectResultModel {
  readonly activeProfile: string;
  readonly persisted: boolean;
  readonly profile: UiProfileSummaryModel;
}

export interface ProjectBindingModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly parentProjectId: string;
  readonly childProjectId: string;
  readonly scopeSubpath: string;
}

export interface ProjectTaskCounts {
  readonly total: number;
  readonly active: number;
  readonly backlog: number;
  readonly ready: number;
  readonly inProgress: number;
  readonly inReview: number;
  readonly blocked: number;
  readonly done: number;
  readonly archived: number;
}

export interface ProjectHierarchyNode {
  readonly project: ProjectModel;
  readonly lineageKey: string;
  readonly depth: number;
  readonly scopeSubpath: string;
  readonly parentProjectId: string | null;
  readonly parentKeyPrefix: string | null;
  readonly counts: ProjectTaskCounts;
  readonly children: readonly ProjectHierarchyNode[];
}

export interface WorkspaceModel {
  readonly id: string;
  readonly slug: string;
  readonly name: string;
  readonly description: string;
}

export interface ActorModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly handle: string;
  readonly displayName: string;
  readonly kind: string;
}

export interface ProjectModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly keyPrefix: string;
  readonly slug: string;
  readonly name: string;
  readonly description: string;
  readonly status: string;
  readonly issueCounter: number;
  readonly hasMarkdownDoc: boolean;
  readonly updatedAt: string;
}

export interface WorkflowStateModel {
  readonly id: string;
  readonly projectId: string;
  readonly name: string;
  readonly statusKey: TaskStatus;
  readonly category: string;
  readonly colorHex: string;
  readonly position: number;
  readonly isDefault: boolean;
}

export interface ObjectiveModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly projectId: string;
  readonly kind: ObjectiveKind;
  readonly status: ObjectiveStatus;
  readonly title: string;
  readonly description: string;
  readonly successCriteria: readonly string[];
  readonly gitBranch: string;
  readonly targetDate?: string;
  readonly closedAt?: string;
  readonly updatedAt?: string;
}

export interface ObjectiveProgressView extends ObjectiveModel {
  readonly projectKeyPrefix: string;
  readonly projectName: string;
  readonly tasks: readonly TaskModel[];
  readonly totalCount: number;
  readonly doneCount: number;
  readonly inProgressCount: number;
  readonly inReviewCount: number;
  readonly blockedCount: number;
  readonly todoCount: number;
  readonly backlogCount: number;
  readonly activeClaimsCount: number;
  readonly progressPct: number;
  readonly activeWorkPct: number;
  readonly blockedPct: number;
}

export interface TaskModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly projectId: string;
  readonly identifier: string;
  readonly externalId: string;
  readonly sequenceNumber: number;
  readonly kind: TaskKind;
  readonly priority: TaskPriority;
  readonly priorityRank: number;
  readonly workflowStateId: string;
  readonly status: TaskStatus;
  readonly title: string;
  readonly description: string;
  readonly acceptanceCriteria: string;
  readonly objectiveId?: string;
  readonly parentTaskId?: string;
  readonly gitBranch: string;
  readonly assigneeActorId?: string;
  readonly claimedByActorId?: string;
  readonly claimExpiresAt?: string;
  readonly labelIds: readonly string[];
  readonly tags: readonly string[];
  readonly hasMarkdownDoc: boolean;
  readonly createdAt: string;
  readonly updatedAt: string;
  readonly completedAt?: string;
  readonly lastSignalAt?: string;
  readonly externalProvider?: string;
  readonly externalUrl?: string;
  readonly externalStatus?: string;
  readonly externalUpdatedAt?: string;
  readonly lastSyncedAt?: string;
  readonly externalContentHash?: string;
  readonly externalUpstreamDrifted?: boolean;
}

export interface TaskRelationModel {
  readonly id: string;
  readonly sourceTaskId: string;
  readonly targetTaskId: string;
  readonly relationType: string;
}

export interface TaskCommentModel {
  readonly id: string;
  readonly taskId: string;
  readonly authorActorId: string;
  readonly kind: string;
  readonly body: string;
  readonly createdAt: string;
}

export interface QuestionExternalReplyModel {
  readonly id: string;
  readonly authorId: string;
  readonly authorName: string;
  readonly body: string;
  readonly createdAt?: string;
  readonly isSelf: boolean;
}

export interface QuestionModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly projectId: string;
  readonly objectiveId?: string;
  readonly taskId?: string;
  readonly taskIds: readonly string[];
  readonly gitBranch: string;
  readonly identifier: string;
  readonly sequenceNumber: number;
  readonly title: string;
  readonly context: string;
  readonly status: QuestionStatus;
  readonly priorityRank: number;
  readonly answerMode: QuestionAnswerMode;
  readonly options: readonly QuestionOptionModel[];
  readonly allowCustomAnswer: boolean;
  readonly selectedOptionIds: readonly string[];
  readonly answer: string;
  readonly submittedAt?: string;
  readonly submittedNote: string;
  readonly externalProvider?: string;
  readonly externalTaskId?: string;
  readonly externalCommentId?: string;
  readonly externalCommentUrl?: string;
  readonly externalReplies: readonly QuestionExternalReplyModel[];
  readonly externalLastSyncedAt?: string;
  readonly askedByActorId: string;
  readonly answeredByActorId?: string;
  readonly answeredAt?: string;
  readonly createdAt: string;
  readonly updatedAt: string;
}

export interface OrphanResourcesReport {
  readonly orphanTaskFilesCount: number;
  readonly missingTaskFilesCount: number;
  readonly orphanProjectFilesCount: number;
  readonly missingProjectFilesCount: number;
  readonly totalIssues: number;
  readonly issueSummaries: readonly string[];
}

export interface PruneResourcesResult {
  readonly removedTaskFilesCount: number;
  readonly clearedTaskRefsCount: number;
  readonly removedProjectFilesCount: number;
  readonly clearedProjectRefsCount: number;
  readonly totalCleaned: number;
  readonly dryRun: boolean;
  readonly cleanedSummaries: readonly string[];
}

export interface PurgeArchivedResult {
  readonly deletedTaskCount: number;
  readonly deletedMarkdownCount: number;
  readonly deletedTaskKeys: readonly string[];
}

export interface StatusColumnSpec {
  readonly status: TaskStatus;
  readonly label: string;
  readonly dotClass: string;
  readonly showOnActiveBoard: boolean;
}

export const CANONICAL_STATUS_COLUMNS: readonly StatusColumnSpec[] = [
  { status: 'backlog', label: 'Backlog', dotClass: 'bg-zinc-400', showOnActiveBoard: true },
  { status: 'ready', label: 'Todo', dotClass: 'bg-sky-400', showOnActiveBoard: true },
  { status: 'in_progress', label: 'In Progress', dotClass: 'bg-amber-400', showOnActiveBoard: true },
  { status: 'in_review', label: 'In Review', dotClass: 'bg-violet-400', showOnActiveBoard: true },
  { status: 'blocked', label: 'Blocked', dotClass: 'bg-rose-500', showOnActiveBoard: true },
  { status: 'done', label: 'Done', dotClass: 'bg-emerald-400', showOnActiveBoard: true },
  { status: 'cancelled', label: 'Canceled', dotClass: 'bg-zinc-500', showOnActiveBoard: false },
  { status: 'archived', label: 'Archived', dotClass: 'bg-slate-500', showOnActiveBoard: false },
];

export function formatPriorityLabel(priority: TaskPriority): string {
  switch (priority) {
    case 'TASK_PRIORITY_URGENT':
      return 'P1 · Urgent';
    case 'TASK_PRIORITY_HIGH':
      return 'P2 · High';
    case 'TASK_PRIORITY_MEDIUM':
      return 'P3 · Medium';
    case 'TASK_PRIORITY_LOW':
      return 'P4 · Low';
    case 'TASK_PRIORITY_NONE':
      return 'Unprioritized';
    default:
      return 'P3 · Normal';
  }
}

export function formatShortPriority(priority: TaskPriority): string {
  switch (priority) {
    case 'TASK_PRIORITY_URGENT':
      return 'P1';
    case 'TASK_PRIORITY_HIGH':
      return 'P2';
    case 'TASK_PRIORITY_MEDIUM':
      return 'P3';
    case 'TASK_PRIORITY_LOW':
      return 'P4';
    case 'TASK_PRIORITY_NONE':
      return '—';
    default:
      return 'P3';
  }
}

/**
 * Duration (10 minutes in milliseconds) during which a recent agent/CLI/MCP signal
 * illuminates the pulsing green task glow on active workflow stages (`ready`, `in_progress`, `in_review`).
 */
export const TASK_SIGNAL_GLOW_WINDOW_MS = 10 * 60 * 1000;

/**
 * Returns true when a task carries an active, unexpired actor lease at `nowMs`.
 */
export function isTaskLeaseActive(
  task: Pick<TaskModel, 'claimedByActorId' | 'claimExpiresAt'>,
  nowMs: number,
): boolean {
  if (!task.claimedByActorId) {
    return false;
  }
  if (!task.claimExpiresAt) {
    return true;
  }
  const expiresMs = Date.parse(task.claimExpiresAt);
  return Number.isNaN(expiresMs) ? true : expiresMs > nowMs;
}

/**
 * Returns true strictly when `task.status` is in an active pre-completion stage
 * (`ready`, `in_progress`, or `in_review` — never `backlog`, `blocked`, `done`, `cancelled`,
 * or `archived`) AND `task.lastSignalAt` occurred within the last 10 minutes of `nowMs`.
 */
export function isTaskSignalGlowing(
  task: Pick<TaskModel, 'status' | 'lastSignalAt'>,
  nowMs: number,
): boolean {
  if (
    task.status !== 'ready' &&
    task.status !== 'in_progress' &&
    task.status !== 'in_review'
  ) {
    return false;
  }
  if (!task.lastSignalAt) {
    return false;
  }
  const signalMs = Date.parse(task.lastSignalAt);
  if (Number.isNaN(signalMs)) {
    return false;
  }
  return nowMs - signalMs <= TASK_SIGNAL_GLOW_WINDOW_MS;
}

/**
 * Formats a concise human-readable relative age for `lastSignalAt` relative to `nowMs`.
 */
export function formatSignalAge(lastSignalAt: string | undefined, nowMs: number): string {
  if (!lastSignalAt) {
    return '';
  }
  const signalMs = Date.parse(lastSignalAt);
  if (Number.isNaN(signalMs)) {
    return '';
  }
  const diffSec = Math.max(0, Math.floor((nowMs - signalMs) / 1000));
  if (diffSec < 45) {
    return 'just now';
  }
  const diffMin = Math.floor(diffSec / 60);
  if (diffMin < 60) {
    return `${diffMin}m ago`;
  }
  const diffHours = Math.floor(diffMin / 60);
  if (diffHours < 24) {
    return `${diffHours}h ago`;
  }
  const diffDays = Math.floor(diffHours / 24);
  return `${diffDays}d ago`;
}

export function formatKindLabel(kind: TaskKind): string {
  switch (kind) {
    case 'TASK_KIND_EPIC':
      return 'Epic';
    case 'TASK_KIND_FEATURE':
      return 'Feature';
    case 'TASK_KIND_BUG':
      return 'Bug';
    case 'TASK_KIND_ISSUE':
      return 'Research';
    default:
      return 'Task';
  }
}

export function formatStatusLabel(status: TaskStatus): string {
  const found = CANONICAL_STATUS_COLUMNS.find((c) => c.status === status);
  return found ? found.label : status;
}

export function formatObjectiveKindLabel(kind: ObjectiveKind): string {
  switch (kind) {
    case 'milestone':
      return 'Milestone';
    case 'cycle':
      return 'Cycle';
    default:
      return 'Goal';
  }
}

export function formatObjectiveStatusLabel(status: ObjectiveStatus): string {
  switch (status) {
    case 'planned':
      return 'Planned';
    case 'active':
      return 'Active';
    case 'at_risk':
      return 'At Risk';
    case 'achieved':
      return 'Achieved';
    case 'dropped':
      return 'Dropped';
    default:
      return 'Active';
  }
}

/**
 * Returns true when an objective is still open (`planned`, `active`, or `at_risk`),
 * excluding closed terminal statuses (`achieved` and `dropped`).
 */
export function isObjectiveOpen(obj: Pick<ObjectiveModel, 'status'>): boolean {
  return obj.status !== 'achieved' && obj.status !== 'dropped';
}

const BASE_GIT_BRANCHES: ReadonlySet<string> = new Set([
  '',
  'main',
  'master',
  'dev',
  'develop',
  'head',
  'detached',
]);

/**
 * Returns true when `branch` is empty or represents a default/base or detached
 * Git ref (`main`, `master`, `dev`, `develop`, `HEAD`, `detached`), matching
 * case-insensitively after stripping any leading `refs/heads/` prefix.
 */
export function isBaseGitBranch(branch?: string | null): boolean {
  let cleaned = (branch ?? '').trim();
  if (cleaned.toLowerCase().startsWith('refs/heads/')) {
    cleaned = cleaned.slice('refs/heads/'.length).trim();
  }
  return BASE_GIT_BRANCHES.has(cleaned.toLowerCase());
}

/**
 * Formats a compact priority badge (`P1`..`P4`, or `—` when unprioritized) for a question's 0..4 rank.
 */
export function formatQuestionShortPriority(priorityRank: number): string {
  switch (priorityRank) {
    case 1:
      return 'P1';
    case 2:
      return 'P2';
    case 3:
      return 'P3';
    case 4:
      return 'P4';
    default:
      return '—';
  }
}

/**
 * Formats a human-readable priority label for a question's 0..4 rank.
 */
export function formatQuestionPriorityLabel(priorityRank: number): string {
  switch (priorityRank) {
    case 1:
      return 'P1 · Urgent';
    case 2:
      return 'P2 · High';
    case 3:
      return 'P3 · Medium';
    case 4:
      return 'P4 · Low';
    default:
      return 'Unprioritized';
  }
}

/**
 * Formats a display label for a question resolution status.
 */
export function formatQuestionStatusLabel(status: QuestionStatus): string {
  switch (status) {
    case 'submitted':
      return 'Submitted';
    case 'answered':
      return 'Answered';
    case 'dismissed':
      return 'Dismissed';
    default:
      return 'Open';
  }
}

/**
 * Normalizes question priority rank into a display sort order (`1..4` first, `0=none` last).
 */
export function questionPrioritySortOrder(priorityRank: number): number {
  return priorityRank >= 1 && priorityRank <= 4 ? priorityRank : 5;
}

export type TrackerProvider = 'TRACKER_PROVIDER_CLICKUP';

export type TrackerBindingScope =
  | 'TRACKER_BINDING_SCOPE_LIST'
  | 'TRACKER_BINDING_SCOPE_FOLDER';

export type TrackerSyncDirection =
  | 'TRACKER_SYNC_DIRECTION_PULL_ONLY'
  | 'TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS';

export type TrackerSyncStatus =
  | 'TRACKER_SYNC_STATUS_IDLE'
  | 'TRACKER_SYNC_STATUS_OK'
  | 'TRACKER_SYNC_STATUS_ERROR';

export interface TrackerStatusMappingModel {
  readonly pullMap: Record<string, string>;
  readonly pushMap: Record<string, string>;
}

export interface TrackerConnectionModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly provider: TrackerProvider;
  readonly displayName: string;
  readonly hasApiToken: boolean;
  readonly apiTokenHint: string;
  readonly apiBaseUrl: string;
  readonly defaultTeamId: string;
  readonly defaultTeamName: string;
  readonly enabled: boolean;
  readonly pollIntervalSeconds: number;
  readonly lastTestedAt?: string;
  readonly lastError: string;
  readonly createdAt: string;
  readonly updatedAt: string;
}

export interface TrackerSyncItemOutcomeModel {
  readonly taskKey: string;
  readonly externalId: string;
  readonly externalUrl: string;
  readonly title: string;
  readonly action: string;
  readonly reason: string;
}

export interface TrackerSyncSummaryModel {
  readonly bindingId: string;
  readonly projectId: string;
  readonly provider: TrackerProvider;
  readonly dryRun: boolean;
  readonly fetched: number;
  readonly created: number;
  readonly updated: number;
  readonly pushed: number;
  readonly drifted: number;
  readonly skipped: number;
  readonly errors: number;
  readonly questionRepliesSynced: number;
  readonly archived: number;
  readonly startedAt: string;
  readonly completedAt: string;
  readonly items: readonly TrackerSyncItemOutcomeModel[];
}

export interface PublishQuestionCommentResultModel {
  readonly question: QuestionModel;
  readonly externalCommentId: string;
  readonly externalTaskId: string;
  readonly externalCommentUrl: string;
}

export interface SyncQuestionRepliesResultModel {
  readonly checkedCount: number;
  readonly updatedCount: number;
  readonly newRepliesCount: number;
  readonly questions: readonly QuestionModel[];
}

export interface TrackerProjectBindingModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly projectId: string;
  readonly connectionId: string;
  readonly provider: TrackerProvider;
  readonly scopeKind: TrackerBindingScope;
  readonly externalTeamId: string;
  readonly externalSpaceId: string;
  readonly externalSpaceName: string;
  readonly externalFolderId: string;
  readonly externalFolderName: string;
  readonly externalListId: string;
  readonly externalListName: string;
  readonly syncDirection: TrackerSyncDirection;
  readonly onlyAssignedToMe: boolean;
  readonly includeClosed: boolean;
  readonly autoArchiveUpstream: boolean;
  readonly statusMapping: TrackerStatusMappingModel;
  readonly lastCursorMs: number;
  readonly lastSyncedAt?: string;
  readonly lastSyncStatus: TrackerSyncStatus;
  readonly lastSyncSummary?: TrackerSyncSummaryModel;
  readonly lastSyncError: string;
  readonly enabled: boolean;
  readonly createdAt: string;
  readonly updatedAt: string;
}

export interface TrackerExternalUserModel {
  readonly id: string;
  readonly username: string;
  readonly email: string;
  readonly color: string;
}

export interface TrackerExternalStatusOptionModel {
  readonly name: string;
  readonly type: string;
  readonly color: string;
  readonly orderIndex: number;
}

export interface TrackerExternalListModel {
  readonly id: string;
  readonly name: string;
  readonly statuses: readonly TrackerExternalStatusOptionModel[];
}

export interface TrackerExternalFolderModel {
  readonly id: string;
  readonly name: string;
  readonly lists: readonly TrackerExternalListModel[];
}

export interface TrackerExternalSpaceModel {
  readonly id: string;
  readonly name: string;
  readonly folders: readonly TrackerExternalFolderModel[];
  readonly folderlessLists: readonly TrackerExternalListModel[];
}

export interface TrackerExternalTeamModel {
  readonly id: string;
  readonly name: string;
  readonly color: string;
  readonly spaces: readonly TrackerExternalSpaceModel[];
}

export interface TrackerHierarchyModel {
  readonly user: TrackerExternalUserModel;
  readonly teams: readonly TrackerExternalTeamModel[];
}

export interface TrackerTestResultModel {
  readonly ok: boolean;
  readonly user: TrackerExternalUserModel;
  readonly teams: readonly TrackerExternalTeamModel[];
  readonly connection?: TrackerConnectionModel;
}

export function isSafeHttpUrl(raw?: string | null): boolean {
  const trimmed = (raw ?? '').trim();
  if (!trimmed) {
    return false;
  }
  try {
    const parsed = new URL(trimmed);
    return (parsed.protocol === 'http:' || parsed.protocol === 'https:') && parsed.host.trim().length > 0;
  } catch {
    return false;
  }
}

export type WebhookDeliveryStatus = 'pending' | 'delivering' | 'succeeded' | 'failed';

export interface ProjectWebhookConfigModel {
  readonly projectId: string;
  readonly workspaceId: string;
  readonly signingToken: string;
  readonly createdAt: string;
  readonly updatedAt: string;
}

export interface WebhookEventDescriptorModel {
  readonly eventType: string;
  readonly category: string;
  readonly label: string;
  readonly description: string;
  readonly featured: boolean;
}

export interface ProjectWebhookModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly projectId: string;
  readonly name: string;
  readonly targetUrl: string;
  readonly events: readonly string[];
  readonly enabled: boolean;
  readonly lastDeliveryStatus: string;
  readonly lastHttpStatus: number;
  readonly lastDeliveredAt?: string;
  readonly lastError: string;
  readonly createdAt: string;
  readonly updatedAt: string;
}

export interface WebhookDeliveryModel {
  readonly id: string;
  readonly workspaceId: string;
  readonly projectId: string;
  readonly webhookId: string;
  readonly eventType: string;
  readonly resourceType: string;
  readonly resourceId: string;
  readonly targetUrl: string;
  readonly payloadJson: string;
  readonly status: WebhookDeliveryStatus;
  readonly attemptCount: number;
  readonly maxAttempts: number;
  readonly nextAttemptAt?: string;
  readonly httpStatus: number;
  readonly responseExcerpt: string;
  readonly errorMessage: string;
  readonly durationMs: number;
  readonly createdAt: string;
  readonly updatedAt: string;
  readonly deliveredAt?: string;
}

export interface WebhookTestResultModel {
  readonly delivery: WebhookDeliveryModel;
  readonly webhook: ProjectWebhookModel;
}
