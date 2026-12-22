import { isPlatformBrowser } from '@angular/common';
import {
  ChangeDetectionStrategy,
  Component,
  PLATFORM_ID,
  computed,
  effect,
  inject,
  signal,
  untracked,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  CANONICAL_STATUS_COLUMNS,
  QuestionModel,
  TaskKind,
  TaskModel,
  TaskPriority,
  TaskRelationModel,
  TaskStatus,
  formatStatusLabel,
  isObjectiveOpen,
  isSafeHttpUrl,
  questionPrioritySortOrder,
} from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';
import { EntityOpenQuestionsSummary, LinkedQuestionEntry } from '../../core/utils/question-dependencies';
import { MarkdownViewerComponent } from '../markdown-viewer/markdown-viewer.component';
import { QuestionCardComponent } from '../question-card/question-card.component';

interface ResolvedTaskRelationView {
  readonly id: string;
  readonly directionLabel: string;
  readonly isBlocker: boolean;
  readonly otherTaskId: string;
  readonly otherIdentifier: string;
  readonly otherTitle: string;
  readonly otherStatusLabel: string;
}

/**
 * Slide-over task inspector drawer with dirty-draft protection against background SSE
 * updates, project-scoped objective selection, lease ownership & takeover controls,
 * task relation links, Markdown spec editor, and actor-attributed timeline comments.
 */
