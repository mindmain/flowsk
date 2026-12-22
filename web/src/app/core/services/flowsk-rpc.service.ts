import { HttpClient } from '@angular/common/http';
import { Injectable, inject } from '@angular/core';
import { EMPTY, Observable, defer, expand, map, reduce } from 'rxjs';
import {
  ActorModel,
  ObjectiveKind,
  ObjectiveModel,
  ObjectiveStatus,
  OrphanResourcesReport,
  ProjectBindingModel,
  ProjectModel,
  ProjectWebhookConfigModel,
  ProjectWebhookModel,
  PruneResourcesResult,
  PublishQuestionCommentResultModel,
  PurgeArchivedResult,
  QuestionAnswerMode,
  QuestionExternalReplyModel,
  QuestionModel,
  QuestionOptionModel,
  QuestionStatus,
  RuntimeBootstrapConfig,
  SyncQuestionRepliesResultModel,
  TaskCommentModel,
  TaskKind,
  TaskModel,
  TaskPriority,
  TaskRelationModel,
  TaskStatus,
  TrackerBindingScope,
  TrackerConnectionModel,
  TrackerExternalTeamModel,
  TrackerHierarchyModel,
  TrackerProjectBindingModel,
  TrackerProvider,
  TrackerStatusMappingModel,
  TrackerSyncDirection,
  TrackerSyncItemOutcomeModel,
  TrackerSyncStatus,
  TrackerSyncSummaryModel,
  TrackerTestResultModel,
  UiProfileSelectResultModel,
  UiProfilesStateModel,
  UpdateStatusModel,
  WebhookDeliveryModel,
  WebhookDeliveryStatus,
  WebhookEventDescriptorModel,
  WebhookTestResultModel,
  WorkflowStateModel,
  WorkspaceModel,
} from '../models/flowsk.models';

interface RawWorkspaceDto {
  id?: string;
  slug?: string;
  name?: string;
  description?: string;
}

interface RawActorDto {
  id?: string;
  workspaceId?: string;
  handle?: string;
  displayName?: string;
  kind?: string;
}

interface RawProjectDto {
  id?: string;
  workspaceId?: string;
  keyPrefix?: string;
  slug?: string;
  name?: string;
  description?: string;
  status?: string;
  issueCounter?: string | number;
  hasMarkdownDoc?: boolean;
  updatedAt?: string;
}

interface RawProjectBindingDto {
  id?: string;
  workspaceId?: string;
  parentProjectId?: string;
  childProjectId?: string;
  scopeSubpath?: string;
}

interface RawWorkflowStateDto {
  id?: string;
  projectId?: string;
  name?: string;
  category?: string;
  colorHex?: string;
  position?: number;
  isDefault?: boolean;
}

interface RawObjectiveDto {
  id?: string;
  workspaceId?: string;
  projectId?: string;
  kind?: string;
  status?: string;
  title?: string;
  description?: string;
  successCriteria?: string;
  gitBranch?: string;
  targetDate?: string;
  closedAt?: string;
  updatedAt?: string;
}

interface RawTaskDto {
  id?: string;
  workspaceId?: string;
  projectId?: string;
  identifier?: string;
  externalId?: string;
  sequenceNumber?: string | number;
  kind?: TaskKind;
  priority?: TaskPriority;
  workflowStateId?: string;
  stateCategory?: string;
  status?: string;
  title?: string;
  description?: string;
  acceptanceCriteria?: string;
  objectiveId?: string;
  parentTaskId?: string;
  gitBranch?: string;
  assigneeActorId?: string;
  claimedByActorId?: string;
  claimExpiresAt?: string;
  labelIds?: string[];
  tags?: string[];
  hasMarkdownDoc?: boolean;
  createdAt?: string;
  updatedAt?: string;
  completedAt?: string;
  lastSignalAt?: string;
  externalProvider?: string;
  externalUrl?: string;
  externalStatus?: string;
  externalUpdatedAt?: string;
  lastSyncedAt?: string;
  externalContentHash?: string;
  externalUpstreamDrifted?: boolean;
}

export interface RawQuestionOptionDto {
  id?: string;
  label?: string;
  description?: string;
  recommended?: boolean;
}

interface RawQuestionExternalReplyDto {
  id?: string;
  authorId?: string;
  authorName?: string;
  body?: string;
  createdAt?: string;
  isSelf?: boolean;
}

export interface RawQuestionDto {
  id?: string;
  workspaceId?: string;
  projectId?: string;
  objectiveId?: string;
  taskId?: string;
  taskIds?: string[];
  gitBranch?: string;
  identifier?: string;
  sequenceNumber?: string | number;
  title?: string;
  context?: string;
  status?: string;
  priorityRank?: number;
  answerMode?: string;
  options?: RawQuestionOptionDto[];
  allowCustomAnswer?: boolean;
  selectedOptionIds?: string[];
  answer?: string;
  submittedAt?: string;
  submittedNote?: string;
  externalProvider?: string;
  externalTaskId?: string;
  externalCommentId?: string;
  externalCommentUrl?: string;
  externalReplies?: RawQuestionExternalReplyDto[];
  externalLastSyncedAt?: string;
  askedByActorId?: string;
  answeredByActorId?: string;
  answeredAt?: string;
  createdAt?: string;
  updatedAt?: string;
}

/**
 * Typed ConnectRPC JSON transport service consumed exclusively by FlowskStore.
 */
@Injectable({ providedIn: 'root' })
export class FlowskRpcService {
  private readonly http = inject(HttpClient);

  getBootstrapConfig(): Observable<RuntimeBootstrapConfig> {
    return this.http.get<RuntimeBootstrapConfig>('/api/ui-config');
  }

  fetchUiUpdateStatus(): Observable<UpdateStatusModel> {
    return this.http.get<UpdateStatusModel>('/api/ui-update');
  }

  fetchUiProfiles(): Observable<UiProfilesStateModel> {
    return this.http.get<UiProfilesStateModel>('/api/ui-profiles');
  }

  selectUiProfile(name: string, persist = false): Observable<UiProfileSelectResultModel> {
    return this.http.post<UiProfileSelectResultModel>('/api/ui-profiles/select', {
      name: name.trim(),
      persist,
    });
  }

  authenticateSession(token: string): Observable<{ authenticated: boolean }> {
    return this.http
      .post<{ authenticated?: boolean }>('/api/ui-auth', {
        token: token.trim(),
      })
      .pipe(map((res) => ({ authenticated: Boolean(res.authenticated) })));
  }

  registerActor(workspaceRef: string, handle: string): Observable<ActorModel> {
    return this.http
      .post<{ actor?: RawActorDto }>('/flowsk.workspace.v1.WorkspaceService/RegisterActor', {
        workspaceId: workspaceRef,
        kind: 'ACTOR_KIND_HUMAN',
        handle,
        displayName: handle,
      })
      .pipe(map((res) => mapActor(res.actor)));
  }

  listWorkspaces(): Observable<WorkspaceModel[]> {
    return this.http
      .post<{ workspaces?: RawWorkspaceDto[] }>('/flowsk.workspace.v1.WorkspaceService/ListWorkspaces', {
        pageSize: 100,
      })
      .pipe(map((res) => (res.workspaces ?? []).map(mapWorkspace)));
  }

  listActors(workspaceId: string, actorId: string): Observable<ActorModel[]> {
    return this.http
      .post<{ actors?: RawActorDto[] }>('/flowsk.workspace.v1.WorkspaceService/ListActors', {
        workspaceId,
        actorId,
        pageSize: 100,
      })
      .pipe(map((res) => (res.actors ?? []).map(mapActor)));
  }

  listProjects(workspaceId: string, actorId: string): Observable<ProjectModel[]> {
    return collectPaginatedPages((pageToken) => {
      const body: Record<string, unknown> = {
        workspaceId,
        actorId,
        includeArchived: true,
        pageSize: 200,
      };
      if (pageToken) {
        body['pageToken'] = pageToken;
      }
      return this.http
        .post<{ projects?: RawProjectDto[]; nextPageToken?: string }>(
          '/flowsk.project.v1.ProjectService/ListProjects',
          body,
        )
        .pipe(
          map((res) => ({
            items: (res.projects ?? []).map(mapProject),
            nextPageToken: res.nextPageToken ?? '',
          })),
        );
    });
  }

  createProject(params: {
    workspaceId: string;
    actorId: string;
    keyPrefix: string;
    slug: string;
    name: string;
    description: string;
  }): Observable<ProjectModel> {
    return this.http
      .post<{ project?: RawProjectDto }>('/flowsk.project.v1.ProjectService/CreateProject', {
        ...params,
        status: 'PROJECT_STATUS_ACTIVE',
        seedDefaultWorkflowStates: true,
      })
      .pipe(map((res) => mapProject(res.project)));
  }

  updateProject(params: {
    workspaceId: string;
    actorId: string;
    projectId: string;
    name?: string;
    description?: string;
    status?: string;
  }): Observable<ProjectModel> {
    return this.http
      .post<{ project?: RawProjectDto }>('/flowsk.project.v1.ProjectService/UpdateProject', params)
      .pipe(map((res) => mapProject(res.project)));
  }

  archiveProject(workspaceId: string, actorId: string, projectId: string): Observable<ProjectModel> {
    return this.http
      .post<{ project?: RawProjectDto }>('/flowsk.project.v1.ProjectService/ArchiveProject', {
        workspaceId,
        actorId,
        projectId,
      })
      .pipe(map((res) => mapProject(res.project)));
  }

  listProjectBindings(workspaceId: string, actorId: string): Observable<ProjectBindingModel[]> {
    return this.http
      .post<{ bindings?: RawProjectBindingDto[] }>('/flowsk.project.v1.ProjectService/ListProjectBindings', {
        workspaceId,
        actorId,
      })
      .pipe(map((res) => (res.bindings ?? []).map(mapProjectBinding)));
  }

  bindSubproject(params: {
    workspaceId: string;
    actorId: string;
    parentProjectId: string;
    childProjectId: string;
    scopeSubpath?: string;
  }): Observable<ProjectBindingModel> {
    return this.http
      .post<{ binding?: RawProjectBindingDto }>('/flowsk.project.v1.ProjectService/BindSubproject', {
        workspaceId: params.workspaceId,
        actorId: params.actorId,
        parentProjectId: params.parentProjectId,
        childProjectId: params.childProjectId,
        scopeSubpath: params.scopeSubpath ?? '',
      })
      .pipe(map((res) => mapProjectBinding(res.binding)));
  }

  unbindSubproject(params: {
    workspaceId: string;
    actorId: string;
    parentProjectId: string;
    childProjectId: string;
  }): Observable<boolean> {
    return this.http
      .post<{ unbound?: boolean }>('/flowsk.project.v1.ProjectService/UnbindSubproject', params)
      .pipe(map((res) => Boolean(res.unbound)));
  }

