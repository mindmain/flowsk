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
  QuestionAnswerMode,
  QuestionExternalReplyModel,
  QuestionModel,
  QuestionStatus,
  TaskModel,
  TrackerConnectionModel,
  formatQuestionPriorityLabel,
  formatQuestionShortPriority,
  formatQuestionStatusLabel,
  isSafeHttpUrl,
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

            @if (q.answerMode !== 'text') {
              <span
                class="text-[10px] font-mono px-1.5 py-0.5 rounded border border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300"
              >
                {{ answerModeLabel(q.answerMode) }}
              </span>
            }

            @if (showProjectBadge() && linkedProject(); as proj) {
              <span
                class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 border border-zinc-200 dark:border-zinc-700 text-zinc-600 dark:text-zinc-300"
                [title]="proj.name"
              >
                {{ proj.keyPrefix }}
              </span>
            }

            @if (branchInfo(); as bi) {
              <span
                class="inline-flex items-center gap-1 text-[10px] font-mono px-1.5 py-0.5 rounded border max-w-[190px]"
                [class]="
                  bi.inherited
                    ? 'border-dashed border-indigo-500/30 bg-indigo-500/5 text-indigo-600/85 dark:text-indigo-300/85'
                    : 'border-indigo-500/30 bg-indigo-500/10 text-indigo-700 dark:text-indigo-300'
                "
                [title]="bi.inherited ? 'Inherited branch: ' + bi.branch : 'Git branch: ' + bi.branch"
              >
                <svg class="w-2.5 h-2.5 shrink-0" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="2" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
                  <line x1="6" y1="3" x2="6" y2="15" />
                  <circle cx="18" cy="6" r="3" />
                  <circle cx="6" cy="18" r="3" />
                  <path d="M18 9a9 9 0 0 1-9 9" />
                </svg>
                <span class="truncate">{{ bi.branch }}</span>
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
        @if ((showGoalChip() && linkedObjective()) || (showTaskChip() && linkedTasks().length > 0)) {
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

            @if (showTaskChip()) {
              @for (task of linkedTasks(); track task.id) {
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

            @if (q.status === 'answered' && isStructured(q)) {
              @if (q.selectedOptionIds.length > 0) {
                <div class="flex flex-wrap items-center gap-1.5">
                  @for (optId of q.selectedOptionIds; track optId) {
                    <span
                      class="inline-flex items-center gap-1.5 px-2.5 py-1 rounded-md text-xs font-medium bg-emerald-500/15 border border-emerald-500/40 text-emerald-800 dark:text-emerald-200"
                    >
                      <span>{{ q.answerMode === 'multi_select' ? '☑' : '◉' }}</span>
                      <span>{{ optionLabelById(q, optId) }}</span>
                    </span>
                  }
                </div>
              }
              @if (extractCustomNote(q).length > 0) {
                <app-markdown-viewer [markdown]="extractCustomNote(q)" />
              }
            } @else if (q.answer.trim().length > 0) {
              <app-markdown-viewer [markdown]="q.answer" />
            } @else if (q.status === 'dismissed') {
              <p class="text-xs text-zinc-500 dark:text-zinc-400 italic">
                Dismissed without a recorded rationale.
              </p>
            }
          </div>
        } @else {
          <!-- Open / Submitted Question / Active Answer Editor -->
          <div class="pt-1 space-y-2.5">
            @if (q.status === 'submitted') {
              <div
                class="rounded-lg border border-sky-500/35 bg-sky-500/8 p-2.5 space-y-2.5"
              >
                <div class="flex flex-wrap items-start justify-between gap-2">
                  <div class="space-y-1 min-w-0 flex-1">
                    <div class="flex flex-wrap items-center gap-2 text-[11px] font-mono">
                      <span class="font-semibold text-sky-700 dark:text-sky-300">
                        {{
                          q.externalCommentId
                            ? 'Sent to ClickUp — awaiting client reply'
                            : 'Submitted externally — awaiting client reply'
                        }}
                      </span>
                      @if (q.submittedAt) {
                        <span class="text-sky-600/80 dark:text-sky-400/80">{{ formatTimestamp(q.submittedAt) }}</span>
                      }
                      @if (q.externalLastSyncedAt) {
                        <span class="text-zinc-500 dark:text-zinc-400">
                          · Synced {{ formatTimestamp(q.externalLastSyncedAt) }}
                        </span>
                      }
                    </div>
                    @if (q.externalCommentUrl && isSafeHttpUrl(q.externalCommentUrl)) {
                      <a
                        [href]="q.externalCommentUrl"
                        target="_blank"
                        rel="noopener noreferrer"
                        class="inline-flex items-center gap-1 text-[11px] font-mono text-sky-600 dark:text-sky-400 hover:underline"
                      >
                        Open in ClickUp ↗
                      </a>
                    }
                    @if (q.submittedNote.trim().length > 0) {
                      <p class="text-xs text-zinc-700 dark:text-zinc-300 break-words">
                        {{ q.submittedNote }}
                      </p>
                    }
                  </div>

                  <div class="flex flex-wrap items-center gap-1.5 shrink-0">
                    @if (q.externalCommentId) {
                      <button
                        type="button"
                        (click)="checkReplies(q.id)"
                        [disabled]="store.trackerSyncingReplies()"
                        class="px-2 py-1 rounded text-[11px] border border-sky-500/40 text-sky-700 dark:text-sky-300 hover:bg-sky-500/15 disabled:opacity-50 transition-colors"
                      >
                        {{ store.trackerSyncingReplies() ? 'Checking...' : 'Check Replies' }}
                      </button>
                    } @else {
                      <button
                        type="button"
                        (click)="openSubmitBox(q)"
                        [disabled]="store.saving()"
                        class="px-2 py-1 rounded text-[11px] border border-sky-500/40 text-sky-700 dark:text-sky-300 hover:bg-sky-500/15 disabled:opacity-50 transition-colors"
                      >
                        Update Note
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
                  </div>
                </div>

                @if (q.externalCommentId) {
                  @if (q.externalReplies.length > 0) {
                    <div class="space-y-2 pt-2 border-t border-sky-500/20">
                      <div class="text-[10px] font-mono uppercase tracking-wider text-sky-700/80 dark:text-sky-300/80">
                        External Discussion ({{ q.externalReplies.length }})
                      </div>
                      @for (reply of q.externalReplies; track reply.id || $index) {
                        <div
                          class="rounded-md border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-950/70 p-2.5 space-y-1.5"
                        >
                          <div class="flex flex-wrap items-center justify-between gap-2 text-[11px]">
                            <div class="flex flex-wrap items-center gap-1.5">
                              <span class="font-medium text-zinc-900 dark:text-zinc-100">
                                {{ reply.authorName || 'ClickUp User' }}
                              </span>
                              <span
                                class="text-[10px] font-mono px-1.5 py-0.5 rounded border"
                                [class]="
                                  reply.isSelf
                                    ? 'border-zinc-300 dark:border-zinc-700 bg-zinc-100 dark:bg-zinc-800 text-zinc-600 dark:text-zinc-300'
                                    : 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
                                "
                              >
                                {{ reply.isSelf ? 'You' : 'Client' }}
                              </span>
                              @if (reply.createdAt) {
                                <span class="font-mono text-[10px] text-zinc-400">
                                  {{ formatTimestamp(reply.createdAt) }}
                                </span>
                              }
                            </div>

                            <div class="flex items-center gap-1.5">
                              <button
                                type="button"
                                (click)="useReplyInEditor(q, reply)"
                                [disabled]="store.saving()"
                                class="px-2 py-0.5 rounded text-[10px] border border-zinc-200 dark:border-zinc-700 text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                              >
                                Use in Editor
                              </button>
                              <button
                                type="button"
                                (click)="acceptReplyAsAnswer(q, reply)"
                                [disabled]="store.saving() || !reply.body.trim()"
                                class="px-2 py-0.5 rounded text-[10px] bg-emerald-600 text-white font-medium hover:bg-emerald-500 disabled:opacity-50"
                              >
                                Accept as Answer
                              </button>
                            </div>
                          </div>

                          <div class="text-xs text-zinc-800 dark:text-zinc-200">
                            <app-markdown-viewer [markdown]="reply.body" />
                          </div>
                        </div>
                      }
                    </div>
                  } @else if (q.externalLastSyncedAt) {
                    <div class="text-[11px] text-zinc-500 dark:text-zinc-400 italic pt-1 border-t border-sky-500/15">
                      No replies yet.
                    </div>
                  }
                }
              </div>
            }

            @if (isStructured(q)) {
              <!-- Inline Option Box / Checkboxes Picker -->
              <div class="space-y-2">
                <div class="grid grid-cols-1 gap-1.5">
                  @for (opt of q.options; track opt.id) {
                    @let checked = isOptionSelected(opt.id);
                    <button
                      type="button"
                      (click)="toggleOption(q, opt.id)"
                      [disabled]="store.saving()"
                      class="w-full text-left px-3 py-2 rounded-lg border transition-colors flex items-start gap-2.5 disabled:opacity-50"
                      [class]="
                        checked
                          ? 'border-emerald-500/60 bg-emerald-500/10 text-zinc-900 dark:text-zinc-50'
                          : 'border-zinc-200 dark:border-zinc-800 bg-zinc-50/70 dark:bg-zinc-950/60 text-zinc-800 dark:text-zinc-200 hover:border-zinc-300 dark:hover:border-zinc-700'
                      "
                    >
                      <span
                        class="mt-0.5 shrink-0 w-4 h-4 flex items-center justify-center border text-[10px] font-bold"
                        [class]="
                          (q.answerMode === 'multi_select' ? 'rounded ' : 'rounded-full ') +
                          (checked
                            ? 'border-emerald-500 bg-emerald-500 text-white'
                            : 'border-zinc-400 dark:border-zinc-600 bg-white dark:bg-zinc-900')
                        "
                      >
                        @if (checked) {
                          <span>{{ q.answerMode === 'multi_select' ? '✓' : '•' }}</span>
                        }
                      </span>
                      <span class="min-w-0 flex-1 space-y-0.5">
                        <span class="flex flex-wrap items-center gap-1.5">
                          <span class="text-xs font-medium leading-tight">{{ opt.label }}</span>
                          @if (opt.recommended) {
                            <span
                              class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-emerald-500/15 border border-emerald-500/35 text-emerald-700 dark:text-emerald-300"
                            >
                              Recommended
                            </span>
                          }
                        </span>
                        @if (opt.description) {
                          <span class="block text-[11px] text-zinc-500 dark:text-zinc-400 leading-snug">
                            {{ opt.description }}
                          </span>
                        }
                      </span>
                    </button>
                  }
                </div>

                @if (q.allowCustomAnswer) {
                  <input
                    type="text"
                    [ngModel]="answerDraft()"
                    (ngModelChange)="answerDraft.set($event)"
                    placeholder="Optional note or custom answer..."
                    class="w-full px-3 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 placeholder:text-zinc-400 focus:outline-none focus:border-zinc-400 dark:focus:border-zinc-600"
                  />
                }

                <div class="flex flex-wrap items-center justify-between gap-2 pt-0.5">
                  <div class="flex flex-wrap items-center gap-1.5">
                    @if (q.status === 'open') {
                      @if (canPublishToClickUp()) {
                        <button
                          type="button"
                          (click)="openClickUpComposer(q)"
                          [disabled]="store.saving() || isPublishingToClickUp()"
                          class="px-2.5 py-1 rounded-md text-xs border border-indigo-500/40 text-indigo-700 dark:text-indigo-300 hover:bg-indigo-500/10 disabled:opacity-50 transition-colors"
                        >
                          Send to ClickUp
                        </button>
                      }
                      <button
                        type="button"
                        (click)="openSubmitBox(q)"
                        [disabled]="store.saving()"
                        class="px-2.5 py-1 rounded-md text-xs border border-sky-500/40 text-sky-700 dark:text-sky-300 hover:bg-sky-500/10 disabled:opacity-50 transition-colors"
                      >
                        Mark Submitted
                      </button>
                    }
                    @if (q.status === 'open' || q.status === 'submitted') {
                      <button
                        type="button"
                        (click)="toggleDismissBox()"
                        [disabled]="store.saving()"
                        class="px-2.5 py-1 rounded-md text-xs border border-zinc-200 dark:border-zinc-800 text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50 transition-colors"
                      >
                        Dismiss
                      </button>
                    }
                    <button
                      type="button"
                      (click)="removeQuestion(q.id)"
                      [disabled]="store.saving()"
                      class="px-2.5 py-1 rounded-md text-xs border border-rose-500/30 text-rose-600 dark:text-rose-400 hover:bg-rose-500/10 disabled:opacity-50 transition-colors"
                    >
                      Delete
                    </button>
                  </div>

                  <div class="flex items-center gap-2">
                    @if (answerEditorOpen() && q.status === 'answered') {
                      <button
                        type="button"
                        (click)="cancelAnswerEditor()"
                        [disabled]="store.saving()"
                        class="px-2.5 py-1 rounded text-[11px] text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200"
                      >
                        Cancel
                      </button>
                    }
                    <button
                      type="button"
                      (click)="submitStructuredAnswer(q)"
                      [disabled]="store.saving() || !canSubmitStructured(q)"
                      class="px-3 py-1 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:bg-zinc-800 dark:hover:bg-zinc-200 disabled:opacity-50 transition-colors"
                    >
                      Submit Answer
                    </button>
                  </div>
                </div>
              </div>
            } @else if (answerEditorOpen()) {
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
                  <div class="flex flex-wrap items-center gap-1.5">
                    @if (q.status === 'open') {
                      @if (canPublishToClickUp()) {
                        <button
                          type="button"
                          (click)="openClickUpComposer(q)"
                          [disabled]="store.saving() || isPublishingToClickUp()"
                          class="px-2.5 py-1 rounded text-[11px] border border-indigo-500/40 text-indigo-700 dark:text-indigo-300 hover:bg-indigo-500/10 disabled:opacity-50"
                        >
                          Send to ClickUp
                        </button>
                      }
                      <button
                        type="button"
                        (click)="openSubmitBox(q)"
                        [disabled]="store.saving()"
                        class="px-2.5 py-1 rounded text-[11px] border border-sky-500/40 text-sky-700 dark:text-sky-300 hover:bg-sky-500/10 disabled:opacity-50"
                      >
                        Mark Submitted
                      </button>
                    }
                    @if (q.status === 'open' || q.status === 'submitted') {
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
                  @if (q.status === 'open') {
                    @if (canPublishToClickUp()) {
                      <button
                        type="button"
                        (click)="openClickUpComposer(q)"
                        [disabled]="store.saving() || isPublishingToClickUp()"
                        class="px-2.5 py-1 rounded-md text-xs border border-indigo-500/40 text-indigo-700 dark:text-indigo-300 hover:bg-indigo-500/10 disabled:opacity-50 transition-colors"
                      >
                        Send to ClickUp
                      </button>
                    }
                    <button
                      type="button"
                      (click)="openSubmitBox(q)"
                      [disabled]="store.saving()"
                      class="px-2.5 py-1 rounded-md text-xs border border-sky-500/40 text-sky-700 dark:text-sky-300 hover:bg-sky-500/10 disabled:opacity-50 transition-colors"
                    >
                      Mark Submitted
                    </button>
                  }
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

            @if (clickUpComposerOpen() && primaryClickUpTask(); as cuTask) {
              <div
                class="rounded-lg border border-indigo-500/35 bg-indigo-50/50 dark:bg-indigo-950/25 p-3 space-y-2.5"
              >
                <div class="flex flex-wrap items-center justify-between gap-2 text-[11px]">
                  <span class="font-medium text-indigo-700 dark:text-indigo-300">
                    Post neutral comment to ClickUp task
                    <span class="font-mono ml-1">{{ cuTask.externalId }}</span>
                  </span>
                  <span class="text-zinc-500 dark:text-zinc-400">
                    No internal keys or branding included
                  </span>
                </div>

                @if (showPublishConnectionPicker()) {
                  <div class="max-w-xs">
                    <label class="block text-[10px] text-zinc-500 mb-1">ClickUp Connection</label>
                    <select
                      [ngModel]="clickUpConnectionId()"
                      (ngModelChange)="clickUpConnectionId.set($event)"
                      class="w-full px-2.5 py-1 rounded text-xs bg-white dark:bg-zinc-900 border border-indigo-300/60 dark:border-indigo-800 text-zinc-900 dark:text-zinc-100"
                    >
                      @for (conn of enabledClickUpConnections(); track conn.id) {
                        <option [value]="conn.id">{{ conn.displayName || 'ClickUp' }}</option>
                      }
                    </select>
                  </div>
                }

                <textarea
                  rows="6"
                  [ngModel]="clickUpCommentDraft()"
                  (ngModelChange)="clickUpCommentDraft.set($event)"
                  class="w-full p-2.5 rounded-md text-xs font-mono leading-relaxed bg-white dark:bg-zinc-900 border border-indigo-300/60 dark:border-indigo-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
                ></textarea>

                <div class="flex flex-wrap items-center justify-between gap-2">
                  <label class="inline-flex items-center gap-2 text-[11px] text-zinc-700 dark:text-zinc-300 cursor-pointer select-none">
                    <input
                      type="checkbox"
                      [ngModel]="clickUpNotifyAll()"
                      (ngModelChange)="clickUpNotifyAll.set($event)"
                    />
                    <span>Notify assignees</span>
                  </label>

                  <div class="flex items-center gap-2">
                    <button
                      type="button"
                      (click)="cancelClickUpComposer()"
                      [disabled]="isPublishingToClickUp()"
                      class="px-2.5 py-1 rounded text-[11px] text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200"
                    >
                      Cancel
                    </button>
                    <button
                      type="button"
                      (click)="confirmPublishToClickUp(q.id, cuTask.externalId)"
                      [disabled]="isPublishingToClickUp() || !clickUpCommentDraft().trim()"
                      class="px-3 py-1 rounded-md bg-indigo-600 text-white text-[11px] font-medium hover:bg-indigo-500 disabled:opacity-50"
                    >
                      {{ isPublishingToClickUp() ? 'Posting...' : 'Post Comment to ClickUp' }}
                    </button>
                  </div>
                </div>
              </div>
            }

            @if (submitBoxOpen()) {
              <div
                class="rounded-lg border border-sky-500/35 bg-sky-50/60 dark:bg-sky-950/25 p-2.5 space-y-2"
              >
                <input
                  type="text"
                  [ngModel]="submitNote()"
                  (ngModelChange)="submitNote.set($event)"
                  placeholder="Optional external tracking note (e.g., ClickUp #CU-881 comment link)..."
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-sky-300/60 dark:border-sky-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
                />
                <div class="flex justify-end gap-2">
                  <button
                    type="button"
                    (click)="cancelSubmit()"
                    [disabled]="store.saving()"
                    class="px-2.5 py-1 rounded text-[11px] text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200"
                  >
                    Cancel
                  </button>
                  <button
                    type="button"
                    (click)="confirmSubmit(q.id)"
                    [disabled]="store.saving()"
                    class="px-3 py-1 rounded-md bg-sky-600 text-white text-[11px] font-medium hover:bg-sky-700 disabled:opacity-50"
                  >
                    Confirm Submitted
                  </button>
                </div>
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
  protected readonly isSafeHttpUrl = isSafeHttpUrl;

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
  readonly selectedOptionIds = signal<string[]>([]);
  readonly clickUpComposerOpen = signal<boolean>(false);
  readonly clickUpCommentDraft = signal<string>('');
  readonly clickUpNotifyAll = signal<boolean>(false);
  readonly clickUpConnectionId = signal<string>('');
  readonly submitBoxOpen = signal<boolean>(false);
  readonly submitNote = signal<string>('');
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

  readonly branchInfo = computed<{ branch: string; inherited: boolean } | null>(() =>
    this.store.questionBranchInfo(this.question()),
  );

  readonly linkedTasks = computed<readonly TaskModel[]>(() => {
    const q = this.question();
    const tids = q.taskIds.length > 0 ? q.taskIds : q.taskId ? [q.taskId] : [];
    const byId = this.store.taskMapById();
    const resolved: TaskModel[] = [];
    for (const tid of tids) {
      const t = byId[tid];
      if (t) {
        resolved.push(t);
      }
    }
    return resolved;
  });

  readonly primaryClickUpTask = computed<TaskModel | null>(() => {
    for (const t of this.linkedTasks()) {
      if (t.externalProvider?.toLowerCase() === 'clickup' && t.externalId.trim().length > 0) {
        return t;
      }
    }
    return null;
  });

  readonly enabledClickUpConnections = computed<readonly TrackerConnectionModel[]>(() =>
    this.store
      .trackerConnections()
      .filter((c) => c.provider === 'TRACKER_PROVIDER_CLICKUP' && c.enabled && c.hasApiToken),
  );

  readonly projectClickUpBinding = computed(() => {
    const pid = this.question().projectId;
    return (
      this.store
        .trackerBindings()
        .find((b) => b.projectId === pid && b.provider === 'TRACKER_PROVIDER_CLICKUP' && b.enabled) ??
      null
    );
  });

  readonly showPublishConnectionPicker = computed<boolean>(
    () => !this.projectClickUpBinding() && this.enabledClickUpConnections().length > 1,
  );

  readonly canPublishToClickUp = computed<boolean>(() => {
    const q = this.question();
    if (q.status !== 'open' || Boolean(q.externalCommentId) || !this.primaryClickUpTask()) {
      return false;
    }
    const conns = this.enabledClickUpConnections();
    if (conns.length === 0) {
      return false;
    }
    const binding = this.projectClickUpBinding();
    if (binding) {
      return conns.some((c) => c.id === binding.connectionId);
    }
    return true;
  });

  readonly isPublishingToClickUp = computed<boolean>(
    () => this.store.trackerPublishingQuestionId() === this.question().id,
  );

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
        this.selectedOptionIds.set([]);
        this.clickUpComposerOpen.set(false);
        this.clickUpCommentDraft.set('');
        this.clickUpNotifyAll.set(false);
        this.clickUpConnectionId.set('');
        this.submitBoxOpen.set(false);
        this.submitNote.set('');
        this.dismissBoxOpen.set(false);
        this.dismissReason.set('');
      }
    });
  }

  isStructured(q: QuestionModel): boolean {
    return q.answerMode !== 'text' && q.options.length > 0;
  }

  answerModeLabel(mode: QuestionAnswerMode): string {
    return mode === 'multi_select' ? 'Checkboxes' : 'Option Box';
  }

  isOptionSelected(optionId: string): boolean {
    return this.selectedOptionIds().includes(optionId);
  }

  toggleOption(q: QuestionModel, optionId: string): void {
    const current = this.selectedOptionIds();
    if (q.answerMode === 'multi_select') {
      if (current.includes(optionId)) {
        this.selectedOptionIds.set(current.filter((id) => id !== optionId));
      } else {
        this.selectedOptionIds.set([...current, optionId]);
      }
      return;
    }
    this.selectedOptionIds.set(current.includes(optionId) ? [] : [optionId]);
  }

  optionLabelById(q: QuestionModel, optionId: string): string {
    const match = q.options.find((opt) => opt.id.toLowerCase() === optionId.toLowerCase());
    return match ? match.label : optionId;
  }

  extractCustomNote(q: QuestionModel): string {
    if (q.selectedOptionIds.length === 0) {
      return q.answer.trim();
    }
    const marker = '\n\nNote: ';
    const idx = q.answer.indexOf(marker);
    if (idx === -1) {
      return '';
    }
    return q.answer.slice(idx + marker.length).trim();
  }

  canSubmitStructured(q: QuestionModel): boolean {
    if (this.selectedOptionIds().length > 0) {
      return true;
    }
    return q.allowCustomAnswer && this.answerDraft().trim().length > 0;
  }

  openNewAnswerEditor(): void {
    this.dismissBoxOpen.set(false);
    this.answerViewMode.set('edit');
    this.answerDraft.set('');
    this.selectedOptionIds.set([]);
    this.answerEditorOpen.set(true);
  }

  startEditAnswer(q: QuestionModel): void {
    this.dismissBoxOpen.set(false);
    this.answerViewMode.set('edit');
    if (this.isStructured(q)) {
      this.selectedOptionIds.set([...q.selectedOptionIds]);
      this.answerDraft.set(this.extractCustomNote(q));
    } else {
      this.selectedOptionIds.set([]);
      this.answerDraft.set(q.answer);
    }
    this.answerEditorOpen.set(true);
  }

  cancelAnswerEditor(): void {
    this.answerEditorOpen.set(false);
    this.answerDraft.set('');
    this.selectedOptionIds.set([]);
  }

  submitStructuredAnswer(q: QuestionModel): void {
    if (!this.canSubmitStructured(q)) {
      return;
    }
    const selected = this.selectedOptionIds();
    const note = q.allowCustomAnswer ? this.answerDraft().trim() : '';
    this.store.answerQuestion({
      payload: {
        questionId: q.id,
        answer: note,
        selectedOptionIds: selected,
      },
      onSuccess: () => {
        this.answerEditorOpen.set(false);
        this.answerDraft.set('');
        this.selectedOptionIds.set([]);
      },
    });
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

  openClickUpComposer(q: QuestionModel): void {
    this.answerEditorOpen.set(false);
    this.submitBoxOpen.set(false);
    this.dismissBoxOpen.set(false);
    this.clickUpCommentDraft.set(buildNeutralClickUpComment(q));
    this.clickUpNotifyAll.set(false);
    const binding = this.projectClickUpBinding();
    this.clickUpConnectionId.set(binding?.connectionId ?? this.enabledClickUpConnections()[0]?.id ?? '');
    this.clickUpComposerOpen.set(true);
  }

  cancelClickUpComposer(): void {
    this.clickUpComposerOpen.set(false);
    this.clickUpCommentDraft.set('');
    this.clickUpNotifyAll.set(false);
    this.clickUpConnectionId.set('');
  }

  confirmPublishToClickUp(questionId: string, externalTaskId: string): void {
    const body = this.clickUpCommentDraft().trim();
    if (!body) {
      return;
    }
    const binding = this.projectClickUpBinding();
    const connId = binding?.connectionId || this.clickUpConnectionId() || undefined;
    this.store.publishQuestionToClickUp({
      payload: {
        questionId,
        connectionId: connId,
        externalTaskId,
        commentBody: body,
        notifyAll: this.clickUpNotifyAll(),
      },
      onSuccess: () => {
        this.cancelClickUpComposer();
      },
    });
  }

  checkReplies(questionId: string): void {
    this.store.syncClickUpQuestionReplies({
      payload: { questionId },
    });
  }

  useReplyInEditor(q: QuestionModel, reply: QuestionExternalReplyModel): void {
    const text = reply.body.trim();
    if (!text) {
      return;
    }
    this.clickUpComposerOpen.set(false);
    this.submitBoxOpen.set(false);
    this.dismissBoxOpen.set(false);
    if (this.isStructured(q)) {
      if (!q.allowCustomAnswer) {
        this.store.notifyToast('Custom note is disabled for this question — select matching option(s) above.');
        return;
      }
      this.answerDraft.set(text);
      return;
    }
    this.answerViewMode.set('edit');
    this.answerDraft.set(text);
    this.answerEditorOpen.set(true);
  }

  acceptReplyAsAnswer(q: QuestionModel, reply: QuestionExternalReplyModel): void {
    const text = reply.body.trim();
    if (!text) {
      return;
    }
    if (!this.isStructured(q)) {
      this.store.answerQuestion({
        payload: { questionId: q.id, answer: text },
      });
      return;
    }
    const lower = text.toLowerCase();
    const exactOpt = q.options.find(
      (opt) => opt.id.toLowerCase() === lower || opt.label.toLowerCase() === lower,
    );
    if (exactOpt) {
      this.selectedOptionIds.set([exactOpt.id]);
      if (q.allowCustomAnswer) {
        this.answerDraft.set(text);
      }
      this.store.notifyToast(`Selected "${exactOpt.label}" — review and click Submit Answer.`);
      return;
    }
    if (q.allowCustomAnswer) {
      this.answerDraft.set(text);
      this.store.notifyToast('Pre-filled custom answer note — review and click Submit Answer.');
      return;
    }
    this.store.notifyToast('Reply does not match an option — select one above and click Submit Answer.');
  }

  openSubmitBox(q: QuestionModel): void {
    this.clickUpComposerOpen.set(false);
    this.dismissBoxOpen.set(false);
    this.submitNote.set(q.submittedNote ?? '');
    this.submitBoxOpen.set(true);
  }

  cancelSubmit(): void {
    this.submitBoxOpen.set(false);
    this.submitNote.set('');
  }

  confirmSubmit(questionId: string): void {
    this.store.submitQuestion({
      payload: { questionId, note: this.submitNote().trim() || undefined },
      onSuccess: () => {
        this.submitBoxOpen.set(false);
        this.submitNote.set('');
      },
    });
  }

  toggleDismissBox(): void {
    const next = !this.dismissBoxOpen();
    if (next) {
      this.clickUpComposerOpen.set(false);
      this.submitBoxOpen.set(false);
    }
    this.dismissBoxOpen.set(next);
  }

  cancelDismiss(): void {
    this.dismissBoxOpen.set(false);
    this.dismissReason.set('');
  }

  confirmDismiss(questionId: string): void {
    this.store.dismissQuestion({
      payload: { questionId, reason: this.dismissReason().trim() || undefined },
      onSuccess: () => {
        this.submitBoxOpen.set(false);
        this.submitNote.set('');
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
      case 'submitted':
        return 'border-sky-500/40 bg-sky-500/15 text-sky-700 dark:text-sky-300';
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

/**
 * Formats a compact, neutral Markdown comment matching the backend
 * `FormatNeutralExternalQuestionComment` helper byte-for-byte.
 *
 * Zero-Branding Invariant:
 *   NEVER emit "Flowsk", "flowsk", internal question keys (e.g., "PRJ-Q1"),
 *   or agent markers (e.g., "claude:" or "flowsk:").
 */
function buildNeutralClickUpComment(q: QuestionModel): string {
  const sections: string[] = [];
  const title = q.title.trim();
  if (title) {
    sections.push(`**${title}**`);
  }
  const ctxBody = q.context.trim();
  if (ctxBody) {
    sections.push(ctxBody);
  }
  if (q.options.length > 0) {
    const lines = q.options.map((opt, idx) => {
      let line = `${idx + 1}. **${opt.label.trim()}**`;
      const desc = opt.description.trim();
      if (desc) {
        line += `: ${desc}`;
      }
      if (opt.recommended) {
        line += ' (recommended)';
      }
      return line;
    });
    let optionsBlock = `**Options**\n${lines.join('\n')}`;
    if (q.allowCustomAnswer) {
      optionsBlock += '\n\nA different answer is also fine.';
    }
    sections.push(optionsBlock);
  }
  sections.push('Reply to this comment to answer.');
  return sections.join('\n\n');
}
