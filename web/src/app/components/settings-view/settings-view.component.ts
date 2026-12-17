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
  TrackerExternalFolderModel,
  TrackerExternalListModel,
  TrackerExternalSpaceModel,
  TrackerExternalTeamModel,
  TrackerProjectBindingModel,
  TrackerSyncDirection,
  isSafeHttpUrl,
} from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';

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
 * Modular Integrations & Settings panel hosted inside the main workspace canvas.
 * Currently configures ClickUp Personal API Token credentials, workspace/space/folder/list
 * bindings, editable bidirectional status mappings, manual/dry-run sync, and optional
 * polling cadence without ever persisting or exposing raw secret tokens in the browser.
 */
@Component({
  selector: 'app-settings-view',
  standalone: true,
  imports: [CommonModule, FormsModule],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="h-full overflow-y-auto px-6 py-6">
      <div class="max-w-5xl mx-auto space-y-6">
        <!-- Page Header & Extensibility Overview -->
        <div class="flex flex-wrap items-start justify-between gap-4 border-b border-zinc-200 dark:border-zinc-800 pb-4">
          <div>
            <div class="flex items-center gap-2">
              <h1 class="text-lg font-semibold text-zinc-900 dark:text-zinc-100">
                Integrations & Settings
              </h1>
              <span class="text-[11px] font-mono px-2 py-0.5 rounded-full bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-600 dark:text-zinc-400">
                Workspace
              </span>
            </div>
            <p class="mt-1 text-xs text-zinc-500 dark:text-zinc-400 max-w-2xl">
              Connect external issue trackers for initial 1-way task import (preserving local Flowsk descriptions and
              <span class="font-mono">.md</span> agent specs), upstream drift alerts, and optional 2-way workflow status sync.
            </p>
          </div>

          <div class="flex flex-wrap items-center gap-2 text-[11px]">
            <span class="px-2.5 py-1 rounded-full bg-emerald-500/10 border border-emerald-500/35 text-emerald-700 dark:text-emerald-300 font-medium flex items-center gap-1.5">
              <span class="w-1.5 h-1.5 rounded-full bg-emerald-500"></span>
              ClickUp API v2 · Supported
            </span>
            <span class="px-2 py-1 rounded-full bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-400">
              Linear · Planned
            </span>
            <span class="px-2 py-1 rounded-full bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-400">
              GitHub Issues · Planned
            </span>
            <span class="px-2 py-1 rounded-full bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-400">
              Jira · Planned
            </span>
          </div>
        </div>

        @if (store.trackerError(); as errMsg) {
          <div class="px-3.5 py-2.5 rounded-lg border border-rose-500/40 bg-rose-500/10 text-rose-700 dark:text-rose-300 text-xs flex items-center justify-between gap-3">
            <span>{{ errMsg }}</span>
          </div>
        }

        <!-- Section 1: ClickUp Connection -->
        <section class="rounded-xl border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/50 p-5 space-y-4">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <div>
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100 flex items-center gap-2">
                <span>ClickUp Connection</span>
                @if (store.trackerConnection()?.hasApiToken) {
                  <span class="text-[11px] font-mono px-2 py-0.5 rounded bg-emerald-500/10 border border-emerald-500/35 text-emerald-700 dark:text-emerald-300">
                    Token set · {{ store.trackerConnection()?.apiTokenHint }}
                  </span>
                } @else {
                  <span class="text-[11px] font-mono px-2 py-0.5 rounded bg-zinc-100 dark:bg-zinc-800 text-zinc-500">
                    Not configured
                  </span>
                }
              </h2>
              <p class="mt-1 text-[11px] text-zinc-500 dark:text-zinc-400">
                Generate a Personal API Token in <span class="font-medium text-zinc-700 dark:text-zinc-300">ClickUp → Settings → Apps → API Token</span>
                (any Workspace Member can generate one without Owner/Admin privileges). Tokens are write-only and never returned over RPC or stored in browser storage.
              </p>
            </div>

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

          <div class="grid grid-cols-1 md:grid-cols-2 gap-4">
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
                  [placeholder]="store.trackerConnection()?.hasApiToken ? 'Enter new token to replace existing pk_...' : 'pk_...'"
                  class="flex-1 px-3 py-1.5 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-950 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none focus:border-zinc-400"
                />
                @if (store.trackerConnection()?.hasApiToken) {
                  <button
                    type="button"
                    (click)="clearStoredToken()"
                    [disabled]="store.trackerSaving()"
                    class="px-2.5 py-1.5 rounded-md border border-rose-500/40 text-rose-600 dark:text-rose-300 text-xs hover:bg-rose-500/10 disabled:opacity-50"
                  >
                    Clear Token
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
                class="w-full px-3 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-950 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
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
              <div class="mt-2 grid grid-cols-1 md:grid-cols-2 gap-4">
                <div>
                  <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">
                    Custom API Base URL (optional; http/https)
                  </label>
                  <input
                    type="url"
                    [ngModel]="baseUrlDraft()"
                    (ngModelChange)="baseUrlDraft.set($event)"
                    placeholder="https://api.clickup.com/api/v2"
                    class="w-full px-3 py-1.5 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-950 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  />
                </div>
                <div>
                  <label class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400 mb-1">
                    Connection Display Label
                  </label>
                  <input
                    type="text"
                    [ngModel]="displayNameDraft()"
                    (ngModelChange)="displayNameDraft.set($event)"
                    placeholder="ClickUp"
                    class="w-full px-3 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-950 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  />
                </div>
              </div>
            }
          </div>

          <div class="flex flex-wrap items-center justify-between gap-3 pt-2 border-t border-zinc-200/70 dark:border-zinc-800/70">
            <div class="text-[11px] text-zinc-500 dark:text-zinc-400 space-y-0.5">
              @if (store.trackerTestResult(); as tr) {
                <div class="text-emerald-600 dark:text-emerald-400 font-medium">
                  Verified account: {{ tr.user.username || tr.user.email || tr.user.id }} · {{ tr.teams.length }} workspace(s)
                </div>
              } @else if (store.trackerConnection()?.lastTestedAt; as testedAt) {
                <div>
                  Last tested {{ formatTimestamp(testedAt) }}
                  @if (store.trackerConnection()?.lastError; as lastErr) {
                    <span class="text-rose-500 ml-1">· {{ lastErr }}</span>
                  }
                </div>
              }
            </div>

            <div class="flex flex-wrap items-center gap-2">
              @if (store.trackerConnection()) {
                <button
                  type="button"
                  (click)="disconnectClickUp()"
                  [disabled]="store.trackerSaving()"
                  class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
                >
                  Disconnect
                </button>
              }
              <button
                type="button"
                (click)="testConnection()"
                [disabled]="store.trackerTesting() || (!tokenDraft().trim() && !store.trackerConnection()?.hasApiToken)"
                class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs font-medium text-zinc-800 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
              >
                {{ store.trackerTesting() ? 'Testing...' : 'Test Connection' }}
              </button>
              <button
                type="button"
                (click)="saveConnection()"
                [disabled]="store.trackerSaving()"
                class="px-3.5 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:opacity-90 disabled:opacity-50"
              >
                {{ store.trackerSaving() ? 'Saving...' : 'Save Settings' }}
              </button>
            </div>
          </div>
        </section>

        <!-- Section 2: Project Bindings & Status Mapping -->
        <section class="rounded-xl border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-900/50 p-5 space-y-5">
          <div class="flex flex-wrap items-center justify-between gap-3">
            <div>
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">
                Project List Bindings & Status Mapping
              </h2>
              <p class="mt-0.5 text-[11px] text-zinc-500 dark:text-zinc-400">
                Discover your ClickUp Workspaces, Spaces, Folders, and Lists, bind each Flowsk project to its target list,
                and preview or run sync passes anytime.
              </p>
            </div>

            <div class="flex flex-wrap items-center gap-2">
              <button
                type="button"
                (click)="discoverLists()"
                [disabled]="store.trackerDiscovering() || !store.trackerConnection()?.hasApiToken"
                class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-700 text-xs font-medium text-zinc-800 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-50"
              >
                {{ store.trackerDiscovering() ? 'Discovering...' : 'Discover ClickUp Lists' }}
              </button>
              <button
                type="button"
                (click)="syncAll(false)"
                [disabled]="store.trackerSyncing() || store.trackerBindings().length === 0"
                class="px-3 py-1.5 rounded-md bg-emerald-600 text-white text-xs font-medium hover:bg-emerald-500 disabled:opacity-50"
              >
                {{ store.trackerSyncing() ? 'Syncing...' : 'Sync All Projects' }}
              </button>
            </div>
          </div>

          <!-- Add / Edit Binding Form -->
          <div class="p-4 rounded-lg bg-zinc-50/80 dark:bg-zinc-950/60 border border-zinc-200 dark:border-zinc-800 space-y-4">
            <div class="flex items-center justify-between">
              <span class="text-xs font-medium text-zinc-800 dark:text-zinc-200">
                {{ editingBindingId() ? 'Edit Project Binding' : 'Bind a Flowsk Project to a ClickUp List' }}
              </span>
              @if (editingBindingId()) {
                <button
                  type="button"
                  (click)="resetBindingForm()"
                  class="text-[11px] text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200 underline"
                >
                  Cancel Edit
                </button>
              }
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
                  <label class="block text-[11px] text-zinc-500 mb-1">ClickUp List</label>
                  <select
                    [ngModel]="selectedListId()"
                    (ngModelChange)="onListChange($event)"
                    class="w-full px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                  >
                    <option value="">Select List...</option>
                    @for (l of availableLists(); track l.id) {
                      <option [value]="l.id">{{ l.name }}</option>
                    }
                  </select>
                </div>
              } @else {
                <div>
                  <label class="block text-[11px] text-zinc-500 mb-1">ClickUp List ID (or click Discover Lists)</label>
                  <input
                    type="text"
                    [ngModel]="selectedListId()"
                    (ngModelChange)="selectedListId.set($event)"
                    placeholder="90123456"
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
                  [ngModel]="bindingEnabled()"
                  (ngModelChange)="bindingEnabled.set($event)"
                />
                <span>Binding enabled</span>
              </label>
            </div>

            <!-- Status Mapping Table -->
            @if (pullMapEntries().length > 0 || syncDirection() === 'TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS') {
              <div class="grid grid-cols-1 lg:grid-cols-2 gap-4 pt-2 border-t border-zinc-200 dark:border-zinc-800">
                <div class="space-y-2">
                  <div class="text-[11px] font-medium text-zinc-600 dark:text-zinc-300">
                    Pull Mapping (ClickUp → Flowsk)
                  </div>
                  @if (pullMapEntries().length === 0) {
                    <div class="text-[11px] text-zinc-400">
                      Click "Discover ClickUp Lists" and pick a list to customize its upstream status mappings. Default heuristics apply automatically.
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

            <div class="flex justify-end">
              <button
                type="button"
                (click)="saveBinding()"
                [disabled]="store.trackerSaving() || !selectedProjectId() || !selectedListId().trim() || !store.trackerConnection()"
                class="px-3.5 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium hover:opacity-90 disabled:opacity-50"
              >
                {{ editingBindingId() ? 'Update Binding' : 'Save Project Binding' }}
              </button>
            </div>
          </div>

          <!-- Active Bindings List -->
          @if (store.trackerBindings().length === 0) {
            <div class="py-8 text-center rounded-lg border border-dashed border-zinc-200 dark:border-zinc-800 text-xs text-zinc-400">
              No Flowsk projects bound to ClickUp lists yet.
            </div>
          } @else {
            <div class="space-y-2.5">
              @for (b of store.trackerBindings(); track b.id) {
                <div class="p-3.5 rounded-lg border border-zinc-200 dark:border-zinc-800 bg-white dark:bg-zinc-950/60 flex flex-wrap items-center justify-between gap-3">
                  <div class="space-y-1 min-w-0">
                    <div class="flex flex-wrap items-center gap-2 text-xs">
                      <span class="font-semibold text-zinc-900 dark:text-zinc-100">
                        {{ projectLabel(b.projectId) }}
                      </span>
                      <span class="text-zinc-400">⇄</span>
                      <span class="font-mono text-zinc-700 dark:text-zinc-300">
                        {{ b.externalListName || b.externalListId }}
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
                      (click)="editBinding(b)"
                      class="px-2.5 py-1 rounded border border-zinc-200 dark:border-zinc-700 text-[11px] text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-800"
                    >
                      Edit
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
                      (click)="syncBinding(b.id, false)"
                      [disabled]="store.trackerSyncing() || !b.enabled"
                      class="px-2.5 py-1 rounded bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-[11px] font-medium hover:opacity-90 disabled:opacity-50"
                    >
                      Sync Now
                    </button>
                    <button
                      type="button"
                      (click)="removeBinding(b.id)"
                      [disabled]="store.trackerSaving()"
                      class="px-2 py-1 rounded border border-rose-500/40 text-rose-600 dark:text-rose-300 text-[11px] hover:bg-rose-500/10 disabled:opacity-50"
                    >
                      Delete
                    </button>
                  </div>
                </div>
              }
            </div>
          }

          <!-- Sync Result Summary -->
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
                  <span>skipped: {{ sum.skipped }}</span>
                  @if (sum.errors > 0) {
                    <span class="text-rose-600 dark:text-rose-400">errors: {{ sum.errors }}</span>
                  }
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
    </div>
  `,
})
export class SettingsViewComponent {
  readonly store = inject(FlowskStore);
  readonly statusColumns = CANONICAL_STATUS_COLUMNS;
  protected readonly isSafeHttpUrl = isSafeHttpUrl;

  // Connection form state (tokenDraft never enters browser storage and resets right after save)
  readonly tokenDraft = signal<string>('');
  readonly baseUrlDraft = signal<string>('');
  readonly displayNameDraft = signal<string>('ClickUp');
  readonly pollIntervalDraft = signal<number>(0);
  readonly connEnabled = signal<boolean>(true);
  readonly showAdvancedBaseUrl = signal<boolean>(false);

  // Project binding form state
  readonly editingBindingId = signal<string | null>(null);
  readonly selectedProjectId = signal<string>('');
  readonly selectedTeamId = signal<string>('');
  readonly selectedSpaceId = signal<string>('');
  readonly selectedSpaceName = signal<string>('');
  readonly selectedFolderKey = signal<string>('__folderless__');
  readonly selectedFolderName = signal<string>('');
  readonly selectedListId = signal<string>('');
  readonly selectedListName = signal<string>('');
  readonly syncDirection = signal<TrackerSyncDirection>('TRACKER_SYNC_DIRECTION_TWO_WAY_STATUS');
  readonly onlyAssignedToMe = signal<boolean>(false);
  readonly includeClosed = signal<boolean>(false);
  readonly bindingEnabled = signal<boolean>(true);
  readonly pullMapDraft = signal<Record<string, string>>({});
  readonly pushMapDraft = signal<Record<string, string>>({});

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

  readonly availableSpaces = computed<readonly TrackerExternalSpaceModel[]>(() => {
    return this.selectedTeam()?.spaces ?? [];
  });

  readonly selectedSpace = computed<TrackerExternalSpaceModel | null>(() => {
    const sid = this.selectedSpaceId();
    return this.availableSpaces().find((s) => s.id === sid) ?? null;
  });

  readonly availableFolders = computed<readonly TrackerExternalFolderModel[]>(() => {
    return this.selectedSpace()?.folders ?? [];
  });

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

  readonly selectedListStatuses = computed(() => {
    const lid = this.selectedListId();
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
      const conn = this.store.trackerConnection();
      if (conn) {
        this.displayNameDraft.set(conn.displayName || 'ClickUp');
        this.baseUrlDraft.set(conn.apiBaseUrl || '');
        this.pollIntervalDraft.set(conn.pollIntervalSeconds ?? 0);
        this.connEnabled.set(conn.enabled);
        if (conn.apiBaseUrl) {
          this.showAdvancedBaseUrl.set(true);
        }
      } else {
        this.displayNameDraft.set('ClickUp');
        this.baseUrlDraft.set('');
        this.pollIntervalDraft.set(0);
        this.connEnabled.set(true);
        this.showAdvancedBaseUrl.set(false);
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

  saveConnection(): void {
    this.store.saveTrackerConnection({
      payload: {
        provider: 'TRACKER_PROVIDER_CLICKUP',
        displayName: this.displayNameDraft().trim() || 'ClickUp',
        apiToken: this.tokenDraft().trim(),
        apiBaseUrl: this.baseUrlDraft().trim(),
        enabled: this.connEnabled(),
        pollIntervalSeconds: this.pollIntervalDraft(),
      },
      onSuccess: () => {
        // Immediately wipe write-only token from component memory.
        this.tokenDraft.set('');
      },
    });
  }

  clearStoredToken(): void {
    this.store.saveTrackerConnection({
      payload: {
        provider: 'TRACKER_PROVIDER_CLICKUP',
        displayName: this.displayNameDraft().trim() || 'ClickUp',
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

  disconnectClickUp(): void {
    this.store.deleteTrackerConnection({
      payload: { provider: 'TRACKER_PROVIDER_CLICKUP' },
      onSuccess: () => {
        this.tokenDraft.set('');
        this.resetBindingForm();
      },
    });
  }

  testConnection(): void {
    const token = this.tokenDraft().trim();
    const baseUrl = this.baseUrlDraft().trim();
    const savedBaseUrl = (this.store.trackerConnection()?.apiBaseUrl ?? '').trim();
    this.store.testTrackerConnection({
      payload: {
        provider: 'TRACKER_PROVIDER_CLICKUP',
        apiToken: token,
        apiBaseUrl: !token && baseUrl === savedBaseUrl ? undefined : baseUrl,
      },
    });
  }

  discoverLists(): void {
    this.store.discoverTrackerHierarchy({
      payload: {},
      onSuccess: (hier) => {
        if (!this.editingBindingId() && !this.selectedTeamId() && hier.teams.length > 0) {
          this.onTeamChange(hier.teams[0].id);
        }
      },
    });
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
    const lid = this.selectedListId().trim();
    if (!pid || !lid) {
      return;
    }
    const sp = this.selectedSpace();
    const fKey = this.selectedFolderKey();
    const folder = fKey !== '__folderless__' ? this.availableFolders().find((f) => f.id === fKey) : undefined;
    const listObj = this.availableLists().find((l) => l.id === lid);

    const pullMap: Record<string, string> = {};
    for (const entry of this.pullMapEntries()) {
      pullMap[entry.upstream] = entry.flowskStatus;
    }

    this.store.saveTrackerBinding({
      payload: {
        bindingId: this.editingBindingId() ?? undefined,
        projectId: pid,
        externalTeamId: this.selectedTeamId(),
        externalSpaceId: this.selectedSpaceId(),
        externalSpaceName: sp?.name ?? this.selectedSpaceName(),
        externalFolderId: folder?.id ?? (fKey !== '__folderless__' ? fKey : ''),
        externalFolderName: folder?.name ?? this.selectedFolderName(),
        externalListId: lid,
        externalListName: listObj?.name ?? this.selectedListName(),
        syncDirection: this.syncDirection(),
        onlyAssignedToMe: this.onlyAssignedToMe(),
        includeClosed: this.includeClosed(),
        statusMapping: {
          pullMap,
          pushMap: { ...this.pushMapDraft() },
        },
        enabled: this.bindingEnabled(),
      },
      onSuccess: () => {
        this.resetBindingForm();
      },
    });
  }

  editBinding(b: TrackerProjectBindingModel): void {
    this.editingBindingId.set(b.id);
    this.selectedProjectId.set(b.projectId);
    this.selectedTeamId.set(b.externalTeamId);
    this.selectedSpaceId.set(b.externalSpaceId);
    this.selectedSpaceName.set(b.externalSpaceName);
    this.selectedFolderKey.set(b.externalFolderId || '__folderless__');
    this.selectedFolderName.set(b.externalFolderName);
    this.selectedListId.set(b.externalListId);
    this.selectedListName.set(b.externalListName);
    this.syncDirection.set(b.syncDirection);
    this.onlyAssignedToMe.set(b.onlyAssignedToMe);
    this.includeClosed.set(b.includeClosed);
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
    this.onlyAssignedToMe.set(false);
    this.includeClosed.set(false);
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

  removeBinding(bindingId: string): void {
    this.store.deleteTrackerBinding({
      payload: { bindingId },
      onSuccess: () => {
        if (this.editingBindingId() === bindingId) {
          this.resetBindingForm();
        }
      },
    });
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
