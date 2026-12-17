import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  output,
  signal,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  ObjectiveModel,
  ProjectModel,
  QuestionModel,
  QuestionStatus,
  TaskModel,
  formatQuestionPriorityLabel,
  formatQuestionShortPriority,
  formatQuestionStatusLabel,
} from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';
import { MarkdownViewerComponent } from '../markdown-viewer/markdown-viewer.component';

/**
 * Reusable OnPush card rendering a Question's identity, priority, status, linked
 * Goal/Task chips, GFM Markdown context, and inline Answer/Dismiss/Reopen/Delete workflows.
 */
@Component({
  selector: 'app-question-card',
  standalone: true,
  imports: [FormsModule, MarkdownViewerComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @let q = question();
    <article
      class="rounded-xl bg-white dark:bg-zinc-900/65 border border-zinc-200 dark:border-zinc-800/90 overflow-hidden shadow-2xs"
    >
      <div [class]="compact() ? 'p-3.5 space-y-2.5' : 'p-4 sm:px-5 space-y-3'">
        <!-- Header Metadata -->
        <div class="flex flex-wrap items-center justify-between gap-2">
          <div class="flex flex-wrap items-center gap-1.5 min-w-0">
            <span
              class="font-mono text-[11px] px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 border border-zinc-200 dark:border-zinc-700 text-zinc-700 dark:text-zinc-300"
            >
              {{ q.identifier }}
            </span>

            <span
              class="text-[10px] font-mono px-1.5 py-0.5 rounded border"
              [class]="priorityClass(q.priorityRank)"
              [title]="priorityTooltip(q.priorityRank)"
            >
              {{ shortPriority(q.priorityRank) }}
            </span>

            <span
              class="text-[10px] font-mono uppercase tracking-wider px-1.5 py-0.5 rounded border"
              [class]="statusBadgeClass(q.status)"
            >
              {{ statusLabel(q.status) }}
            </span>

            @if (showProjectBadge() && linkedProject(); as proj) {
              <span
                class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 border border-zinc-200 dark:border-zinc-700 text-zinc-600 dark:text-zinc-300"
                [title]="proj.name"
              >
                {{ proj.keyPrefix }}
              </span>
            }
          </div>

          <div class="flex items-center gap-2 text-[11px] font-mono text-zinc-500 dark:text-zinc-400">
            <span>@{{ actorHandle(q.askedByActorId) }}</span>
            @if (q.createdAt) {
              <span class="text-zinc-400 dark:text-zinc-500">{{ formatTimestamp(q.createdAt) }}</span>
            }
          </div>
        </div>

        <!-- Question Headline -->
        <h3 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100 leading-snug">
          {{ q.title }}
        </h3>

        <!-- Linked Goal & Task Chips -->
        @if ((showGoalChip() && linkedObjective()) || (showTaskChip() && linkedTask())) {
          <div class="flex flex-wrap items-center gap-2">
            @if (showGoalChip() && linkedObjective(); as obj) {
              <button
                type="button"
                (click)="goalClick.emit(obj.id)"
                class="text-[11px] px-2 py-0.5 rounded-md bg-violet-500/10 border border-violet-500/30 text-violet-700 dark:text-violet-300 hover:bg-violet-500/20 transition-colors flex items-center gap-1 max-w-xs"
                title="Filter questions by this goal (click again to view Goals)"
              >
                <span>◎</span>
                <span class="truncate">{{ obj.title }}</span>
              </button>
            }

            @if (showTaskChip() && linkedTask(); as task) {
              <button
                type="button"
                (click)="taskClick.emit(task.id)"
                class="text-[11px] px-2 py-0.5 rounded-md bg-sky-500/10 border border-sky-500/30 text-sky-700 dark:text-sky-300 hover:bg-sky-500/20 transition-colors flex items-center gap-1.5 max-w-sm"
                title="Open task inspector for {{ task.identifier }}"
              >
                <span class="font-mono font-medium shrink-0">{{ task.identifier }}</span>
                <span class="truncate">{{ task.title }}</span>
              </button>
            }
          </div>
        }

        <!-- Background Context (Markdown) -->
        @if (q.context.trim().length > 0) {
          <div
            class="p-3 rounded-lg bg-zinc-50/75 dark:bg-zinc-950/60 border border-zinc-200/80 dark:border-zinc-800/80"
          >
            <app-markdown-viewer [markdown]="q.context" />
          </div>
        }

        <!-- Resolution / Answer Area -->
        @if ((q.status === 'answered' || q.status === 'dismissed') && !answerEditorOpen()) {
          <div
            class="rounded-lg border p-3 space-y-2.5"
            [class]="
              q.status === 'answered'
                ? 'bg-emerald-500/5 border-emerald-500/30'
                : 'bg-zinc-50 dark:bg-zinc-950/50 border-zinc-200 dark:border-zinc-800'
            "
          >
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="flex items-center gap-2 text-[11px] font-mono">
                <span
                  class="font-semibold uppercase tracking-wider"
                  [class]="
                    q.status === 'answered'
                      ? 'text-emerald-700 dark:text-emerald-300'
                      : 'text-zinc-500 dark:text-zinc-400'
                  "
                >
                  {{ q.status === 'answered' ? 'Answer' : 'Dismissed' }}
                </span>
                @if (q.answeredByActorId; as resolverId) {
                  <span class="text-zinc-600 dark:text-zinc-300">@{{ actorHandle(resolverId) }}</span>
                }
                @if (q.answeredAt) {
                  <span class="text-zinc-400 dark:text-zinc-500">{{ formatTimestamp(q.answeredAt) }}</span>
                }
              </div>

              <div class="flex items-center gap-1.5">
                @if (q.status === 'answered') {
                  <button
                    type="button"
                    (click)="startEditAnswer(q)"
                    [disabled]="store.saving()"
                    class="px-2 py-1 rounded text-[11px] border border-zinc-200 dark:border-zinc-700 text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50 transition-colors"
                  >
                    Edit Answer
                  </button>
                }
                <button
                  type="button"
                  (click)="reopen(q.id)"
                  [disabled]="store.saving()"
                  class="px-2 py-1 rounded text-[11px] border border-amber-500/40 text-amber-700 dark:text-amber-300 hover:bg-amber-500/10 disabled:opacity-50 transition-colors"
                >
                  Reopen
                </button>
                <button
                  type="button"
                  (click)="removeQuestion(q.id)"
                  [disabled]="store.saving()"
                  class="px-2 py-1 rounded text-[11px] border border-rose-500/30 text-rose-600 dark:text-rose-400 hover:bg-rose-500/10 disabled:opacity-50 transition-colors"
                >
                  Delete
                </button>
              </div>
            </div>

            @if (q.answer.trim().length > 0) {
              <app-markdown-viewer [markdown]="q.answer" />
            } @else if (q.status === 'dismissed') {
              <p class="text-xs text-zinc-500 dark:text-zinc-400 italic">
                Dismissed without a recorded rationale.
              </p>
            }
          </div>
        } @else {
          <!-- Open Question / Active Answer Markdown Editor -->
          <div class="pt-1 space-y-2.5">
            @if (answerEditorOpen()) {
              <div
                class="rounded-lg border border-zinc-200 dark:border-zinc-800 bg-zinc-50/75 dark:bg-zinc-950/60 p-3 space-y-2.5"
              >
                <div class="flex items-center justify-between gap-2 flex-wrap">
                  <span class="text-[11px] font-medium text-zinc-700 dark:text-zinc-300">
                    {{ q.status === 'answered' ? 'Edit Answer (Markdown)' : 'Write Answer (Markdown)' }}
                  </span>

                  <div
                    class="inline-flex items-center p-0.5 rounded-md bg-zinc-200/70 dark:bg-zinc-800 border border-zinc-300/60 dark:border-zinc-700 text-[11px]"
                  >
                    <button
                      type="button"
                      (click)="answerViewMode.set('edit')"
                      class="px-2 py-0.5 rounded transition-colors"
                      [class]="
                        answerViewMode() === 'edit'
                          ? 'bg-white dark:bg-zinc-950 text-zinc-900 dark:text-zinc-100 font-medium shadow-xs'
                          : 'text-zinc-600 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200'
                      "
                    >
                      Edit Raw
                    </button>
                    <button
                      type="button"
                      (click)="answerViewMode.set('preview')"
                      class="px-2 py-0.5 rounded transition-colors"
                      [class]="
                        answerViewMode() === 'preview'
                          ? 'bg-white dark:bg-zinc-950 text-zinc-900 dark:text-zinc-100 font-medium shadow-xs'
                          : 'text-zinc-600 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200'
                      "
                    >
                      Preview
                    </button>
                  </div>
                </div>

                @if (answerViewMode() === 'preview') {
                  <div
                    class="p-3 rounded-md bg-white dark:bg-zinc-900/60 border border-zinc-200 dark:border-zinc-800 min-h-[76px]"
                  >
                    <app-markdown-viewer
                      [markdown]="answerDraft()"
                      emptyLabel="Nothing written yet — switch to Edit Raw to compose an answer."
                    />
                  </div>
                } @else {
                  <textarea
                    rows="4"
                    [ngModel]="answerDraft()"
                    (ngModelChange)="answerDraft.set($event)"
                    placeholder="Record an authoritative answer or architectural decision in Markdown..."
                    class="w-full p-2.5 rounded-md text-xs font-mono leading-relaxed bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400 dark:focus:border-zinc-600"
                  ></textarea>
                }

                <div class="flex flex-wrap items-center justify-between gap-2">
                  <div class="flex items-center gap-1.5">
                    @if (q.status === 'open') {
                      <button
                        type="button"
                        (click)="toggleDismissBox()"
                        [disabled]="store.saving()"
                        class="px-2.5 py-1 rounded text-[11px] border border-zinc-200 dark:border-zinc-700 text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                      >
                        Dismiss
                      </button>
                    }
                    <button
                      type="button"
                      (click)="removeQuestion(q.id)"
                      [disabled]="store.saving()"
                      class="px-2.5 py-1 rounded text-[11px] border border-rose-500/30 text-rose-600 dark:text-rose-400 hover:bg-rose-500/10 disabled:opacity-50"
                    >
                      Delete
                    </button>
                  </div>

                  <div class="flex items-center gap-2">
                    <button
                      type="button"
                      (click)="cancelAnswerEditor()"
                      [disabled]="store.saving()"
                      class="px-2.5 py-1 rounded text-[11px] text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200"
                    >
                      Cancel
                    </button>
                    <button
                      type="button"
                      (click)="submitAnswer(q.id)"
                      [disabled]="store.saving() || !answerDraft().trim()"
                      class="px-3 py-1 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:bg-zinc-800 dark:hover:bg-zinc-200 disabled:opacity-50 transition-colors"
                    >
                      Submit Answer
                    </button>
                  </div>
                </div>
              </div>
            } @else {
              <div class="flex flex-wrap items-center justify-between gap-2">
                <div class="flex flex-wrap items-center gap-2">
                  <button
                    type="button"
                    (click)="openNewAnswerEditor()"
                    [disabled]="store.saving()"
                    class="px-3 py-1 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:bg-zinc-800 dark:hover:bg-zinc-200 disabled:opacity-50 transition-colors"
                  >
                    Answer
                  </button>
                  <button
                    type="button"
                    (click)="toggleDismissBox()"
                    [disabled]="store.saving()"
                    class="px-2.5 py-1 rounded-md text-xs border border-zinc-200 dark:border-zinc-800 text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50 transition-colors"
                  >
                    Dismiss
                  </button>
                </div>

                <button
                  type="button"
                  (click)="removeQuestion(q.id)"
                  [disabled]="store.saving()"
                  class="px-2.5 py-1 rounded-md text-xs border border-rose-500/30 text-rose-600 dark:text-rose-400 hover:bg-rose-500/10 disabled:opacity-50 transition-colors"
                >
                  Delete
                </button>
              </div>
            }

            @if (dismissBoxOpen()) {
              <div
                class="rounded-lg border border-zinc-200 dark:border-zinc-800 bg-zinc-50/80 dark:bg-zinc-950/70 p-2.5 space-y-2"
              >
                <input
                  type="text"
                  [ngModel]="dismissReason()"
                  (ngModelChange)="dismissReason.set($event)"
                  placeholder="Optional dismissal rationale or duplicate reference..."
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
                />
                <div class="flex justify-end gap-2">
                  <button
                    type="button"
                    (click)="cancelDismiss()"
                    [disabled]="store.saving()"
                    class="px-2.5 py-1 rounded text-[11px] text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200"
                  >
                    Cancel
                  </button>
                  <button
                    type="button"
                    (click)="confirmDismiss(q.id)"
                    [disabled]="store.saving()"
                    class="px-3 py-1 rounded-md bg-zinc-800 dark:bg-zinc-200 text-zinc-50 dark:text-zinc-950 text-[11px] font-medium hover:bg-zinc-700 dark:hover:bg-zinc-300 disabled:opacity-50"
                  >
                    Confirm Dismiss
                  </button>
                </div>
              </div>
            }
          </div>
        }
      </div>
    </article>
  `,
})
export class QuestionCardComponent {
  readonly store = inject(FlowskStore);

  readonly question = input.required<QuestionModel>();
  readonly compact = input<boolean>(false);
  readonly showProjectBadge = input<boolean>(false);
  readonly showGoalChip = input<boolean>(true);
  readonly showTaskChip = input<boolean>(true);

  readonly goalClick = output<string>();
  readonly taskClick = output<string>();

  readonly answerEditorOpen = signal<boolean>(false);
  readonly answerViewMode = signal<'edit' | 'preview'>('edit');
  readonly answerDraft = signal<string>('');
  readonly dismissBoxOpen = signal<boolean>(false);
  readonly dismissReason = signal<string>('');

  readonly linkedProject = computed<ProjectModel | null>(() => {
    const pid = this.question().projectId;
    return pid ? (this.store.projectMapById()[pid] ?? null) : null;
  });

  readonly linkedObjective = computed<ObjectiveModel | null>(() => {
    const oid = this.question().objectiveId;
    return oid ? (this.store.objectiveMapById()[oid] ?? null) : null;
  });

  readonly linkedTask = computed<TaskModel | null>(() => {
    const tid = this.question().taskId;
    return tid ? (this.store.taskMapById()[tid] ?? null) : null;
  });

  private trackedQuestionId: string | null = null;
  private trackedStatus: QuestionStatus | null = null;

  constructor() {
    effect(() => {
      const q = this.question();
      if (this.trackedQuestionId !== q.id || this.trackedStatus !== q.status) {
        this.trackedQuestionId = q.id;
        this.trackedStatus = q.status;
        this.answerEditorOpen.set(false);
        this.answerViewMode.set('edit');
        this.answerDraft.set('');
        this.dismissBoxOpen.set(false);
        this.dismissReason.set('');
      }
    });
  }

  openNewAnswerEditor(): void {
    this.dismissBoxOpen.set(false);
    this.answerViewMode.set('edit');
    this.answerDraft.set('');
    this.answerEditorOpen.set(true);
  }

  startEditAnswer(q: QuestionModel): void {
    this.dismissBoxOpen.set(false);
    this.answerViewMode.set('edit');
    this.answerDraft.set(q.answer);
    this.answerEditorOpen.set(true);
  }

  cancelAnswerEditor(): void {
    this.answerEditorOpen.set(false);
    this.answerDraft.set('');
  }

  submitAnswer(questionId: string): void {
    const answer = this.answerDraft().trim();
    if (!answer) {
      return;
    }
    this.store.answerQuestion({
      payload: { questionId, answer },
      onSuccess: () => {
        this.answerEditorOpen.set(false);
        this.answerDraft.set('');
      },
    });
  }

  toggleDismissBox(): void {
    this.dismissBoxOpen.set(!this.dismissBoxOpen());
  }

  cancelDismiss(): void {
    this.dismissBoxOpen.set(false);
    this.dismissReason.set('');
  }

  confirmDismiss(questionId: string): void {
    this.store.dismissQuestion({
      payload: { questionId, reason: this.dismissReason().trim() || undefined },
      onSuccess: () => {
        this.dismissBoxOpen.set(false);
        this.dismissReason.set('');
        this.answerEditorOpen.set(false);
      },
    });
  }

  reopen(questionId: string): void {
    this.store.reopenQuestion({
      payload: { questionId },
    });
  }

  removeQuestion(questionId: string): void {
    this.store.deleteQuestion({
      payload: { questionId },
    });
  }

  actorHandle(actorId: string): string {
    if (!actorId) return 'actor';
    return this.store.actorMapById()[actorId]?.handle ?? 'actor';
  }

  shortPriority(rank: number): string {
    return formatQuestionShortPriority(rank);
  }

  priorityTooltip(rank: number): string {
    return formatQuestionPriorityLabel(rank);
  }

  statusLabel(status: QuestionStatus): string {
    return formatQuestionStatusLabel(status);
  }

  priorityClass(rank: number): string {
    switch (rank) {
      case 1:
        return 'border-rose-500/40 text-rose-600 dark:text-rose-400 bg-rose-500/10';
      case 2:
        return 'border-amber-500/40 text-amber-600 dark:text-amber-400 bg-amber-500/10';
      case 4:
        return 'border-zinc-300 dark:border-zinc-800 text-zinc-400';
      case 0:
        return 'border-zinc-200 dark:border-zinc-800 text-zinc-400';
      default:
        return 'border-zinc-300 dark:border-zinc-700 text-zinc-600 dark:text-zinc-300';
    }
  }

  statusBadgeClass(status: QuestionStatus): string {
    switch (status) {
      case 'answered':
        return 'border-emerald-500/40 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300';
      case 'dismissed':
        return 'border-zinc-300 dark:border-zinc-700 bg-zinc-100 dark:bg-zinc-800 text-zinc-500 dark:text-zinc-400';
      default:
        return 'border-amber-500/40 bg-amber-500/15 text-amber-700 dark:text-amber-300';
    }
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
}