  listWorkflowStates(workspaceId: string, actorId: string, projectId: string): Observable<WorkflowStateModel[]> {
    return this.http
      .post<{ workflowStates?: RawWorkflowStateDto[] }>('/flowsk.project.v1.ProjectService/ListWorkflowStates', {
        workspaceId,
        actorId,
        projectId,
      })
      .pipe(map((res) => (res.workflowStates ?? []).map(mapWorkflowState)));
  }

  getProjectMarkdown(
    workspaceId: string,
    actorId: string,
    projectId: string,
  ): Observable<{ markdown: string; hasMarkdownDoc: boolean }> {
    return this.http
      .post<{ markdown?: string; hasMarkdownDoc?: boolean }>(
        '/flowsk.project.v1.ProjectService/GetProjectMarkdown',
        { workspaceId, actorId, projectId },
      )
      .pipe(
        map((res) => ({
          markdown: res.markdown ?? '',
          hasMarkdownDoc: Boolean(res.hasMarkdownDoc),
        })),
      );
  }

  putProjectMarkdown(
    workspaceId: string,
    actorId: string,
    projectId: string,
    markdown: string,
  ): Observable<ProjectModel> {
    return this.http
      .post<{ project?: RawProjectDto }>('/flowsk.project.v1.ProjectService/PutProjectMarkdown', {
        workspaceId,
        actorId,
        projectId,
        markdown,
      })
      .pipe(map((res) => mapProject(res.project)));
  }

  deleteProjectMarkdown(workspaceId: string, actorId: string, projectId: string): Observable<ProjectModel> {
    return this.http
      .post<{ project?: RawProjectDto }>('/flowsk.project.v1.ProjectService/DeleteProjectMarkdown', {
        workspaceId,
        actorId,
        projectId,
      })
      .pipe(map((res) => mapProject(res.project)));
  }

  listObjectives(workspaceId: string, actorId: string, projectId?: string | null): Observable<ObjectiveModel[]> {
    return collectPaginatedPages((pageToken) => {
      const body: Record<string, unknown> = {
        workspaceId,
        actorId,
        pageSize: 200,
      };
      if (projectId) {
        body['projectId'] = projectId;
      }
      if (pageToken) {
        body['pageToken'] = pageToken;
      }
      return this.http
        .post<{ objectives?: RawObjectiveDto[]; nextPageToken?: string }>(
          '/flowsk.objective.v1.ObjectiveService/ListObjectives',
          body,
        )
        .pipe(
          map((res) => ({
            items: (res.objectives ?? []).map(mapObjective),
            nextPageToken: res.nextPageToken ?? '',
          })),
        );
    });
  }

  createObjective(params: {
    workspaceId: string;
    actorId: string;
    projectId: string;
    kind: ObjectiveKind;
    status?: ObjectiveStatus;
    title: string;
    description: string;
    successCriteria?: string;
    gitBranch?: string;
    targetDate?: string;
  }): Observable<ObjectiveModel> {
    const kindEnum = toObjectiveKindEnum(params.kind);
    const statusEnum = toObjectiveStatusEnum(params.status ?? 'active');
    const body: Record<string, unknown> = {
      workspaceId: params.workspaceId,
      actorId: params.actorId,
      projectId: params.projectId,
      kind: kindEnum,
      status: statusEnum,
      title: params.title,
      description: params.description,
      successCriteria: params.successCriteria?.trim() ?? '',
    };
    const trimmedBranch = params.gitBranch?.trim() ?? '';
    if (trimmedBranch) {
      body['gitBranch'] = trimmedBranch;
    }
    const isoTarget = toProtoTimestampIso(params.targetDate);
    if (isoTarget) {
      body['targetDate'] = isoTarget;
    }
    return this.http
      .post<{ objective?: RawObjectiveDto }>('/flowsk.objective.v1.ObjectiveService/CreateObjective', body)
      .pipe(map((res) => mapObjective(res.objective)));
  }

  updateObjective(params: {
    workspaceId: string;
    actorId: string;
    objectiveId: string;
    title?: string;
    description?: string;
    successCriteria?: string;
    status?: ObjectiveStatus;
    gitBranch?: string;
    clearGitBranch?: boolean;
    targetDate?: string;
    clearTargetDate?: boolean;
  }): Observable<ObjectiveModel> {
    const body: Record<string, unknown> = {
      workspaceId: params.workspaceId,
      actorId: params.actorId,
      objectiveId: params.objectiveId,
    };
    if (params.title !== undefined) {
      body['title'] = params.title;
    }
    if (params.description !== undefined) {
      body['description'] = params.description;
    }
    if (params.successCriteria !== undefined) {
      body['successCriteria'] = params.successCriteria;
    }
    if (params.status !== undefined) {
      body['status'] = toObjectiveStatusEnum(params.status);
    }
    if (params.clearGitBranch || (params.gitBranch !== undefined && params.gitBranch.trim() === '')) {
      body['clearGitBranch'] = true;
    } else if (params.gitBranch !== undefined) {
      body['gitBranch'] = params.gitBranch.trim();
    }
    if (params.clearTargetDate || params.targetDate === '') {
      body['clearTargetDate'] = true;
    } else {
      const isoTarget = toProtoTimestampIso(params.targetDate);
      if (isoTarget) {
        body['targetDate'] = isoTarget;
      }
    }
    return this.http
      .post<{ objective?: RawObjectiveDto }>('/flowsk.objective.v1.ObjectiveService/UpdateObjective', body)
      .pipe(map((res) => mapObjective(res.objective)));
  }

  deleteObjective(workspaceId: string, actorId: string, objectiveId: string): Observable<string> {
    return this.http
      .post<{ deletedObjectiveId?: string }>('/flowsk.objective.v1.ObjectiveService/DeleteObjective', {
        workspaceId,
        actorId,
        objectiveId,
      })
      .pipe(map((res) => res.deletedObjectiveId ?? objectiveId));
  }

  closeObjective(
    workspaceId: string,
    actorId: string,
    objectiveId: string,
    achieved: boolean,
  ): Observable<ObjectiveModel> {
    return this.http
      .post<{ objective?: RawObjectiveDto }>('/flowsk.objective.v1.ObjectiveService/CloseObjective', {
        workspaceId,
        actorId,
        objectiveId,
        terminalStatus: achieved ? 'OBJECTIVE_STATUS_ACHIEVED' : 'OBJECTIVE_STATUS_DROPPED',
        resolutionSummary: achieved ? 'Completed from Flowsk Web UI' : 'Dropped from Flowsk Web UI',
      })
      .pipe(map((res) => mapObjective(res.objective)));
  }

  completeObjectivePlan(
    workspaceId: string,
    actorId: string,
    objectiveId: string,
    note = '',
  ): Observable<ObjectiveModel> {
    return this.http
      .post<{ objective?: RawObjectiveDto }>('/flowsk.objective.v1.ObjectiveService/CompletePlan', {
        workspaceId,
        actorId,
        objectiveId,
        note,
      })
      .pipe(map((res) => mapObjective(res.objective)));
  }

  listTasksWithRelations(
    workspaceId: string,
    actorId: string,
    projectId?: string,
  ): Observable<{ tasks: TaskModel[]; relations: TaskRelationModel[] }> {
    const fetchPage = (pageToken: string) => {
      const body: Record<string, unknown> = {
        workspaceId,
        actorId,
        pageSize: 200,
      };
      if (projectId) {
        body['projectId'] = projectId;
      }
      if (pageToken) {
        body['pageToken'] = pageToken;
      }
      return this.http
        .post<{
          tasks?: RawTaskDto[];
          nextPageToken?: string;
          relations?: Array<{ id?: string; sourceTaskId?: string; targetTaskId?: string; relationType?: string }>;
        }>('/flowsk.task.v1.TaskService/ListTasks', body)
        .pipe(
          map((res) => ({
            tasks: (res.tasks ?? []).map(mapTask),
            relations: (res.relations ?? []).map((r) => ({
              id: r.id ?? '',
              sourceTaskId: r.sourceTaskId ?? '',
              targetTaskId: r.targetTaskId ?? '',
              relationType: r.relationType ?? '',
            })),
            nextPageToken: res.nextPageToken ?? '',
          })),
        );
    };
    return defer(() => {
      const seenTokens = new Set<string>();
      const seenRelKeys = new Set<string>();
      return fetchPage('').pipe(
        expand((page, pageIndex) => {
          const nextToken = page.nextPageToken.trim();
          if (!nextToken || pageIndex + 1 >= MAX_PAGINATED_PAGES || seenTokens.has(nextToken)) {
            return EMPTY;
          }
          seenTokens.add(nextToken);
          return fetchPage(nextToken);
        }),
        reduce(
          (acc, page) => {
            acc.tasks.push(...page.tasks);
            for (const rel of page.relations) {
              const key = rel.id || `${rel.sourceTaskId}|${rel.targetTaskId}|${rel.relationType}`;
              if (!seenRelKeys.has(key)) {
                seenRelKeys.add(key);
                acc.relations.push(rel);
              }
            }
            return acc;
          },
          { tasks: [] as TaskModel[], relations: [] as TaskRelationModel[] },
        ),
      );
    });
  }

  listTasks(workspaceId: string, actorId: string, projectId?: string): Observable<TaskModel[]> {
    return this.listTasksWithRelations(workspaceId, actorId, projectId).pipe(
      map((res) => res.tasks),
    );
  }

  getTaskDetail(
    workspaceId: string,
    actorId: string,
    taskId: string,
  ): Observable<{ task: TaskModel; relations: TaskRelationModel[] }> {
    return this.http
      .post<{
        task?: RawTaskDto;
        relations?: Array<{ id?: string; sourceTaskId?: string; targetTaskId?: string; relationType?: string }>;
      }>('/flowsk.task.v1.TaskService/GetTask', {
        workspaceId,
        actorId,
        taskId,
      })
      .pipe(
        map((res) => ({
          task: mapTask(res.task),
          relations: (res.relations ?? []).map((r) => ({
            id: r.id ?? '',
            sourceTaskId: r.sourceTaskId ?? '',
            targetTaskId: r.targetTaskId ?? '',
            relationType: r.relationType ?? '',
          })),
        })),
      );
  }