@Component({
  selector: 'app-task-drawer',
  standalone: true,
  imports: [FormsModule, MarkdownViewerComponent, QuestionCardComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (store.selectedTask(); as task) {
      <div
        class="fixed inset-0 z-40 bg-black/35 backdrop-blur-[1px] flex justify-end"
        (click)="store.closeTaskInspector()"
      >
        <aside
          (click)="$event.stopPropagation()"
          class="w-full max-w-2xl h-full bg-white dark:bg-zinc-950 border-l border-zinc-200 dark:border-zinc-800 shadow-2xl flex flex-col"
        >
          <!-- Header -->
          <div class="px-5 py-3.5 border-b border-zinc-200 dark:border-zinc-800 flex items-center justify-between gap-3">
            <div class="flex items-center gap-2 min-w-0 flex-wrap">
              <span class="font-mono text-xs px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-700 dark:text-zinc-300">
                {{ task.identifier }}
              </span>
              @if (store.effectiveTaskBranch(task); as effBranch) {
                <span
                  class="inline-flex items-center gap-1 text-[11px] font-mono px-2 py-0.5 rounded border max-w-[200px]"
                  [class]="
                    task.gitBranch
                      ? 'border-indigo-500/35 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300'
                      : 'border-dashed border-indigo-500/30 bg-indigo-500/5 text-indigo-600/85 dark:text-indigo-300/85'
                  "
                  [title]="task.gitBranch ? 'Git branch: ' + effBranch : 'Inherited from goal: ' + effBranch"
                >
                  <svg class="w-3 h-3 shrink-0" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                    <line x1="6" y1="3" x2="6" y2="15" />
                    <circle cx="18" cy="6" r="3" />
                    <circle cx="6" cy="18" r="3" />
                    <path d="M18 9a9 9 0 0 1-9 9" />
                  </svg>
                  <span class="truncate">{{ effBranch }}</span>
                </span>
              }
              @if (task.externalId) {
                @if (isSafeHttpUrl(task.externalUrl)) {
                  <a
                    [href]="task.externalUrl"
                    target="_blank"
                    rel="noopener noreferrer"
                    [title]="'Open in ' + (task.externalProvider || 'external tracker')"
                    class="text-[11px] font-mono px-2 py-0.5 rounded bg-indigo-500/10 text-indigo-600 dark:text-indigo-300 border border-indigo-500/30 hover:bg-indigo-500/20 transition-colors"
                  >
                    {{ task.externalId }} ↗
                  </a>
                } @else {
                  <span class="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-600 dark:text-zinc-400">
                    {{ task.externalId }}
                  </span>
                }
              }
              @if (task.hasMarkdownDoc) {
                <button
                  type="button"
                  (click)="openMarkdownPreview()"
                  title="Open rendered Task .md document"
                  class="text-[11px] font-mono px-1.5 py-0.5 rounded bg-sky-500/10 text-sky-600 dark:text-sky-300 border border-sky-500/30 hover:bg-sky-500/20 transition-colors cursor-pointer"
                >
                  ~/.flowsk/tasks .md
                </button>
              }
              @if (store.isTaskGlowing(task)) {
                <span
                  class="text-[11px] font-mono px-2 py-0.5 rounded bg-emerald-500/15 text-emerald-700 dark:text-emerald-300 border border-emerald-500/40 flex items-center gap-1.5"
                  [title]="'Agent/CLI/MCP signal received ' + store.taskSignalAgeLabel(task)"
                >
                  <span class="relative flex h-2 w-2 shrink-0">
                    <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-emerald-400 opacity-75"></span>
                    <span class="relative inline-flex rounded-full h-2 w-2 bg-emerald-500"></span>
                  </span>
                  <span>Signal · {{ store.taskSignalAgeLabel(task) }}</span>
                </span>
              }
              @if (store.activeClaimHolderId(task); as holderId) {
                <span
                  class="text-[11px] font-mono px-2 py-0.5 rounded bg-emerald-500/10 text-emerald-700 dark:text-emerald-300 border border-emerald-500/30 flex items-center gap-1.5"
                >
                  <span class="w-1.5 h-1.5 rounded-full bg-emerald-400 animate-pulse"></span>
                  <span>@{{ actorHandle(holderId) }}</span>
                </span>
              }
              @if (taskQuestionsSummary().totalUnresolvedCount > 0) {
                <button
                  type="button"
                  (click)="activeTab.set('questions')"
                  class="inline-flex items-center gap-1.5 text-[11px] font-mono font-semibold px-2 py-0.5 rounded-full bg-amber-500/15 text-amber-700 dark:text-amber-300 border border-amber-500/45 hover:bg-amber-500/25 transition-colors"
                  [title]="drawerQuestionTooltip()"
                >
                  <span class="relative flex h-1.5 w-1.5 shrink-0">
                    <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                    <span class="relative inline-flex rounded-full h-1.5 w-1.5 bg-amber-500"></span>
                  </span>
                  <span>? {{ taskQuestionsSummary().totalUnresolvedCount }} open</span>
                </button>
              }
            </div>

            <div class="flex items-center gap-2 shrink-0">
              @if (store.activeClaimHolderId(task); as holderId) {
                @if (holderId === store.actorId()) {
                  <button
                    type="button"
                    (click)="releaseOwnLease(task.id)"
                    [disabled]="store.saving()"
                    class="px-2.5 py-1 rounded text-xs border border-amber-500/40 text-amber-600 dark:text-amber-300 hover:bg-amber-500/10 disabled:opacity-50"
                  >
                    Release Lease
                  </button>
                } @else {
                  <button
                    type="button"
                    (click)="takeOverLease(task.id, task.identifier, holderId)"
                    [disabled]="store.saving()"
                    class="px-2.5 py-1 rounded text-xs border border-amber-500/40 text-amber-700 dark:text-amber-300 hover:bg-amber-500/10 disabled:opacity-50"
                  >
                    Take Over Lease
                  </button>
                }
              } @else {
                <button
                  type="button"
                  (click)="claimUnleasedTask(task.id)"
                  [disabled]="store.saving()"
                  class="px-2.5 py-1 rounded text-xs border border-zinc-200 dark:border-zinc-800 text-zinc-700 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-900 disabled:opacity-50"
                >
                  Claim Lease
                </button>
              }

              @if (task.status !== 'archived') {
                <button
                  type="button"
                  (click)="setStatus(task.id, 'archived')"
                  class="px-2.5 py-1 rounded text-xs border border-zinc-200 dark:border-zinc-800 text-zinc-600 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-100"
                >
                  Archive
                </button>
              } @else {
                <button
                  type="button"
                  (click)="setStatus(task.id, 'backlog')"
                  class="px-2.5 py-1 rounded text-xs border border-emerald-500/40 text-emerald-600 dark:text-emerald-300"
                >
                  Restore
                </button>
              }

              <button
                type="button"
                (click)="store.closeTaskInspector()"
                class="px-2 py-1 rounded text-sm text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-100"
              >
                ✕
              </button>
            </div>
          </div>

          <!-- Sub-navigation Tabs -->
          <div class="px-5 border-b border-zinc-200 dark:border-zinc-800 flex gap-5 text-xs">
            <button
              type="button"
              (click)="activeTab.set('details')"
              class="py-2.5 border-b-2 transition-colors flex items-center gap-1.5"
              [class]="
                activeTab() === 'details'
                  ? 'border-zinc-900 dark:border-zinc-100 text-zinc-900 dark:text-zinc-100 font-medium'
                  : 'border-transparent text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-300'
              "
            >
              <span>Overview</span>
              @if (detailsDirty()) {
                <span class="w-1.5 h-1.5 rounded-full bg-amber-400" title="Unsaved overview edits"></span>
              }
            </button>
            <button
              type="button"
              (click)="activeTab.set('markdown')"
              class="py-2.5 border-b-2 transition-colors flex items-center gap-1.5"
              [class]="
                activeTab() === 'markdown'
                  ? 'border-zinc-900 dark:border-zinc-100 text-zinc-900 dark:text-zinc-100 font-medium'
                  : 'border-transparent text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-300'
              "
            >
              <span>Task .md Resource</span>
              @if (markdownDirty()) {
                <span class="w-1.5 h-1.5 rounded-full bg-amber-400" title="Unsaved Markdown edits"></span>
              } @else if (task.hasMarkdownDoc) {
                <span class="w-1.5 h-1.5 rounded-full bg-sky-400"></span>
              }
            </button>
            <button
              type="button"
              (click)="activeTab.set('comments')"
              class="py-2.5 border-b-2 transition-colors"
              [class]="
                activeTab() === 'comments'
                  ? 'border-zinc-900 dark:border-zinc-100 text-zinc-900 dark:text-zinc-100 font-medium'
                  : 'border-transparent text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-300'
              "
            >
              Timeline ({{ store.selectedTaskComments().length }})
            </button>
            <button
              type="button"
              (click)="activeTab.set('questions')"
              class="py-2.5 border-b-2 transition-colors flex items-center gap-1.5"
              [class]="
                activeTab() === 'questions'
                  ? 'border-zinc-900 dark:border-zinc-100 text-zinc-900 dark:text-zinc-100 font-medium'
                  : 'border-transparent text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-300'
              "
            >
              <span>Questions ({{ totalQuestionsTabCount() }})</span>
              @if (openTaskQuestionsCount() > 0) {
                <span
                  class="inline-flex items-center gap-1 text-[10px] font-mono font-semibold px-1.5 py-0.5 rounded-full bg-amber-500/15 text-amber-700 dark:text-amber-300 border border-amber-500/45"
                >
                  <span class="relative flex h-1.5 w-1.5 shrink-0">
                    <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                    <span class="relative inline-flex rounded-full h-1.5 w-1.5 bg-amber-500"></span>
                  </span>
                  <span>{{ openTaskQuestionsCount() }}</span>
                </span>
              }
            </button>
          </div>

          <!-- Drawer Body -->
          <div class="p-5 flex-1 overflow-y-auto space-y-4">
            @if (activeTab() === 'details') {
              @if (taskQuestionsSummary().totalUnresolvedCount > 0) {
                <div class="p-3 rounded-lg border border-amber-500/45 bg-amber-500/10 text-amber-900 dark:text-amber-100 text-xs flex flex-wrap items-center justify-between gap-3">
                  <div class="flex items-start gap-2 min-w-0 flex-1">
                    <span class="relative flex h-2 w-2 shrink-0 mt-1">
                      <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                      <span class="relative inline-flex rounded-full h-2 w-2 bg-amber-500"></span>
                    </span>
                    <div class="space-y-0.5 min-w-0">
                      <div class="font-semibold">
                        {{ taskQuestionsSummary().totalUnresolvedCount }} unresolved question(s) affect this task
                      </div>
                      <div class="text-[11px] opacity-90">
                        {{ taskQuestionsSummary().directUnresolvedCount }} direct · {{ taskQuestionsSummary().inheritedUnresolvedCount }} co-dependent / goal
                      </div>
                    </div>
                  </div>
                  <button
                    type="button"
                    (click)="activeTab.set('questions')"
                    class="px-2.5 py-1 rounded-md border border-amber-500/50 bg-amber-500/15 hover:bg-amber-500/25 text-xs font-medium shrink-0 transition-colors"
                  >
                    Review Questions →
                  </button>
                </div>
              }
              @if (task.externalUpstreamDrifted) {
                <div class="p-3 rounded-lg border border-amber-500/40 bg-amber-500/10 text-amber-800 dark:text-amber-200 text-xs flex flex-wrap items-center justify-between gap-3">
                  <div class="space-y-0.5 min-w-0">
                    <div class="font-medium">
                      Upstream {{ task.externalProvider || 'ClickUp' }} description/title changed since import — local Flowsk spec preserved
                    </div>
                    <div class="text-[11px] opacity-85 flex flex-wrap items-center gap-2">
                      @if (task.externalStatus) {
                        <span>Upstream status: <span class="font-mono">{{ task.externalStatus }}</span></span>
                      }
                      @if (isSafeHttpUrl(task.externalUrl)) {
                        <a
                          [href]="task.externalUrl"
                          target="_blank"
                          rel="noopener noreferrer"
                          class="underline font-mono"
                        >
                          View in {{ task.externalProvider || 'ClickUp' }} ↗
                        </a>
                      }
                    </div>
                  </div>
                  <button
                    type="button"
                    (click)="store.acknowledgeTaskExternalDrift({ taskId: task.id })"
                    [disabled]="store.saving()"
                    class="px-2.5 py-1 rounded-md border border-amber-500/50 bg-amber-500/15 hover:bg-amber-500/25 text-xs font-medium disabled:opacity-50 shrink-0"
                  >
                    Acknowledge
                  </button>
                </div>
              }
              <div>
                <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">Title</label>
                <input
                  type="text"
                  [ngModel]="draftTitle()"
                  (ngModelChange)="onDetailsFieldChange('title', $event)"
                  class="w-full px-3 py-2 rounded-md text-sm font-medium bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                />
              </div>

              <div class="grid grid-cols-2 sm:grid-cols-4 gap-2.5">
                <div>
                  <label class="block text-[11px] text-zinc-500 mb-1">Status</label>
                  <select
                    [ngModel]="task.status"
                    (ngModelChange)="setStatus(task.id, $event)"
                    class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  >
                    @for (col of statusColumns; track col.status) {
                      <option [value]="col.status">{{ col.label }}</option>
                    }
                  </select>
                </div>

                <div>
                  <label class="block text-[11px] text-zinc-500 mb-1">Priority</label>
                  <select
                    [ngModel]="draftPriority()"
                    (ngModelChange)="onPriorityChange($event)"
                    class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  >
                    <option value="TASK_PRIORITY_URGENT">P1 · Urgent</option>
                    <option value="TASK_PRIORITY_HIGH">P2 · High</option>
                    <option value="TASK_PRIORITY_MEDIUM">P3 · Medium</option>
                    <option value="TASK_PRIORITY_LOW">P4 · Low</option>
                    <option value="TASK_PRIORITY_NONE">Unprioritized</option>
                  </select>
                </div>

                <div>
                  <label class="block text-[11px] text-zinc-500 mb-1">Kind</label>
                  <select
                    [ngModel]="draftKind()"
                    (ngModelChange)="onKindChange($event)"
                    class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  >
                    <option value="TASK_KIND_FEATURE">Feature</option>
                    <option value="TASK_KIND_TASK">Task</option>
                    <option value="TASK_KIND_BUG">Bug</option>
                    <option value="TASK_KIND_EPIC">Epic</option>
                    <option value="TASK_KIND_ISSUE">Research</option>
                  </select>
                </div>

                <div>
                  <label class="block text-[11px] text-zinc-500 mb-1">Objective</label>
                  <select
                    [ngModel]="draftObjectiveId()"
                    (ngModelChange)="onDetailsFieldChange('objectiveId', $event)"
                    class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  >
                    <option value="">None</option>
                    @for (obj of projectObjectives(); track obj.id) {
                      <option [value]="obj.id">{{ obj.title }}{{ isObjectiveOpen(obj) ? '' : ' (' + obj.status + ')' }}</option>
                    }
                  </select>
                </div>
              </div>

              <!-- Git Branch Assignment -->
              <div class="space-y-1">
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <label for="flowsk-drawer-git-branch" class="text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
                    Git Branch
                  </label>
                  @if (!draftGitBranch().trim() && inheritedObjectiveBranch(); as inheritedBranch) {
                    <span class="text-[10px] font-mono text-indigo-600/85 dark:text-indigo-300/85">
                      inherited from goal: {{ inheritedBranch }}
                    </span>
                  }
                </div>
                <div class="flex items-center gap-2">
                  <input
                    id="flowsk-drawer-git-branch"
                    type="text"
                    list="flowsk-drawer-branches"
                    [ngModel]="draftGitBranch()"
                    (ngModelChange)="onDetailsFieldChange('gitBranch', $event)"
                    (blur)="saveGitBranchIfChanged(task)"
                    (keydown.enter)="onGitBranchEnter($event)"
                    placeholder="Optional (e.g. feat/branch-selector; empty inherits from goal)"
                    class="flex-1 px-2.5 py-1.5 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 placeholder:font-sans placeholder:text-zinc-400 focus:outline-none focus:border-zinc-400 dark:focus:border-zinc-600"
                  />
                  <datalist id="flowsk-drawer-branches">
                    @for (b of store.availableBranches(); track b) {
                      <option [value]="b"></option>
                    }
                  </datalist>
                  @if (draftGitBranch().trim().length > 0 || task.gitBranch) {
                    <button
                      type="button"
                      (mousedown)="$event.preventDefault()"
                      (click)="clearGitBranch(task)"
                      [disabled]="store.saving()"
                      class="px-2.5 py-1.5 rounded-md text-[11px] border border-zinc-200 dark:border-zinc-800 text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-900 disabled:opacity-50 shrink-0 transition-colors"
                      title="Clear branch override"
                    >
                      Clear
                    </button>
                  }
                </div>
              </div>

              @if (task.externalStatus || task.lastSyncedAt) {
                <div class="text-[11px] font-mono text-zinc-500 dark:text-zinc-400 flex flex-wrap items-center gap-3">
                  @if (task.externalStatus) {
                    <span>External status: <span class="text-zinc-700 dark:text-zinc-300">{{ task.externalStatus }}</span></span>
                  }
                  @if (task.lastSyncedAt) {
                    <span>Synced: <span class="text-zinc-700 dark:text-zinc-300">{{ formatTimestamp(task.lastSyncedAt) }}</span></span>
                  }
                </div>
              }

              @if (task.lastSignalAt) {
                <div class="text-[11px] font-mono text-zinc-500 dark:text-zinc-400 flex items-center gap-2">
                  <span>Last agent/CLI/MCP signal:</span>
                  <span class="text-zinc-700 dark:text-zinc-300">{{ formatTimestamp(task.lastSignalAt) }}</span>
                  @if (store.taskSignalAgeLabel(task); as ageLabel) {
                    <span class="text-zinc-400">({{ ageLabel }})</span>
                  }
                </div>
              }

              @if (task.tags.length > 0) {
                <div class="flex flex-wrap items-center gap-1.5">
                  @for (tag of task.tags; track $index) {
                    <span
                      class="text-[10px] font-mono px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-600 dark:text-zinc-400"
                    >
                      #{{ tag }}
                    </span>
                  }
                </div>
              }

              @if (resolvedRelations().length > 0) {
                <div class="p-3 rounded-lg bg-zinc-50 dark:bg-zinc-900/60 border border-zinc-200 dark:border-zinc-800 space-y-2">
                  <div class="text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
                    Dependencies & Relations ({{ resolvedRelations().length }})
                  </div>
                  <div class="space-y-1.5">
                    @for (rel of resolvedRelations(); track rel.id) {
                      <button
                        type="button"
                        (click)="inspectRelatedTask(rel.otherTaskId)"
                        class="w-full px-2.5 py-1.5 rounded-md bg-white dark:bg-zinc-950 border border-zinc-200/80 dark:border-zinc-800 hover:border-zinc-400 dark:hover:border-zinc-600 flex items-center justify-between gap-2 text-left text-xs transition-colors"
                      >
                        <div class="flex items-center gap-2 min-w-0">
                          <span
                            class="text-[10px] font-mono uppercase px-1.5 py-0.5 rounded border shrink-0"
                            [class]="
                              rel.isBlocker
                                ? 'border-rose-500/40 bg-rose-500/10 text-rose-600 dark:text-rose-300'
                                : 'border-zinc-300 dark:border-zinc-700 text-zinc-600 dark:text-zinc-400'
                            "
                          >
                            {{ rel.directionLabel }}
                          </span>
                          <span class="font-mono text-[11px] text-zinc-500 dark:text-zinc-400 shrink-0">
                            {{ rel.otherIdentifier }}
                          </span>
                          <span class="truncate text-zinc-800 dark:text-zinc-200">
                            {{ rel.otherTitle }}
                          </span>
                        </div>
                        <div class="flex items-center gap-2 shrink-0">
                          @if (relatedTaskUnresolvedCount(rel.otherTaskId); as relOpen) {
                            <span
                              class="inline-flex items-center gap-1 text-[10px] font-mono font-semibold px-1.5 py-0.5 rounded-full bg-amber-500/15 text-amber-700 dark:text-amber-300 border border-amber-500/45"
                              title="Linked task has {{ relOpen }} unresolved question(s)"
                            >
                              <span class="relative flex h-1.5 w-1.5 shrink-0">
                                <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                                <span class="relative inline-flex rounded-full h-1.5 w-1.5 bg-amber-500"></span>
                              </span>
                              <span>? {{ relOpen }}</span>
                            </span>
                          }
                          <span class="text-[10px] font-mono text-zinc-400">
                            {{ rel.otherStatusLabel }}
                          </span>
                        </div>
                      </button>
                    }
                  </div>
                </div>
              }

              <div>
                <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">
                  Summary / Description
                </label>
                <textarea
                  rows="5"
                  [ngModel]="draftDescription()"
                  (ngModelChange)="onDetailsFieldChange('description', $event)"
                  placeholder="Concise implementation context..."
                  class="w-full px-3 py-2 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                ></textarea>
              </div>

              <div>
                <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">
                  Acceptance Criteria (one per line)
                </label>
                <textarea
                  rows="4"
                  [ngModel]="draftAcceptance()"
                  (ngModelChange)="onDetailsFieldChange('acceptance', $event)"
                  placeholder="Deterministic verification checkpoints..."
                  class="w-full px-3 py-2 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                ></textarea>
              </div>

              <div class="flex justify-end pt-2">
                <button
                  type="button"
                  (click)="saveOverview(task.id)"
                  [disabled]="store.saving() || !draftTitle().trim()"
                  class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:bg-zinc-800 dark:hover:bg-zinc-200 disabled:opacity-50"
                >
                  Save Changes
                </button>
              </div>
            }

            @if (activeTab() === 'markdown') {
              <div class="space-y-3">
                <div class="p-3 rounded-lg bg-zinc-50 dark:bg-zinc-900/70 border border-zinc-200 dark:border-zinc-800 flex items-center justify-between gap-3 flex-wrap">
                  <div class="text-xs text-zinc-600 dark:text-zinc-400 min-w-0 flex-1">
                    Extended Markdown specification stored inside
                    <code class="font-mono text-[11px]">~/.flowsk/tasks/</code>.
                  </div>

                  <div class="inline-flex items-center p-0.5 rounded-md bg-zinc-200/70 dark:bg-zinc-800 border border-zinc-300/60 dark:border-zinc-700 text-xs shrink-0">
                    <button
                      type="button"
                      (click)="setMarkdownViewMode('preview')"
                      class="px-2.5 py-1 rounded transition-colors"
                      [class]="
                        markdownViewMode() === 'preview'
                          ? 'bg-white dark:bg-zinc-950 text-zinc-900 dark:text-zinc-100 font-medium shadow-xs'
                          : 'text-zinc-600 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200'
                      "
                    >
                      Preview
                    </button>
                    <button
                      type="button"
                      (click)="setMarkdownViewMode('edit')"
                      class="px-2.5 py-1 rounded transition-colors"
                      [class]="
                        markdownViewMode() === 'edit'
                          ? 'bg-white dark:bg-zinc-950 text-zinc-900 dark:text-zinc-100 font-medium shadow-xs'
                          : 'text-zinc-600 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200'
                      "
                    >
                      Edit Raw
                    </button>
                  </div>
                </div>

                @if (store.selectedTaskMarkdownLoading() && !markdownDirty()) {
                  <div class="py-10 text-center text-xs font-mono text-zinc-400">
                    Loading Task .md document...
                  </div>
                } @else if (markdownViewMode() === 'preview') {
                  @if (draftMarkdown().trim()) {
                    <div class="p-4 rounded-lg bg-zinc-50/40 dark:bg-zinc-900/40 border border-zinc-200 dark:border-zinc-800">
                      <app-markdown-viewer [markdown]="draftMarkdown()" />
                    </div>
                  } @else {
                    <div class="p-8 rounded-lg border border-dashed border-zinc-200 dark:border-zinc-800 text-center space-y-2.5">
                      <div class="text-xs text-zinc-500 dark:text-zinc-400">
                        No Markdown specification is attached to this task yet.
                      </div>
                      <button
                        type="button"
                        (click)="setMarkdownViewMode('edit')"
                        class="px-3 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:bg-zinc-800 dark:hover:bg-zinc-200"
                      >
                        Write Task .md Document
                      </button>
                    </div>
                  }
                } @else {
                  <textarea
                    rows="16"
                    [ngModel]="draftMarkdown()"
                    (ngModelChange)="onMarkdownChange($event)"
                    placeholder="# Task Specification&#10;&#10;Write architectural notes, rollout checklists, or agent context..."
                    class="w-full p-3 rounded-lg text-xs font-mono leading-relaxed bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                  ></textarea>
                }

                <div class="flex items-center justify-between pt-1">
                  @if (task.hasMarkdownDoc) {
                    <button
                      type="button"
                      (click)="removeMarkdown(task.id)"
                      [disabled]="store.saving() || store.selectedTaskMarkdownLoading()"
                      class="px-3 py-1.5 rounded-md border border-rose-500/40 text-rose-600 dark:text-rose-300 text-xs hover:bg-rose-500/10 disabled:opacity-50"
                    >
                      Delete .md Resource
                    </button>
                  } @else {
                    <span></span>
                  }

                  @if (markdownViewMode() === 'edit' || markdownDirty()) {
                    <button
                      type="button"
                      (click)="saveMarkdown(task.id)"
                      [disabled]="store.saving() || store.selectedTaskMarkdownLoading() || !draftMarkdown().trim()"
                      class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:bg-zinc-800 dark:hover:bg-zinc-200 disabled:opacity-50"
                    >
                      Save Task .md
                    </button>
                  }
                </div>
              </div>
            }

            @if (activeTab() === 'comments') {
              <div class="space-y-3">
                <div class="space-y-2">
                  @for (c of store.selectedTaskComments(); track c.id) {
                    <div class="p-3 rounded-lg border border-zinc-200 dark:border-zinc-800 bg-zinc-50/70 dark:bg-zinc-900/50">
                      <div class="flex items-center justify-between gap-2 text-[11px] text-zinc-500">
                        <div class="flex items-center gap-2 min-w-0">
                          <span class="font-mono font-medium text-zinc-800 dark:text-zinc-200 truncate">
                            @{{ actorHandle(c.authorActorId) }}
                          </span>
                          <span
                            class="font-mono text-[10px] px-1.5 py-0.5 rounded bg-zinc-200/70 dark:bg-zinc-800 text-zinc-600 dark:text-zinc-300"
                          >
                            {{ c.kind.replace('TASK_COMMENT_KIND_', '') }}
                          </span>
                        </div>
                        <span class="font-mono text-[10px] text-zinc-400 shrink-0">
                          {{ formatTimestamp(c.createdAt) }}
                        </span>
                      </div>
                      <p class="mt-1.5 text-xs text-zinc-800 dark:text-zinc-200 whitespace-pre-wrap">{{ c.body }}</p>
                    </div>
                  }
                  @if (store.selectedTaskComments().length === 0) {
                    <div class="py-6 text-center text-xs text-zinc-400">No comments yet.</div>
                  }
                </div>

                <div class="pt-3 border-t border-zinc-200 dark:border-zinc-800 space-y-2">
                  <div class="flex items-center gap-2">
                    <select
                      [ngModel]="commentKind()"
                      (ngModelChange)="commentKind.set($event)"
                      class="px-2.5 py-1 rounded text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-700 dark:text-zinc-300"
                    >
                      <option value="TASK_COMMENT_KIND_COMMENT">Note / Progress</option>
                      <option value="TASK_COMMENT_KIND_HANDOFF">Agent Handoff</option>
                      <option value="TASK_COMMENT_KIND_BLOCKER_REPORT">Blocker Report</option>
                      <option value="TASK_COMMENT_KIND_RESOLUTION">Resolution</option>
                    </select>
                  </div>
                  <textarea
                    rows="3"
                    [ngModel]="commentBody()"
                    (ngModelChange)="commentBody.set($event)"
                    placeholder="Add timeline comment or handoff note..."
                    class="w-full p-2.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
                  ></textarea>
                  <div class="flex justify-end">
                    <button
                      type="button"
                      (click)="postComment(task.id)"
                      [disabled]="!commentBody().trim() || store.saving()"
                      class="px-3 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium disabled:opacity-50"
                    >
                      Post Comment
                    </button>
                  </div>
                </div>
              </div>
            }

            @if (activeTab() === 'questions') {
              <div class="space-y-4">
                <div class="space-y-2.5">
                  <div class="text-[11px] font-medium uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
                    Direct Questions on {{ task.identifier }} ({{ taskQuestions().length }})
                  </div>
                  @if (taskQuestions().length > 0) {
                    <div class="space-y-3">
                      @for (q of taskQuestions(); track q.id) {
                        <app-question-card
                          [question]="q"
                          [compact]="true"
                          [showTaskChip]="true"
                          (taskClick)="inspectRelatedTask($event, 'questions')"
                          (goalClick)="jumpToGoalQuestions($event)"
                        />
                      }
                    </div>
                  } @else {
                    <div class="py-5 rounded-lg border border-dashed border-zinc-200 dark:border-zinc-800 text-center text-xs text-zinc-400">
                      No questions linked directly to {{ task.identifier }} yet.
                    </div>
                  }
                </div>

                @if (coDependentEntries().length > 0) {
                  <div class="space-y-2.5 pt-2 border-t border-amber-500/30">
                    <div class="flex items-center gap-2 text-[11px] font-semibold uppercase tracking-wider text-amber-800 dark:text-amber-200">
                      <span class="relative flex h-2 w-2 shrink-0">
                        <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                        <span class="relative inline-flex rounded-full h-2 w-2 bg-amber-500"></span>
                      </span>
                      <span>Co-Dependent &amp; Goal Questions ({{ coDependentEntries().length }})</span>
                    </div>
                    <div class="space-y-3">
                      @for (entry of coDependentEntries(); track entry.question.id) {
                        <div class="rounded-xl border border-amber-500/40 bg-amber-500/5 overflow-hidden">
                          <div class="px-3 py-2 border-b border-amber-500/25 flex flex-wrap items-center gap-1.5 text-[10px]">
                            <span class="relative flex h-1.5 w-1.5 shrink-0">
                              <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                              <span class="relative inline-flex rounded-full h-1.5 w-1.5 bg-amber-500"></span>
                            </span>
                            <span class="font-mono font-semibold text-amber-800 dark:text-amber-200">
                              {{ entry.reasonLabel }}
                            </span>
                            @for (st of entry.sourceTasks; track st.id) {
                              <button
                                type="button"
                                (click)="inspectRelatedTask(st.id, 'questions')"
                                class="font-mono px-1.5 py-0.5 rounded bg-sky-500/10 border border-sky-500/30 text-sky-700 dark:text-sky-300 hover:bg-sky-500/20 transition-colors"
                              >
                                {{ st.identifier }}
                              </button>
                            }
                            @if (entry.sourceGoal; as sg) {
                              <button
                                type="button"
                                (click)="jumpToGoalQuestions(sg.id)"
                                class="px-1.5 py-0.5 rounded border border-violet-500/30 bg-violet-500/10 text-violet-700 dark:text-violet-300 hover:bg-violet-500/20 transition-colors truncate max-w-[200px]"
                              >
                                ◎ {{ sg.title }}
                              </button>
                            }
                          </div>
                          <div class="p-2.5">
                            <app-question-card
                              [question]="entry.question"
                              [compact]="true"
                              [showTaskChip]="true"
                              [showGoalChip]="true"
                              (taskClick)="inspectRelatedTask($event, 'questions')"
                              (goalClick)="jumpToGoalQuestions($event)"
                            />
                          </div>
                        </div>
                      }
                    </div>
                  </div>
                }

                <!-- Quick Inline Ask Question Form -->
                <div class="pt-3 border-t border-zinc-200 dark:border-zinc-800 space-y-2.5">
                  <div class="flex items-center justify-between gap-2">
                    <span class="text-[11px] font-medium text-zinc-600 dark:text-zinc-300">
                      Ask a question on {{ task.identifier }}
                    </span>
                    <select
                      aria-label="Question priority"
                      [ngModel]="newQuestionPriority()"
                      (ngModelChange)="onNewQuestionPriorityChange($event)"
                      class="px-2 py-1 rounded text-[11px] bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-700 dark:text-zinc-300"
                    >
                      <option [ngValue]="1">P1 · Urgent</option>
                      <option [ngValue]="2">P2 · High</option>
                      <option [ngValue]="3">P3 · Medium</option>
                      <option [ngValue]="4">P4 · Low</option>
                      <option [ngValue]="0">Unprioritized</option>
                    </select>
                  </div>

                  <input
                    type="text"
                    [ngModel]="newQuestionTitle()"
                    (ngModelChange)="onNewQuestionTitleChange($event)"
                    placeholder="Concise question headline (e.g. Should retry backoff reset after lease takeover?)"
                    class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                  />

                  <textarea
                    rows="3"
                    [ngModel]="newQuestionContext()"
                    (ngModelChange)="newQuestionContext.set($event)"
                    placeholder="Optional terse context (max 2-4 factual bullets)..."
                    class="w-full p-2.5 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                  ></textarea>

                  @if (questionConflictMessage(); as conflictMsg) {
                    <div
                      class="rounded-lg border border-amber-500/40 bg-amber-500/10 p-2.5 space-y-2 text-[11px] text-amber-800 dark:text-amber-200"
                    >
                      <div class="font-medium leading-snug">{{ conflictMsg }}</div>
                      <div class="flex justify-end gap-2">
                        <button
                          type="button"
                          (click)="questionConflictMessage.set(null)"
                          class="px-2 py-1 rounded text-[11px] hover:bg-amber-500/10"
                        >
                          Cancel
                        </button>
                        <button
                          type="button"
                          (click)="askQuestionForTask(task, true)"
                          [disabled]="store.saving()"
                          class="px-2.5 py-1 rounded-md bg-amber-500 text-zinc-950 font-semibold hover:bg-amber-400 disabled:opacity-50"
                        >
                          Create Anyway
                        </button>
                      </div>
                    </div>
                  }

                  <div class="flex justify-end">
                    <button
                      type="button"
                      (click)="askQuestionForTask(task)"
                      [disabled]="!newQuestionTitle().trim() || store.saving()"
                      class="px-3.5 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:bg-zinc-800 dark:hover:bg-zinc-200 disabled:opacity-50 transition-colors"
                    >
                      Ask Question
                    </button>
                  </div>
                </div>
              </div>
            }
          </div>
        </aside>
      </div>
    }
  `,
})
export class TaskDrawerComponent {
  readonly store = inject(FlowskStore);
  private readonly platformId = inject(PLATFORM_ID);
  protected readonly isObjectiveOpen = isObjectiveOpen;
  protected readonly isSafeHttpUrl = isSafeHttpUrl;
  readonly statusColumns = CANONICAL_STATUS_COLUMNS;
  readonly activeTab = signal<'details' | 'markdown' | 'comments' | 'questions'>('details');
  readonly markdownViewMode = signal<'preview' | 'edit'>('preview');
  private markdownModeChosen = false;

  readonly draftTitle = signal<string>('');
  readonly draftDescription = signal<string>('');
  readonly draftAcceptance = signal<string>('');
  readonly draftPriority = signal<TaskPriority>('TASK_PRIORITY_MEDIUM');
  readonly draftKind = signal<TaskKind>('TASK_KIND_FEATURE');
  readonly draftObjectiveId = signal<string>('');
  readonly draftGitBranch = signal<string>('');
  readonly draftMarkdown = signal<string>('');

  readonly commentKind = signal<string>('TASK_COMMENT_KIND_COMMENT');
  readonly commentBody = signal<string>('');

  readonly newQuestionTitle = signal<string>('');
  readonly newQuestionContext = signal<string>('');
  readonly newQuestionPriority = signal<number>(2);
  readonly questionConflictMessage = signal<string | null>(null);

  readonly detailsDirty = signal<boolean>(false);
  readonly markdownDirty = signal<boolean>(false);

  private hydratedTaskId: string | null = null;
  private hydratedTabNonce = -1;

  readonly projectObjectives = computed(() => {
    const task = this.store.selectedTask();
    if (!task) {
      return [];
    }
    return this.store
      .objectives()
      .filter((o) => o.projectId === task.projectId && (isObjectiveOpen(o) || o.id === task.objectiveId));
  });

  readonly inheritedObjectiveBranch = computed<string>(() => {
    const task = this.store.selectedTask();
    if (!task) {
      return '';
    }
    const oid = this.draftObjectiveId() || task.objectiveId || '';
    if (!oid) {
      return '';
    }
    return (this.store.objectiveMapById()[oid]?.gitBranch ?? '').trim();
  });

  readonly resolvedRelations = computed<readonly ResolvedTaskRelationView[]>(() => {
    const task = this.store.selectedTask();
    if (!task) {
      return [];
    }
    const byId = this.store.taskMapById();
    return this.store.selectedTaskRelations().map((rel, idx) =>
      formatRelationForTask(rel, task.id, byId, idx),
    );
  });

  readonly taskQuestions = computed<readonly QuestionModel[]>(() => {
    const task = this.store.selectedTask();
    if (!task) {
      return [];
    }
    const statusOrder = (status: QuestionModel['status']): number => {
      if (status === 'open') return 0;
      if (status === 'submitted') return 1;
      if (status === 'answered') return 2;
      return 3;
    };
    return this.store
      .questions()
      .filter((q) => (q.taskIds.length > 0 ? q.taskIds.includes(task.id) : q.taskId === task.id))
      .slice()
      .sort((a, b) => {
        const sa = statusOrder(a.status);
        const sb = statusOrder(b.status);
        if (sa !== sb) return sa - sb;
        const pa = questionPrioritySortOrder(a.priorityRank);
        const pb = questionPrioritySortOrder(b.priorityRank);
        if (pa !== pb) return pa - pb;
        return b.sequenceNumber - a.sequenceNumber;
      });
  });

  readonly taskQuestionsSummary = computed<EntityOpenQuestionsSummary>(() => {
    const task = this.store.selectedTask();
    if (!task) {
      return {
        totalUnresolvedCount: 0,
        openCount: 0,
        submittedCount: 0,
        directUnresolvedCount: 0,
        inheritedUnresolvedCount: 0,
        entries: [],
      };
    }
    return this.store.taskQuestionsSummary(task.id);
  });

  readonly coDependentEntries = computed<readonly LinkedQuestionEntry[]>(() =>
    this.taskQuestionsSummary().entries.filter((e) => e.origin !== 'direct'),
  );

  readonly totalQuestionsTabCount = computed<number>(
    () => this.taskQuestions().length + this.coDependentEntries().length,
  );

  readonly openTaskQuestionsCount = computed<number>(
    () => this.taskQuestionsSummary().totalUnresolvedCount,
  );

  constructor() {
    effect(() => {
      const t = this.store.selectedTask();
      const md = this.store.selectedTaskMarkdown();
      const mdLoading = this.store.selectedTaskMarkdownLoading();
      const initialTab = this.store.selectedTaskInitialTab();
      const tabNonce = this.store.selectedTaskTabNonce();

      if (!t) {
        this.hydratedTaskId = null;
        this.hydratedTabNonce = -1;
        this.markdownModeChosen = false;
        this.detailsDirty.set(false);
        this.markdownDirty.set(false);
        return;
      }

      if (this.hydratedTaskId !== t.id) {
        this.hydratedTaskId = t.id;
        this.hydratedTabNonce = tabNonce;
        this.markdownModeChosen = false;
        this.activeTab.set(initialTab);
        this.markdownViewMode.set(t.hasMarkdownDoc || md.trim().length > 0 ? 'preview' : 'edit');
        this.detailsDirty.set(false);
        this.markdownDirty.set(false);
        this.commentKind.set('TASK_COMMENT_KIND_COMMENT');
        this.commentBody.set('');
        this.newQuestionTitle.set('');
        this.newQuestionContext.set('');
        this.newQuestionPriority.set(2);
        this.questionConflictMessage.set(null);

        this.draftTitle.set(t.title);
        this.draftDescription.set(t.description);
        this.draftAcceptance.set(t.acceptanceCriteria);
        this.draftPriority.set(t.priority);
        this.draftKind.set(t.kind);
        this.draftObjectiveId.set(t.objectiveId ?? '');
        this.draftGitBranch.set(t.gitBranch ?? '');
        this.draftMarkdown.set(md);
        return;
      }

      if (this.hydratedTabNonce !== tabNonce) {
        this.hydratedTabNonce = tabNonce;
        this.activeTab.set(initialTab);
      }

      if (!untracked(() => this.detailsDirty())) {
        this.draftTitle.set(t.title);
        this.draftDescription.set(t.description);
        this.draftAcceptance.set(t.acceptanceCriteria);
        this.draftPriority.set(t.priority);
        this.draftKind.set(t.kind);
        this.draftObjectiveId.set(t.objectiveId ?? '');
        this.draftGitBranch.set(t.gitBranch ?? '');
      }

      if (!mdLoading && !untracked(() => this.markdownDirty())) {
        this.draftMarkdown.set(md);
        if (!this.markdownModeChosen) {
          this.markdownViewMode.set(md.trim().length > 0 ? 'preview' : 'edit');
        }
      }
    });
  }

  onDetailsFieldChange(
    field: 'title' | 'description' | 'acceptance' | 'objectiveId' | 'gitBranch',
    value: string,
  ): void {
    this.detailsDirty.set(true);
    switch (field) {
      case 'title':
        this.draftTitle.set(value);
        break;
      case 'description':
        this.draftDescription.set(value);
        break;
      case 'acceptance':
        this.draftAcceptance.set(value);
        break;
      case 'objectiveId':
        this.draftObjectiveId.set(value);
        break;
      case 'gitBranch':
        this.draftGitBranch.set(value);
        break;
    }
  }

  onGitBranchEnter(event: Event): void {
    event.preventDefault();
    (event.target as HTMLInputElement | null)?.blur();
  }

  saveGitBranchIfChanged(task: TaskModel): void {
    const nextBranch = this.draftGitBranch().trim();
    const currentBranch = (task.gitBranch ?? '').trim();
    if (nextBranch === currentBranch || this.store.saving()) {
      return;
    }
    this.persistGitBranch(task, nextBranch);
  }

  clearGitBranch(task: TaskModel): void {
    this.draftGitBranch.set('');
    if (!(task.gitBranch ?? '').trim() || this.store.saving()) {
      const otherChanged = this.hasNonBranchEdits(task);
      this.detailsDirty.set(otherChanged);
      return;
    }
    this.persistGitBranch(task, '');
  }

  private hasNonBranchEdits(task: TaskModel): boolean {
    return (
      this.draftTitle().trim() !== task.title ||
      this.draftDescription() !== task.description ||
      this.draftAcceptance() !== task.acceptanceCriteria ||
      this.draftPriority() !== task.priority ||
      this.draftKind() !== task.kind ||
      this.draftObjectiveId() !== (task.objectiveId ?? '')
    );
  }

  private persistGitBranch(task: TaskModel, nextBranch: string): void {
    this.store.updateTaskDetails({
      payload: {
        taskId: task.id,
        title: task.title,
        description: task.description,
        acceptanceCriteria: task.acceptanceCriteria,
        kind: task.kind,
        priority: task.priority,
        objectiveId: task.objectiveId ?? '',
        gitBranch: nextBranch || undefined,
        clearGitBranch: !nextBranch,
      },
      onSuccess: (updated) => {
        this.draftGitBranch.set(updated.gitBranch ?? '');
        this.detailsDirty.set(this.hasNonBranchEdits(updated));
      },
    });
  }

  onPriorityChange(priority: TaskPriority): void {
    this.detailsDirty.set(true);
    this.draftPriority.set(priority);
  }

  onKindChange(kind: TaskKind): void {
    this.detailsDirty.set(true);
    this.draftKind.set(kind);
  }

  onMarkdownChange(value: string): void {
    this.markdownDirty.set(true);
    this.draftMarkdown.set(value);
  }

  setMarkdownViewMode(mode: 'preview' | 'edit'): void {
    this.markdownModeChosen = true;
    this.markdownViewMode.set(mode);
  }

  openMarkdownPreview(): void {
    this.activeTab.set('markdown');
    this.setMarkdownViewMode('preview');
  }

  actorHandle(actorId: string): string {
    if (!actorId) return 'actor';
    return this.store.actorMapById()[actorId]?.handle ?? 'actor';
  }

  formatTimestamp(iso: string): string {
    if (!iso) return '';
    const parsed = new Date(iso);
    if (Number.isNaN(parsed.getTime())) {
      return iso;
    }
    const yyyy = parsed.getFullYear();
    const mm = String(parsed.getMonth() + 1).padStart(2, '0');
    const dd = String(parsed.getDate()).padStart(2, '0');
    const hh = String(parsed.getHours()).padStart(2, '0');
    const min = String(parsed.getMinutes()).padStart(2, '0');
    return `${yyyy}-${mm}-${dd} ${hh}:${min}`;
  }

  inspectRelatedTask(
    otherTaskId: string,
    initialTab?: 'details' | 'markdown' | 'comments' | 'questions',
  ): void {
    if (!otherTaskId) return;
    this.store.loadTaskInspector({ taskId: otherTaskId, initialTab });
  }

  relatedTaskUnresolvedCount(otherTaskId: string): number {
    if (!otherTaskId) return 0;
    return this.store.taskQuestionsSummary(otherTaskId).totalUnresolvedCount;
  }

  drawerQuestionTooltip(): string {
    const summary = this.taskQuestionsSummary();
    const lines = summary.entries.map((e) => {
      const goalRef = e.sourceGoal ? ` · Goal: ${e.sourceGoal.title}` : '';
      return `${e.question.identifier} (${e.question.status}) — ${e.reasonLabel}${goalRef}`;
    });
    return `${summary.totalUnresolvedCount} unresolved question(s):\n${lines.join('\n')}`;
  }

  claimUnleasedTask(taskId: string): void {
    this.store.toggleTaskClaim({
      payload: { taskId, claim: true, forceTakeover: false },
    });
  }

  releaseOwnLease(taskId: string): void {
    this.store.toggleTaskClaim({
      payload: { taskId, claim: false },
    });
  }

  takeOverLease(taskId: string, identifier: string, holderId: string): void {
    const holder = this.actorHandle(holderId);
    if (isPlatformBrowser(this.platformId)) {
      const confirmed = window.confirm(
        `Task ${identifier} is currently leased by @${holder}. Take over this lease?`,
      );
      if (!confirmed) {
        return;
      }
    }
    this.store.toggleTaskClaim({
      payload: { taskId, claim: true, forceTakeover: true },
    });
  }

  setStatus(taskId: string, targetStatus: TaskStatus): void {
    this.store.moveTaskToStatus({ payload: { taskId, targetStatus } });
  }

  saveOverview(taskId: string): void {
    const title = this.draftTitle().trim();
    if (!title) return;
    const trimmedBranch = this.draftGitBranch().trim();
    this.store.updateTaskDetails({
      payload: {
        taskId,
        title,
        description: this.draftDescription(),
        acceptanceCriteria: this.draftAcceptance(),
        kind: this.draftKind(),
        priority: this.draftPriority(),
        objectiveId: this.draftObjectiveId(),
        gitBranch: trimmedBranch || undefined,
        clearGitBranch: !trimmedBranch,
      },
      onSuccess: (updated) => {
        this.detailsDirty.set(false);
        this.draftTitle.set(updated.title);
        this.draftDescription.set(updated.description);
        this.draftAcceptance.set(updated.acceptanceCriteria);
        this.draftPriority.set(updated.priority);
        this.draftKind.set(updated.kind);
        this.draftObjectiveId.set(updated.objectiveId ?? '');
        this.draftGitBranch.set(updated.gitBranch ?? '');
      },
    });
  }

  saveMarkdown(taskId: string): void {
    this.store.saveTaskMarkdown({
      payload: { taskId, markdown: this.draftMarkdown() },
      onSuccess: () => {
        this.markdownDirty.set(false);
        if (this.draftMarkdown().trim()) {
          this.markdownViewMode.set('preview');
        }
      },
    });
  }

  removeMarkdown(taskId: string): void {
    this.store.deleteTaskMarkdown({
      payload: { taskId },
      onSuccess: () => {
        this.markdownDirty.set(false);
        this.draftMarkdown.set('');
        this.markdownViewMode.set('edit');
      },
    });
  }

  postComment(taskId: string): void {
    const body = this.commentBody().trim();
    if (!body) return;
    this.store.addComment({
      payload: { taskId, kind: this.commentKind(), body },
      onSuccess: () => {
        this.commentBody.set('');
      },
    });
  }

  onNewQuestionTitleChange(value: string): void {
    this.newQuestionTitle.set(value);
    if (this.questionConflictMessage()) {
      this.questionConflictMessage.set(null);
    }
  }

  onNewQuestionPriorityChange(raw: number | string): void {
    const parsed = Number(raw);
    this.newQuestionPriority.set(Number.isFinite(parsed) ? parsed : 2);
  }

  askQuestionForTask(task: TaskModel, force = false): void {
    const title = this.newQuestionTitle().trim();
    if (!title) {
      return;
    }
    this.store.createQuestion({
      payload: {
        projectId: task.projectId,
        taskId: task.id,
        taskIds: [task.id],
        objectiveId: task.objectiveId || undefined,
        title,
        context: this.newQuestionContext(),
        priorityRank: this.newQuestionPriority(),
        force,
      },
      onSuccess: () => {
        this.newQuestionTitle.set('');
        this.newQuestionContext.set('');
        this.newQuestionPriority.set(2);
        this.questionConflictMessage.set(null);
      },
      onError: (msg) => {
        if (msg.toLowerCase().includes('similar question')) {
          this.questionConflictMessage.set(msg);
        }
      },
    });
  }

  jumpToGoalQuestions(objectiveId: string): void {
    this.store.closeTaskInspector();
    this.store.openQuestionsForObjective(objectiveId);
  }
}

function formatRelationForTask(
  rel: TaskRelationModel,
  currentTaskId: string,
  taskMap: Record<string, { identifier: string; title: string; status: TaskStatus }>,
  index: number,
): ResolvedTaskRelationView {
  const normType = rel.relationType.replace('TASK_RELATION_TYPE_', '').toUpperCase();
  const isSource = rel.sourceTaskId === currentTaskId;
  const otherTaskId = isSource ? rel.targetTaskId : rel.sourceTaskId;
  const other = taskMap[otherTaskId];

  let directionLabel = normType.toLowerCase().replace(/_/g, ' ') || 'related';
  let isBlocker = false;

  if (normType === 'BLOCKS') {
    if (isSource) {
      directionLabel = 'Blocks';
    } else {
      directionLabel = 'Blocked by';
      isBlocker = true;
    }
  } else if (normType === 'BLOCKED_BY') {
    if (isSource) {
      directionLabel = 'Blocked by';
      isBlocker = true;
    } else {
      directionLabel = 'Blocks';
    }
  }

  return {
    id: rel.id || `${rel.sourceTaskId}-${rel.targetTaskId}-${normType}-${index}`,
    directionLabel,
    isBlocker,
    otherTaskId,
    otherIdentifier: other?.identifier ?? otherTaskId.slice(0, 8),
    otherTitle: other?.title ?? 'Linked task',
    otherStatusLabel: other ? formatStatusLabel(other.status) : 'Unknown',
  };
}
