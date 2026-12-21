import { CommonModule, isPlatformBrowser } from '@angular/common';
import {
  ChangeDetectionStrategy,
  Component,
  DestroyRef,
  PLATFORM_ID,
  computed,
  effect,
  inject,
  signal,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  ProjectModel,
  ProjectWebhookConfigModel,
  ProjectWebhookModel,
  WebhookDeliveryModel,
  WebhookEventDescriptorModel,
  isSafeHttpUrl,
} from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';

interface EventCategoryGroup {
  readonly key: string;
  readonly label: string;
  readonly events: readonly WebhookEventDescriptorModel[];
}

const KEY_AUTOMATION_PRESET: readonly string[] = [
  'plan.completed',
  'question.all_answered',
  'objective.questions_resolved',
  'question.created',
  'question.answered',
  'goal.achieved',
];

const QUESTIONS_PRESET: readonly string[] = [
  'question.created',
  'question.updated',
  'question.submitted',
  'question.answered',
  'question.reopened',
  'question.dismissed',
  'question.external_reply_received',
  'question.all_answered',
  'objective.questions_resolved',
];

const TASKS_PRESET: readonly string[] = [
  'task.created',
  'task.updated',
  'task.status_changed',
  'task.claimed',
  'task.released',
  'task.commented',
  'task.deleted',
];

const CATEGORY_LABELS: Readonly<Record<string, string>> = {
  automation: 'Automation',
  goals: 'Goals & Planning',
  questions: 'Questions',
  tasks: 'Tasks',
  project: 'Project',
};

/**
 * Per-project outbound HTTP POST webhooks configuration view.
 * Displays the shared project security token visibly in clear monospace text,
 * provides copy/rotate actions, header & payload documentation, grouped event
 * selection (including `*` all-events mode), webhook CRUD + test trigger, and
 * recent delivery inspection with retry support.
 */