  createTask(params: {
    workspaceId: string;
    actorId: string;
    projectId: string;
    title: string;
    description: string;
    acceptanceCriteria: string;
    kind: TaskKind;
    priority: TaskPriority;
    workflowStateId?: string;
    objectiveId?: string;
    gitBranch?: string;
  }): Observable<TaskModel> {
    const body: Record<string, unknown> = {
      workspaceId: params.workspaceId,
      actorId: params.actorId,
      projectId: params.projectId,
      title: params.title,
      description: params.description,
      acceptanceCriteria: params.acceptanceCriteria,
      kind: params.kind,
      priority: params.priority,
    };
    if (params.workflowStateId) {
      body['workflowStateId'] = params.workflowStateId;
    }
    if (params.objectiveId) {
      body['objectiveId'] = params.objectiveId;
    }
    const trimmedBranch = params.gitBranch?.trim() ?? '';
    if (trimmedBranch) {
      body['gitBranch'] = trimmedBranch;
    }
    return this.http
      .post<{ task?: RawTaskDto }>('/flowsk.task.v1.TaskService/CreateTask', body)
      .pipe(map((res) => mapTask(res.task)));
  }

  updateTask(params: {
    workspaceId: string;
    actorId: string;
    taskId: string;
    title?: string;
    description?: string;
    acceptanceCriteria?: string;
    kind?: TaskKind;
    priority?: TaskPriority;
    objectiveId?: string;
    clearObjective?: boolean;
    gitBranch?: string;
    clearGitBranch?: boolean;
    externalProvider?: string;
    externalUrl?: string;
    externalStatus?: string;
    acknowledgeExternalDrift?: boolean;
  }): Observable<TaskModel> {
    const body: Record<string, unknown> = {
      workspaceId: params.workspaceId,
      actorId: params.actorId,
      taskId: params.taskId,
    };
    if (params.title !== undefined) {
      body['title'] = params.title;
    }
    if (params.description !== undefined) {
      body['description'] = params.description;
    }
    if (params.acceptanceCriteria !== undefined) {
      body['acceptanceCriteria'] = params.acceptanceCriteria;
    }
    if (params.kind !== undefined) {
      body['kind'] = params.kind;
    }
    if (params.priority !== undefined) {
      body['priority'] = params.priority;
    }
    if (params.clearObjective) {
      body['clearObjective'] = true;
    } else if (params.objectiveId !== undefined) {
      body['objectiveId'] = params.objectiveId;
    }
    if (params.clearGitBranch || (params.gitBranch !== undefined && params.gitBranch.trim() === '')) {
      body['clearGitBranch'] = true;
    } else if (params.gitBranch !== undefined) {
      body['gitBranch'] = params.gitBranch.trim();
    }
    if (params.externalProvider !== undefined) {
      body['externalProvider'] = params.externalProvider;
    }
    if (params.externalUrl !== undefined) {
      body['externalUrl'] = params.externalUrl;
    }
    if (params.externalStatus !== undefined) {
      body['externalStatus'] = params.externalStatus;
    }
    if (params.acknowledgeExternalDrift !== undefined) {
      body['acknowledgeExternalDrift'] = params.acknowledgeExternalDrift;
    }
    return this.http
      .post<{ task?: RawTaskDto }>('/flowsk.task.v1.TaskService/UpdateTask', body)
      .pipe(map((res) => mapTask(res.task)));
  }

  transitionTaskState(params: {
    workspaceId: string;
    actorId: string;
    taskId: string;
    workflowStateId: string;
    resolutionNote?: string;
    releaseClaim?: boolean;
  }): Observable<TaskModel> {
    return this.http
      .post<{ task?: RawTaskDto }>('/flowsk.task.v1.TaskService/TransitionTaskState', {
        workspaceId: params.workspaceId,
        actorId: params.actorId,
        taskId: params.taskId,
        workflowStateId: params.workflowStateId,
        resolutionNote: params.resolutionNote ?? '',
        releaseClaim: Boolean(params.releaseClaim),
      })
      .pipe(map((res) => mapTask(res.task)));
  }

  claimTask(
    workspaceId: string,
    actorId: string,
    taskId: string,
    forceTakeover = false,
  ): Observable<TaskModel> {
    return this.http
      .post<{ task?: RawTaskDto }>('/flowsk.task.v1.TaskService/ClaimTask', {
        workspaceId,
        actorId,
        taskId,
        leaseTtlSeconds: 1800,
        forceTakeover: Boolean(forceTakeover),
      })
      .pipe(map((res) => mapTask(res.task)));
  }

  releaseTaskClaim(
    workspaceId: string,
    actorId: string,
    taskId: string,
    handoffNote: string,
    force = false,
  ): Observable<TaskModel> {
    return this.http
      .post<{ task?: RawTaskDto }>('/flowsk.task.v1.TaskService/ReleaseTaskClaim', {
        workspaceId,
        actorId,
        taskId,
        handoffNote,
        force: Boolean(force),
      })
      .pipe(map((res) => mapTask(res.task)));
  }

  listTaskComments(workspaceId: string, actorId: string, taskId: string): Observable<TaskCommentModel[]> {
    return this.http
      .post<{
        comments?: Array<{
          id?: string;
          taskId?: string;
          authorActorId?: string;
          kind?: string;
          body?: string;
          createdAt?: string;
        }>;
      }>('/flowsk.task.v1.TaskService/ListTaskComments', {
        workspaceId,
        actorId,
        taskId,
        pageSize: 100,
      })
      .pipe(
        map((res) =>
          (res.comments ?? []).map((c) => ({
            id: c.id ?? '',
            taskId: c.taskId ?? taskId,
            authorActorId: c.authorActorId ?? '',
            kind: c.kind ?? 'TASK_COMMENT_KIND_COMMENT',
            body: c.body ?? '',
            createdAt: c.createdAt ?? '',
          })),
        ),
      );
  }

  addTaskComment(
    workspaceId: string,
    actorId: string,
    taskId: string,
    kind: string,
    body: string,
  ): Observable<TaskCommentModel> {
    return this.http
      .post<{
        comment?: {
          id?: string;
          taskId?: string;
          authorActorId?: string;
          kind?: string;
          body?: string;
          createdAt?: string;
        };
      }>('/flowsk.task.v1.TaskService/AddTaskComment', {
        workspaceId,
        actorId,
        taskId,
        kind,
        body,
      })
      .pipe(
        map((res) => ({
          id: res.comment?.id ?? '',
          taskId: res.comment?.taskId ?? taskId,
          authorActorId: res.comment?.authorActorId ?? actorId,
          kind: res.comment?.kind ?? kind,
          body: res.comment?.body ?? body,
          createdAt: res.comment?.createdAt ?? new Date().toISOString(),
        })),
      );
  }

  getTaskMarkdown(
    workspaceId: string,
    actorId: string,
    taskId: string,
  ): Observable<{ markdown: string; hasMarkdownDoc: boolean }> {
    return this.http
      .post<{ markdown?: string; hasMarkdownDoc?: boolean }>('/flowsk.task.v1.TaskService/GetTaskMarkdown', {
        workspaceId,
        actorId,
        taskId,
      })
      .pipe(
        map((res) => ({
          markdown: res.markdown ?? '',
          hasMarkdownDoc: Boolean(res.hasMarkdownDoc),
        })),
      );
  }

  putTaskMarkdown(workspaceId: string, actorId: string, taskId: string, markdown: string): Observable<TaskModel> {
    return this.http
      .post<{ task?: RawTaskDto }>('/flowsk.task.v1.TaskService/PutTaskMarkdown', {
        workspaceId,
        actorId,
        taskId,
        markdown,
      })
      .pipe(map((res) => mapTask(res.task)));
  }

  deleteTaskMarkdown(workspaceId: string, actorId: string, taskId: string): Observable<TaskModel> {
    return this.http
      .post<{ task?: RawTaskDto }>('/flowsk.task.v1.TaskService/DeleteTaskMarkdown', {
        workspaceId,
        actorId,
        taskId,
      })
      .pipe(map((res) => mapTask(res.task)));
  }

  purgeArchivedTasks(workspaceId: string, actorId: string): Observable<PurgeArchivedResult> {
    return this.http
      .post<{
        deletedTaskCount?: number;
        deletedMarkdownCount?: number;
        deletedTaskKeys?: string[];
      }>('/flowsk.task.v1.TaskService/PurgeArchivedTasks', {
        workspaceId,
        actorId,
      })
      .pipe(
        map((res) => ({
          deletedTaskCount: res.deletedTaskCount ?? 0,
          deletedMarkdownCount: res.deletedMarkdownCount ?? 0,
          deletedTaskKeys: res.deletedTaskKeys ?? [],
        })),
      );
  }

  inspectOrphanResources(workspaceId: string, actorId: string): Observable<OrphanResourcesReport> {
    return this.http
      .post<{
        orphanTaskFilesCount?: number;
        missingTaskFilesCount?: number;
        orphanProjectFilesCount?: number;
        missingProjectFilesCount?: number;
        totalIssues?: number;
        issueSummaries?: string[];
      }>('/flowsk.task.v1.TaskService/InspectOrphanResources', {
        workspaceId,
        actorId,
      })
      .pipe(
        map((res) => ({
          orphanTaskFilesCount: res.orphanTaskFilesCount ?? 0,
          missingTaskFilesCount: res.missingTaskFilesCount ?? 0,
          orphanProjectFilesCount: res.orphanProjectFilesCount ?? 0,
          missingProjectFilesCount: res.missingProjectFilesCount ?? 0,
          totalIssues: res.totalIssues ?? 0,
          issueSummaries: res.issueSummaries ?? [],
        })),
      );
  }

  pruneOrphanResources(workspaceId: string, actorId: string, dryRun: boolean): Observable<PruneResourcesResult> {
    return this.http
      .post<{
        removedTaskFilesCount?: number;
        clearedTaskRefsCount?: number;
        removedProjectFilesCount?: number;
        clearedProjectRefsCount?: number;
        totalCleaned?: number;
        dryRun?: boolean;
        cleanedSummaries?: string[];
      }>('/flowsk.task.v1.TaskService/PruneOrphanResources', {
        workspaceId,
        actorId,
        dryRun,
      })
      .pipe(
        map((res) => ({
          removedTaskFilesCount: res.removedTaskFilesCount ?? 0,
          clearedTaskRefsCount: res.clearedTaskRefsCount ?? 0,
          removedProjectFilesCount: res.removedProjectFilesCount ?? 0,
          clearedProjectRefsCount: res.clearedProjectRefsCount ?? 0,
          totalCleaned: res.totalCleaned ?? 0,
          dryRun: Boolean(res.dryRun),
          cleanedSummaries: res.cleanedSummaries ?? [],
        })),
      );
  }

