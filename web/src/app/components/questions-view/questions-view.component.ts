import { ChangeDetectionStrategy, Component, computed, inject, output, signal } from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  ObjectiveModel,
  QuestionModel,
  QuestionStatus,
  isObjectiveOpen,
  questionPrioritySortOrder,
} from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';
import { QuestionCardComponent } from '../question-card/question-card.component';

type QuestionStatusFilter = 'all' | QuestionStatus;

/**
 * Workspace- and project-scoped Questions & Clarifications view.
 * Surfaces open ambiguities, architectural decision prompts, Goal/Task cross-links,
 * and inline Markdown answer/dismiss/reopen workflows.
 */
@Component({
  selector: 'app-questions-view',
  standalone: true,
  imports: [FormsModule, QuestionCardComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="h-full overflow-y-auto px-6 py-5">
      <div class="max-w-6xl mx-auto space-y-5">
        <!-- KPI & Filter Header -->
        <div
          class="rounded-xl bg-white dark:bg-zinc-900/70 border border-zinc-200 dark:border-zinc-800/90 p-5 space-y-4"
        >
          <div class="flex flex-wrap items-start justify-between gap-4">
            <div class="space-y-1">
              <div class="flex items-center gap-2.5">
                <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">
                  Questions & Clarifications
                </h2>
                <span
                  class="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-300"
                >
                  {{ summary().totalCount }} total
                </span>
                @if (store.branchFilter() !== 'all') {
                  <span
                    class="inline-flex items-center gap-1 text-[11px] font-mono px-2 py-0.5 rounded border border-indigo-500/35 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300"
                  >
                    <svg class="w-3 h-3 shrink-0" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                      <line x1="6" y1="3" x2="6" y2="15" />
                      <circle cx="18" cy="6" r="3" />
                      <circle cx="6" cy="18" r="3" />
                      <path d="M18 9a9 9 0 0 1-9 9" />
                    </svg>
                    <span>{{ store.branchFilter() === 'unassigned' ? 'Unassigned (Main)' : store.branchFilter() }}</span>
                    <button
                      type="button"
                      (click)="store.setBranchFilter('all')"
                      class="ml-0.5 hover:text-zinc-900 dark:hover:text-white"
                      title="Show all branches"
                    >
                      ×
                    </button>
                  </span>
                }
                @if (summary().openCount > 0) {
                  <span
                    class="text-[11px] font-mono px-2 py-0.5 rounded bg-amber-500/15 border border-amber-500/30 text-amber-700 dark:text-amber-300"
                  >
                    {{ summary().openCount }} awaiting answer
                  </span>
                }
                @if (summary().submittedCount > 0) {
                  <span
                    class="text-[11px] font-mono px-2 py-0.5 rounded bg-sky-500/15 border border-sky-500/30 text-sky-700 dark:text-sky-300"
                  >
                    {{ summary().submittedCount }} submitted externally
                  </span>
                }
              </div>
              <p class="text-xs text-zinc-500 dark:text-zinc-400 max-w-2xl">
                Track open product, architectural, and implementation questions raised by humans or agents across goals and tasks.
              </p>
            </div>

            <div class="flex flex-wrap items-center gap-2">
              @if (canSyncClickUpReplies()) {
                <button
                  type="button"
                  (click)="syncClickUpReplies()"
                  [disabled]="store.trackerSyncingReplies()"
                  class="px-3 py-1.5 rounded-md border border-sky-500/40 text-sky-700 dark:text-sky-300 hover:bg-sky-500/10 text-xs font-medium disabled:opacity-50 transition-colors"
                >
                  {{ store.trackerSyncingReplies() ? 'Checking ClickUp...' : 'Sync ClickUp Replies' }}
                </button>
              }
              <button
                type="button"
                (click)="openNewQuestion.emit()"
                [disabled]="store.visibleProjects().length === 0"
                class="px-3.5 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 hover:bg-zinc-800 dark:hover:bg-zinc-200 text-xs font-medium disabled:opacity-50 transition-colors"
              >
                + Ask Question
              </button>
            </div>
          </div>

          <!-- KPI Strip -->
          <div class="grid grid-cols-2 sm:grid-cols-4 gap-3 pt-1">
            <div class="p-3 rounded-lg bg-zinc-50 dark:bg-zinc-950/70 border border-zinc-200/80 dark:border-zinc-800/80">
              <div class="text-[11px] text-zinc-500 dark:text-zinc-400">Open</div>
              <div
                class="mt-0.5 text-lg font-mono font-semibold"
                [class]="summary().openCount > 0 ? 'text-amber-600 dark:text-amber-400' : 'text-zinc-900 dark:text-zinc-100'"
              >
                {{ summary().openCount }}
              </div>
            </div>

            <div class="p-3 rounded-lg bg-zinc-50 dark:bg-zinc-950/70 border border-zinc-200/80 dark:border-zinc-800/80">
              <div class="text-[11px] text-zinc-500 dark:text-zinc-400">Submitted</div>
              <div
                class="mt-0.5 text-lg font-mono font-semibold"
                [class]="summary().submittedCount > 0 ? 'text-sky-600 dark:text-sky-400' : 'text-zinc-900 dark:text-zinc-100'"
              >
                {{ summary().submittedCount }}
              </div>
            </div>

            <div class="p-3 rounded-lg bg-zinc-50 dark:bg-zinc-950/70 border border-zinc-200/80 dark:border-zinc-800/80">
              <div class="text-[11px] text-zinc-500 dark:text-zinc-400">Answered</div>
              <div class="mt-0.5 text-lg font-mono font-semibold text-emerald-600 dark:text-emerald-400">
                {{ summary().answeredCount }}
              </div>
            </div>

            <div class="p-3 rounded-lg bg-zinc-50 dark:bg-zinc-950/70 border border-zinc-200/80 dark:border-zinc-800/80">
              <div class="text-[11px] text-zinc-500 dark:text-zinc-400">Dismissed</div>
              <div class="mt-0.5 text-lg font-mono font-semibold text-zinc-600 dark:text-zinc-400">
                {{ summary().dismissedCount }}
              </div>
            </div>
          </div>

          <!-- Filter Controls -->
          <div
            class="flex flex-wrap items-center justify-between gap-2.5 pt-1 border-t border-zinc-200/70 dark:border-zinc-800/70"
          >
            <div class="flex flex-wrap items-center gap-1.5">
              <button
                type="button"
                (click)="statusFilter.set('open')"
                class="px-2.5 py-1 rounded-md text-xs transition-colors"
                [class]="filterBtnClass(statusFilter() === 'open')"
              >
                Open ({{ summary().openCount }})
              </button>
              <button
                type="button"
                (click)="statusFilter.set('submitted')"
                class="px-2.5 py-1 rounded-md text-xs transition-colors"
                [class]="filterBtnClass(statusFilter() === 'submitted')"
              >
                Submitted ({{ summary().submittedCount }})
              </button>
              <button
                type="button"
                (click)="statusFilter.set('answered')"
                class="px-2.5 py-1 rounded-md text-xs transition-colors"
                [class]="filterBtnClass(statusFilter() === 'answered')"
              >
                Answered ({{ summary().answeredCount }})
              </button>
              <button
                type="button"
                (click)="statusFilter.set('dismissed')"
                class="px-2.5 py-1 rounded-md text-xs transition-colors"
                [class]="filterBtnClass(statusFilter() === 'dismissed')"
              >
                Dismissed ({{ summary().dismissedCount }})
              </button>
              <button
                type="button"
                (click)="statusFilter.set('all')"
                class="px-2.5 py-1 rounded-md text-xs transition-colors"
                [class]="filterBtnClass(statusFilter() === 'all')"
              >
                All ({{ summary().totalCount }})
              </button>
            </div>

            <div class="flex flex-wrap items-center gap-2">
              @if (store.openScopedObjectives().length > 0 || selectedClosedObjective()) {
                <select
                  aria-label="Filter questions by goal or phase"
                  [ngModel]="store.questionObjectiveFilterId()"
                  (ngModelChange)="store.setQuestionObjectiveFilter($event)"
                  class="px-2.5 py-1 rounded-md text-xs bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-700 dark:text-zinc-300 focus:outline-none max-w-[220px]"
                >
                  <option value="all">All Goals & Phases</option>
                  @for (obj of store.openScopedObjectives(); track obj.id) {
                    <option [value]="obj.id">{{ obj.title }}</option>
                  }
                  @if (selectedClosedObjective(); as closedObj) {
                    <option [value]="closedObj.id">{{ closedObj.title }} ({{ closedObj.status }})</option>
                  }
                </select>
              }

              <input
                type="search"
                [ngModel]="query()"
                (ngModelChange)="query.set($event)"
                placeholder="Search key, title, context, note, answer..."
                class="px-3 py-1 rounded-md text-xs bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 placeholder:text-zinc-400 focus:outline-none w-56"
              />
            </div>
          </div>
        </div>

        <!-- Empty State -->
        @if (visibleQuestions().length === 0) {
          <div
            class="rounded-xl border border-dashed border-zinc-300 dark:border-zinc-800 p-10 text-center space-y-3 bg-white/50 dark:bg-zinc-900/30"
          >
            <div class="text-sm font-medium text-zinc-800 dark:text-zinc-200">
              @if (store.branchFilter() !== 'all' && store.scopedQuestions().length === 0) {
                @if (store.branchFilter() === 'unassigned') {
                  No unassigned questions on Main
                } @else {
                  No questions for branch "{{ store.branchFilter() }}"
                }
              } @else if (store.rawScopedQuestions().length === 0) {
                No questions recorded yet
              } @else {
                No questions match the active filters
              }
            </div>
            <p class="text-xs text-zinc-500 max-w-md mx-auto">
              @if (store.branchFilter() !== 'all' && store.scopedQuestions().length === 0) {
                Show all branches to inspect questions across every branch, or ask a new question scoped to this branch.
              } @else if (store.rawScopedQuestions().length === 0) {
                Capture ambiguities, design decisions, or agent clarification requests linked to goals and tasks.
              } @else {
                Try switching the status pill, clearing the goal filter, or adjusting your search query.
              }
            </p>
            <div class="flex flex-wrap items-center justify-center gap-2 pt-1">
              @if (store.branchFilter() !== 'all') {
                <button
                  type="button"
                  (click)="store.setBranchFilter('all')"
                  class="px-3.5 py-1.5 rounded-md border border-indigo-500/40 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300 text-xs font-medium hover:bg-indigo-500/20 transition-colors"
                >
                  Show all branches
                </button>
              }
              @if (store.scopedQuestions().length === 0) {
                <button
                  type="button"
                  (click)="openNewQuestion.emit()"
                  [disabled]="store.visibleProjects().length === 0"
                  class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium disabled:opacity-50"
                >
                  + Ask First Question
                </button>
              } @else {
                <button
                  type="button"
                  (click)="resetFilters()"
                  class="px-3.5 py-1.5 rounded-md border border-zinc-300 dark:border-zinc-700 text-zinc-700 dark:text-zinc-200 text-xs font-medium hover:bg-zinc-100 dark:hover:bg-zinc-800"
                >
                  Show All Questions
                </button>
              }
            </div>
          </div>
        }

        <!-- Question Cards -->
        <div class="space-y-3.5">
          @for (q of visibleQuestions(); track q.id) {
            <div class="space-y-1">
              @if (goalContextLabel(q); as ctxLabel) {
                <div class="flex items-center gap-1.5 px-2 text-[10px] font-mono text-amber-700 dark:text-amber-300">
                  <span class="relative flex h-1.5 w-1.5 shrink-0">
                    <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                    <span class="relative inline-flex rounded-full h-1.5 w-1.5 bg-amber-500"></span>
                  </span>
                  <span>{{ ctxLabel }}</span>
                </div>
              }
              <app-question-card
                [question]="q"
                [showProjectBadge]="!store.activeProjectId()"
                (goalClick)="onGoalBadgeClick($event)"
                (taskClick)="openTaskDrawer($event)"
              />
            </div>
          }
        </div>
      </div>
    </div>
  `,
})
export class QuestionsViewComponent {
  readonly store = inject(FlowskStore);
  readonly openNewQuestion = output<void>();

  readonly statusFilter = signal<QuestionStatusFilter>('open');
  readonly query = signal<string>('');

  readonly selectedClosedObjective = computed<ObjectiveModel | null>(() => {
    const filterId = this.store.questionObjectiveFilterId();
    if (filterId === 'all') {
      return null;
    }
    const match = this.store.scopedObjectives().find((o) => o.id === filterId);
    return match && !isObjectiveOpen(match) ? match : null;
  });

  readonly summary = computed(() => {
    const all = this.store.scopedQuestions();
    let openCount = 0;
    let submittedCount = 0;
    let answeredCount = 0;
    let dismissedCount = 0;
    for (const q of all) {
      if (q.status === 'submitted') {
        submittedCount++;
      } else if (q.status === 'answered') {
        answeredCount++;
      } else if (q.status === 'dismissed') {
        dismissedCount++;
      } else {
        openCount++;
      }
    }
    return {
      totalCount: all.length,
      openCount,
      submittedCount,
      answeredCount,
      dismissedCount,
    };
  });

  readonly canSyncClickUpReplies = computed<boolean>(() => {
    if (this.summary().submittedCount === 0) {
      return false;
    }
    const activePid = this.store.activeProjectId();
    const hasScopedBinding = this.store
      .trackerBindings()
      .some(
        (b) =>
          b.enabled &&
          b.provider === 'TRACKER_PROVIDER_CLICKUP' &&
          (!activePid || b.projectId === activePid),
      );
    if (hasScopedBinding) {
      return true;
    }
    return this.store
      .scopedQuestions()
      .some((q) => q.status === 'submitted' && Boolean(q.externalCommentId));
  });

  readonly visibleQuestions = computed<readonly QuestionModel[]>(() => {
    const sf = this.statusFilter();
    const objFilter = this.store.questionObjectiveFilterId();
    const objQuestionIds =
      objFilter !== 'all' ? this.store.objectiveMatchingQuestionIdsMap()[objFilter] : undefined;
    const tokens = this.query()
      .trim()
      .toLowerCase()
      .split(/\s+/)
      .filter((tok) => tok.length > 0);
    const tasksById = this.store.taskMapById();

    return this.store
      .scopedQuestions()
      .filter((item) => {
        if (sf !== 'all' && item.status !== sf) {
          return false;
        }
        if (objFilter !== 'all') {
          const matchesGraph = objQuestionIds ? objQuestionIds.has(item.id) : false;
          if (item.objectiveId !== objFilter && !matchesGraph) {
            return false;
          }
        }
        if (tokens.length > 0) {
          const optText = item.options.map((o) => `${o.label} ${o.description}`).join(' ');
          const tids = item.taskIds.length > 0 ? item.taskIds : item.taskId ? [item.taskId] : [];
          const taskKeys = tids.map((tid) => tasksById[tid]?.identifier ?? '').join(' ');
          const replyText = item.externalReplies.map((r) => `${r.authorName} ${r.body}`).join(' ');
          const hay = `${item.identifier} ${item.title} ${item.context} ${item.submittedNote} ${item.answer} ${optText} ${replyText} ${taskKeys}`.toLowerCase();
          for (const tok of tokens) {
            if (!hay.includes(tok)) {
              return false;
            }
          }
        }
        return true;
      })
      .slice()
      .sort((a, b) => {
        const pa = questionPrioritySortOrder(a.priorityRank);
        const pb = questionPrioritySortOrder(b.priorityRank);
        if (pa !== pb) {
          return pa - pb;
        }
        return b.sequenceNumber - a.sequenceNumber;
      });
  });

  onGoalBadgeClick(objectiveId: string): void {
    if (this.store.questionObjectiveFilterId() === objectiveId) {
      this.store.setScopeTab('goals');
      return;
    }
    this.store.setQuestionObjectiveFilter(objectiveId);
  }

  openTaskDrawer(taskId: string): void {
    this.store.loadTaskInspector({ taskId, initialTab: 'questions' });
  }

  goalContextLabel(q: QuestionModel): string {
    const objFilter = this.store.questionObjectiveFilterId();
    if (objFilter === 'all' || q.objectiveId === objFilter) {
      return '';
    }
    const objSummary = this.store.objectiveQuestionsSummary(objFilter);
    const matched = objSummary.entries.find((e) => e.question.id === q.id);
    if (matched) {
      return matched.origin === 'goal_task'
        ? `Linked to this goal · ${matched.reasonLabel}`
        : `Co-dependent · ${matched.reasonLabel}`;
    }
    const tids = q.taskIds.length > 0 ? q.taskIds : q.taskId ? [q.taskId] : [];
    const tasksById = this.store.taskMapById();
    const matchedKeys = tids
      .map((tid) => tasksById[tid])
      .filter((t): t is NonNullable<typeof t> => Boolean(t && t.objectiveId === objFilter))
      .map((t) => t.identifier);
    if (matchedKeys.length > 0) {
      return `Linked via task ${matchedKeys.join(', ')}`;
    }
    return '';
  }

  syncClickUpReplies(): void {
    this.store.syncClickUpQuestionReplies({
      payload: {
        projectId: this.store.activeProjectId() ?? undefined,
      },
    });
  }

  resetFilters(): void {
    this.statusFilter.set('all');
    this.store.setQuestionObjectiveFilter('all');
    this.query.set('');
  }

  filterBtnClass(active: boolean): string {
    return active
      ? 'bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 font-medium'
      : 'bg-zinc-100 dark:bg-zinc-800/80 text-zinc-600 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200';
  }
}
