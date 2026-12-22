import { ChangeDetectionStrategy, Component, inject, output, signal } from '@angular/core';
import { FlowskStore } from '../../core/store/flowsk.store';
import { EntityOpenQuestionsSummary } from '../../core/utils/question-dependencies';

@Component({
  selector: 'app-objectives-strip',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (store.activeProjectId() && store.scopeTab() === 'board') {
      <section class="px-5 py-2 border-b border-zinc-200 dark:border-zinc-800/80 bg-zinc-50/50 dark:bg-zinc-950/50">
        <div class="flex items-center justify-between gap-2">
          <div class="flex items-center gap-3">
            <button
              type="button"
              (click)="expanded.set(!expanded())"
              class="text-[11px] font-medium text-zinc-500 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200 flex items-center gap-1.5"
            >
              <span>{{ expanded() ? '▾' : '▸' }}</span>
              <span>Goals & Milestones ({{ store.openObjectivesWithProgress().length }})</span>
            </button>

            @if (store.closedObjectivesCount() > 0) {
              <button
                type="button"
                (click)="store.setScopeTab('goals')"
                class="text-[11px] text-zinc-400 dark:text-zinc-500 hover:text-zinc-700 dark:hover:text-zinc-300 transition-colors"
                title="View achieved and dropped objectives in Goals & Roadmap"
              >
                {{ store.closedObjectivesCount() }} completed →
              </button>
            }

            @if (store.objectiveFilterId() !== 'all') {
              <button
                type="button"
                (click)="store.setObjectiveFilter('all')"
                class="text-[10px] px-1.5 py-0.5 rounded bg-zinc-200/80 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-300"
              >
                Clear goal filter ✕
              </button>
            }
          </div>

          <div class="flex items-center gap-3">
            <button
              type="button"
              (click)="store.setScopeTab('goals')"
              class="text-[11px] text-zinc-500 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-100 transition-colors"
            >
              Structured Roadmap →
            </button>
            <button
              type="button"
              (click)="openNewObjective.emit()"
              class="text-[11px] font-medium text-zinc-600 dark:text-zinc-300 hover:text-zinc-900 dark:hover:text-zinc-100 transition-colors"
            >
              + Add Goal
            </button>
          </div>
        </div>

        @if (expanded() && store.openObjectivesWithProgress().length === 0 && store.branchFilter() !== 'all') {
          <div
            class="mt-2 px-3 py-2 rounded-lg border border-dashed border-zinc-200 dark:border-zinc-800 bg-white/60 dark:bg-zinc-900/40 flex flex-wrap items-center justify-between gap-2 text-[11px] text-zinc-500 dark:text-zinc-400"
          >
            <span>
              @if (store.branchFilter() === 'unassigned') {
                No unassigned open goals on Main.
              } @else {
                No open goals assigned to <code class="font-mono text-zinc-700 dark:text-zinc-300">{{ store.branchFilter() }}</code>.
              }
            </span>
            <button
              type="button"
              (click)="store.setBranchFilter('all')"
              class="px-2 py-0.5 rounded border border-zinc-300 dark:border-zinc-700 text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 transition-colors"
            >
              Show all branches
            </button>
          </div>
        }

        @if (expanded() && store.openObjectivesWithProgress().length > 0) {
          <div class="mt-2 flex gap-2.5 overflow-x-auto pb-1">
            @for (obj of store.openObjectivesWithProgress(); track obj.id) {
              @let qSummary = store.objectiveQuestionsSummary(obj.id);
              <div
                class="goal-card min-w-[225px] max-w-[270px] p-2.5 rounded-lg border transition-colors cursor-pointer"
                [class.goal-question-glow]="store.hasObjectivePulsingQuestions(obj)"
                [class]="
                  store.objectiveFilterId() === obj.id
                    ? 'border-zinc-900 dark:border-zinc-300 bg-white dark:bg-zinc-900'
                    : 'border-zinc-200 dark:border-zinc-800/90 bg-white/70 dark:bg-zinc-900/50 hover:border-zinc-300 dark:hover:border-zinc-700'
                "
                (click)="toggleFilter(obj.id)"
              >
                <div class="flex items-center justify-between gap-2 text-[10px] uppercase tracking-wider text-zinc-400">
                  <span class="flex items-center gap-1.5">
                    <span>{{ obj.kind }}</span>
                    <span>·</span>
                    <span
                      [class]="
                        obj.status === 'at_risk'
                          ? 'text-amber-500 font-semibold'
                          : obj.status === 'achieved'
                            ? 'text-emerald-500'
                            : ''
                      "
                    >
                      {{ obj.status.replace('_', ' ') }}
                    </span>
                  </span>
                  @if (obj.status !== 'achieved' && obj.status !== 'dropped') {
                    <button
                      type="button"
                      (click)="$event.stopPropagation(); markDone(obj.id)"
                      class="text-[10px] text-zinc-400 hover:text-emerald-500"
                      title="Mark objective achieved"
                    >
                      ✓ Close
                    </button>
                  }
                </div>
                <div class="mt-1 text-xs font-medium text-zinc-900 dark:text-zinc-100 truncate">
                  {{ obj.title }}
                </div>
                @if (obj.gitBranch) {
                  <div class="mt-1">
                    <span
                      class="inline-flex items-center gap-1 text-[10px] font-mono px-1.5 py-0.5 rounded border border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300 max-w-full"
                      [title]="'Git branch: ' + obj.gitBranch"
                    >
                      <svg class="w-2.5 h-2.5 shrink-0" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                        <line x1="6" y1="3" x2="6" y2="15" />
                        <circle cx="18" cy="6" r="3" />
                        <circle cx="6" cy="18" r="3" />
                        <path d="M18 9a9 9 0 0 1-9 9" />
                      </svg>
                      <span class="truncate">{{ obj.gitBranch }}</span>
                    </span>
                  </div>
                }
                <div class="mt-2 flex items-center gap-2">
                  <div class="flex-1 h-1.5 rounded-full bg-zinc-200 dark:bg-zinc-800 overflow-hidden flex">
                    @if (obj.progressPct > 0) {
                      <div class="h-full bg-emerald-500 transition-all" [style.width.%]="obj.progressPct"></div>
                    }
                    @if (obj.activeWorkPct > 0) {
                      <div class="h-full bg-amber-400 transition-all" [style.width.%]="obj.activeWorkPct"></div>
                    }
                    @if (obj.blockedPct > 0) {
                      <div class="h-full bg-rose-500 transition-all" [style.width.%]="obj.blockedPct"></div>
                    }
                  </div>
                  <span class="text-[10px] font-mono text-zinc-500 dark:text-zinc-400">
                    {{ obj.doneCount }}/{{ obj.totalCount }}
                  </span>
                  @if (qSummary.totalUnresolvedCount > 0) {
                    <button
                      type="button"
                      (click)="$event.stopPropagation(); store.openQuestionsForObjective(obj.id)"
                      [title]="goalQuestionTooltip(qSummary)"
                      class="inline-flex items-center gap-1 text-[10px] font-mono font-semibold px-1.5 py-0.5 rounded-full bg-amber-500/15 text-amber-700 dark:text-amber-300 border border-amber-500/45 hover:bg-amber-500/25 transition-colors shrink-0"
                    >
                      <span class="relative flex h-1.5 w-1.5 shrink-0">
                        <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                        <span class="relative inline-flex rounded-full h-1.5 w-1.5 bg-amber-500"></span>
                      </span>
                      <span>? {{ qSummary.totalUnresolvedCount }}</span>
                    </button>
                  }
                </div>
              </div>
            }
          </div>
        }
      </section>
    }
  `,
})
export class ObjectivesStripComponent {
  readonly store = inject(FlowskStore);
  readonly openNewObjective = output<void>();
  readonly expanded = signal<boolean>(true);

  toggleFilter(objectiveId: string): void {
    const next = this.store.objectiveFilterId() === objectiveId ? 'all' : objectiveId;
    this.store.setObjectiveFilter(next);
  }

  markDone(objectiveId: string): void {
    this.store.closeObjective({ payload: { objectiveId, achieved: true } });
  }

  goalQuestionTooltip(summary: EntityOpenQuestionsSummary): string {
    const direct = summary.directUnresolvedCount;
    const goalTasks = summary.entries.filter((e) => e.origin === 'goal_task').length;
    const codep = summary.totalUnresolvedCount - direct - goalTasks;
    const details = summary.entries
      .slice(0, 5)
      .map((e) => `${e.question.identifier} (${e.reasonLabel})`)
      .join('\n');
    return `${summary.totalUnresolvedCount} open/submitted question(s): ${direct} direct, ${goalTasks} task-linked, ${codep} co-dependent\n${details}`;
  }
}