@Component({
  selector: 'app-webhooks-settings',
  standalone: true,
  imports: [CommonModule, FormsModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="space-y-5">
      @if (store.webhookError(); as errMsg) {
        <div
          class="px-3.5 py-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300 text-xs flex items-center justify-between gap-3"
        >
          <span>{{ errMsg }}</span>
          <button
            type="button"
            (click)="store.dismissWebhookError()"
            class="px-1.5 py-0.5 rounded border border-rose-500/30 text-[10px] hover:bg-rose-500/10"
            aria-label="Dismiss webhook error"
          >
            ×
          </button>
        </div>
      }

      @if (store.visibleProjects().length === 0) {
        <div class="p-8 rounded-xl border border-dashed border-zinc-200 dark:border-zinc-800 text-center text-xs text-zinc-500">
          Create a project first to configure outbound webhooks and its shared security token.
        </div>
      } @else {
        <!-- Project Scope Selector & KPI Strip -->
        <section class="rounded-xl border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/50 p-4 flex flex-wrap items-center justify-between gap-4">
          <div class="flex flex-wrap items-center gap-3 min-w-0">
            <label for="webhook-project-select" class="text-xs font-medium text-zinc-600 dark:text-zinc-300">
              Project Scope
            </label>
            <select
              id="webhook-project-select"
              [ngModel]="selectedProjectId()"
              (ngModelChange)="onProjectChange($event)"
              class="min-w-56 px-3 py-1.5 rounded-md text-xs font-medium bg-zinc-50 dark:bg-zinc-950 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
            >
              @for (p of store.visibleProjects(); track p.id) {
                <option [value]="p.id">{{ p.keyPrefix }} · {{ p.name }}</option>
              }
            </select>
          </div>

          <div class="flex flex-wrap items-center gap-2 text-[11px] font-mono">
            @if (selectedProject(); as proj) {
              <span class="px-2 py-1 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-200">
                {{ proj.keyPrefix }}
              </span>
            }
            <span class="px-2 py-1 rounded bg-emerald-500/10 border border-emerald-500/30 text-emerald-700 dark:text-emerald-300">
              {{ enabledProjectWebhooksCount() }} active
            </span>
            <span class="px-2 py-1 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-600 dark:text-zinc-300">
              {{ projectWebhooks().length }} total webhook{{ projectWebhooks().length === 1 ? '' : 's' }}
            </span>
          </div>
        </section>

        <!-- Section 1: Project Security Token Card (Intentionally Visible) -->
        <section class="rounded-xl border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/50 p-5 space-y-4">
          <div class="flex flex-wrap items-start justify-between gap-3">
            <div class="space-y-1">
              <div class="flex flex-wrap items-center gap-2">
                <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">
                  Project Security Token
                </h2>
                <span class="text-[10px] font-mono px-1.5 py-0.5 rounded border border-sky-500/35 bg-sky-500/10 text-sky-700 dark:text-sky-300">
                  Internal Project Token · Visible
                </span>
              </div>
              <p class="text-[11px] text-zinc-500 dark:text-zinc-400 max-w-2xl">
                Shared by every webhook in this project. Flowsk sends it in <code class="font-mono text-zinc-700 dark:text-zinc-200">X-Flowsk-Token</code>
                alongside an HMAC-SHA256 digest in <code class="font-mono text-zinc-700 dark:text-zinc-200">X-Flowsk-Signature-256</code>.
              </p>
            </div>

            <button
              type="button"
              (click)="showHeadersDocs.set(!showHeadersDocs())"
              class="px-2.5 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-700 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800"
            >
              {{ showHeadersDocs() ? 'Hide' : 'Show' }} HTTP Headers &amp; Sample Payload
            </button>
          </div>

          <div class="p-3 rounded-lg border border-zinc-200 dark:border-zinc-800 bg-zinc-50 dark:bg-zinc-950/70 flex flex-wrap items-center justify-between gap-3">
            <code class="text-xs font-mono text-zinc-900 dark:text-zinc-100 break-all select-all flex-1 min-w-0">
              {{ currentConfig()?.signingToken || 'Loading token...' }}
            </code>

            <div class="flex flex-wrap items-center gap-2 shrink-0">
              <button
                type="button"
                (click)="copyToken()"
                [disabled]="!currentConfig()?.signingToken"
                class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs font-medium text-zinc-800 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
              >
                {{ tokenCopied() ? 'Copied!' : 'Copy Token' }}
              </button>

              @if (confirmingRotate()) {
                <button
                  type="button"
                  (click)="confirmRotateToken()"
                  [disabled]="store.webhookSaving()"
                  class="px-3 py-1.5 rounded-md bg-rose-600 text-white text-xs font-medium hover:bg-rose-500 disabled:opacity-50"
                >
                  {{ store.webhookSaving() ? 'Rotating...' : 'Confirm Rotate' }}
                </button>
                <button
                  type="button"
                  (click)="confirmingRotate.set(false)"
                  [disabled]="store.webhookSaving()"
                  class="px-2.5 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                >
                  Cancel
                </button>
              } @else {
                <button
                  type="button"
                  (click)="confirmingRotate.set(true)"
                  [disabled]="store.webhookSaving() || !currentConfig()"
                  class="px-3 py-1.5 rounded-md border border-amber-500/40 text-amber-700 dark:text-amber-300 text-xs font-medium hover:bg-amber-500/10 disabled:opacity-50"
                >
                  Regenerate Token
                </button>
              }
            </div>
          </div>

          @if (confirmingRotate()) {
            <p class="text-[11px] text-amber-700 dark:text-amber-300">
              Rotating invalidates the current token immediately for all webhooks in this project. Update downstream listeners afterwards.
            </p>
          }

          @if (showHeadersDocs()) {
            <div class="grid grid-cols-1 lg:grid-cols-2 gap-3 pt-2 border-t border-zinc-200/70 dark:border-zinc-800/70">
              <div class="p-3 rounded-lg bg-zinc-950 text-zinc-200 border border-zinc-800 space-y-1.5">
                <div class="text-[10px] font-mono uppercase tracking-wider text-zinc-400">Outbound HTTP POST Headers</div>
                <pre class="text-[11px] font-mono leading-relaxed overflow-x-auto whitespace-pre">{{ headersSample() }}</pre>
              </div>
              <div class="p-3 rounded-lg bg-zinc-950 text-zinc-200 border border-zinc-800 space-y-1.5">
                <div class="text-[10px] font-mono uppercase tracking-wider text-zinc-400">Sample JSON Payload</div>
                <pre class="text-[11px] font-mono leading-relaxed overflow-x-auto whitespace-pre">{{ payloadSample() }}</pre>
              </div>
            </div>
          }
        </section>

        <!-- Section 2: Project Webhook Subscriptions -->
        <section class="rounded-xl border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/50 p-5 space-y-4">
          <div class="flex flex-wrap items-start justify-between gap-3">
            <div>
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100 flex items-center gap-2">
                <span>Outbound Webhooks</span>
                <span class="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-600 dark:text-zinc-300">
                  {{ projectWebhooks().length }}
                </span>
              </h2>
              <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                Trigger external workflows on <code class="font-mono">plan.completed</code>, <code class="font-mono">question.all_answered</code>, question updates, or every project event (<code class="font-mono">*</code>).
              </p>
            </div>

            <button
              type="button"
              (click)="openNewWebhookForm()"
              [disabled]="store.webhookSaving()"
              class="px-3 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:opacity-90 disabled:opacity-50"
            >
              + New Webhook
            </button>
          </div>

          <!-- Collapsible Add / Edit Webhook Form -->
          @if (showWebhookForm()) {
            <div class="p-4 rounded-lg bg-zinc-50/80 dark:bg-zinc-950/60 border border-zinc-200 dark:border-zinc-800 space-y-4">
              <div class="flex flex-wrap items-center justify-between gap-2">
                <span class="text-xs font-medium text-zinc-800 dark:text-zinc-200">
                  {{ editingWebhookId() ? 'Edit Webhook Subscription' : 'Create Project Webhook' }}
                </span>
                <label class="inline-flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300 cursor-pointer select-none">
                  <input
                    type="checkbox"
                    [ngModel]="enabledDraft()"
                    (ngModelChange)="enabledDraft.set($event)"
                  />
                  <span>Enabled</span>
                </label>
              </div>

              <div class="grid grid-cols-1 md:grid-cols-3 gap-3">
                <div>
                  <label class="block text-[11px] text-zinc-500 mb-1">Display Name (optional)</label>
                  <input
                    type="text"
                    [ngModel]="nameDraft()"
                    (ngModelChange)="nameDraft.set($event)"
                    placeholder="Automation Trigger"
                    class="w-full px-3 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                  />
                </div>
                <div class="md:col-span-2">
                  <label class="block text-[11px] text-zinc-500 mb-1">Target Endpoint URL (HTTP / HTTPS POST)</label>
                  <input
                    type="url"
                    [ngModel]="targetUrlDraft()"
                    (ngModelChange)="targetUrlDraft.set($event)"
                    placeholder="https://n8n.internal/webhook/flowsk"
                    class="w-full px-3 py-1.5 rounded-md text-xs font-mono bg-white dark:bg-zinc-900 border text-zinc-900 dark:text-zinc-100 focus:outline-none"
                    [class]="
                      targetUrlDraft().trim() && !isTargetUrlValid()
                        ? 'border-rose-500/70'
                        : 'border-zinc-200 dark:border-zinc-800 focus:border-zinc-400'
                    "
                  />
                  @if (targetUrlDraft().trim() && !isTargetUrlValid()) {
                    <p class="mt-1 text-[11px] text-rose-500">Enter a valid http:// or https:// URL with a host.</p>
                  }
                </div>
              </div>

              <!-- Event Subscriptions Picker -->
              <div class="space-y-3 pt-2 border-t border-zinc-200/70 dark:border-zinc-800/70">
                <div class="flex flex-wrap items-center justify-between gap-2">
                  <span class="text-xs font-medium text-zinc-800 dark:text-zinc-200">
                    Event Subscriptions
                    <span class="ml-1 text-[11px] font-mono text-zinc-500">
                      ({{ allEventsSelected() ? 'All events *' : selectedEventCount() + ' selected' }})
                    </span>
                  </span>

                  <div class="flex flex-wrap items-center gap-1.5">
                    <button
                      type="button"
                      (click)="applyPreset('automation')"
                      class="px-2 py-0.5 rounded border border-zinc-200 dark:border-zinc-700 text-[10px] font-mono text-zinc-600 dark:text-zinc-300 hover:bg-zinc-200/60 dark:hover:bg-zinc-800"
                    >
                      Key Automation
                    </button>
                    <button
                      type="button"
                      (click)="applyPreset('questions')"
                      class="px-2 py-0.5 rounded border border-zinc-200 dark:border-zinc-700 text-[10px] font-mono text-zinc-600 dark:text-zinc-300 hover:bg-zinc-200/60 dark:hover:bg-zinc-800"
                    >
                      Questions Lifecycle
                    </button>
                    <button
                      type="button"
                      (click)="applyPreset('tasks')"
                      class="px-2 py-0.5 rounded border border-zinc-200 dark:border-zinc-700 text-[10px] font-mono text-zinc-600 dark:text-zinc-300 hover:bg-zinc-200/60 dark:hover:bg-zinc-800"
                    >
                      All Tasks
                    </button>
                    <button
                      type="button"
                      (click)="clearSelectedEvents()"
                      class="px-2 py-0.5 rounded border border-zinc-200 dark:border-zinc-700 text-[10px] font-mono text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                    >
                      Clear
                    </button>
                  </div>
                </div>

                <!-- Master Toggle: All Application Events (*) -->
                <label
                  class="flex items-start gap-2.5 p-3 rounded-lg border cursor-pointer transition-colors"
                  [class]="
                    allEventsSelected()
                      ? 'border-emerald-500/50 bg-emerald-500/10'
                      : 'border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/60 hover:border-zinc-300 dark:hover:border-zinc-700'
                  "
                >
                  <input
                    type="checkbox"
                    class="mt-0.5"
                    [ngModel]="allEventsSelected()"
                    (ngModelChange)="toggleAllEvents($event)"
                  />
                  <div class="min-w-0">
                    <div class="text-xs font-semibold text-zinc-900 dark:text-zinc-100 flex items-center gap-2">
                      <span>All Application Events</span>
                      <code class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-200/80 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-200">*</code>
                    </div>
                    <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                      Deliver every event emitted in this project. Uncheck to select specific triggers below.
                    </p>
                  </div>
                </label>

                <!-- Highlighted Key Automation Triggers -->
                @if (featuredEvents().length > 0) {
                  <div class="space-y-1.5">
                    <div class="text-[10px] font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
                      Key Automation Triggers
                    </div>
                    <div class="grid grid-cols-1 md:grid-cols-2 gap-2">
                      @for (ev of featuredEvents(); track ev.eventType) {
                        <label
                          class="flex items-start gap-2 p-2.5 rounded-lg border text-xs transition-colors"
                          [class]="eventCardClass(ev.eventType)"
                        >
                          <input
                            type="checkbox"
                            class="mt-0.5"
                            [disabled]="allEventsSelected()"
                            [checked]="isEventChecked(ev.eventType)"
                            (change)="toggleEvent(ev.eventType)"
                          />
                          <div class="min-w-0">
                            <div class="flex flex-wrap items-center gap-1.5">
                              <span class="font-medium text-zinc-900 dark:text-zinc-100">{{ ev.label }}</span>
                              <code class="text-[10px] font-mono text-zinc-500">{{ ev.eventType }}</code>
                            </div>
                            <p class="text-[11px] text-zinc-500 dark:text-zinc-400">{{ ev.description }}</p>
                          </div>
                        </label>
                      }
                    </div>
                  </div>
                }

                <!-- Remaining Events Grouped by Category -->
                @if (groupedOtherEvents().length > 0) {
                  <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
                    @for (group of groupedOtherEvents(); track group.key) {
                      <div class="p-3 rounded-lg border border-zinc-200/80 dark:border-zinc-800/80 bg-white dark:bg-zinc-900/40 space-y-2">
                        <div class="text-[10px] font-semibold uppercase tracking-wider text-zinc-500 dark:text-zinc-400">
                          {{ group.label }}
                        </div>
                        <div class="space-y-1.5">
                          @for (ev of group.events; track ev.eventType) {
                            <label
                              class="flex items-start gap-2 text-xs"
                              [class]="allEventsSelected() ? 'opacity-50 cursor-not-allowed' : 'cursor-pointer'"
                            >
                              <input
                                type="checkbox"
                                class="mt-0.5"
                                [disabled]="allEventsSelected()"
                                [checked]="isEventChecked(ev.eventType)"
                                (change)="toggleEvent(ev.eventType)"
                              />
                              <div class="min-w-0">
                                <div class="flex flex-wrap items-center gap-1.5">
                                  <span class="text-zinc-800 dark:text-zinc-200">{{ ev.label }}</span>
                                  <code class="text-[10px] font-mono text-zinc-500">{{ ev.eventType }}</code>
                                </div>
                              </div>
                            </label>
                          }
                        </div>
                      </div>
                    }
                  </div>
                }
              </div>

              <div class="flex justify-end gap-2 pt-2 border-t border-zinc-200/70 dark:border-zinc-800/70">
                @if (projectWebhooks().length > 0 || editingWebhookId()) {
                  <button
                    type="button"
                    (click)="cancelWebhookForm()"
                    [disabled]="store.webhookSaving()"
                    class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                  >
                    Cancel
                  </button>
                }
                <button
                  type="button"
                  (click)="saveWebhook()"
                  [disabled]="!canSaveWebhook() || store.webhookSaving()"
                  class="px-3.5 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:opacity-90 disabled:opacity-50"
                >
                  {{
                    store.webhookSaving()
                      ? 'Saving...'
                      : editingWebhookId()
                        ? 'Save Changes'
                        : 'Create Webhook'
                  }}
                </button>
              </div>
            </div>
          }

          <!-- Existing Webhooks Cards -->
          @if (projectWebhooks().length > 0) {
            <div class="space-y-2.5">
              @for (wh of projectWebhooks(); track wh.id) {
                <div
                  class="p-4 rounded-lg border bg-white dark:bg-zinc-950/60 space-y-2.5"
                  [class]="
                    editingWebhookId() === wh.id
                      ? 'border-sky-500/60 ring-1 ring-sky-500/20'
                      : 'border-zinc-200 dark:border-zinc-800'
                  "
                >
                  <div class="flex flex-wrap items-start justify-between gap-3">
                    <div class="space-y-1 min-w-0 flex-1">
                      <div class="flex flex-wrap items-center gap-2">
                        <span class="text-xs font-semibold text-zinc-900 dark:text-zinc-100">
                          {{ webhookDisplayName(wh) }}
                        </span>
                        <span
                          class="text-[10px] font-mono px-1.5 py-0.5 rounded border"
                          [class]="
                            wh.enabled
                              ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
                              : 'border-zinc-300 dark:border-zinc-700 bg-zinc-100 dark:bg-zinc-800 text-zinc-500'
                          "
                        >
                          {{ wh.enabled ? 'Enabled' : 'Paused' }}
                        </span>
                        <span
                          class="text-[10px] font-mono px-1.5 py-0.5 rounded border"
                          [class]="healthBadgeClass(wh)"
                        >
                          {{ healthBadgeLabel(wh) }}
                        </span>
                      </div>

                      <div class="text-[11px] font-mono text-zinc-600 dark:text-zinc-400 break-all">
                        {{ wh.targetUrl }}
                      </div>

                      <div class="flex flex-wrap items-center gap-1 pt-0.5">
                        @for (ev of visibleWebhookEvents(wh); track ev) {
                          <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-300">
                            {{ ev === '*' ? 'all events (*)' : ev }}
                          </span>
                        }
                        @if (wh.events.length > 6) {
                          <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-500">
                            +{{ wh.events.length - 6 }} more
                          </span>
                        }
                      </div>

                      @if (wh.lastDeliveredAt || wh.lastError) {
                        <div class="text-[11px] text-zinc-500 dark:text-zinc-400 flex flex-wrap items-center gap-2 pt-0.5">
                          @if (wh.lastDeliveredAt) {
                            <span>Last delivery {{ formatTimestamp(wh.lastDeliveredAt) }}</span>
                          }
                          @if (wh.lastError) {
                            <span class="text-rose-500 truncate max-w-xl">· {{ wh.lastError }}</span>
                          }
                        </div>
                      }
                    </div>

                    <div class="flex flex-wrap items-center gap-1.5 shrink-0">
                      <button
                        type="button"
                        (click)="sendTest(wh)"
                        [disabled]="store.webhookTestingId() === wh.id"
                        class="px-2.5 py-1 rounded bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-[11px] font-medium hover:opacity-90 disabled:opacity-50"
                      >
                        {{ store.webhookTestingId() === wh.id ? 'Sending...' : 'Send Test' }}
                      </button>
                      <button
                        type="button"
                        (click)="toggleEnabled(wh)"
                        [disabled]="store.webhookSaving()"
                        class="px-2.5 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                      >
                        {{ wh.enabled ? 'Pause' : 'Enable' }}
                      </button>
                      <button
                        type="button"
                        (click)="editWebhook(wh)"
                        class="px-2.5 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                      >
                        Edit
                      </button>
                      @if (confirmingDeleteId() === wh.id) {
                        <button
                          type="button"
                          (click)="confirmDeleteWebhook(wh.id)"
                          [disabled]="store.webhookSaving()"
                          class="px-2.5 py-1 rounded bg-rose-600 text-white text-[11px] font-medium hover:bg-rose-500 disabled:opacity-50"
                        >
                          Confirm
                        </button>
                        <button
                          type="button"
                          (click)="confirmingDeleteId.set(null)"
                          class="px-2 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-500"
                        >
                          Cancel
                        </button>
                      } @else {
                        <button
                          type="button"
                          (click)="confirmingDeleteId.set(wh.id)"
                          [disabled]="store.webhookSaving()"
                          class="px-2.5 py-1 rounded border border-rose-500/40 text-rose-600 dark:text-rose-300 text-[11px] hover:bg-rose-500/10 disabled:opacity-50"
                        >
                          Delete
                        </button>
                      }
                    </div>
                  </div>
                </div>
              }
            </div>
          }
        </section>

        <!-- Section 3: Recent Deliveries Log -->
        <section class="rounded-xl border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/50 p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <div>
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">
                Recent Deliveries
              </h2>
              <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                Inspect outgoing JSON payloads, HTTP response excerpts, latency, and retry failed deliveries.
              </p>
            </div>

            <div class="flex flex-wrap items-center gap-2">
              <select
                aria-label="Filter deliveries by webhook"
                [ngModel]="deliveryWebhookFilterId()"
                (ngModelChange)="onDeliveryFilterChange($event)"
                class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-950 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              >
                <option value="">All project webhooks</option>
                @for (wh of projectWebhooks(); track wh.id) {
                  <option [value]="wh.id">{{ webhookDisplayName(wh) }}</option>
                }
              </select>
              <button
                type="button"
                (click)="refreshDeliveries()"
                class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs font-medium text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800"
              >
                Refresh
              </button>
            </div>
          </div>

          @if (projectDeliveries().length === 0) {
            <div class="py-8 text-center rounded-lg border border-dashed border-zinc-200 dark:border-zinc-800 text-xs text-zinc-400">
              No outbound webhook deliveries recorded for this project yet.
            </div>
          } @else {
            <div class="divide-y divide-zinc-200/80 dark:divide-zinc-800/80 border border-zinc-200 dark:border-zinc-800 rounded-lg overflow-hidden">
              @for (d of projectDeliveries(); track d.id) {
                <div class="bg-white dark:bg-zinc-950/50">
                  <div class="px-3.5 py-2.5 flex flex-wrap items-center justify-between gap-2 text-xs">
                    <button
                      type="button"
                      (click)="toggleDeliveryExpanded(d.id)"
                      class="flex flex-wrap items-center gap-2 min-w-0 flex-1 text-left"
                    >
                      <span class="font-mono text-[10px] text-zinc-400">
                        {{ expandedDeliveryId() === d.id ? '▾' : '▸' }}
                      </span>
                      <span
                        class="text-[10px] font-mono px-1.5 py-0.5 rounded border uppercase"
                        [class]="deliveryStatusClass(d.status)"
                      >
                        {{ d.status }}
                      </span>
                      <code class="text-[11px] font-mono text-zinc-800 dark:text-zinc-200">
                        {{ d.eventType }}
                      </code>
                      <span class="text-[11px] font-mono text-zinc-500">
                        HTTP {{ d.httpStatus > 0 ? d.httpStatus : '-' }} · {{ d.durationMs }}ms · {{ d.attemptCount }}/{{ d.maxAttempts }}
                      </span>
                      <span class="text-[11px] text-zinc-400">
                        {{ formatTimestamp(d.createdAt) }}
                      </span>
                    </button>

                    <div class="flex items-center gap-2 shrink-0">
                      @if (d.errorMessage) {
                        <span class="text-[11px] text-rose-500 max-w-52 truncate" [title]="d.errorMessage">
                          {{ d.errorMessage }}
                        </span>
                      }
                      @if (d.status === 'failed') {
                        <button
                          type="button"
                          (click)="retryDelivery(d)"
                          [disabled]="store.webhookRetryingId() === d.id"
                          class="px-2.5 py-1 rounded border border-amber-500/40 text-amber-700 dark:text-amber-300 text-[11px] font-medium hover:bg-amber-500/10 disabled:opacity-50"
                        >
                          {{ store.webhookRetryingId() === d.id ? 'Queuing...' : 'Retry' }}
                        </button>
                      }
                    </div>
                  </div>

                  @if (expandedDeliveryId() === d.id) {
                    <div class="px-4 pb-3.5 pt-2 border-t border-zinc-200/70 dark:border-zinc-800/70 bg-zinc-50/70 dark:bg-zinc-950/90 space-y-2.5">
                      <div class="flex flex-wrap items-center gap-3 text-[11px] font-mono text-zinc-500">
                        <span>Delivery: {{ d.id }}</span>
                        <span>URL: {{ d.targetUrl }}</span>
                        @if (d.resourceType) {
                          <span>Resource: {{ d.resourceType }}/{{ d.resourceId }}</span>
                        }
                      </div>

                      <div class="grid grid-cols-1 lg:grid-cols-2 gap-3">
                        <div class="space-y-1">
                          <div class="text-[10px] font-mono uppercase tracking-wider text-zinc-500">Request Payload (JSON)</div>
                          <pre class="p-2.5 rounded bg-zinc-950 text-zinc-200 border border-zinc-800 text-[11px] font-mono overflow-x-auto max-h-60 whitespace-pre-wrap break-words">{{ formatPrettyJson(d.payloadJson) }}</pre>
                        </div>
                        <div class="space-y-1">
                          <div class="text-[10px] font-mono uppercase tracking-wider text-zinc-500">Response / Error</div>
                          <pre class="p-2.5 rounded bg-zinc-950 text-zinc-200 border border-zinc-800 text-[11px] font-mono overflow-x-auto max-h-60 whitespace-pre-wrap break-words">{{ d.responseExcerpt || d.errorMessage || '(no response body captured)' }}</pre>
                        </div>
                      </div>
                    </div>
                  }
                </div>
              }
            </div>
          }
        </section>
      }
    </div>
  `,
})
export class WebhooksSettingsComponent {
  readonly store = inject(FlowskStore);
  private readonly platformId = inject(PLATFORM_ID);
  private readonly destroyRef = inject(DestroyRef);

  private copyTimer: ReturnType<typeof setTimeout> | null = null;

  readonly selectedProjectId = signal<string>('');
  readonly tokenCopied = signal<boolean>(false);
  readonly confirmingRotate = signal<boolean>(false);
  readonly showHeadersDocs = signal<boolean>(false);

  readonly webhookFormOpen = signal<boolean>(false);
  readonly editingWebhookId = signal<string | null>(null);
  readonly confirmingDeleteId = signal<string | null>(null);
  readonly nameDraft = signal<string>('');
  readonly targetUrlDraft = signal<string>('');
  readonly enabledDraft = signal<boolean>(true);
  readonly allEventsSelected = signal<boolean>(false);
  readonly selectedEvents = signal<ReadonlySet<string>>(new Set(KEY_AUTOMATION_PRESET));

  readonly deliveryWebhookFilterId = signal<string>('');
  readonly expandedDeliveryId = signal<string | null>(null);

  readonly selectedProject = computed<ProjectModel | null>(() => {
    const pid = this.selectedProjectId();
    return this.store.visibleProjects().find((p) => p.id === pid) ?? null;
  });

  readonly currentConfig = computed<ProjectWebhookConfigModel | null>(() => {
    const pid = this.selectedProjectId();
    return pid ? (this.store.webhookConfigsByProject()[pid] ?? null) : null;
  });

  readonly projectWebhooks = computed<readonly ProjectWebhookModel[]>(() => {
    const pid = this.selectedProjectId();
    return pid ? this.store.webhooks().filter((w) => w.projectId === pid) : [];
  });

  readonly enabledProjectWebhooksCount = computed<number>(
    () => this.projectWebhooks().filter((w) => w.enabled).length,
  );

  readonly projectDeliveries = computed<readonly WebhookDeliveryModel[]>(() => {
    const pid = this.selectedProjectId();
    const whFilter = this.deliveryWebhookFilterId();
    return this.store.webhookDeliveries().filter((d) => {
      if (d.projectId !== pid) {
        return false;
      }
      if (whFilter && d.webhookId !== whFilter) {
        return false;
      }
      return true;
    });
  });

  readonly showWebhookForm = computed<boolean>(() => {
    if (this.webhookFormOpen() || this.editingWebhookId() !== null) {
      return true;
    }
    return this.projectWebhooks().length === 0;
  });

  readonly featuredEvents = computed<readonly WebhookEventDescriptorModel[]>(() =>
    this.store
      .webhookEventCatalog()
      .filter((ev) => ev.eventType !== '*' && ev.featured),
  );

  readonly groupedOtherEvents = computed<readonly EventCategoryGroup[]>(() => {
    const buckets = new Map<string, WebhookEventDescriptorModel[]>();
    for (const ev of this.store.webhookEventCatalog()) {
      if (ev.eventType === '*' || ev.featured) {
        continue;
      }
      const key = ev.category || 'project';
      const list = buckets.get(key) ?? [];
      list.push(ev);
      buckets.set(key, list);
    }
    const order = ['automation', 'goals', 'questions', 'tasks', 'project'];
    const result: EventCategoryGroup[] = [];
    for (const key of order) {
      const items = buckets.get(key);
      if (items && items.length > 0) {
        result.push({
          key,
          label: CATEGORY_LABELS[key] ?? key,
          events: items,
        });
        buckets.delete(key);
      }
    }
    for (const [key, items] of buckets.entries()) {
      if (items.length > 0) {
        result.push({
          key,
          label: CATEGORY_LABELS[key] ?? key,
          events: items,
        });
      }
    }
    return result;
  });

  readonly selectedEventCount = computed<number>(() => this.selectedEvents().size);

  readonly isTargetUrlValid = computed<boolean>(() => isSafeHttpUrl(this.targetUrlDraft()));

  readonly canSaveWebhook = computed<boolean>(
    () =>
      Boolean(this.selectedProjectId()) &&
      this.isTargetUrlValid() &&
      (this.allEventsSelected() || this.selectedEvents().size > 0),
  );

  readonly headersSample = computed<string>(() => {
    const token = this.currentConfig()?.signingToken || '<project_signing_token>';
    const key = this.selectedProject()?.keyPrefix || 'PRJ';
    return [
      'POST <target_url>',
      'Content-Type: application/json',
      `X-Flowsk-Token: ${token}`,
      'X-Flowsk-Signature-256: sha256=<hmac_sha256_hex>',
      'X-Flowsk-Event: question.all_answered',
      'X-Flowsk-Delivery: <delivery_uuid>',
      'X-Flowsk-Timestamp: 2026-12-21T16:00:00Z',
      `X-Flowsk-Project: ${key}`,
    ].join('\n');
  });

  readonly payloadSample = computed<string>(() => {
    const proj = this.selectedProject();
    return JSON.stringify(
      {
        event: 'question.all_answered',
        deliveryId: '00000000-0000-0000-0000-000000000000',
        occurredAt: '2026-12-21T16:00:00Z',
        project: {
          id: proj?.id || '<project_uuid>',
          key: proj?.keyPrefix || 'PRJ',
          name: proj?.name || 'Project',
        },
        actor: {
          id: '<actor_uuid>',
          handle: this.store.actorHandle(),
        },
        data: {
          questionKey: `${proj?.keyPrefix || 'PRJ'}-Q12`,
          status: 'answered',
        },
        stats: {
          openQuestionsCount: 0,
        },
      },
      null,
      2,
    );
  });

  constructor() {
    this.destroyRef.onDestroy(() => {
      if (this.copyTimer !== null) {
        clearTimeout(this.copyTimer);
        this.copyTimer = null;
      }
    });

    effect(() => {
      const visible = this.store.visibleProjects();
      const activeProj = this.store.activeProjectId();
      const current = this.selectedProjectId();
      if (current && visible.some((p) => p.id === current)) {
        return;
      }
      const next =
        (activeProj && visible.some((p) => p.id === activeProj) ? activeProj : '') ||
        visible[0]?.id ||
        '';
      if (next !== current) {
        this.selectedProjectId.set(next);
      }
    });

    effect(() => {
      const pid = this.selectedProjectId();
      const wsId = this.store.workspaceId();
      if (!pid || !wsId || this.store.authRequired()) {
        return;
      }
      this.store.loadWebhookCatalog();
      this.store.loadProjectWebhookConfig({ projectId: pid });
      this.store.loadWebhookDeliveries({ projectId: pid, limit: 30 });
    });
  }

  onProjectChange(projectId: string): void {
    this.selectedProjectId.set(projectId);
    this.confirmingRotate.set(false);
    this.confirmingDeleteId.set(null);
    this.deliveryWebhookFilterId.set('');
    this.expandedDeliveryId.set(null);
    this.cancelWebhookForm();
  }

  copyToken(): void {
    const token = this.currentConfig()?.signingToken ?? '';
    if (!token || !isPlatformBrowser(this.platformId)) {
      return;
    }
    const markCopied = () => {
      this.tokenCopied.set(true);
      this.store.notifyToast('Project webhook token copied');
      if (this.copyTimer !== null) {
        clearTimeout(this.copyTimer);
      }
      this.copyTimer = setTimeout(() => {
        this.copyTimer = null;
        this.tokenCopied.set(false);
      }, 2000);
    };

    if (navigator.clipboard && typeof navigator.clipboard.writeText === 'function') {
      navigator.clipboard.writeText(token).then(markCopied, () => {
        this.fallbackCopyText(token);
        markCopied();
      });
      return;
    }
    this.fallbackCopyText(token);
    markCopied();
  }

  private fallbackCopyText(text: string): void {
    try {
      const el = document.createElement('textarea');
      el.value = text;
      el.setAttribute('readonly', '');
      el.style.position = 'fixed';
      el.style.opacity = '0';
      document.body.appendChild(el);
      el.select();
      document.execCommand('copy');
      document.body.removeChild(el);
    } catch {
      // Ignore clipboard failures in restricted contexts.
    }
  }

  confirmRotateToken(): void {
    const pid = this.selectedProjectId();
    if (!pid) {
      return;
    }
    this.store.rotateProjectWebhookToken({
      payload: { projectId: pid },
      onSuccess: () => {
        this.confirmingRotate.set(false);
      },
    });
  }

  openNewWebhookForm(): void {
    this.editingWebhookId.set(null);
    this.nameDraft.set('');
    this.targetUrlDraft.set('');
    this.enabledDraft.set(true);
    this.allEventsSelected.set(false);
    this.selectedEvents.set(new Set(KEY_AUTOMATION_PRESET));
    this.webhookFormOpen.set(true);
  }

  editWebhook(wh: ProjectWebhookModel): void {
    this.editingWebhookId.set(wh.id);
    this.nameDraft.set(wh.name);
    this.targetUrlDraft.set(wh.targetUrl);
    this.enabledDraft.set(wh.enabled);
    if (wh.events.includes('*')) {
      this.allEventsSelected.set(true);
      this.selectedEvents.set(new Set());
    } else {
      this.allEventsSelected.set(false);
      this.selectedEvents.set(new Set(wh.events));
    }
    this.webhookFormOpen.set(true);
  }

  cancelWebhookForm(): void {
    this.editingWebhookId.set(null);
    this.webhookFormOpen.set(false);
    this.nameDraft.set('');
    this.targetUrlDraft.set('');
    this.enabledDraft.set(true);
    this.allEventsSelected.set(false);
    this.selectedEvents.set(new Set(KEY_AUTOMATION_PRESET));
  }

  toggleAllEvents(checked: boolean): void {
    this.allEventsSelected.set(Boolean(checked));
    if (!checked && this.selectedEvents().size === 0) {
      this.selectedEvents.set(new Set(KEY_AUTOMATION_PRESET));
    }
  }

  toggleEvent(eventType: string): void {
    if (this.allEventsSelected()) {
      return;
    }
    const next = new Set(this.selectedEvents());
    if (next.has(eventType)) {
      next.delete(eventType);
    } else {
      next.add(eventType);
    }
    this.selectedEvents.set(next);
  }

  isEventChecked(eventType: string): boolean {
    return this.allEventsSelected() || this.selectedEvents().has(eventType);
  }

  applyPreset(preset: 'automation' | 'questions' | 'tasks'): void {
    this.allEventsSelected.set(false);
    const catalogTypes = new Set(this.store.webhookEventCatalog().map((e) => e.eventType));
    const source =
      preset === 'automation'
        ? KEY_AUTOMATION_PRESET
        : preset === 'questions'
          ? QUESTIONS_PRESET
          : TASKS_PRESET;
    const filtered = catalogTypes.size > 0 ? source.filter((e) => catalogTypes.has(e)) : source;
    this.selectedEvents.set(new Set(filtered.length > 0 ? filtered : source));
  }

  clearSelectedEvents(): void {
    this.allEventsSelected.set(false);
    this.selectedEvents.set(new Set());
  }

  saveWebhook(): void {
    const pid = this.selectedProjectId();
    if (!pid || !this.canSaveWebhook()) {
      return;
    }
    const events = this.allEventsSelected() ? ['*'] : [...this.selectedEvents()];
    const editId = this.editingWebhookId();
    if (editId) {
      this.store.updateProjectWebhook({
        payload: {
          webhookId: editId,
          name: this.nameDraft().trim(),
          targetUrl: this.targetUrlDraft().trim(),
          events,
          replaceEvents: true,
          enabled: this.enabledDraft(),
        },
        onSuccess: () => {
          this.cancelWebhookForm();
        },
      });
      return;
    }
    this.store.createProjectWebhook({
      payload: {
        projectId: pid,
        name: this.nameDraft().trim(),
        targetUrl: this.targetUrlDraft().trim(),
        events,
        enabled: this.enabledDraft(),
      },
      onSuccess: () => {
        this.cancelWebhookForm();
      },
    });
  }

  toggleEnabled(wh: ProjectWebhookModel): void {
    this.store.updateProjectWebhook({
      payload: {
        webhookId: wh.id,
        enabled: !wh.enabled,
      },
    });
  }

  sendTest(wh: ProjectWebhookModel): void {
    this.store.testProjectWebhook({
      payload: { webhookId: wh.id },
    });
  }

  confirmDeleteWebhook(webhookId: string): void {
    this.store.deleteProjectWebhook({
      payload: { webhookId },
      onSuccess: () => {
        this.confirmingDeleteId.set(null);
        if (this.editingWebhookId() === webhookId) {
          this.cancelWebhookForm();
        }
        if (this.deliveryWebhookFilterId() === webhookId) {
          this.deliveryWebhookFilterId.set('');
        }
      },
    });
  }

  onDeliveryFilterChange(webhookId: string): void {
    this.deliveryWebhookFilterId.set(webhookId);
    this.refreshDeliveries();
  }

  refreshDeliveries(): void {
    const pid = this.selectedProjectId();
    if (!pid) {
      return;
    }
    this.store.loadWebhookDeliveries({
      projectId: pid,
      webhookId: this.deliveryWebhookFilterId() || undefined,
      limit: 30,
    });
  }

  toggleDeliveryExpanded(deliveryId: string): void {
    this.expandedDeliveryId.set(this.expandedDeliveryId() === deliveryId ? null : deliveryId);
  }

  retryDelivery(d: WebhookDeliveryModel): void {
    const pid = this.selectedProjectId();
    if (!pid) {
      return;
    }
    this.store.retryWebhookDelivery({
      payload: {
        deliveryId: d.id,
        projectId: pid,
        webhookFilterId: this.deliveryWebhookFilterId() || undefined,
      },
    });
  }

  eventCardClass(eventType: string): string {
    if (this.allEventsSelected()) {
      return 'border-zinc-200/70 dark:border-zinc-800/70 bg-zinc-50 dark:bg-zinc-900/20 opacity-50 cursor-not-allowed';
    }
    return this.isEventChecked(eventType)
      ? 'border-sky-500/45 bg-sky-500/10 cursor-pointer'
      : 'border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/40 hover:border-zinc-300 dark:hover:border-zinc-700 cursor-pointer';
  }

  visibleWebhookEvents(wh: ProjectWebhookModel): readonly string[] {
    return wh.events.slice(0, 6);
  }

  webhookDisplayName(wh: ProjectWebhookModel): string {
    if (wh.name.trim()) {
      return wh.name.trim();
    }
    try {
      return new URL(wh.targetUrl).host || 'Webhook';
    } catch {
      return 'Webhook';
    }
  }

  healthBadgeLabel(wh: ProjectWebhookModel): string {
    if (wh.lastDeliveryStatus === 'ok') {
      return wh.lastHttpStatus > 0 ? `OK · ${wh.lastHttpStatus}` : 'OK';
    }
    if (wh.lastDeliveryStatus === 'failed') {
      return wh.lastHttpStatus > 0 ? `Failed · ${wh.lastHttpStatus}` : 'Failed';
    }
    return 'Idle';
  }

  healthBadgeClass(wh: ProjectWebhookModel): string {
    if (wh.lastDeliveryStatus === 'ok') {
      return 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300';
    }
    if (wh.lastDeliveryStatus === 'failed') {
      return 'border-rose-500/35 bg-rose-500/10 text-rose-700 dark:text-rose-300';
    }
    return 'border-zinc-300 dark:border-zinc-700 bg-zinc-100 dark:bg-zinc-800 text-zinc-500';
  }

  deliveryStatusClass(status: WebhookDeliveryModel['status']): string {
    switch (status) {
      case 'succeeded':
        return 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300';
      case 'failed':
        return 'border-rose-500/35 bg-rose-500/10 text-rose-700 dark:text-rose-300';
      default:
        return 'border-amber-500/35 bg-amber-500/10 text-amber-700 dark:text-amber-300';
    }
  }

  formatPrettyJson(raw: string): string {
    if (!raw.trim()) {
      return '{}';
    }
    try {
      return JSON.stringify(JSON.parse(raw), null, 2);
    } catch {
      return raw;
    }
  }

  formatTimestamp(iso: string): string {
    const ms = Date.parse(iso);
    if (!Number.isFinite(ms)) {
      return iso;
    }
    return new Date(ms).toLocaleString();
  }
}
