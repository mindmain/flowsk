import { CommonModule } from '@angular/common';
import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  signal,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  CANONICAL_STATUS_COLUMNS,
  TaskStatus,
  TrackerConnectionModel,
  TrackerExternalFolderModel,
  TrackerExternalListModel,
  TrackerExternalSpaceModel,
  TrackerExternalTeamModel,
  TrackerProjectBindingModel,
  TrackerSyncDirection,
  isSafeHttpUrl,
} from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';

const ALL_FOLDER_LISTS_SENTINEL = '__all_folder_lists__';

interface PollIntervalOption {
  readonly label: string;
  readonly seconds: number;
}

const POLL_INTERVAL_OPTIONS: readonly PollIntervalOption[] = [
  { label: 'Disabled (Manual only)', seconds: 0 },
  { label: 'Every 15 minutes', seconds: 900 },
  { label: 'Every 30 minutes', seconds: 1800 },
  { label: 'Every 1 hour', seconds: 3600 },
  { label: 'Every 6 hours', seconds: 21600 },
  { label: 'Every 24 hours', seconds: 86400 },
];

/**
 * ClickUp API v2 integration settings component.
 * Manages multi-account write-only Personal API Token connections, collapsible
 * project-to-list bindings, editable bidirectional status mappings, manual/dry-run
 * sync passes, reply sync, and a dismissible latest sync output report.
 */