  listQuestions(
    workspaceId: string,
    actorId: string,
    projectId?: string | null,
  ): Observable<QuestionModel[]> {
    return collectPaginatedPages((pageToken) => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', workspaceId),
        actorId: requireUuid('actorId', actorId),
        pageSize: 200,
      };
      const optProjectId = optionalUuid('projectId', projectId);
      if (optProjectId) {
        body['projectId'] = optProjectId;
      }
      if (pageToken) {
        body['pageToken'] = pageToken;
      }
      return this.http
        .post<{ questions?: RawQuestionDto[]; nextPageToken?: string }>(
          '/flowsk.question.v1.QuestionService/ListQuestions',
          body,
        )
        .pipe(
          map((res) => ({
            items: (res.questions ?? []).map(mapQuestionDto),
            nextPageToken: res.nextPageToken ?? '',
          })),
        );
    });
  }

  createQuestion(params: {
    workspaceId: string;
    actorId: string;
    projectId: string;
    objectiveId?: string;
    taskId?: string;
    taskIds?: readonly string[];
    gitBranch?: string;
    title: string;
    context?: string;
    priorityRank?: number;
    answerMode?: QuestionAnswerMode;
    options?: readonly QuestionOptionModel[];
    allowCustomAnswer?: boolean;
    force?: boolean;
  }): Observable<QuestionModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
        actorId: requireUuid('actorId', params.actorId),
        projectId: requireUuid('projectId', params.projectId),
        title: params.title.trim(),
        context: params.context ?? '',
      };
      const optObjectiveId = optionalUuid('objectiveId', params.objectiveId);
      if (optObjectiveId) {
        body['objectiveId'] = optObjectiveId;
      }
      const trimmedBranch = params.gitBranch?.trim() ?? '';
      if (trimmedBranch) {
        body['gitBranch'] = trimmedBranch;
      }
      const normalizedTaskIds: string[] = [];
      const pushTaskId = (raw?: string): void => {
        const clean = optionalUuid('taskId', raw);
        if (clean && !normalizedTaskIds.includes(clean)) {
          normalizedTaskIds.push(clean);
        }
      };
      pushTaskId(params.taskId);
      for (const tid of params.taskIds ?? []) {
        pushTaskId(tid);
      }
      if (normalizedTaskIds.length > 0) {
        body['taskId'] = normalizedTaskIds[0];
        body['taskIds'] = normalizedTaskIds;
      }
      if (params.priorityRank !== undefined) {
        body['priorityRank'] = params.priorityRank;
      }
      if (params.answerMode) {
        body['answerMode'] = toQuestionAnswerModeEnum(params.answerMode);
      }
      if (params.options && params.options.length > 0) {
        body['options'] = params.options.map((opt) => ({
          id: opt.id.trim(),
          label: opt.label.trim(),
          description: opt.description.trim(),
          recommended: Boolean(opt.recommended),
        }));
      }
      if (params.allowCustomAnswer !== undefined) {
        body['allowCustomAnswer'] = Boolean(params.allowCustomAnswer);
      }
      if (params.force) {
        body['force'] = true;
      }
      return this.http
        .post<{ question?: RawQuestionDto }>(
          '/flowsk.question.v1.QuestionService/CreateQuestion',
          body,
        )
        .pipe(map((res) => mapQuestionDto(res.question)));
    });
  }

  updateQuestion(params: {
    workspaceId: string;
    actorId: string;
    questionId: string;
    title?: string;
    context?: string;
    priorityRank?: number;
    objectiveId?: string;
    clearObjective?: boolean;
    taskId?: string;
    clearTask?: boolean;
    taskIds?: readonly string[];
    replaceTaskIds?: boolean;
    addTaskIds?: readonly string[];
    removeTaskIds?: readonly string[];
    gitBranch?: string;
    clearGitBranch?: boolean;
    answerMode?: QuestionAnswerMode;
    options?: readonly QuestionOptionModel[];
    replaceOptions?: boolean;
    allowCustomAnswer?: boolean;
  }): Observable<QuestionModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
        actorId: requireUuid('actorId', params.actorId),
        questionId: requireUuid('questionId', params.questionId),
      };
      if (params.title !== undefined) {
        body['title'] = params.title.trim();
      }
      if (params.context !== undefined) {
        body['context'] = params.context;
      }
      if (params.priorityRank !== undefined) {
        body['priorityRank'] = params.priorityRank;
      }
      if (params.clearObjective) {
        body['clearObjective'] = true;
      } else {
        const optObjectiveId = optionalUuid('objectiveId', params.objectiveId);
        if (optObjectiveId) {
          body['objectiveId'] = optObjectiveId;
        }
      }
      if (params.clearTask) {
        body['clearTask'] = true;
      } else {
        const optTaskId = optionalUuid('taskId', params.taskId);
        if (optTaskId) {
          body['taskId'] = optTaskId;
        }
      }
      if (params.replaceTaskIds) {
        body['replaceTaskIds'] = true;
        body['taskIds'] = (params.taskIds ?? []).map((id) => requireUuid('taskId', id));
      }
      if (params.addTaskIds && params.addTaskIds.length > 0) {
        body['addTaskIds'] = params.addTaskIds.map((id) => requireUuid('taskId', id));
      }
      if (params.removeTaskIds && params.removeTaskIds.length > 0) {
        body['removeTaskIds'] = params.removeTaskIds.map((id) => requireUuid('taskId', id));
      }
      if (params.clearGitBranch || (params.gitBranch !== undefined && params.gitBranch.trim() === '')) {
        body['clearGitBranch'] = true;
      } else if (params.gitBranch !== undefined) {
        body['gitBranch'] = params.gitBranch.trim();
      }
      if (params.answerMode) {
        body['answerMode'] = toQuestionAnswerModeEnum(params.answerMode);
      }
      if (params.replaceOptions) {
        body['replaceOptions'] = true;
        body['options'] = (params.options ?? []).map((opt) => ({
          id: opt.id.trim(),
          label: opt.label.trim(),
          description: opt.description.trim(),
          recommended: Boolean(opt.recommended),
        }));
      }
      if (params.allowCustomAnswer !== undefined) {
        body['allowCustomAnswer'] = Boolean(params.allowCustomAnswer);
      }
      return this.http
        .post<{ question?: RawQuestionDto }>(
          '/flowsk.question.v1.QuestionService/UpdateQuestion',
          body,
        )
        .pipe(map((res) => mapQuestionDto(res.question)));
    });
  }

  answerQuestion(
    workspaceId: string,
    actorId: string,
    questionId: string,
    answer: string,
    selectedOptionIds?: readonly string[],
  ): Observable<QuestionModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', workspaceId),
        actorId: requireUuid('actorId', actorId),
        questionId: requireUuid('questionId', questionId),
        answer: (answer ?? '').trim(),
      };
      if (selectedOptionIds && selectedOptionIds.length > 0) {
        body['selectedOptionIds'] = [...selectedOptionIds];
      }
      return this.http
        .post<{ question?: RawQuestionDto }>(
          '/flowsk.question.v1.QuestionService/AnswerQuestion',
          body,
        )
        .pipe(map((res) => mapQuestionDto(res.question)));
    });
  }

  submitQuestion(
    workspaceId: string,
    actorId: string,
    questionId: string,
    note?: string,
  ): Observable<QuestionModel> {
    return defer(() =>
      this.http
        .post<{ question?: RawQuestionDto }>(
          '/flowsk.question.v1.QuestionService/SubmitQuestion',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            actorId: requireUuid('actorId', actorId),
            questionId: requireUuid('questionId', questionId),
            note: (note ?? '').trim(),
          },
        )
        .pipe(map((res) => mapQuestionDto(res.question))),
    );
  }

  reopenQuestion(
    workspaceId: string,
    actorId: string,
    questionId: string,
    note?: string,
  ): Observable<QuestionModel> {
    return defer(() =>
      this.http
        .post<{ question?: RawQuestionDto }>(
          '/flowsk.question.v1.QuestionService/ReopenQuestion',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            actorId: requireUuid('actorId', actorId),
            questionId: requireUuid('questionId', questionId),
            note: (note ?? '').trim(),
          },
        )
        .pipe(map((res) => mapQuestionDto(res.question))),
    );
  }

  dismissQuestion(
    workspaceId: string,
    actorId: string,
    questionId: string,
    reason?: string,
  ): Observable<QuestionModel> {
    return defer(() =>
      this.http
        .post<{ question?: RawQuestionDto }>(
          '/flowsk.question.v1.QuestionService/DismissQuestion',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            actorId: requireUuid('actorId', actorId),
            questionId: requireUuid('questionId', questionId),
            reason: (reason ?? '').trim(),
          },
        )
        .pipe(map((res) => mapQuestionDto(res.question))),
    );
  }

  deleteQuestion(workspaceId: string, actorId: string, questionId: string): Observable<string> {
    return defer(() =>
      this.http
        .post<{ deletedQuestionId?: string }>(
          '/flowsk.question.v1.QuestionService/DeleteQuestion',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            actorId: requireUuid('actorId', actorId),
            questionId: requireUuid('questionId', questionId),
          },
        )
        .pipe(map((res) => res.deletedQuestionId ?? questionId)),
    );
  }

  getTrackerConnection(
    workspaceId: string,
    provider: TrackerProvider = 'TRACKER_PROVIDER_CLICKUP',
    connectionId?: string,
  ): Observable<TrackerConnectionModel | null> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', workspaceId),
        provider,
      };
      const cid = optionalUuid('connectionId', connectionId);
      if (cid) {
        body['connectionId'] = cid;
      }
      return this.http
        .post<{ connection?: RawTrackerConnectionDto }>('/flowsk.tracker.v1.TrackerService/GetConnection', body)
        .pipe(map((res) => (res.connection ? mapTrackerConnection(res.connection) : null)));
    });
  }

  listTrackerConnections(workspaceId: string): Observable<TrackerConnectionModel[]> {
    return defer(() =>
      this.http
        .post<{ connections?: RawTrackerConnectionDto[] }>(
          '/flowsk.tracker.v1.TrackerService/ListConnections',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
          },
        )
        .pipe(map((res) => (res.connections ?? []).map(mapTrackerConnection))),
    );
  }

  upsertTrackerConnection(params: {
    workspaceId: string;
    connectionId?: string;
    createNew?: boolean;
    provider?: TrackerProvider;
    displayName: string;
    apiToken?: string;
    clearApiToken?: boolean;
    apiBaseUrl?: string;
    defaultTeamId?: string;
    defaultTeamName?: string;
    enabled: boolean;
    pollIntervalSeconds: number;
  }): Observable<TrackerConnectionModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
        provider: params.provider ?? 'TRACKER_PROVIDER_CLICKUP',
        displayName: params.displayName.trim(),
        apiToken: params.apiToken ?? '',
        clearApiToken: Boolean(params.clearApiToken),
        apiBaseUrl: params.apiBaseUrl?.trim() ?? '',
        defaultTeamId: params.defaultTeamId?.trim() ?? '',
        defaultTeamName: params.defaultTeamName?.trim() ?? '',
        enabled: Boolean(params.enabled),
        pollIntervalSeconds: Number(params.pollIntervalSeconds ?? 0),
        createNew: Boolean(params.createNew),
      };
      const cid = optionalUuid('connectionId', params.connectionId);
      if (cid) {
        body['connectionId'] = cid;
      }
      return this.http
        .post<{ connection?: RawTrackerConnectionDto }>(
          '/flowsk.tracker.v1.TrackerService/UpsertConnection',
          body,
        )
        .pipe(map((res) => mapTrackerConnection(res.connection)));
    });
  }

  deleteTrackerConnection(
    workspaceId: string,
    provider: TrackerProvider = 'TRACKER_PROVIDER_CLICKUP',
    connectionId?: string,
  ): Observable<boolean> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', workspaceId),
        provider,
      };
      const cid = optionalUuid('connectionId', connectionId);
      if (cid) {
        body['connectionId'] = cid;
      }
      return this.http
        .post<{ deleted?: boolean }>('/flowsk.tracker.v1.TrackerService/DeleteConnection', body)
        .pipe(map((res) => Boolean(res.deleted)));
    });
  }

  testTrackerConnection(params: {
    workspaceId: string;
    connectionId?: string;
    provider?: TrackerProvider;
    apiToken?: string;
    apiBaseUrl?: string;
  }): Observable<TrackerTestResultModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
        provider: params.provider ?? 'TRACKER_PROVIDER_CLICKUP',
        apiToken: params.apiToken ?? '',
        apiBaseUrl: params.apiBaseUrl?.trim() ?? '',
      };
      const cid = optionalUuid('connectionId', params.connectionId);
      if (cid) {
        body['connectionId'] = cid;
      }
      return this.http
        .post<{
          ok?: boolean;
          user?: RawTrackerUserDto;
          teams?: RawTrackerTeamDto[];
          connection?: RawTrackerConnectionDto;
        }>('/flowsk.tracker.v1.TrackerService/TestConnection', body)
        .pipe(
          map((res) => ({
            ok: Boolean(res.ok),
            user: mapTrackerUser(res.user),
            teams: (res.teams ?? []).map(mapTrackerTeam),
            connection: res.connection ? mapTrackerConnection(res.connection) : undefined,
          })),
        );
    });
  }

  discoverTrackerHierarchy(
    workspaceId: string,
    provider: TrackerProvider = 'TRACKER_PROVIDER_CLICKUP',
    teamId = '',
    connectionId?: string,
  ): Observable<TrackerHierarchyModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', workspaceId),
        provider,
        teamId: teamId.trim(),
      };
      const cid = optionalUuid('connectionId', connectionId);
      if (cid) {
        body['connectionId'] = cid;
      }
      return this.http
        .post<{ hierarchy?: RawTrackerHierarchyDto }>(
          '/flowsk.tracker.v1.TrackerService/DiscoverHierarchy',
          body,
        )
        .pipe(
          map((res) => ({
            user: mapTrackerUser(res.hierarchy?.user),
            teams: (res.hierarchy?.teams ?? []).map(mapTrackerTeam),
          })),
        );
    });
  }

  listTrackerBindings(
    workspaceId: string,
    projectId?: string,
  ): Observable<TrackerProjectBindingModel[]> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', workspaceId),
      };
      const pid = optionalUuid('projectId', projectId);
      if (pid) {
        body['projectId'] = pid;
      }
      return this.http
        .post<{ bindings?: RawTrackerBindingDto[] }>(
          '/flowsk.tracker.v1.TrackerService/ListProjectBindings',
          body,
        )
        .pipe(map((res) => (res.bindings ?? []).map(mapTrackerBinding)));
    });
  }

  upsertTrackerBinding(params: {
    workspaceId: string;
    bindingId?: string;
    connectionId?: string;
    projectId: string;
    provider?: TrackerProvider;
    scopeKind?: TrackerBindingScope;
    externalTeamId: string;
    externalSpaceId: string;
    externalSpaceName: string;
    externalFolderId?: string;
    externalFolderName?: string;
    externalListId: string;
    externalListName: string;
    syncDirection: TrackerSyncDirection;
    onlyAssignedToMe: boolean;
    includeClosed: boolean;
    autoArchiveUpstream?: boolean;
    statusMapping: TrackerStatusMappingModel;
    enabled: boolean;
  }): Observable<TrackerProjectBindingModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
        projectId: requireUuid('projectId', params.projectId),
        provider: params.provider ?? 'TRACKER_PROVIDER_CLICKUP',
        scopeKind: params.scopeKind ?? 'TRACKER_BINDING_SCOPE_LIST',
        externalTeamId: params.externalTeamId.trim(),
        externalSpaceId: params.externalSpaceId.trim(),
        externalSpaceName: params.externalSpaceName.trim(),
        externalFolderId: params.externalFolderId?.trim() ?? '',
        externalFolderName: params.externalFolderName?.trim() ?? '',
        externalListId: params.externalListId.trim(),
        externalListName: params.externalListName.trim(),
        syncDirection: params.syncDirection,
        onlyAssignedToMe: Boolean(params.onlyAssignedToMe),
        includeClosed: Boolean(params.includeClosed),
        statusMapping: {
          pullMap: params.statusMapping.pullMap,
          pushMap: params.statusMapping.pushMap,
        },
        enabled: Boolean(params.enabled),
      };
      if (params.autoArchiveUpstream !== undefined) {
        body['autoArchiveUpstream'] = Boolean(params.autoArchiveUpstream);
      }
      const bid = optionalUuid('bindingId', params.bindingId);
      if (bid) {
        body['bindingId'] = bid;
      }
      const cid = optionalUuid('connectionId', params.connectionId);
      if (cid) {
        body['connectionId'] = cid;
      }
      return this.http
        .post<{ binding?: RawTrackerBindingDto }>(
          '/flowsk.tracker.v1.TrackerService/UpsertProjectBinding',
          body,
        )
        .pipe(map((res) => mapTrackerBinding(res.binding)));
    });
  }

  deleteTrackerBinding(workspaceId: string, bindingId: string): Observable<boolean> {
    return defer(() =>
      this.http
        .post<{ deleted?: boolean }>('/flowsk.tracker.v1.TrackerService/DeleteProjectBinding', {
          workspaceId: requireUuid('workspaceId', workspaceId),
          bindingId: requireUuid('bindingId', bindingId),
        })
        .pipe(map((res) => Boolean(res.deleted))),
    );
  }

  triggerTrackerSync(params: {
    workspaceId: string;
    connectionId?: string;
    provider?: TrackerProvider;
    projectId?: string;
    bindingId?: string;
    dryRun?: boolean;
  }): Observable<TrackerSyncSummaryModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
        provider: params.provider ?? 'TRACKER_PROVIDER_CLICKUP',
        dryRun: Boolean(params.dryRun),
      };
      const cid = optionalUuid('connectionId', params.connectionId);
      if (cid) {
        body['connectionId'] = cid;
      }
      const pid = optionalUuid('projectId', params.projectId);
      if (pid) {
        body['projectId'] = pid;
      }
      const bid = optionalUuid('bindingId', params.bindingId);
      if (bid) {
        body['bindingId'] = bid;
      }
      return this.http
        .post<{ summary?: RawTrackerSyncSummaryDto }>(
          '/flowsk.tracker.v1.TrackerService/TriggerSync',
          body,
        )
        .pipe(map((res) => mapTrackerSyncSummary(res.summary)));
    });
  }

  publishQuestionComment(params: {
    workspaceId: string;
    questionId: string;
    connectionId?: string;
    externalTaskId?: string;
    commentBody?: string;
    notifyAll?: boolean;
  }): Observable<PublishQuestionCommentResultModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
        questionId: requireUuid('questionId', params.questionId),
        notifyAll: Boolean(params.notifyAll),
      };
      const cid = optionalUuid('connectionId', params.connectionId);
      if (cid) {
        body['connectionId'] = cid;
      }
      const extTaskId = params.externalTaskId?.trim();
      if (extTaskId) {
        body['externalTaskId'] = extTaskId;
      }
      if (params.commentBody !== undefined && params.commentBody.trim().length > 0) {
        body['commentBody'] = params.commentBody;
      }
      return this.http
        .post<{
          question?: RawQuestionDto;
          externalCommentId?: string;
          externalTaskId?: string;
          externalCommentUrl?: string;
        }>('/flowsk.tracker.v1.TrackerService/PublishQuestionComment', body)
        .pipe(
          map((res) => ({
            question: mapQuestionDto(res.question),
            externalCommentId: res.externalCommentId ?? '',
            externalTaskId: res.externalTaskId ?? '',
            externalCommentUrl: res.externalCommentUrl ?? '',
          })),
        );
    });
  }

  syncQuestionReplies(params: {
    workspaceId: string;
    projectId?: string;
    questionId?: string;
  }): Observable<SyncQuestionRepliesResultModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
      };
      const pid = optionalUuid('projectId', params.projectId);
      if (pid) {
        body['projectId'] = pid;
      }
      const qid = optionalUuid('questionId', params.questionId);
      if (qid) {
        body['questionId'] = qid;
      }
      return this.http
        .post<{
          checkedCount?: number;
          updatedCount?: number;
          newRepliesCount?: number;
          questions?: RawQuestionDto[];
        }>('/flowsk.tracker.v1.TrackerService/SyncQuestionReplies', body)
        .pipe(
          map((res) => ({
            checkedCount: Number(res.checkedCount ?? 0),
            updatedCount: Number(res.updatedCount ?? 0),
            newRepliesCount: Number(res.newRepliesCount ?? 0),
            questions: (res.questions ?? []).map(mapQuestionDto),
          })),
        );
    });
  }

  getProjectWebhookConfig(workspaceId: string, projectId: string): Observable<ProjectWebhookConfigModel> {
    return defer(() =>
      this.http
        .post<{ config?: RawProjectWebhookConfigDto }>(
          '/flowsk.webhook.v1.WebhookService/GetProjectWebhookConfig',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            projectId: requireUuid('projectId', projectId),
          },
        )
        .pipe(map((res) => mapWebhookConfig(res.config))),
    );
  }

  rotateProjectWebhookToken(workspaceId: string, projectId: string): Observable<ProjectWebhookConfigModel> {
    return defer(() =>
      this.http
        .post<{ config?: RawProjectWebhookConfigDto }>(
          '/flowsk.webhook.v1.WebhookService/RotateProjectWebhookToken',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            projectId: requireUuid('projectId', projectId),
          },
        )
        .pipe(map((res) => mapWebhookConfig(res.config))),
    );
  }

  listWebhookEventCatalog(workspaceId: string): Observable<WebhookEventDescriptorModel[]> {
    return defer(() =>
      this.http
        .post<{ events?: RawWebhookEventDescriptorDto[] }>(
          '/flowsk.webhook.v1.WebhookService/ListWebhookEventCatalog',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
          },
        )
        .pipe(map((res) => (res.events ?? []).map(mapWebhookEventDescriptor))),
    );
  }

  listWebhooks(workspaceId: string, projectId?: string): Observable<ProjectWebhookModel[]> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', workspaceId),
      };
      const pid = optionalUuid('projectId', projectId);
      if (pid) {
        body['projectId'] = pid;
      }
      return this.http
        .post<{ webhooks?: RawProjectWebhookDto[] }>(
          '/flowsk.webhook.v1.WebhookService/ListWebhooks',
          body,
        )
        .pipe(map((res) => (res.webhooks ?? []).map(mapProjectWebhook)));
    });
  }

  createWebhook(params: {
    workspaceId: string;
    projectId: string;
    name: string;
    targetUrl: string;
    events: readonly string[];
    enabled: boolean;
  }): Observable<{ webhook: ProjectWebhookModel; config: ProjectWebhookConfigModel }> {
    return defer(() =>
      this.http
        .post<{ webhook?: RawProjectWebhookDto; config?: RawProjectWebhookConfigDto }>(
          '/flowsk.webhook.v1.WebhookService/CreateWebhook',
          {
            workspaceId: requireUuid('workspaceId', params.workspaceId),
            projectId: requireUuid('projectId', params.projectId),
            name: params.name.trim(),
            targetUrl: params.targetUrl.trim(),
            events: [...params.events],
            enabled: Boolean(params.enabled),
          },
        )
        .pipe(
          map((res) => ({
            webhook: mapProjectWebhook(res.webhook),
            config: mapWebhookConfig(res.config),
          })),
        ),
    );
  }

  updateWebhook(params: {
    workspaceId: string;
    webhookId: string;
    name?: string;
    targetUrl?: string;
    events?: readonly string[];
    replaceEvents?: boolean;
    enabled?: boolean;
  }): Observable<ProjectWebhookModel> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', params.workspaceId),
        webhookId: requireUuid('webhookId', params.webhookId),
        replaceEvents: Boolean(params.replaceEvents),
      };
      if (params.name !== undefined) {
        body['name'] = params.name.trim();
      }
      if (params.targetUrl !== undefined) {
        body['targetUrl'] = params.targetUrl.trim();
      }
      if (params.replaceEvents) {
        body['events'] = [...(params.events ?? [])];
      }
      if (params.enabled !== undefined) {
        body['enabled'] = Boolean(params.enabled);
      }
      return this.http
        .post<{ webhook?: RawProjectWebhookDto }>(
          '/flowsk.webhook.v1.WebhookService/UpdateWebhook',
          body,
        )
        .pipe(map((res) => mapProjectWebhook(res.webhook)));
    });
  }

  deleteWebhook(workspaceId: string, webhookId: string): Observable<string> {
    return defer(() =>
      this.http
        .post<{ deletedWebhookId?: string }>(
          '/flowsk.webhook.v1.WebhookService/DeleteWebhook',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            webhookId: requireUuid('webhookId', webhookId),
          },
        )
        .pipe(map((res) => res.deletedWebhookId ?? webhookId)),
    );
  }

  testWebhook(workspaceId: string, webhookId: string): Observable<WebhookTestResultModel> {
    return defer(() =>
      this.http
        .post<{ delivery?: RawWebhookDeliveryDto; webhook?: RawProjectWebhookDto }>(
          '/flowsk.webhook.v1.WebhookService/TestWebhook',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            webhookId: requireUuid('webhookId', webhookId),
          },
        )
        .pipe(
          map((res) => ({
            delivery: mapWebhookDelivery(res.delivery),
            webhook: mapProjectWebhook(res.webhook),
          })),
        ),
    );
  }

  listWebhookDeliveries(
    workspaceId: string,
    projectId: string,
    webhookId?: string,
    limit = 30,
  ): Observable<WebhookDeliveryModel[]> {
    return defer(() => {
      const body: Record<string, unknown> = {
        workspaceId: requireUuid('workspaceId', workspaceId),
        projectId: requireUuid('projectId', projectId),
        limit: Math.min(Math.max(Math.trunc(limit), 1), 100),
      };
      const whId = optionalUuid('webhookId', webhookId);
      if (whId) {
        body['webhookId'] = whId;
      }
      return this.http
        .post<{ deliveries?: RawWebhookDeliveryDto[] }>(
          '/flowsk.webhook.v1.WebhookService/ListWebhookDeliveries',
          body,
        )
        .pipe(map((res) => (res.deliveries ?? []).map(mapWebhookDelivery)));
    });
  }

  retryWebhookDelivery(workspaceId: string, deliveryId: string): Observable<WebhookDeliveryModel> {
    return defer(() =>
      this.http
        .post<{ delivery?: RawWebhookDeliveryDto }>(
          '/flowsk.webhook.v1.WebhookService/RetryWebhookDelivery',
          {
            workspaceId: requireUuid('workspaceId', workspaceId),
            deliveryId: requireUuid('deliveryId', deliveryId),
          },
        )
        .pipe(map((res) => mapWebhookDelivery(res.delivery))),
    );
  }
}

