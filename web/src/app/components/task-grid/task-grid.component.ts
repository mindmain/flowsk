import { ChangeDetectionStrategy, Component, inject } from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  CANONICAL_STATUS_COLUMNS,
  TaskModel,
  TaskStatus,
  formatKindLabel,
  formatShortPriority,
} from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';
import { EntityOpenQuestionsSummary, LinkedQuestionEntry } from '../../core/utils/question-dependencies';

@Component({
  selector: 'app-task-grid',
  standalone: true,
  imports: [FormsModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="h-full overflow-auto px-5 py-4">
      <div
        class="rounded-xl border border-zinc-200 dark:border-zinc-800/90 bg-white dark:bg-zinc-950 overflow-hidden"
      >
        <table class="w-full text-left border-collapse">
          <thead>
            <tr
              class="border-b border-zinc-200 dark:border-zinc-800 bg-zinc-50/90 dark:bg-zinc-900/60 text-[11px] font-medium text-zinc-500 dark:text-zinc-400"
            >
              <th class="py-2.5 px-3 w-24">Key</th>
              <th class="py-2.5 px-3 w-16">Prio</th>
              <th class="py-2.5 px-3">Title</th>
              <th class="py-2.5 px-3 w-36">Status</th>
              <th class="py-2.5 px-3 w-28">Kind</th>
              <th class="py-2.5 px-3 w-36">Branch</th>
              <th class="py-2.5 px-3 w-36">Objective</th>
              <th class="py-2.5 px-3 w-28">Lease</th>
              <th class="py-2.5 px-3 w-24 text-right">Action</th>
            </tr>
          </thead>
          <tbody class="divide-y divide-zinc-200/70 dark:divide-zinc-800/70 text-xs">
            @for (task of store.filteredTasks(); track task.id) {
              @let qSummary = store.taskQuestionsSummary(task.id);
              <tr
                (click)="store.loadTaskInspector({ taskId: task.id })"
                [class.task-signal-row-glow]="store.isTaskGlowing(task)"
                [class.task-question-row-glow]="store.hasTaskPulsingQuestions(task)"
                class="hover:bg-zinc-50 dark:hover:bg-zinc-900/50 cursor-pointer transition-colors"
              >
                <td class="py-2.5 px-3 font-mono text-[11px] text-zinc-500 dark:text-zinc-400">
                  <div class="flex items-center gap-1.5">
                    @if (store.isTaskGlowing(task)) {
                      <span
                        class="relative flex h-2 w-2 shrink-0"
                        [title]="'Active agent signal · ' + store.taskSignalAgeLabel(task)"
                      >
                        <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-emerald-400 opacity-75"></span>
                        <span class="relative inline-flex rounded-full h-2 w-2 bg-emerald-500"></span>
                      </span>
                    }
                    <span>{{ task.identifier }}</span>
                  </div>
                </td>
                <td class="py-2.5 px-3 font-mono text-[11px] text-zinc-700 dark:text-zinc-300">
                  {{ shortPrio(task) }}
                </td>
                <td class="py-2.5 px-3 font-medium text-zinc-900 dark:text-zinc-100">
                  <div class="flex items-center gap-2">
                    <span class="truncate max-w-md">{{ task.title }}</span>
                    @if (task.hasMarkdownDoc) {
                      <span
                        class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-sky-500/10 text-sky-600 dark:text-sky-300 border border-sky-500/30"
                      >
                        .md
                      </span>
                    }
                    @if (qSummary.totalUnresolvedCount > 0) {
                      <button
                        type="button"
                        (click)="$event.stopPropagation(); openTaskQuestions(task.id)"
                        [title]="questionSummaryTooltip(qSummary)"
                        class="inline-flex items-center gap-1 text-[10px] font-mono font-semibold px-1.5 py-0.5 rounded-full bg-amber-500/15 text-amber-700 dark:text-amber-300 border border-amber-500/45 hover:bg-amber-500/25 transition-colors shrink-0 max-w-[200px]"
                      >
                        <span class="relative flex h-1.5 w-1.5 shrink-0">
                          <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                          <span class="relative inline-flex rounded-full h-1.5 w-1.5 bg-amber-500"></span>
                        </span>
                        <span>? {{ qSummary.totalUnresolvedCount }}</span>
                        @if (primaryInheritedHint(qSummary); as hint) {
                          <span class="font-normal opacity-90 truncate">{{ hint }}</span>
                        }
                      </button>
                    }
                  </div>
                </td>
                <td class="py-2.5 px-3" (click)="$event.stopPropagation()">
                  <select
                    [ngModel]="task.status"
                    (ngModelChange)="changeStatus(task.id, $event)"
                    class="px-2 py-1 rounded text-[11px] bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200 focus:outline-none"
                  >
                    @for (col of statusColumns; track col.status) {
                      <option [value]="col.status">{{ col.label }}</option>
                    }
                  </select>
                </td>
                <td class="py-2.5 px-3 text-zinc-500 dark:text-zinc-400">
                  {{ kindLabel(task) }}
                </td>
                <td class="py-2.5 px-3 max-w-[160px]">
                  @if (store.effectiveTaskBranch(task); as effBranch) {
                    <span
                      class="inline-flex items-center gap-1 text-[10px] font-mono px-1.5 py-0.5 rounded border max-w-full"
                      [class]="
                        task.gitBranch
                          ? 'border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300'
                          : 'border-dashed border-indigo-500/30 bg-indigo-500/5 text-indigo-600/85 dark:text-indigo-300/85'
                      "
                      [title]="task.gitBranch ? 'Git branch: ' + effBranch : 'Inherited from goal: ' + effBranch"
                    >
                      <svg class="w-2.5 h-2.5 shrink-0" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                        <line x1="6" y1="3" x2="6" y2="15" />
                        <circle cx="18" cy="6" r="3" />
                        <circle cx="6" cy="18" r="3" />
                        <path d="M18 9a9 9 0 0 1-9 9" />
                      </svg>
                      <span class="truncate">{{ effBranch }}</span>
                    </span>
                  } @else {
                    <span class="text-zinc-400">—</span>
                  }
                </td>
                <td class="py-2.5 px-3 text-zinc-500 dark:text-zinc-400 truncate max-w-[140px]">
                  @if (task.objectiveId; as objId) {
                    {{ store.objectiveMapById()[objId]?.title ?? '—' }}
                  } @else {
                    <span>—</span>
                  }
                </td>
                <td class="py-2.5 px-3 font-mono text-[11px]">
                  @if (store.activeClaimHolderId(task); as holderId) {
                    <span class="text-emerald-600 dark:text-emerald-400">
                      @{{ store.actorMapById()[holderId]?.handle ?? 'agent' }}
                    </span>
                  } @else {
                    <span class="text-zinc-400">—</span>
                  }
                </td>
                <td class="py-2.5 px-3 text-right" (click)="$event.stopPropagation()">
                  @if (task.status !== 'archived') {
                    <button
                      type="button"
                      (click)="changeStatus(task.id, 'archived')"
                      class="text-[11px] px-2 py-0.5 rounded border border-zinc-200 dark:border-zinc-800 text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                    >
                      Archive
                    </button>
                  } @else {
                    <button
                      type="button"
                      (click)="changeStatus(task.id, 'backlog')"
                      class="text-[11px] px-2 py-0.5 rounded border border-zinc-200 dark:border-zinc-800 text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                    >
                      Restore
                    </button>
                  }
                </td>
              </tr>
            }

            @if (store.filteredTasks().length === 0) {
              <tr>
                <td colspan="9" class="py-12 text-center text-xs text-zinc-400 dark:text-zinc-500">
                  No tasks match the current view and filters.
                </td>
              </tr>
            }
          </tbody>
        </table>
      </div>
    </div>
  `,
})
export class TaskGridComponent {
  readonly store = inject(FlowskStore);
  readonly statusColumns = CANONICAL_STATUS_COLUMNS;

  changeStatus(taskId: string, targetStatus: TaskStatus): void {
    this.store.moveTaskToStatus({
      payload: { taskId, targetStatus },
    });
  }

  shortPrio(task: TaskModel): string {
    return formatShortPriority(task.priority);
  }

  kindLabel(task: TaskModel): string {
    return formatKindLabel(task.kind);
  }

  openTaskQuestions(taskId: string): void {
    this.store.loadTaskInspector({ taskId, initialTab: 'questions' });
  }

  primaryInheritedHint(summary: EntityOpenQuestionsSummary): string {
    if (summary.directUnresolvedCount > 0) {
      return '';
    }
    const first: LinkedQuestionEntry | undefined = summary.entries[0];
    if (!first) {
      return '';
    }
    if (first.origin === 'goal') {
      return '◎ Goal';
    }
    const viaKey = first.sourceTasks[0]?.identifier ?? first.viaTasks[0]?.identifier;
    return viaKey ? `via ${viaKey}` : '';
  }

  questionSummaryTooltip(summary: EntityOpenQuestionsSummary): string {
    const lines = summary.entries.map((entry) => {
      const goalRef = entry.sourceGoal ? ` · Goal: ${entry.sourceGoal.title}` : '';
      return `${entry.question.identifier} (${entry.question.status}) — ${entry.reasonLabel}${goalRef}`;
    });
    return `${summary.totalUnresolvedCount} unresolved question(s):\n${lines.join('\n')}`;
  }
}