@Component({
  selector: 'app-clickup-settings',
  standalone: true,
  imports: [CommonModule, FormsModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="space-y-5">
      @if (store.trackerError(); as errMsg) {
        <div
          class="px-3.5 py-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300 text-xs flex items-center justify-between gap-3"
        >
          <span>{{ errMsg }}</span>
        </div>
      }

      <!-- Section 1: ClickUp Connections (Multi-Account) -->
      <section class="rounded-xl border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/50 p-5 space-y-4">
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div>
            <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100 flex items-center gap-2">
              <span>ClickUp Connections</span>
              <span class="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-600 dark:text-zinc-300">
                {{ clickUpConnections().length }} account{{ clickUpConnections().length === 1 ? '' : 's' }}
              </span>
            </h2>
            <p class="mt-1 text-[11px] text-zinc-500 dark:text-zinc-400 max-w-2xl">
              Add one or more Personal API Tokens (<span class="font-medium text-zinc-700 dark:text-zinc-300">ClickUp → Personal Avatar (top-right) → Settings → Apps → API Token</span>).
              Tokens are write-only and never returned over RPC or stored in browser storage.
            </p>
          </div>

          <button
            type="button"
            (click)="openAddConnection()"
            [disabled]="store.trackerSaving()"
            class="px-3 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:opacity-90 disabled:opacity-50"
          >
            + Add ClickUp Connection
          </button>
        </div>

        @if (clickUpConnections().length > 0) {
          <div class="grid grid-cols-1 md:grid-cols-2 gap-3">
            @for (conn of clickUpConnections(); track conn.id) {
              <div
                class="p-3.5 rounded-lg border bg-white dark:bg-zinc-950/60 space-y-2.5"
                [class]="
                  editingConnectionId() === conn.id
                    ? 'border-sky-500/60 ring-1 ring-sky-500/20'
                    : 'border-zinc-200 dark:border-zinc-800'
                "
              >
                <div class="flex flex-wrap items-start justify-between gap-2">
                  <div class="min-w-0 space-y-1">
                    <div class="flex flex-wrap items-center gap-1.5">
                      <span class="text-xs font-semibold text-zinc-900 dark:text-zinc-100 truncate">
                        {{ conn.displayName || 'ClickUp' }}
                      </span>
                      <span
                        class="text-[10px] font-mono px-1.5 py-0.5 rounded border"
                        [class]="
                          conn.enabled
                            ? 'border-emerald-500/35 bg-emerald-500/10 text-emerald-700 dark:text-emerald-300'
                            : 'border-zinc-300 dark:border-zinc-700 bg-zinc-100 dark:bg-zinc-800 text-zinc-500'
                        "
                      >
                        {{ conn.enabled ? 'Enabled' : 'Disabled' }}
                      </span>
                    </div>
                    <div class="flex flex-wrap items-center gap-2 text-[11px] font-mono text-zinc-500 dark:text-zinc-400">
                      @if (conn.hasApiToken) {
                        <span class="text-emerald-600 dark:text-emerald-400">{{ conn.apiTokenHint }}</span>
                      } @else {
                        <span class="text-amber-600 dark:text-amber-400">No token</span>
                      }
                      <span>·</span>
                      <span>{{ formatPollLabel(conn.pollIntervalSeconds) }}</span>
                      <span>·</span>
                      <span>{{ boundProjectCount(conn.id) }} project{{ boundProjectCount(conn.id) === 1 ? '' : 's' }}</span>
                    </div>
                  </div>
                </div>

                @if (conn.lastTestedAt || conn.lastError) {
                  <div class="text-[11px] text-zinc-500 dark:text-zinc-400">
                    @if (conn.lastTestedAt) {
                      <span>Tested {{ formatTimestamp(conn.lastTestedAt) }}</span>
                    }
                    @if (conn.lastError) {
                      <span class="text-rose-500" [class.ml-1]="conn.lastTestedAt">· {{ conn.lastError }}</span>
                    }
                  </div>
                }

                <div class="flex flex-wrap items-center gap-1.5 pt-2 border-t border-zinc-200/70 dark:border-zinc-800/70">
                  <button
                    type="button"
                    (click)="editConnection(conn)"
                    class="px-2.5 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  >
                    Edit
                  </button>
                  <button
                    type="button"
                    (click)="testConnectionById(conn.id)"
                    [disabled]="store.trackerTesting() || !conn.hasApiToken"
                    class="px-2.5 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                  >
                    Test
                  </button>
                  <button
                    type="button"
                    (click)="discoverListsForConnection(conn.id)"
                    [disabled]="store.trackerDiscovering() || !conn.hasApiToken"
                    class="px-2.5 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                  >
                    Discover Lists
                  </button>
                  <button
                    type="button"
                    (click)="deleteConnectionById(conn.id)"
                    [disabled]="store.trackerSaving()"
                    class="px-2.5 py-1 rounded border border-rose-500/40 text-[11px] text-rose-600 dark:text-rose-300 hover:bg-rose-500/10 disabled:opacity-50 ml-auto"
                  >
                    Delete
                  </button>
                </div>
              </div>
            }
          </div>
        }

        @if (connFormOpen() || clickUpConnections().length === 0) {
          <div class="p-4 rounded-lg bg-zinc-50/80 dark:bg-zinc-950/60 border border-zinc-200 dark:border-zinc-800 space-y-4">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <span class="text-xs font-medium text-zinc-800 dark:text-zinc-200">
                {{ editingConnectionId() ? 'Edit ClickUp Connection' : 'Add ClickUp Connection' }}
              </span>
              <label class="inline-flex items-center gap-2 text-xs text-zinc-700 dark:text-zinc-300 cursor-pointer select-none">
                <input
                  type="checkbox"
                  [ngModel]="connEnabled()"
                  (ngModelChange)="connEnabled.set($event)"
                  class="rounded border-zinc-300 dark:border-zinc-700"
                />
                <span>Enabled</span>
              </label>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-3 gap-4">
              <div>
                <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">
                  Connection Display Name
                </label>
                <input
                  type="text"
                  [ngModel]="displayNameDraft()"
                  (ngModelChange)="displayNameDraft.set($event)"
                  placeholder="e.g., Client A ClickUp"
                  class="w-full px-3 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                />
              </div>

              <div>
                <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">
                  Personal API Token (write-only)
                </label>
                <div class="flex items-center gap-2">
                  <input
                    type="password"
                    autocomplete="off"
                    [ngModel]="tokenDraft()"
                    (ngModelChange)="tokenDraft.set($event)"
                    [placeholder]="editingConnection()?.hasApiToken ? 'Enter new token to replace existing pk_...' : 'pk_...'"
                    class="flex-1 min-w-0 px-3 py-1.5 rounded-md text-xs font-mono bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                  />
                  @if (editingConnection()?.hasApiToken) {
                    <button
                      type="button"
                      (click)="clearStoredToken()"
                      [disabled]="store.trackerSaving()"
                      class="px-2.5 py-1.5 rounded-md border border-rose-500/40 text-rose-600 dark:text-rose-300 text-xs hover:bg-rose-500/10 disabled:opacity-50 shrink-0"
                    >
                      Clear
                    </button>
                  }
                </div>
              </div>

              <div>
                <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">
                  Background Polling Cadence
                </label>
                <select
                  [ngModel]="pollIntervalDraft()"
                  (ngModelChange)="pollIntervalDraft.set(+$event)"
                  class="w-full px-3 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                >
                  @for (opt of effectivePollOptions(); track opt.seconds) {
                    <option [ngValue]="opt.seconds">{{ opt.label }}</option>
                  }
                </select>
              </div>
            </div>

            <div>
              <button
                type="button"
                (click)="showAdvancedBaseUrl.set(!showAdvancedBaseUrl())"
                class="text-[11px] text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200 underline"
              >
                {{ showAdvancedBaseUrl() ? 'Hide' : 'Show' }} Advanced API Base URL Override
              </button>

              @if (showAdvancedBaseUrl()) {
                <div class="mt-2 max-w-md">
                  <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">
                    Custom API Base URL (optional; http/https)
                  </label>
                  <input
                    type="url"
                    [ngModel]="baseUrlDraft()"
                    (ngModelChange)="baseUrlDraft.set($event)"
                    placeholder="https://api.clickup.com/api/v2"
                    class="w-full px-3 py-1.5 rounded-md text-xs font-mono bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  />
                </div>
              }
            </div>

            <div class="flex flex-wrap items-center justify-between gap-3 pt-2 border-t border-zinc-200/70 dark:border-zinc-800/70">
              <div class="text-[11px] text-zinc-500 dark:text-zinc-400">
                @if (store.trackerTestResult(); as tr) {
                  <span class="text-emerald-600 dark:text-emerald-400 font-medium">
                    Verified account: {{ tr.user.username || tr.user.email || tr.user.id }} · {{ tr.teams.length }} workspace(s)
                  </span>
                } @else if (editingConnection()?.lastTestedAt; as testedAt) {
                  <span>
                    Last tested {{ formatTimestamp(testedAt) }}
                    @if (editingConnection()?.lastError; as lastErr) {
                      <span class="text-rose-500 ml-1">· {{ lastErr }}</span>
                    }
                  </span>
                }
              </div>

              <div class="flex flex-wrap items-center gap-2">
                @if (clickUpConnections().length > 0) {
                  <button
                    type="button"
                    (click)="cancelConnectionForm()"
                    [disabled]="store.trackerSaving()"
                    class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                  >
                    Cancel
                  </button>
                }
                <button
                  type="button"
                  (click)="testConnection()"
                  [disabled]="store.trackerTesting() || (!tokenDraft().trim() && !editingConnection()?.hasApiToken)"
                  class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs font-medium text-zinc-800 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                >
                  {{ store.trackerTesting() ? 'Testing...' : 'Test Connection' }}
                </button>
                <button
                  type="button"
                  (click)="saveConnection()"
                  [disabled]="store.trackerSaving() || !displayNameDraft().trim()"
                  class="px-3.5 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:opacity-90 disabled:opacity-50"
                >
                  {{
                    store.trackerSaving()
                      ? 'Saving...'
                      : editingConnectionId()
                        ? 'Save Connection'
                        : 'Create Connection'
                  }}
                </button>
              </div>
            </div>
          </div>
        }
      </section>

      <!-- Section 2: Project Bindings & Status Mapping -->
      <section class="rounded-xl border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/50 p-5 space-y-4">
        <div class="flex flex-wrap items-start justify-between gap-3">
          <div>
            <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100 flex items-center gap-2">
              <span>Project List Bindings</span>
              <span class="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-600 dark:text-zinc-300">
                {{ store.trackerBindings().length }} bound
              </span>
            </h2>
            <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
              Map each Flowsk project to its ClickUp list, customize status mapping, and run sync passes anytime.
            </p>
          </div>

          <div class="flex flex-wrap items-center gap-2">
            <button
              type="button"
              (click)="openNewBindingForm()"
              [disabled]="clickUpConnections().length === 0"
              class="px-3 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:opacity-90 disabled:opacity-50"
            >
              + Bind Project
            </button>
            <button
              type="button"
              (click)="discoverLists()"
              [disabled]="store.trackerDiscovering() || !selectedBindingConnection()?.hasApiToken"
              class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs font-medium text-zinc-800 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
            >
              {{ store.trackerDiscovering() ? 'Discovering...' : 'Discover Lists' }}
            </button>
            <button
              type="button"
              (click)="syncReplies()"
              [disabled]="store.trackerSyncingReplies() || !hasEnabledBindings()"
              class="px-3 py-1.5 rounded-md border border-sky-500/40 text-sky-700 dark:text-sky-300 text-xs font-medium hover:bg-sky-500/10 disabled:opacity-50"
            >
              {{ store.trackerSyncingReplies() ? 'Checking Replies...' : 'Sync Replies' }}
            </button>
            <button
              type="button"
              (click)="syncAll(false)"
              [disabled]="store.trackerSyncing() || store.trackerBindings().length === 0"
              class="px-3 py-1.5 rounded-md bg-emerald-600 text-white text-xs font-medium hover:bg-emerald-500 disabled:opacity-50"
            >
              {{ store.trackerSyncing() ? 'Syncing...' : 'Sync All' }}
            </button>
          </div>
        </div>

        <!-- Collapsible Add / Edit Binding Form -->
        @if (showBindingForm()) {
          <div class="p-4 rounded-lg bg-zinc-50/80 dark:bg-zinc-950/60 border border-zinc-200 dark:border-zinc-800 space-y-4">
            <div class="flex items-center justify-between gap-2">
              <span class="text-xs font-medium text-zinc-800 dark:text-zinc-200">
                {{ editingBindingId() ? 'Edit Project Binding' : 'Bind a Flowsk Project to a ClickUp List' }}
              </span>
              <button
                type="button"
                (click)="cancelBindingForm()"
                class="text-[11px] text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200 underline"
              >
                Cancel
              </button>
            </div>

            <div class="grid grid-cols-1 md:grid-cols-2 lg:grid-cols-3 gap-3">
              <div>
                <label class="block text-[11px] text-zinc-500 mb-1">Flowsk Project</label>
                <select
                  [ngModel]="selectedProjectId()"
                  (ngModelChange)="selectedProjectId.set($event)"
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                >
                  <option value="">Select Flowsk project...</option>
                  @for (p of store.visibleProjects(); track p.id) {
                    <option [value]="p.id">{{ p.keyPrefix }} · {{ p.name }}</option>
                  }
                </select>
              </div>

              <div>
                <label class="block text-[11px] text-zinc-500 mb-1">ClickUp Connection</label>
                <select
                  [ngModel]="selectedConnectionId()"
                  (ngModelChange)="onConnectionChange($event)"
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                >
                  @if (clickUpConnections().length === 0) {
                    <option value="">Add a ClickUp connection above...</option>
                  }
                  @for (conn of clickUpConnections(); track conn.id) {
                    <option [value]="conn.id">
                      {{ conn.displayName || 'ClickUp' }}{{ conn.apiTokenHint ? ' (' + conn.apiTokenHint + ')' : '' }}
                    </option>
                  }
                </select>
              </div>

              @if (store.trackerHierarchy(); as hier) {
                <div>
                  <label class="block text-[11px] text-zinc-500 mb-1">ClickUp Workspace</label>
                  <select
                    [ngModel]="selectedTeamId()"
                    (ngModelChange)="onTeamChange($event)"
                    class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  >
                    <option value="">Select Workspace...</option>
                    @for (tm of hier.teams; track tm.id) {
                      <option [value]="tm.id">{{ tm.name }}</option>
                    }
                  </select>
                </div>

                @if (availableSpaces().length > 0 && !manualListIdMode()) {
                  <div>
                    <label class="block text-[11px] text-zinc-500 mb-1">ClickUp Space</label>
                    <select
                      [ngModel]="selectedSpaceId()"
                      (ngModelChange)="onSpaceChange($event)"
                      class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                    >
                      <option value="">Select Space...</option>
                      @for (sp of availableSpaces(); track sp.id) {
                        <option [value]="sp.id">{{ sp.name }}</option>
                      }
                    </select>
                  </div>

                  <div>
                    <label class="block text-[11px] text-zinc-500 mb-1">Folder / Group</label>
                    <select
                      [ngModel]="selectedFolderKey()"
                      (ngModelChange)="onFolderChange($event)"
                      class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                    >
                      <option value="__folderless__">Folderless Lists</option>
                      @for (f of availableFolders(); track f.id) {
                        <option [value]="f.id">{{ f.name }}</option>
                      }
                    </select>
                  </div>

                  <div>
                    <div class="flex items-center justify-between gap-2 mb-1">
                      <label class="block text-[11px] text-zinc-500">ClickUp List</label>
                      <button
                        type="button"
                        (click)="manualListIdMode.set(true)"
                        class="text-[10px] text-sky-600 dark:text-sky-400 hover:underline"
                      >
                        Or enter List ID / URL manually
                      </button>
                    </div>
                    <select
                      [ngModel]="selectedListId()"
                      (ngModelChange)="onListChange($event)"
                      class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                    >
                      <option value="">Select List...</option>
                      @if (selectedFolderKey() !== '__folderless__') {
                        <option [value]="allFolderListsSentinel">
                          All Lists &amp; Sprints in Folder (Auto-track)
                        </option>
                      }
                      @for (l of availableLists(); track l.id) {
                        <option [value]="l.id">{{ l.name }}</option>
                      }
                    </select>
                    @if (isFolderScopeSelected()) {
                      <p class="mt-1 text-[11px] text-violet-600 dark:text-violet-400">
                        Automatically syncs all current and future Sprints/Lists in this folder ({{ availableLists().length }} active).
                      </p>
                    }
                  </div>
                } @else {
                  <div class="md:col-span-2">
                    <div class="flex items-center justify-between gap-2 mb-1">
                      <label class="block text-[11px] text-zinc-500">ClickUp List ID or URL</label>
                      @if (availableSpaces().length > 0) {
                        <button
                          type="button"
                          (click)="manualListIdMode.set(false)"
                          class="text-[10px] text-sky-600 dark:text-sky-400 hover:underline"
                        >
                          Pick from discovered Lists
                        </button>
                      }
                    </div>
                    <input
                      type="text"
                      [ngModel]="selectedListId()"
                      (ngModelChange)="onManualListIdChange($event)"
                      placeholder="90123456 or https://app.clickup.com/.../v/li/90123456"
                      class="w-full px-2.5 py-1.5 rounded-md text-xs font-mono bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                    />
                    @if (availableSpaces().length === 0) {
                      <p class="mt-1 text-[11px] text-amber-600 dark:text-amber-400">
                        No Spaces or shared Lists found in this Workspace — paste a ClickUp List ID or List URL directly.
                      </p>
                    }
                  </div>
                }
              } @else {
                <div>
                  <label class="block text-[11px] text-zinc-500 mb-1">ClickUp List ID or URL</label>
                  <input
                    type="text"
                    [ngModel]="selectedListId()"
                    (ngModelChange)="onManualListIdChange($event)"
                    placeholder="90123456 or https://app.clickup.com/.../v/li/90123456"
                    class="w-full px-2.5 py-1.5 rounded-md text-xs font-mono bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  />
                </div>
              }

              <div>
                <label class="block text-[11px] text-zinc-500 mb-1">Sync Mode</label>
                <select
                  [ngModel]="syncDirection()"
                  (ngModelChange)="syncDirection.set($event)"
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                >
                  <option value="TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS">2-Way Status + 1-Way Import</option>
                  <option value="TRACKER_SYNC_DIRECTION_PULL_ONLY">Pull Only (Read-Only Upstream)</option>
                </select>
              </div>
            </div>

            <div class="flex flex-wrap items-center gap-5 text-xs text-zinc-700 dark:text-zinc-300">
              <label class="inline-flex items-center gap-2 cursor-pointer">
                <input
                  type="checkbox"
                  [ngModel]="onlyAssignedToMe()"
                  (ngModelChange)="onlyAssignedToMe.set($event)"
                />
                <span>Only tasks assigned to me</span>
              </label>
              <label class="inline-flex items-center gap-2 cursor-pointer">
                <input
                  type="checkbox"
                  [ngModel]="includeClosed()"
                  (ngModelChange)="includeClosed.set($event)"
                />
                <span>Include closed tasks</span>
              </label>
              <label class="inline-flex items-center gap-2 cursor-pointer">
                <input
                  type="checkbox"
                  [ngModel]="autoArchiveUpstream()"
                  (ngModelChange)="autoArchiveUpstream.set($event)"
                />
                <span>Auto-archive tasks when archived on ClickUp</span>
              </label>
              <label class="inline-flex items-center gap-2 cursor-pointer">
                <input
                  type="checkbox"
                  [ngModel]="bindingEnabled()"
                  (ngModelChange)="bindingEnabled.set($event)"
                />
                <span>Binding enabled</span>
              </label>
            </div>

            @if (pullMapEntries().length > 0 || syncDirection() === 'TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS') {
              <div class="grid grid-cols-1 lg:grid-cols-2 gap-4 pt-3 border-t border-zinc-200 dark:border-zinc-800">
                <div class="space-y-2">
                  <div class="text-[11px] font-medium text-zinc-600 dark:text-zinc-300">
                    Pull Mapping (ClickUp → Flowsk)
                  </div>
                  @if (pullMapEntries().length === 0) {
                    <div class="text-[11px] text-zinc-400">
                      Click "Discover Lists" and pick a list to customize upstream status mappings.
                    </div>
                  } @else {
                    <div class="space-y-1.5">
                      @for (entry of pullMapEntries(); track entry.upstream) {
                        <div class="flex items-center gap-2 text-xs">
                          <span class="w-36 truncate font-mono text-[11px] px-2 py-1 rounded bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800">
                            {{ entry.upstream }}
                          </span>
                          <span class="text-zinc-400">→</span>
                          <select
                            [ngModel]="entry.flowskStatus"
                            (ngModelChange)="updatePullMapping(entry.upstream, $event)"
                            class="flex-1 px-2 py-1 rounded bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-xs"
                          >
                            @for (col of statusColumns; track col.status) {
                              <option [value]="col.status">{{ col.label }} ({{ col.status }})</option>
                            }
                          </select>
                        </div>
                      }
                    </div>
                  }
                </div>

                @if (syncDirection() === 'TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS') {
                  <div class="space-y-2">
                    <div class="text-[11px] font-medium text-zinc-600 dark:text-zinc-300">
                      Push Mapping (Flowsk → ClickUp Status)
                    </div>
                    <div class="space-y-1.5">
                      @for (col of statusColumns; track col.status) {
                        <div class="flex items-center gap-2 text-xs">
                          <span class="w-36 truncate px-2 py-1 rounded bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800">
                            {{ col.label }}
                          </span>
                          <span class="text-zinc-400">→</span>
                          @if (selectedListStatuses().length > 0) {
                            <select
                              [ngModel]="pushMapValue(col.status)"
                              (ngModelChange)="updatePushMapping(col.status, $event)"
                              class="flex-1 px-2 py-1 rounded font-mono bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-xs"
                            >
                              <option value="">Auto / Do not push</option>
                              @for (st of selectedListStatuses(); track st.name) {
                                <option [value]="st.name">{{ st.name }} ({{ st.type }})</option>
                              }
                            </select>
                          } @else {
                            <input
                              type="text"
                              [ngModel]="pushMapValue(col.status)"
                              (ngModelChange)="updatePushMapping(col.status, $event)"
                              placeholder="ClickUp status (auto)"
                              class="flex-1 px-2 py-1 rounded font-mono bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-xs"
                            />
                          }
                        </div>
                      }
                    </div>
                  </div>
                }
              </div>
            }

            <div class="flex justify-end gap-2 pt-2 border-t border-zinc-200/70 dark:border-zinc-800/70">
              <button
                type="button"
                (click)="cancelBindingForm()"
                [disabled]="store.trackerSaving()"
                class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
              >
                Cancel
              </button>
              <button
                type="button"
                (click)="saveBinding()"
                [disabled]="store.trackerSaving() || !selectedProjectId() || !selectedListId().trim() || !selectedBindingConnection()"
                class="px-3.5 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:opacity-90 disabled:opacity-50"
              >
                {{ editingBindingId() ? 'Save Binding' : 'Create Binding' }}
              </button>
            </div>
          </div>
        }

        <!-- Active Bindings List -->
        @if (store.trackerBindings().length === 0) {
          <div class="py-8 text-center rounded-lg border border-dashed border-zinc-200 dark:border-zinc-800 text-xs text-zinc-400">
            No Flowsk projects bound to ClickUp lists yet.
          </div>
        } @else {
          <div class="grid grid-cols-1 gap-2.5">
            @for (b of store.trackerBindings(); track b.id) {
              <div
                class="p-3.5 rounded-lg border bg-white dark:bg-zinc-950/60 flex flex-wrap items-center justify-between gap-3"
                [class]="
                  editingBindingId() === b.id
                    ? 'border-sky-500/60 ring-1 ring-sky-500/20'
                    : 'border-zinc-200 dark:border-zinc-800'
                "
              >
                <div class="space-y-1 min-w-0">
                  <div class="flex flex-wrap items-center gap-2 text-xs">
                    <span class="font-semibold text-zinc-900 dark:text-zinc-100">
                      {{ projectLabel(b.projectId) }}
                    </span>
                    <span class="text-zinc-400">⇄</span>
                    <span class="font-mono text-zinc-700 dark:text-zinc-300">
                      @if (b.scopeKind === 'TRACKER_BINDING_SCOPE_FOLDER') {
                        {{ b.externalFolderName || b.externalFolderId }}
                      } @else {
                        {{ b.externalListName || b.externalListId }}
                      }
                    </span>
                    @if (b.scopeKind === 'TRACKER_BINDING_SCOPE_FOLDER') {
                      <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-violet-500/10 border border-violet-500/30 text-violet-700 dark:text-violet-300">
                        Folder · Auto-Sprints
                      </span>
                    }
                    <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-indigo-500/10 border border-indigo-500/30 text-indigo-700 dark:text-indigo-300">
                      {{ connectionLabel(b.connectionId) }}
                    </span>
                    <span
                      class="text-[10px] font-mono px-1.5 py-0.5 rounded border"
                      [class]="
                        b.syncDirection === 'TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS'
                          ? 'border-sky-500/40 bg-sky-500/10 text-sky-600 dark:text-sky-300'
                          : 'border-zinc-300 dark:border-zinc-700 text-zinc-500'
                      "
                    >
                      {{ b.syncDirection === 'TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS' ? '2-Way Status' : 'Pull Only' }}
                    </span>
                    @if (!b.enabled) {
                      <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-500">
                        Paused
                      </span>
                    }
                    @if (b.onlyAssignedToMe) {
                      <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-500">
                        mine
                      </span>
                    }
                    @if (b.includeClosed) {
                      <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-500">
                        +closed
                      </span>
                    }
                    @if (b.autoArchiveUpstream) {
                      <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-slate-500/10 border border-slate-500/30 text-slate-600 dark:text-slate-300">
                        auto-archive
                      </span>
                    }
                  </div>
                  <div class="text-[11px] text-zinc-500 dark:text-zinc-400 flex flex-wrap items-center gap-2">
                    @if (b.externalSpaceName) {
                      <span>{{ b.externalSpaceName }}{{ b.externalFolderName ? ' / ' + b.externalFolderName : '' }}</span>
                      <span>·</span>
                    }
                    @if (b.lastSyncedAt) {
                      <span>Last sync {{ formatTimestamp(b.lastSyncedAt) }}</span>
                    } @else {
                      <span>Never synced yet</span>
                    }
                    @if (b.lastSyncError) {
                      <span class="text-rose-500">· Error: {{ b.lastSyncError }}</span>
                    }
                  </div>
                </div>

                <div class="flex flex-wrap items-center gap-1.5">
                  <button
                    type="button"
                    (click)="syncBinding(b.id, false)"
                    [disabled]="store.trackerSyncing() || !b.enabled"
                    class="px-2.5 py-1 rounded bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-[11px] font-medium hover:opacity-90 disabled:opacity-50"
                  >
                    Sync Now
                  </button>
                  <button
                    type="button"
                    (click)="syncBinding(b.id, true)"
                    [disabled]="store.trackerSyncing()"
                    class="px-2.5 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                  >
                    Dry Run
                  </button>
                  <button
                    type="button"
                    (click)="editBinding(b)"
                    class="px-2.5 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                  >
                    Edit
                  </button>
                  <button
                    type="button"
                    (click)="removeBinding(b.id)"
                    [disabled]="store.trackerSaving()"
                    class="px-2 py-1 rounded border border-rose-500/40 text-rose-600 dark:text-rose-300 text-[11px] hover:bg-rose-500/10 disabled:opacity-50"
                  >
                    Unbind
                  </button>
                </div>
              </div>
            }
          </div>
        }

        <!-- Dismissible Latest Sync Output -->
        @if (store.lastTrackerSyncResult(); as sum) {
          <div class="p-4 rounded-lg border border-zinc-200 dark:border-zinc-800 bg-zinc-50 dark:bg-zinc-950/70 space-y-3">
            <div class="flex flex-wrap items-center justify-between gap-2">
              <div class="flex items-center gap-2 text-xs font-medium text-zinc-900 dark:text-zinc-100">
                <span>Latest Sync Output</span>
                @if (sum.dryRun) {
                  <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-amber-500/15 text-amber-700 dark:text-amber-300 border border-amber-500/35">
                    DRY RUN
                  </span>
                }
              </div>
              <div class="flex flex-wrap items-center gap-3 text-[11px] font-mono text-zinc-600 dark:text-zinc-300">
                <span>fetched: {{ sum.fetched }}</span>
                <span class="text-emerald-600 dark:text-emerald-400">created: {{ sum.created }}</span>
                <span class="text-sky-600 dark:text-sky-400">updated: {{ sum.updated }}</span>
                <span class="text-indigo-600 dark:text-indigo-400">pushed: {{ sum.pushed }}</span>
                <span class="text-amber-600 dark:text-amber-400">drifted: {{ sum.drifted }}</span>
                @if (sum.archived > 0) {
                  <span class="text-slate-600 dark:text-slate-300">archived: {{ sum.archived }}</span>
                }
                @if (sum.questionRepliesSynced > 0) {
                  <span class="text-teal-600 dark:text-teal-400">replies: {{ sum.questionRepliesSynced }}</span>
                }
                <span>skipped: {{ sum.skipped }}</span>
                @if (sum.errors > 0) {
                  <span class="text-rose-600 dark:text-rose-400">errors: {{ sum.errors }}</span>
                }
                <button
                  type="button"
                  (click)="store.dismissLastTrackerSyncResult()"
                  class="ml-1 px-1.5 py-0.5 rounded border border-zinc-200 dark:border-zinc-700 text-[10px] text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100 hover:bg-zinc-200/60 dark:hover:bg-zinc-800"
                  aria-label="Dismiss latest sync output"
                  title="Dismiss"
                >
                  ×
                </button>
              </div>
            </div>

            @if (sum.items.length > 0) {
              <div class="max-h-56 overflow-y-auto divide-y divide-zinc-200/70 dark:divide-zinc-800/70 text-[11px]">
                @for (item of sum.items; track $index) {
                  <div class="py-1.5 flex items-center justify-between gap-3">
                    <div class="flex items-center gap-2 min-w-0">
                      <span class="font-mono px-1.5 py-0.5 rounded bg-zinc-200/70 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-200 shrink-0">
                        {{ item.action }}
                      </span>
                      <span class="font-mono text-zinc-500 shrink-0">
                        {{ item.taskKey || item.externalId }}
                      </span>
                      <span class="truncate text-zinc-800 dark:text-zinc-200">{{ item.title }}</span>
                    </div>
                    <div class="flex items-center gap-2 shrink-0 text-zinc-400">
                      @if (item.reason) {
                        <span class="max-w-xs truncate">{{ item.reason }}</span>
                      }
                      @if (isSafeHttpUrl(item.externalUrl)) {
                        <a
                          [href]="item.externalUrl"
                          target="_blank"
                          rel="noopener noreferrer"
                          class="text-sky-600 dark:text-sky-400 hover:underline font-mono"
                        >
                          ClickUp ↗
                        </a>
                      }
                    </div>
                  </div>
                }
              </div>
            }
          </div>
        }
      </section>
    </div>
  `,
})
export class ClickUpSettingsComponent {
  readonly store = inject(FlowskStore);
  readonly statusColumns = CANONICAL_STATUS_COLUMNS;
  readonly allFolderListsSentinel = ALL_FOLDER_LISTS_SENTINEL;
  protected readonly isSafeHttpUrl = isSafeHttpUrl;

  readonly connFormOpen = signal<boolean>(false);
  readonly editingConnectionId = signal<string | null>(null);
  readonly creatingNewConnection = signal<boolean>(false);
  readonly tokenDraft = signal<string>('');
  readonly baseUrlDraft = signal<string>('');
  readonly displayNameDraft = signal<string>('ClickUp');
  readonly pollIntervalDraft = signal<number>(0);
  readonly connEnabled = signal<boolean>(true);
  readonly showAdvancedBaseUrl = signal<boolean>(false);

  readonly bindingFormOpen = signal<boolean>(false);
  readonly editingBindingId = signal<string | null>(null);
  readonly selectedConnectionId = signal<string>('');
  readonly selectedProjectId = signal<string>('');
  readonly selectedTeamId = signal<string>('');
  readonly selectedSpaceId = signal<string>('');
  readonly selectedSpaceName = signal<string>('');
  readonly selectedFolderKey = signal<string>('__folderless__');
  readonly selectedFolderName = signal<string>('');
  readonly selectedListId = signal<string>('');
  readonly selectedListName = signal<string>('');
  readonly manualListIdMode = signal<boolean>(false);
  readonly syncDirection = signal<TrackerSyncDirection>('TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS');
  readonly onlyAssignedToMe = signal<boolean>(false);
  readonly includeClosed = signal<boolean>(false);
  readonly autoArchiveUpstream = signal<boolean>(true);
  readonly bindingEnabled = signal<boolean>(true);
  readonly pullMapDraft = signal<Record<string, string>>({});
  readonly pushMapDraft = signal<Record<string, string>>({});

  readonly clickUpConnections = computed<readonly TrackerConnectionModel[]>(() =>
    this.store.trackerConnections().filter((c) => c.provider === 'TRACKER_PROVIDER_CLICKUP'),
  );

  readonly hasEnabledConnection = computed<boolean>(() =>
    this.clickUpConnections().some((c) => c.enabled && c.hasApiToken),
  );

  readonly showBindingForm = computed<boolean>(() => {
    if (this.bindingFormOpen() || this.editingBindingId() !== null) {
      return true;
    }
    return this.store.trackerBindings().length === 0 && this.hasEnabledConnection();
  });

  readonly editingConnection = computed<TrackerConnectionModel | null>(() => {
    const id = this.editingConnectionId();
    if (!id) {
      return null;
    }
    return this.clickUpConnections().find((c) => c.id === id) ?? null;
  });

  readonly selectedBindingConnection = computed<TrackerConnectionModel | null>(() => {
    const id = this.selectedConnectionId();
    const all = this.clickUpConnections();
    if (!id) {
      return all[0] ?? null;
    }
    return all.find((c) => c.id === id) ?? all[0] ?? null;
  });

  readonly hasEnabledBindings = computed<boolean>(() =>
    this.store.trackerBindings().some((b) => b.enabled),
  );

  readonly effectivePollOptions = computed<readonly PollIntervalOption[]>(() => {
    const current = this.pollIntervalDraft();
    if (current > 0 && !POLL_INTERVAL_OPTIONS.some((opt) => opt.seconds === current)) {
      return [...POLL_INTERVAL_OPTIONS, { label: `Custom (${current}s)`, seconds: current }];
    }
    return POLL_INTERVAL_OPTIONS;
  });

  readonly selectedTeam = computed<TrackerExternalTeamModel | null>(() => {
    const teams = this.store.trackerHierarchy()?.teams ?? [];
    const tid = this.selectedTeamId();
    return teams.find((t) => t.id === tid) ?? null;
  });

  readonly availableSpaces = computed<readonly TrackerExternalSpaceModel[]>(() =>
    this.selectedTeam()?.spaces ?? [],
  );

  readonly selectedSpace = computed<TrackerExternalSpaceModel | null>(() => {
    const sid = this.selectedSpaceId();
    return this.availableSpaces().find((s) => s.id === sid) ?? null;
  });

  readonly availableFolders = computed<readonly TrackerExternalFolderModel[]>(() =>
    this.selectedSpace()?.folders ?? [],
  );

  readonly availableLists = computed<readonly TrackerExternalListModel[]>(() => {
    const sp = this.selectedSpace();
    if (!sp) {
      return [];
    }
    const fKey = this.selectedFolderKey();
    if (fKey === '__folderless__') {
      return sp.folderlessLists;
    }
    const folder = sp.folders.find((f) => f.id === fKey);
    return folder?.lists ?? [];
  });

  readonly isFolderScopeSelected = computed<boolean>(
    () =>
      !this.manualListIdMode() &&
      this.selectedFolderKey() !== '__folderless__' &&
      this.selectedListId() === ALL_FOLDER_LISTS_SENTINEL,
  );

  readonly selectedListStatuses = computed(() => {
    const lid = this.selectedListId();
    if (lid === ALL_FOLDER_LISTS_SENTINEL) {
      const seen = new Set<string>();
      const merged: { name: string; type: string; color: string; orderIndex: number }[] = [];
      for (const l of this.availableLists()) {
        for (const st of l.statuses) {
          const key = st.name.trim().toLowerCase();
          if (key && !seen.has(key)) {
            seen.add(key);
            merged.push(st);
          }
        }
      }
      return merged;
    }
    const match = this.availableLists().find((l) => l.id === lid);
    return match?.statuses ?? [];
  });

  readonly pullMapEntries = computed(() => {
    const mapObj = this.pullMapDraft();
    const statuses = this.selectedListStatuses();
    if (statuses.length > 0) {
      return statuses.map((st) => ({
        upstream: st.name,
        flowskStatus: mapObj[st.name] ?? suggestPullStatus(st.name, st.type),
      }));
    }
    const keys: { upstream: string; flowskStatus: string }[] = [];
    for (const k in mapObj) {
      if (Object.prototype.hasOwnProperty.call(mapObj, k)) {
        keys.push({ upstream: k, flowskStatus: mapObj[k] });
      }
    }
    return keys;
  });

  constructor() {
    effect(() => {
      const conns = this.clickUpConnections();
      const current = this.selectedConnectionId();
      if (current && !conns.some((c) => c.id === current)) {
        this.selectedConnectionId.set(conns[0]?.id ?? '');
        return;
      }
      if (!current && conns.length > 0) {
        this.selectedConnectionId.set(conns[0].id);
      }
    });

    effect(() => {
      const editId = this.editingConnectionId();
      if (editId && !this.clickUpConnections().some((c) => c.id === editId)) {
        this.editingConnectionId.set(null);
        this.creatingNewConnection.set(false);
        this.connFormOpen.set(false);
        this.tokenDraft.set('');
      }
    });

    effect(() => {
      const visible = this.store.visibleProjects();
      const activeProj = this.store.activeProjectId();
      const current = this.selectedProjectId();
      const currentValid = Boolean(current) && visible.some((p) => p.id === current);
      if (current && !currentValid) {
        this.selectedProjectId.set(
          activeProj && visible.some((p) => p.id === activeProj) ? activeProj : '',
        );
        return;
      }
      if (!current && activeProj && visible.some((p) => p.id === activeProj)) {
        this.selectedProjectId.set(activeProj);
      }
    });
  }

  openAddConnection(): void {
    this.editingConnectionId.set(null);
    this.creatingNewConnection.set(true);
    this.tokenDraft.set('');
    this.displayNameDraft.set('');
    this.baseUrlDraft.set('');
    this.pollIntervalDraft.set(0);
    this.connEnabled.set(true);
    this.showAdvancedBaseUrl.set(false);
    this.connFormOpen.set(true);
  }

  editConnection(conn: TrackerConnectionModel): void {
    this.editingConnectionId.set(conn.id);
    this.creatingNewConnection.set(false);
    this.tokenDraft.set('');
    this.displayNameDraft.set(conn.displayName || 'ClickUp');
    this.baseUrlDraft.set(conn.apiBaseUrl || '');
    this.pollIntervalDraft.set(conn.pollIntervalSeconds ?? 0);
    this.connEnabled.set(conn.enabled);
    this.showAdvancedBaseUrl.set(Boolean(conn.apiBaseUrl));
    this.connFormOpen.set(true);
  }

  cancelConnectionForm(): void {
    this.connFormOpen.set(false);
    this.editingConnectionId.set(null);
    this.creatingNewConnection.set(false);
    this.tokenDraft.set('');
  }

  saveConnection(): void {
    const displayName = this.displayNameDraft().trim();
    if (!displayName) {
      return;
    }
    const editId = this.editingConnectionId();
    const isCreate = !editId && (this.creatingNewConnection() || this.clickUpConnections().length > 0);
    this.store.saveTrackerConnection({
      payload: {
        connectionId: editId ?? undefined,
        createNew: isCreate || undefined,
        provider: 'TRACKER_PROVIDER_CLICKUP',
        displayName,
        apiToken: this.tokenDraft().trim(),
        apiBaseUrl: this.baseUrlDraft().trim(),
        enabled: this.connEnabled(),
        pollIntervalSeconds: this.pollIntervalDraft(),
      },
      onSuccess: (saved) => {
        this.tokenDraft.set('');
        this.selectedConnectionId.set(saved.id);
        this.connFormOpen.set(false);
        this.editingConnectionId.set(null);
        this.creatingNewConnection.set(false);
      },
    });
  }

  clearStoredToken(): void {
    const editConn = this.editingConnection();
    if (!editConn) {
      return;
    }
    this.store.saveTrackerConnection({
      payload: {
        connectionId: editConn.id,
        provider: 'TRACKER_PROVIDER_CLICKUP',
        displayName: this.displayNameDraft().trim() || editConn.displayName || 'ClickUp',
        clearApiToken: true,
        apiBaseUrl: this.baseUrlDraft().trim(),
        enabled: this.connEnabled(),
        pollIntervalSeconds: this.pollIntervalDraft(),
      },
      onSuccess: () => {
        this.tokenDraft.set('');
      },
    });
  }

  deleteConnectionById(connectionId: string): void {
    this.store.deleteTrackerConnection({
      payload: { provider: 'TRACKER_PROVIDER_CLICKUP', connectionId },
      onSuccess: () => {
        if (this.editingConnectionId() === connectionId) {
          this.cancelConnectionForm();
        }
        if (this.selectedConnectionId() === connectionId) {
          this.selectedConnectionId.set('');
          this.cancelBindingForm();
        }
      },
    });
  }

  testConnection(): void {
    const editConn = this.editingConnection();
    const token = this.tokenDraft().trim();
    const baseUrl = this.baseUrlDraft().trim();
    const savedBaseUrl = (editConn?.apiBaseUrl ?? '').trim();
    this.store.testTrackerConnection({
      payload: {
        connectionId: editConn?.id,
        provider: 'TRACKER_PROVIDER_CLICKUP',
        apiToken: token,
        apiBaseUrl: !token && baseUrl === savedBaseUrl ? undefined : baseUrl,
      },
    });
  }

  testConnectionById(connectionId: string): void {
    this.store.testTrackerConnection({
      payload: {
        connectionId,
        provider: 'TRACKER_PROVIDER_CLICKUP',
      },
    });
  }

  openNewBindingForm(): void {
    this.resetBindingForm();
    this.bindingFormOpen.set(true);
  }

  cancelBindingForm(): void {
    this.resetBindingForm();
    this.bindingFormOpen.set(false);
  }

  discoverLists(): void {
    const connId = this.selectedBindingConnection()?.id;
    if (!connId) {
      return;
    }
    this.discoverListsForConnection(connId);
  }

  discoverListsForConnection(connectionId: string): void {
    this.selectedConnectionId.set(connectionId);
    this.bindingFormOpen.set(true);
    this.store.discoverTrackerHierarchy({
      payload: { connectionId },
      onSuccess: (hier) => {
        if (hier.teams.some((tm) => tm.spaces.length > 0)) {
          this.manualListIdMode.set(false);
        }
        if (!this.editingBindingId() && !this.selectedTeamId() && hier.teams.length > 0) {
          this.onTeamChange(hier.teams[0].id);
        }
      },
    });
  }

  onManualListIdChange(raw: string): void {
    this.selectedListId.set(extractClickUpListID(raw));
  }

  onConnectionChange(connectionId: string): void {
    this.selectedConnectionId.set(connectionId);
    this.selectedTeamId.set('');
    this.selectedSpaceId.set('');
    this.selectedSpaceName.set('');
    this.selectedFolderKey.set('__folderless__');
    this.selectedFolderName.set('');
    this.selectedListId.set('');
    this.selectedListName.set('');
    this.manualListIdMode.set(false);
    this.pullMapDraft.set({});
    this.pushMapDraft.set({});
    const conn = this.clickUpConnections().find((c) => c.id === connectionId);
    if (conn?.hasApiToken) {
      this.store.discoverTrackerHierarchy({
        payload: { connectionId },
        onSuccess: (hier) => {
          if (hier.teams.length > 0) {
            this.onTeamChange(hier.teams[0].id);
          }
        },
      });
    }
  }

  onTeamChange(teamId: string): void {
    this.selectedTeamId.set(teamId);
    const spaces = this.availableSpaces();
    if (spaces.length > 0) {
      this.onSpaceChange(spaces[0].id);
    } else {
      this.selectedSpaceId.set('');
      this.selectedSpaceName.set('');
      this.selectedFolderKey.set('__folderless__');
      this.selectedFolderName.set('');
      this.selectedListId.set('');
      this.selectedListName.set('');
      this.pullMapDraft.set({});
      this.pushMapDraft.set({});
    }
  }

  onSpaceChange(spaceId: string): void {
    this.selectedSpaceId.set(spaceId);
    const sp = this.selectedSpace();
    this.selectedSpaceName.set(sp?.name ?? '');
    const folders = this.availableFolders();
    if (sp && sp.folderlessLists.length > 0) {
      this.onFolderChange('__folderless__');
    } else if (folders.length > 0) {
      this.onFolderChange(folders[0].id);
    } else {
      this.onFolderChange('__folderless__');
    }
  }

  onFolderChange(folderKey: string): void {
    this.selectedFolderKey.set(folderKey);
    const folder =
      folderKey !== '__folderless__' ? this.availableFolders().find((f) => f.id === folderKey) : undefined;
    this.selectedFolderName.set(folder?.name ?? '');
    if (folderKey !== '__folderless__' && !this.editingBindingId()) {
      this.onListChange(ALL_FOLDER_LISTS_SENTINEL);
      return;
    }
    const lists = this.availableLists();
    if (lists.length > 0) {
      this.onListChange(lists[0].id);
    } else {
      this.selectedListId.set('');
      this.selectedListName.set('');
      this.pullMapDraft.set({});
      this.pushMapDraft.set({});
    }
  }

  onListChange(listId: string): void {
    this.selectedListId.set(listId);
    if (listId === ALL_FOLDER_LISTS_SENTINEL) {
      this.selectedListName.set('');
      const mergedStatuses = this.selectedListStatuses();
      if (mergedStatuses.length > 0) {
        const nextPull: Record<string, string> = {};
        const nextPush: Record<string, string> = {};
        for (const st of mergedStatuses) {
          const mapped = suggestPullStatus(st.name, st.type);
          nextPull[st.name] = mapped;
          if (!nextPush[mapped]) {
            nextPush[mapped] = st.name;
          }
        }
        this.pullMapDraft.set(nextPull);
        this.pushMapDraft.set(nextPush);
      } else {
        this.pullMapDraft.set({});
        this.pushMapDraft.set({});
      }
      return;
    }
    const listObj = this.availableLists().find((l) => l.id === listId);
    this.selectedListName.set(listObj?.name ?? '');
    if (listObj && listObj.statuses.length > 0) {
      const nextPull: Record<string, string> = {};
      const nextPush: Record<string, string> = {};
      for (const st of listObj.statuses) {
        const mapped = suggestPullStatus(st.name, st.type);
        nextPull[st.name] = mapped;
        if (!nextPush[mapped]) {
          nextPush[mapped] = st.name;
        }
      }
      this.pullMapDraft.set(nextPull);
      this.pushMapDraft.set(nextPush);
    } else {
      this.pullMapDraft.set({});
      this.pushMapDraft.set({});
    }
  }

  updatePullMapping(upstream: string, flowskStatus: TaskStatus): void {
    this.pullMapDraft.set({
      ...this.pullMapDraft(),
      [upstream]: flowskStatus,
    });
  }

  pushMapValue(flowskStatus: string): string {
    return this.pushMapDraft()[flowskStatus] ?? '';
  }

  updatePushMapping(flowskStatus: string, upstream: string): void {
    const next = { ...this.pushMapDraft() };
    if (upstream.trim()) {
      next[flowskStatus] = upstream;
    } else {
      delete next[flowskStatus];
    }
    this.pushMapDraft.set(next);
  }

  saveBinding(): void {
    const pid = this.selectedProjectId();
    const fKey = this.selectedFolderKey();
    const isFolderScope =
      !this.manualListIdMode() &&
      fKey !== '__folderless__' &&
      this.selectedListId() === ALL_FOLDER_LISTS_SENTINEL;
    const lid = isFolderScope ? '' : extractClickUpListID(this.selectedListId());
    if (!pid || (!isFolderScope && !lid)) {
      return;
    }
    const sp = this.selectedSpace();
    const folder = fKey !== '__folderless__' ? this.availableFolders().find((f) => f.id === fKey) : undefined;
    const listObj = isFolderScope ? undefined : this.availableLists().find((l) => l.id === lid);

    const pullMap: Record<string, string> = {};
    for (const entry of this.pullMapEntries()) {
      pullMap[entry.upstream] = entry.flowskStatus;
    }

    this.store.saveTrackerBinding({
      payload: {
        bindingId: this.editingBindingId() ?? undefined,
        connectionId: this.selectedBindingConnection()?.id,
        projectId: pid,
        scopeKind: isFolderScope ? 'TRACKER_BINDING_SCOPE_FOLDER' : 'TRACKER_BINDING_SCOPE_LIST',
        externalTeamId: this.selectedTeamId(),
        externalSpaceId: this.selectedSpaceId(),
        externalSpaceName: sp?.name ?? this.selectedSpaceName(),
        externalFolderId: folder?.id ?? (fKey !== '__folderless__' ? fKey : ''),
        externalFolderName: folder?.name ?? this.selectedFolderName(),
        externalListId: lid,
        externalListName: isFolderScope ? '' : listObj?.name ?? this.selectedListName(),
        syncDirection: this.syncDirection(),
        onlyAssignedToMe: this.onlyAssignedToMe(),
        includeClosed: this.includeClosed(),
        autoArchiveUpstream: this.autoArchiveUpstream(),
        statusMapping: {
          pullMap,
          pushMap: { ...this.pushMapDraft() },
        },
        enabled: this.bindingEnabled(),
      },
      onSuccess: () => {
        this.resetBindingForm();
        this.bindingFormOpen.set(false);
      },
    });
  }

  editBinding(b: TrackerProjectBindingModel): void {
    this.editingBindingId.set(b.id);
    this.bindingFormOpen.set(true);
    this.selectedConnectionId.set(b.connectionId);
    this.selectedProjectId.set(b.projectId);
    this.selectedTeamId.set(b.externalTeamId);
    this.selectedSpaceId.set(b.externalSpaceId);
    this.selectedSpaceName.set(b.externalSpaceName);
    this.selectedFolderKey.set(b.externalFolderId || '__folderless__');
    this.selectedFolderName.set(b.externalFolderName);
    this.selectedListId.set(
      b.scopeKind === 'TRACKER_BINDING_SCOPE_FOLDER' ? ALL_FOLDER_LISTS_SENTINEL : b.externalListId,
    );
    this.selectedListName.set(b.externalListName);
    this.syncDirection.set(b.syncDirection);
    this.onlyAssignedToMe.set(b.onlyAssignedToMe);
    this.includeClosed.set(b.includeClosed);
    this.autoArchiveUpstream.set(b.autoArchiveUpstream);
    this.bindingEnabled.set(b.enabled);
    this.pullMapDraft.set({ ...b.statusMapping.pullMap });
    this.pushMapDraft.set({ ...b.statusMapping.pushMap });
  }

  resetBindingForm(): void {
    this.editingBindingId.set(null);
    if (!this.store.trackerHierarchy()) {
      this.selectedTeamId.set('');
      this.selectedSpaceId.set('');
      this.selectedFolderKey.set('__folderless__');
    }
    this.selectedSpaceName.set('');
    this.selectedFolderName.set('');
    this.selectedListId.set('');
    this.selectedListName.set('');
    this.manualListIdMode.set(false);
    this.onlyAssignedToMe.set(false);
    this.includeClosed.set(false);
    this.autoArchiveUpstream.set(true);
    this.bindingEnabled.set(true);
    this.pullMapDraft.set({});
    this.pushMapDraft.set({});
  }

  syncBinding(bindingId: string, dryRun: boolean): void {
    this.store.triggerTrackerSync({
      payload: { bindingId, dryRun },
    });
  }

  syncAll(dryRun: boolean): void {
    this.store.triggerTrackerSync({
      payload: { dryRun },
    });
  }

  syncReplies(): void {
    this.store.syncClickUpQuestionReplies({
      payload: {},
    });
  }

  removeBinding(bindingId: string): void {
    this.store.deleteTrackerBinding({
      payload: { bindingId },
      onSuccess: () => {
        if (this.editingBindingId() === bindingId) {
          this.cancelBindingForm();
        }
      },
    });
  }

  connectionLabel(connectionId: string): string {
    const match = this.clickUpConnections().find((c) => c.id === connectionId);
    return match ? match.displayName || 'ClickUp' : 'ClickUp';
  }

  boundProjectCount(connectionId: string): number {
    return this.store.trackerBindings().filter((b) => b.connectionId === connectionId).length;
  }

  formatPollLabel(seconds: number): string {
    if (!seconds || seconds <= 0) {
      return 'Manual only';
    }
    const preset = POLL_INTERVAL_OPTIONS.find((opt) => opt.seconds === seconds);
    if (preset) {
      return preset.label.replace(/^Every\s+/i, 'Poll ');
    }
    return `Poll ${seconds}s`;
  }

  projectLabel(projectId: string): string {
    const p = this.store.projectMapById()[projectId];
    return p ? `${p.keyPrefix} · ${p.name}` : projectId.slice(0, 8);
  }

  formatTimestamp(iso: string): string {
    const ms = Date.parse(iso);
    if (!Number.isFinite(ms)) {
      return iso;
    }
    return new Date(ms).toLocaleString();
  }
}

function suggestPullStatus(name: string, type: string): TaskStatus {
  const norm = name.trim().toLowerCase();
  if (norm === 'backlog') return 'backlog';
  if (norm === 'in review' || norm === 'review' || norm === 'qa') return 'in_review';
  if (norm === 'blocked') return 'blocked';
  if (norm === 'in progress' || norm === 'doing' || norm === 'active') return 'in_progress';
  if (norm === 'complete' || norm === 'completed' || norm === 'done' || norm === 'closed') return 'done';
  if (norm === 'cancelled' || norm === 'canceled') return 'cancelled';
  const normType = type.trim().toLowerCase();
  if (normType === 'closed' || normType === 'done') return 'done';
  if (normType === 'custom') return 'in_progress';
  return 'ready';
}

function extractClickUpListID(raw: string): string {
  const trimmed = raw.trim();
  const liMatch = /\/li\/([a-zA-Z0-9_-]+)/i.exec(trimmed);
  if (liMatch?.[1]) {
    return liMatch[1];
  }
  const sixMatch = /\/6-([0-9]+)-[0-9]+/i.exec(trimmed);
  if (sixMatch?.[1]) {
    return sixMatch[1];
  }
  return trimmed;
}