interface RawProjectWebhookConfigDto {
  projectId?: string;
  workspaceId?: string;
  signingToken?: string;
  createdAt?: string;
  updatedAt?: string;
}

interface RawWebhookEventDescriptorDto {
  eventType?: string;
  category?: string;
  label?: string;
  description?: string;
  featured?: boolean;
}

interface RawProjectWebhookDto {
  id?: string;
  workspaceId?: string;
  projectId?: string;
  name?: string;
  targetUrl?: string;
  events?: string[];
  enabled?: boolean;
  lastDeliveryStatus?: string;
  lastHttpStatus?: number;
  lastDeliveredAt?: string;
  lastError?: string;
  createdAt?: string;
  updatedAt?: string;
}

interface RawWebhookDeliveryDto {
  id?: string;
  workspaceId?: string;
  projectId?: string;
  webhookId?: string;
  eventType?: string;
  resourceType?: string;
  resourceId?: string;
  targetUrl?: string;
  payloadJson?: string;
  status?: string;
  attemptCount?: number;
  maxAttempts?: number;
  nextAttemptAt?: string;
  httpStatus?: number;
  responseExcerpt?: string;
  errorMessage?: string;
  durationMs?: string | number;
  createdAt?: string;
  updatedAt?: string;
  deliveredAt?: string;
}

function mapWebhookConfig(raw?: RawProjectWebhookConfigDto): ProjectWebhookConfigModel {
  return {
    projectId: raw?.projectId ?? '',
    workspaceId: raw?.workspaceId ?? '',
    signingToken: raw?.signingToken ?? '',
    createdAt: raw?.createdAt ?? '',
    updatedAt: raw?.updatedAt ?? '',
  };
}

function mapWebhookEventDescriptor(raw?: RawWebhookEventDescriptorDto): WebhookEventDescriptorModel {
  return {
    eventType: raw?.eventType ?? '',
    category: raw?.category ?? 'project',
    label: raw?.label ?? raw?.eventType ?? '',
    description: raw?.description ?? '',
    featured: Boolean(raw?.featured),
  };
}

function mapProjectWebhook(raw?: RawProjectWebhookDto): ProjectWebhookModel {
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    projectId: raw?.projectId ?? '',
    name: raw?.name ?? '',
    targetUrl: raw?.targetUrl ?? '',
    events: [...(raw?.events ?? [])],
    enabled: Boolean(raw?.enabled),
    lastDeliveryStatus: raw?.lastDeliveryStatus ?? 'idle',
    lastHttpStatus: Number(raw?.lastHttpStatus ?? 0),
    lastDeliveredAt: raw?.lastDeliveredAt || undefined,
    lastError: raw?.lastError ?? '',
    createdAt: raw?.createdAt ?? '',
    updatedAt: raw?.updatedAt ?? '',
  };
}

function mapWebhookDelivery(raw?: RawWebhookDeliveryDto): WebhookDeliveryModel {
  const norm = (raw?.status ?? 'WEBHOOK_DELIVERY_STATUS_PENDING')
    .replace('WEBHOOK_DELIVERY_STATUS_', '')
    .toLowerCase();
  let status: WebhookDeliveryStatus = 'pending';
  if (norm === 'delivering') {
    status = 'delivering';
  } else if (norm === 'succeeded') {
    status = 'succeeded';
  } else if (norm === 'failed') {
    status = 'failed';
  }
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    projectId: raw?.projectId ?? '',
    webhookId: raw?.webhookId ?? '',
    eventType: raw?.eventType ?? '',
    resourceType: raw?.resourceType ?? '',
    resourceId: raw?.resourceId ?? '',
    targetUrl: raw?.targetUrl ?? '',
    payloadJson: raw?.payloadJson ?? '',
    status,
    attemptCount: Number(raw?.attemptCount ?? 0),
    maxAttempts: Number(raw?.maxAttempts ?? 4),
    nextAttemptAt: raw?.nextAttemptAt || undefined,
    httpStatus: Number(raw?.httpStatus ?? 0),
    responseExcerpt: raw?.responseExcerpt ?? '',
    errorMessage: raw?.errorMessage ?? '',
    durationMs: Number(raw?.durationMs ?? 0),
    createdAt: raw?.createdAt ?? '',
    updatedAt: raw?.updatedAt ?? '',
    deliveredAt: raw?.deliveredAt || undefined,
  };
}

function mapWorkspace(raw?: RawWorkspaceDto): WorkspaceModel {
  return {
    id: raw?.id ?? '',
    slug: raw?.slug ?? 'default',
    name: raw?.name ?? 'Default Workspace',
    description: raw?.description ?? '',
  };
}

function mapActor(raw?: RawActorDto): ActorModel {
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    handle: raw?.handle ?? 'operator',
    displayName: raw?.displayName ?? raw?.handle ?? 'Operator',
    kind: raw?.kind ?? 'ACTOR_KIND_HUMAN',
  };
}

function mapProject(raw?: RawProjectDto): ProjectModel {
  const statusRaw = (raw?.status ?? 'PROJECT_STATUS_ACTIVE').replace('PROJECT_STATUS_', '').toLowerCase();
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    keyPrefix: raw?.keyPrefix ?? 'PRJ',
    slug: raw?.slug ?? '',
    name: raw?.name ?? 'Untitled Project',
    description: raw?.description ?? '',
    status: statusRaw || 'active',
    issueCounter: Number(raw?.issueCounter ?? 0),
    hasMarkdownDoc: Boolean(raw?.hasMarkdownDoc),
    updatedAt: raw?.updatedAt ?? '',
  };
}

function mapProjectBinding(raw?: RawProjectBindingDto): ProjectBindingModel {
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    parentProjectId: raw?.parentProjectId ?? '',
    childProjectId: raw?.childProjectId ?? '',
    scopeSubpath: raw?.scopeSubpath ?? '',
  };
}

function mapWorkflowState(raw?: RawWorkflowStateDto): WorkflowStateModel {
  const name = raw?.name ?? 'Todo';
  const cat = raw?.category ?? '';
  return {
    id: raw?.id ?? '',
    projectId: raw?.projectId ?? '',
    name,
    statusKey: inferTaskStatus(name, cat, ''),
    category: cat,
    colorHex: raw?.colorHex ?? '#64748B',
    position: Number(raw?.position ?? 0),
    isDefault: Boolean(raw?.isDefault),
  };
}

function toObjectiveKindEnum(kind: ObjectiveKind): string {
  switch (kind) {
    case 'milestone':
      return 'OBJECTIVE_KIND_MILESTONE';
    case 'cycle':
      return 'OBJECTIVE_KIND_CYCLE';
    default:
      return 'OBJECTIVE_KIND_GOAL';
  }
}

function toObjectiveStatusEnum(status: ObjectiveStatus): string {
  switch (status) {
    case 'planned':
      return 'OBJECTIVE_STATUS_PLANNED';
    case 'at_risk':
      return 'OBJECTIVE_STATUS_AT_RISK';
    case 'achieved':
      return 'OBJECTIVE_STATUS_ACHIEVED';
    case 'dropped':
      return 'OBJECTIVE_STATUS_DROPPED';
    default:
      return 'OBJECTIVE_STATUS_ACTIVE';
  }
}

function toProtoTimestampIso(dateInput?: string): string | undefined {
  const trimmed = (dateInput ?? '').trim();
  if (!trimmed) {
    return undefined;
  }
  if (/^\d{4}-\d{2}-\d{2}$/.test(trimmed)) {
    return `${trimmed}T00:00:00Z`;
  }
  const parsed = new Date(trimmed);
  return Number.isNaN(parsed.getTime()) ? undefined : parsed.toISOString();
}

function mapObjective(raw?: RawObjectiveDto): ObjectiveModel {
  const kindRaw = (raw?.kind ?? '').toUpperCase();
  const kind: ObjectiveKind = kindRaw.includes('MILESTONE')
    ? 'milestone'
    : kindRaw.includes('CYCLE')
      ? 'cycle'
      : 'goal';
  const statusNorm = (raw?.status ?? 'OBJECTIVE_STATUS_ACTIVE').replace('OBJECTIVE_STATUS_', '').toLowerCase();
  let status: ObjectiveStatus = 'active';
  switch (statusNorm) {
    case 'planned':
    case 'draft':
      status = 'planned';
      break;
    case 'at_risk':
      status = 'at_risk';
      break;
    case 'achieved':
      status = 'achieved';
      break;
    case 'dropped':
      status = 'dropped';
      break;
    default:
      status = 'active';
      break;
  }
  const criteria = (raw?.successCriteria ?? '')
    .split('\n')
    .map((line) => line.trim())
    .filter((line) => line.length > 0);
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    projectId: raw?.projectId ?? '',
    kind,
    status,
    title: raw?.title ?? '',
    description: raw?.description ?? '',
    successCriteria: criteria,
    gitBranch: (raw?.gitBranch ?? '').trim(),
    targetDate: raw?.targetDate,
    closedAt: raw?.closedAt,
    updatedAt: raw?.updatedAt,
  };
}

function mapTask(raw?: RawTaskDto): TaskModel {
  const priority = raw?.priority ?? 'TASK_PRIORITY_MEDIUM';
  const status = inferTaskStatus(raw?.status ?? '', raw?.stateCategory ?? '', raw?.status ?? '');
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    projectId: raw?.projectId ?? '',
    identifier: raw?.identifier ?? 'TSK-0',
    externalId: raw?.externalId ?? '',
    sequenceNumber: Number(raw?.sequenceNumber ?? 0),
    kind: raw?.kind ?? 'TASK_KIND_TASK',
    priority,
    priorityRank: priorityOrder(priority),
    workflowStateId: raw?.workflowStateId ?? '',
    status,
    title: raw?.title ?? '',
    description: raw?.description ?? '',
    acceptanceCriteria: raw?.acceptanceCriteria ?? '',
    objectiveId: raw?.objectiveId,
    parentTaskId: raw?.parentTaskId,
    gitBranch: (raw?.gitBranch ?? '').trim(),
    assigneeActorId: raw?.assigneeActorId,
    claimedByActorId: raw?.claimedByActorId,
    claimExpiresAt: raw?.claimExpiresAt,
    labelIds: raw?.labelIds ?? [],
    tags: raw?.tags ?? [],
    hasMarkdownDoc: Boolean(raw?.hasMarkdownDoc),
    createdAt: raw?.createdAt ?? '',
    updatedAt: raw?.updatedAt ?? '',
    completedAt: raw?.completedAt,
    lastSignalAt: raw?.lastSignalAt,
    externalProvider: raw?.externalProvider || undefined,
    externalUrl: raw?.externalUrl || undefined,
    externalStatus: raw?.externalStatus || undefined,
    externalUpdatedAt: raw?.externalUpdatedAt || undefined,
    lastSyncedAt: raw?.lastSyncedAt || undefined,
    externalContentHash: raw?.externalContentHash || undefined,
    externalUpstreamDrifted: Boolean(raw?.externalUpstreamDrifted),
  };
}

function toQuestionAnswerModeEnum(mode?: QuestionAnswerMode): string {
  switch (mode) {
    case 'single_select':
      return 'QUESTION_ANSWER_MODE_SINGLE_SELECT';
    case 'multi_select':
      return 'QUESTION_ANSWER_MODE_MULTI_SELECT';
    default:
      return 'QUESTION_ANSWER_MODE_TEXT';
  }
}

export function mapQuestionDto(raw?: RawQuestionDto): QuestionModel {
  const statusNorm = (raw?.status ?? 'QUESTION_STATUS_OPEN')
    .replace('QUESTION_STATUS_', '')
    .toLowerCase();
  let status: QuestionStatus = 'open';
  if (statusNorm === 'submitted') {
    status = 'submitted';
  } else if (statusNorm === 'answered') {
    status = 'answered';
  } else if (statusNorm === 'dismissed') {
    status = 'dismissed';
  }
  const modeNorm = (raw?.answerMode ?? 'QUESTION_ANSWER_MODE_TEXT')
    .replace('QUESTION_ANSWER_MODE_', '')
    .toLowerCase();
  let answerMode: QuestionAnswerMode = 'text';
  if (modeNorm === 'single_select') {
    answerMode = 'single_select';
  } else if (modeNorm === 'multi_select') {
    answerMode = 'multi_select';
  }
  const taskIds: string[] = [];
  for (const tid of raw?.taskIds ?? []) {
    if (tid && !taskIds.includes(tid)) {
      taskIds.push(tid);
    }
  }
  if (taskIds.length === 0 && raw?.taskId) {
    taskIds.push(raw.taskId);
  }
  const options: QuestionOptionModel[] = (raw?.options ?? [])
    .filter((opt): opt is RawQuestionOptionDto => Boolean(opt && (opt.label ?? '').trim().length > 0))
    .map((opt) => ({
      id: (opt.id ?? '').trim(),
      label: (opt.label ?? '').trim(),
      description: (opt.description ?? '').trim(),
      recommended: Boolean(opt.recommended),
    }));
  const rankNum = Number(raw?.priorityRank ?? 0);
  const priorityRank = Number.isFinite(rankNum) ? Math.min(Math.max(Math.trunc(rankNum), 0), 4) : 0;
  const externalReplies: QuestionExternalReplyModel[] = (raw?.externalReplies ?? [])
    .filter((r): r is RawQuestionExternalReplyDto => Boolean(r))
    .map((r) => ({
      id: (r.id ?? '').trim(),
      authorId: (r.authorId ?? '').trim(),
      authorName: (r.authorName ?? '').trim(),
      body: r.body ?? '',
      createdAt: r.createdAt || undefined,
      isSelf: Boolean(r.isSelf),
    }));

  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    projectId: raw?.projectId ?? '',
    objectiveId: raw?.objectiveId || undefined,
    taskId: taskIds[0] || undefined,
    taskIds,
    gitBranch: (raw?.gitBranch ?? '').trim(),
    identifier: raw?.identifier ?? 'PRJ-Q0',
    sequenceNumber: Number(raw?.sequenceNumber ?? 0),
    title: raw?.title ?? '',
    context: raw?.context ?? '',
    status,
    priorityRank,
    answerMode,
    options,
    allowCustomAnswer: answerMode === 'text' ? true : Boolean(raw?.allowCustomAnswer),
    selectedOptionIds: [...(raw?.selectedOptionIds ?? [])],
    answer: raw?.answer ?? '',
    submittedAt: raw?.submittedAt || undefined,
    submittedNote: raw?.submittedNote ?? '',
    externalProvider: raw?.externalProvider || undefined,
    externalTaskId: raw?.externalTaskId || undefined,
    externalCommentId: raw?.externalCommentId || undefined,
    externalCommentUrl: raw?.externalCommentUrl || undefined,
    externalReplies,
    externalLastSyncedAt: raw?.externalLastSyncedAt || undefined,
    askedByActorId: raw?.askedByActorId ?? '',
    answeredByActorId: raw?.answeredByActorId || undefined,
    answeredAt: raw?.answeredAt || undefined,
    createdAt: raw?.createdAt ?? '',
    updatedAt: raw?.updatedAt ?? '',
  };
}

const UUID_PATTERN = /^[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}$/i;

function requireUuid(fieldName: string, value: string): string {
  const trimmed = value.trim();
  if (!UUID_PATTERN.test(trimmed)) {
    throw new Error(`${fieldName} must be a valid non-empty UUID.`);
  }
  return trimmed;
}

function optionalUuid(fieldName: string, value?: string | null): string | undefined {
  const trimmed = (value ?? '').trim();
  if (!trimmed) {
    return undefined;
  }
  if (!UUID_PATTERN.test(trimmed)) {
    throw new Error(`${fieldName} must be a valid UUID.`);
  }
  return trimmed;
}

const MAX_PAGINATED_PAGES = 10;

function collectPaginatedPages<TItem>(
  fetchPage: (pageToken: string) => Observable<{ items: TItem[]; nextPageToken: string }>,
): Observable<TItem[]> {
  return defer(() => {
    const seenTokens = new Set<string>();
    return fetchPage('').pipe(
      expand((page, pageIndex) => {
        const nextToken = page.nextPageToken.trim();
        if (!nextToken || pageIndex + 1 >= MAX_PAGINATED_PAGES || seenTokens.has(nextToken)) {
          return EMPTY;
        }
        seenTokens.add(nextToken);
        return fetchPage(nextToken);
      }),
      reduce((acc, page) => {
        acc.push(...page.items);
        return acc;
      }, [] as TItem[]),
    );
  });
}

function priorityOrder(p: TaskPriority): number {
  switch (p) {
    case 'TASK_PRIORITY_URGENT':
      return 1;
    case 'TASK_PRIORITY_HIGH':
      return 2;
    case 'TASK_PRIORITY_MEDIUM':
      return 3;
    case 'TASK_PRIORITY_LOW':
      return 4;
    case 'TASK_PRIORITY_NONE':
      return 5;
    default:
      return 3;
  }
}

function inferTaskStatus(nameOrStatus: string, category: string, explicitStatus: string): TaskStatus {
  const norm = (explicitStatus || nameOrStatus).trim().toLowerCase().replace(/[\s-]+/g, '_');
  switch (norm) {
    case 'backlog':
    case 'triage':
      return 'backlog';
    case 'ready':
    case 'todo':
    case 'unstarted':
      return 'ready';
    case 'in_progress':
    case 'started':
      return 'in_progress';
    case 'in_review':
    case 'review':
      return 'in_review';
    case 'blocked':
      return 'blocked';
    case 'done':
    case 'completed':
      return 'done';
    case 'cancelled':
    case 'canceled':
      return 'cancelled';
    case 'archived':
      return 'archived';
  }
  const cat = category.toUpperCase();
  if (cat.includes('ARCHIVED')) return 'archived';
  if (cat.includes('BACKLOG') || cat.includes('TRIAGE')) return 'backlog';
  if (cat.includes('UNSTARTED')) return 'ready';
  if (cat.includes('STARTED')) return 'in_progress';
  if (cat.includes('COMPLETED')) return 'done';
  if (cat.includes('CANCELED')) return 'cancelled';
  return 'ready';
}

interface RawTrackerConnectionDto {
  id?: string;
  workspaceId?: string;
  provider?: TrackerProvider;
  displayName?: string;
  hasApiToken?: boolean;
  apiTokenHint?: string;
  apiBaseUrl?: string;
  defaultTeamId?: string;
  defaultTeamName?: string;
  enabled?: boolean;
  pollIntervalSeconds?: number;
  lastTestedAt?: string;
  lastError?: string;
  createdAt?: string;
  updatedAt?: string;
}

interface RawTrackerSyncItemOutcomeDto {
  taskKey?: string;
  externalId?: string;
  externalUrl?: string;
  title?: string;
  action?: string;
  reason?: string;
}

interface RawTrackerSyncSummaryDto {
  bindingId?: string;
  projectId?: string;
  provider?: TrackerProvider;
  dryRun?: boolean;
  fetched?: number;
  created?: number;
  updated?: number;
  pushed?: number;
  drifted?: number;
  skipped?: number;
  errors?: number;
  questionRepliesSynced?: number;
  archived?: number;
  startedAt?: string;
  completedAt?: string;
  items?: RawTrackerSyncItemOutcomeDto[];
}

interface RawTrackerBindingDto {
  id?: string;
  workspaceId?: string;
  projectId?: string;
  connectionId?: string;
  provider?: TrackerProvider;
  scopeKind?: TrackerBindingScope;
  externalTeamId?: string;
  externalSpaceId?: string;
  externalSpaceName?: string;
  externalFolderId?: string;
  externalFolderName?: string;
  externalListId?: string;
  externalListName?: string;
  syncDirection?: TrackerSyncDirection;
  onlyAssignedToMe?: boolean;
  includeClosed?: boolean;
  autoArchiveUpstream?: boolean;
  statusMapping?: {
    pullMap?: Record<string, string>;
    pushMap?: Record<string, string>;
  };
  lastCursorMs?: string | number;
  lastSyncedAt?: string;
  lastSyncStatus?: TrackerSyncStatus;
  lastSyncSummary?: RawTrackerSyncSummaryDto;
  lastSyncError?: string;
  enabled?: boolean;
  createdAt?: string;
  updatedAt?: string;
}

interface RawTrackerUserDto {
  id?: string;
  username?: string;
  email?: string;
  color?: string;
}

interface RawTrackerListDto {
  id?: string;
  name?: string;
  statuses?: Array<{
    name?: string;
    type?: string;
    color?: string;
    orderIndex?: number;
  }>;
}

interface RawTrackerTeamDto {
  id?: string;
  name?: string;
  color?: string;
  spaces?: Array<{
    id?: string;
    name?: string;
    folders?: Array<{
      id?: string;
      name?: string;
      lists?: RawTrackerListDto[];
    }>;
    folderlessLists?: RawTrackerListDto[];
  }>;
}

interface RawTrackerHierarchyDto {
  user?: RawTrackerUserDto;
  teams?: RawTrackerTeamDto[];
}

function mapTrackerConnection(raw?: RawTrackerConnectionDto): TrackerConnectionModel {
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    provider: raw?.provider ?? 'TRACKER_PROVIDER_CLICKUP',
    displayName: raw?.displayName ?? 'ClickUp',
    hasApiToken: Boolean(raw?.hasApiToken),
    apiTokenHint: raw?.apiTokenHint ?? '',
    apiBaseUrl: raw?.apiBaseUrl ?? '',
    defaultTeamId: raw?.defaultTeamId ?? '',
    defaultTeamName: raw?.defaultTeamName ?? '',
    enabled: Boolean(raw?.enabled),
    pollIntervalSeconds: Number(raw?.pollIntervalSeconds ?? 0),
    lastTestedAt: raw?.lastTestedAt || undefined,
    lastError: raw?.lastError ?? '',
    createdAt: raw?.createdAt ?? '',
    updatedAt: raw?.updatedAt ?? '',
  };
}

function mapTrackerSyncOutcome(raw?: RawTrackerSyncItemOutcomeDto): TrackerSyncItemOutcomeModel {
  return {
    taskKey: raw?.taskKey ?? '',
    externalId: raw?.externalId ?? '',
    externalUrl: raw?.externalUrl ?? '',
    title: raw?.title ?? '',
    action: raw?.action ?? '',
    reason: raw?.reason ?? '',
  };
}

function mapTrackerSyncSummary(raw?: RawTrackerSyncSummaryDto): TrackerSyncSummaryModel {
  return {
    bindingId: raw?.bindingId ?? '',
    projectId: raw?.projectId ?? '',
    provider: raw?.provider ?? 'TRACKER_PROVIDER_CLICKUP',
    dryRun: Boolean(raw?.dryRun),
    fetched: Number(raw?.fetched ?? 0),
    created: Number(raw?.created ?? 0),
    updated: Number(raw?.updated ?? 0),
    pushed: Number(raw?.pushed ?? 0),
    drifted: Number(raw?.drifted ?? 0),
    skipped: Number(raw?.skipped ?? 0),
    errors: Number(raw?.errors ?? 0),
    questionRepliesSynced: Number(raw?.questionRepliesSynced ?? 0),
    archived: Number(raw?.archived ?? 0),
    startedAt: raw?.startedAt ?? '',
    completedAt: raw?.completedAt ?? '',
    items: (raw?.items ?? []).map(mapTrackerSyncOutcome),
  };
}

function mapTrackerBinding(raw?: RawTrackerBindingDto): TrackerProjectBindingModel {
  return {
    id: raw?.id ?? '',
    workspaceId: raw?.workspaceId ?? '',
    projectId: raw?.projectId ?? '',
    connectionId: raw?.connectionId ?? '',
    provider: raw?.provider ?? 'TRACKER_PROVIDER_CLICKUP',
    scopeKind:
      raw?.scopeKind === 'TRACKER_BINDING_SCOPE_FOLDER'
        ? 'TRACKER_BINDING_SCOPE_FOLDER'
        : 'TRACKER_BINDING_SCOPE_LIST',
    externalTeamId: raw?.externalTeamId ?? '',
    externalSpaceId: raw?.externalSpaceId ?? '',
    externalSpaceName: raw?.externalSpaceName ?? '',
    externalFolderId: raw?.externalFolderId ?? '',
    externalFolderName: raw?.externalFolderName ?? '',
    externalListId: raw?.externalListId ?? '',
    externalListName: raw?.externalListName ?? '',
    syncDirection: raw?.syncDirection ?? 'TRACKER_SYNC_DIRECTION_PULL_ONLY',
    onlyAssignedToMe: Boolean(raw?.onlyAssignedToMe),
    includeClosed: Boolean(raw?.includeClosed),
    autoArchiveUpstream: Boolean(raw?.autoArchiveUpstream),
    statusMapping: {
      pullMap: { ...(raw?.statusMapping?.pullMap ?? {}) },
      pushMap: { ...(raw?.statusMapping?.pushMap ?? {}) },
    },
    lastCursorMs: Number(raw?.lastCursorMs ?? 0),
    lastSyncedAt: raw?.lastSyncedAt || undefined,
    lastSyncStatus: raw?.lastSyncStatus ?? 'TRACKER_SYNC_STATUS_IDLE',
    lastSyncSummary: raw?.lastSyncSummary ? mapTrackerSyncSummary(raw.lastSyncSummary) : undefined,
    lastSyncError: raw?.lastSyncError ?? '',
    enabled: Boolean(raw?.enabled),
    createdAt: raw?.createdAt ?? '',
    updatedAt: raw?.updatedAt ?? '',
  };
}

function mapTrackerUser(raw?: RawTrackerUserDto) {
  return {
    id: raw?.id ?? '',
    username: raw?.username ?? '',
    email: raw?.email ?? '',
    color: raw?.color ?? '',
  };
}

function mapTrackerList(raw?: RawTrackerListDto) {
  return {
    id: raw?.id ?? '',
    name: raw?.name ?? '',
    statuses: (raw?.statuses ?? []).map((st) => ({
      name: st.name ?? '',
      type: st.type ?? '',
      color: st.color ?? '',
      orderIndex: Number(st.orderIndex ?? 0),
    })),
  };
}

function mapTrackerTeam(raw?: RawTrackerTeamDto): TrackerExternalTeamModel {
  return {
    id: raw?.id ?? '',
    name: raw?.name ?? '',
    color: raw?.color ?? '',
    spaces: (raw?.spaces ?? []).map((sp) => ({
      id: sp.id ?? '',
      name: sp.name ?? '',
      folders: (sp.folders ?? []).map((f) => ({
        id: f.id ?? '',
        name: f.name ?? '',
        lists: (f.lists ?? []).map(mapTrackerList),
      })),
      folderlessLists: (sp.folderlessLists ?? []).map(mapTrackerList),
    })),
  };
}
