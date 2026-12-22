import { ChangeDetectionStrategy, Component, computed, inject, output } from '@angular/core';
import { ScopeTab } from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';

@Component({
  selector: 'app-sidebar',
  standalone: true,
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <aside
      class="w-64 shrink-0 border-r border-zinc-200 dark:border-zinc-800/90 bg-zinc-50/80 dark:bg-zinc-950 flex flex-col h-full select-none"
    >
      <!-- Brand & Workspace Header -->
      <div class="h-13 px-4 border-b border-zinc-200 dark:border-zinc-800/80 flex items-center justify-between">
        <div class="flex items-center gap-2.5 min-w-0">
          <div
            class="w-6 h-6 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 flex items-center justify-center text-xs font-semibold tracking-tight"
          >
            F
          </div>
          <div class="truncate">
            <div class="text-xs font-semibold text-zinc-900 dark:text-zinc-100 leading-tight truncate">
              Flowsk
            </div>
            <div class="text-[11px] text-zinc-500 dark:text-zinc-400 truncate">
              {{ store.workspaceSlug() }} · @{{ store.actorHandle() }}
            </div>
          </div>
        </div>
        <button
          type="button"
          (click)="store.toggleDarkMode()"
          class="p-1.5 rounded-md text-zinc-500 hover:text-zinc-900 dark:text-zinc-400 dark:hover:text-zinc-100 hover:bg-zinc-200/60 dark:hover:bg-zinc-800/70 transition-colors text-xs"
          title="Toggle light/dark theme"
        >
          @if (store.darkMode()) {
            <span>☀</span>
          } @else {
            <span>☾</span>
          }
        </button>
      </div>

      <!-- Primary Views -->
      <div class="p-2.5 space-y-0.5">
        <div class="px-2 pb-1 text-[10px] font-medium uppercase tracking-wider text-zinc-400 dark:text-zinc-500">
          Work
        </div>

        <button
          type="button"
          (click)="selectTab('board')"
          class="w-full px-2.5 py-1.5 rounded-md text-xs flex items-center justify-between transition-colors"
          [class]="tabClass('board')"
        >
          <span class="flex items-center gap-2 min-w-0">
            <svg class="w-3.5 h-3.5 shrink-0 text-emerald-500" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <rect x="3" y="3" width="18" height="18" rx="2" />
              <path d="M9 3v18M15 3v18" />
            </svg>
            <span class="truncate">Active Board</span>
          </span>
          <span class="text-[11px] tabular-nums opacity-70">{{ store.projectActiveCount() }}</span>
        </button>

        <button
          type="button"
          (click)="selectTab('goals')"
          class="w-full px-2.5 py-1.5 rounded-md text-xs flex items-center justify-between transition-colors"
          [class]="tabClass('goals')"
        >
          <span class="flex items-center gap-2 min-w-0">
            <svg class="w-3.5 h-3.5 shrink-0 text-violet-500" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <circle cx="12" cy="12" r="9" />
              <circle cx="12" cy="12" r="5" />
              <circle cx="12" cy="12" r="1.5" fill="currentColor" stroke="none" />
            </svg>
            <span class="truncate">Goals & Roadmap</span>
          </span>
          <span class="text-[11px] tabular-nums opacity-70">{{ store.activeObjectivesCount() }}</span>
        </button>

        <button
          type="button"
          (click)="selectTab('questions')"
          class="w-full px-2.5 py-1.5 rounded-md text-xs flex items-center justify-between transition-colors"
          [class]="tabClass('questions')"
        >
          <span class="flex items-center gap-2 min-w-0">
            <svg class="w-3.5 h-3.5 shrink-0 text-amber-500" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <path d="M21 15a2 2 0 0 1-2 2H7l-4 4V5a2 2 0 0 1 2-2h14a2 2 0 0 1 2 2z" />
              <path d="M9.5 9a2.5 2.5 0 0 1 4.9.8c0 1.4-2.4 2-2.4 3.2" />
              <circle cx="12" cy="15.2" r="0.6" fill="currentColor" stroke="none" />
            </svg>
            <span class="truncate">Questions</span>
          </span>
          <span
            class="inline-flex items-center gap-1.5 text-[11px] tabular-nums"
            [class]="
              store.openQuestionsCount() > 0
                ? 'px-1.5 py-0.5 rounded-full bg-amber-500/15 border border-amber-500/35 text-amber-700 dark:text-amber-300 font-mono font-medium'
                : 'opacity-70'
            "
          >
            @if (store.openQuestionsCount() > 0) {
              <span class="relative flex h-1.5 w-1.5 shrink-0">
                <span class="animate-ping absolute inline-flex h-full w-full rounded-full bg-amber-400 opacity-75"></span>
                <span class="relative inline-flex rounded-full h-1.5 w-1.5 bg-amber-500"></span>
              </span>
            }
            <span>{{ store.openQuestionsCount() }}</span>
          </span>
        </button>

        <div class="my-1.5 border-t border-zinc-200/70 dark:border-zinc-800/70"></div>

        <button
          type="button"
          (click)="selectTab('backlog')"
          class="w-full px-2.5 py-1.5 rounded-md text-xs flex items-center justify-between transition-colors"
          [class]="tabClass('backlog')"
        >
          <span class="flex items-center gap-2 min-w-0">
            <svg class="w-3.5 h-3.5 shrink-0 text-zinc-400" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <path d="M4 6h16M4 12h16M4 18h10" />
            </svg>
            <span class="truncate">Backlog & Triage</span>
          </span>
          <span class="text-[11px] tabular-nums opacity-70">{{ store.projectBacklogCount() }}</span>
        </button>

        <button
          type="button"
          (click)="selectTab('all')"
          class="w-full px-2.5 py-1.5 rounded-md text-xs flex items-center justify-between transition-colors"
          [class]="tabClass('all')"
        >
          <span class="flex items-center gap-2 min-w-0">
            <svg class="w-3.5 h-3.5 shrink-0 text-sky-500" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <polygon points="12 2 2 7 12 12 22 7 12 2" />
              <polyline points="2 17 12 22 22 17" />
              <polyline points="2 12 12 17 22 12" />
            </svg>
            <span class="truncate">All States</span>
          </span>
        </button>

        <button
          type="button"
          (click)="selectTab('archived')"
          class="w-full px-2.5 py-1.5 rounded-md text-xs flex items-center justify-between transition-colors"
          [class]="tabClass('archived')"
        >
          <span class="flex items-center gap-2 min-w-0">
            <svg class="w-3.5 h-3.5 shrink-0 text-slate-500" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <rect x="2" y="4" width="20" height="5" rx="1" />
              <path d="M4 9v9a2 2 0 0 0 2 2h12a2 2 0 0 0 2-2V9M10 13h4" />
            </svg>
            <span class="truncate">Archive</span>
          </span>
          <span class="text-[11px] tabular-nums opacity-70">{{ store.workspaceArchivedCount() }}</span>
        </button>
      </div>

      <!-- Projects Section -->
      <div class="px-2.5 pt-3 pb-2 flex-1 overflow-y-auto min-h-0">
        <div class="px-2 pb-1.5 flex items-center justify-between">
          <span class="text-[10px] font-medium uppercase tracking-wider text-zinc-400 dark:text-zinc-500">
            Projects
          </span>
          <button
            type="button"
            (click)="openNewProject.emit()"
            class="text-[11px] px-1.5 py-0.5 rounded text-zinc-600 dark:text-zinc-300 hover:bg-zinc-200/70 dark:hover:bg-zinc-800 transition-colors"
          >
            + New
          </button>
        </div>

        <div class="space-y-0.5">
          <button
            type="button"
            (click)="store.selectProject(null)"
            class="w-full px-2.5 py-1.5 rounded-md text-xs flex items-center justify-between transition-colors"
            [class]="
              store.activeProjectId() === null
                ? 'bg-zinc-200/80 dark:bg-zinc-800/90 text-zinc-900 dark:text-zinc-100 font-medium'
                : 'text-zinc-600 dark:text-zinc-400 hover:bg-zinc-200/40 dark:hover:bg-zinc-900'
            "
          >
            <span class="truncate">All Registered Projects</span>
            <span class="text-[10px] font-mono opacity-70 tabular-nums">
              {{ store.visibleProjects().length }}
            </span>
          </button>

          @for (node of store.flatProjectHierarchy(); track node.lineageKey) {
            <div class="group flex items-center gap-1">
              <button
                type="button"
                (click)="store.selectProject(node.project.id)"
                class="flex-1 min-w-0 py-1.5 pr-2.5 rounded-md text-xs flex items-center justify-between transition-colors"
                [style.padding-left.px]="10 + node.depth * 14"
                [class]="
                  store.activeProjectId() === node.project.id
                    ? 'bg-zinc-200/80 dark:bg-zinc-800/90 text-zinc-900 dark:text-zinc-100 font-medium'
                    : 'text-zinc-600 dark:text-zinc-400 hover:bg-zinc-200/40 dark:hover:bg-zinc-900'
                "
                [title]="
                  node.scopeSubpath
                    ? node.project.name + ' · subpath: ' + node.scopeSubpath
                    : node.project.name
                "
              >
                <span class="flex items-center gap-1.5 min-w-0">
                  @if (node.depth > 0) {
                    <span class="text-[10px] font-mono text-zinc-400 dark:text-zinc-500 shrink-0">└─</span>
                  }
                  <span
                    class="text-[10px] font-mono px-1 py-0.5 rounded bg-zinc-200/70 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-300 shrink-0"
                  >
                    {{ node.project.keyPrefix }}
                  </span>
                  <span class="truncate">{{ node.project.name }}</span>
                </span>
                <span class="flex items-center gap-1 shrink-0 ml-1">
                  @if (node.project.hasMarkdownDoc) {
                    <span
                      class="text-[9px] font-mono px-1 rounded border border-zinc-300 dark:border-zinc-700 text-zinc-500 dark:text-zinc-400"
                      title="Project has Markdown charter in ~/.flowsk/projects"
                    >
                      MD
                    </span>
                  }
                  <span class="text-[10px] tabular-nums opacity-65">{{ node.counts.active }}</span>
                </span>
              </button>
            </div>
          }
        </div>

        <div class="mt-3 px-2">
          <button
            type="button"
            (click)="store.toggleArchivedProjects()"
            class="text-[11px] text-zinc-400 hover:text-zinc-700 dark:hover:text-zinc-300 transition-colors"
          >
            {{ store.showArchivedProjects() ? 'Hide archived projects' : 'Show archived projects' }}
          </button>
        </div>
      </div>

      <!-- Footer: Integrations, Settings & Memory Health -->
      <div class="p-2.5 border-t border-zinc-200 dark:border-zinc-800/80 space-y-2">
        <button
          type="button"
          (click)="selectTab('settings')"
          class="w-full px-2.5 py-1.5 rounded-md text-xs flex items-center justify-between gap-2 transition-colors"
          [class]="tabClass('settings')"
          [title]="settingsTooltip()"
        >
          <span class="flex items-center gap-2 min-w-0">
            <svg class="w-3.5 h-3.5 shrink-0 opacity-80" viewBox="0 0 24 24" fill="none" stroke="currentColor" stroke-width="1.8" stroke-linecap="round" stroke-linejoin="round" aria-hidden="true">
              <circle cx="12" cy="12" r="3" />
              <path d="M19.4 15a1.65 1.65 0 0 0 .33 1.82l.06.06a2 2 0 1 1-2.83 2.83l-.06-.06a1.65 1.65 0 0 0-1.82-.33 1.65 1.65 0 0 0-1 1.51V21a2 2 0 1 1-4 0v-.09a1.65 1.65 0 0 0-1-1.51 1.65 1.65 0 0 0-1.82.33l-.06.06a2 2 0 1 1-2.83-2.83l.06-.06a1.65 1.65 0 0 0 .33-1.82 1.65 1.65 0 0 0-1.51-1H3a2 2 0 1 1 0-4h.09a1.65 1.65 0 0 0 1.51-1 1.65 1.65 0 0 0-.33-1.82l-.06-.06a2 2 0 1 1 2.83-2.83l.06.06a1.65 1.65 0 0 0 1.82.33H9a1.65 1.65 0 0 0 1-1.51V3a2 2 0 1 1 4 0v.09a1.65 1.65 0 0 0 1 1.51 1.65 1.65 0 0 0 1.82-.33l.06-.06a2 2 0 1 1 2.83 2.83l-.06.06a1.65 1.65 0 0 0-.33 1.82V9a1.65 1.65 0 0 0 1.51 1H21a2 2 0 1 1 0 4h-.09a1.65 1.65 0 0 0-1.51 1z" />
            </svg>
            <span class="truncate">Integrations &amp; Settings</span>
          </span>
          @if (settingsBadgeCount() > 0) {
            <span
              class="inline-flex items-center gap-1 px-1.5 py-0.5 rounded-full bg-emerald-500/15 border border-emerald-500/35 text-emerald-700 dark:text-emerald-300 text-[10px] font-mono font-medium shrink-0"
              [title]="settingsTooltip()"
            >
              <span class="w-1.5 h-1.5 rounded-full bg-emerald-500"></span>
              {{ settingsBadgeCount() }}
            </span>
          } @else {
            <span class="w-1.5 h-1.5 rounded-full bg-zinc-400/70 shrink-0" title="No active integration or webhook configured"></span>
          }
        </button>

        @if (store.orphanReport().totalIssues > 0) {
          <button
            type="button"
            (click)="openPruneModal.emit()"
            class="w-full px-2.5 py-2 rounded-md bg-amber-500/15 border border-amber-500/40 text-amber-700 dark:text-amber-300 text-left text-[11px] hover:bg-amber-500/20 transition-colors"
          >
            <div class="font-medium flex items-center justify-between">
              <span>⚠ Prune needed</span>
              <span class="font-mono">{{ store.orphanReport().totalIssues }}</span>
            </div>
            <div class="opacity-80 mt-0.5">Orphan or missing .md refs detected</div>
          </button>
        } @else {
          <button
            type="button"
            (click)="openPruneModal.emit()"
            class="w-full px-2.5 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-800 text-[11px] text-zinc-500 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200 hover:border-zinc-300 dark:hover:border-zinc-700 flex items-center justify-between transition-colors"
          >
            <span>Memory ~/.flowsk clean</span>
            <span class="font-mono text-[10px] text-emerald-500">OK</span>
          </button>
        }
      </div>
    </aside>
  `,
})
export class SidebarComponent {
  readonly store = inject(FlowskStore);
  readonly openNewProject = output<void>();
  readonly openPruneModal = output<void>();

  readonly activeTrackerConnectionsCount = computed<number>(
    () => this.store.trackerConnections().filter((c) => c.enabled && c.hasApiToken).length,
  );

  readonly settingsBadgeCount = computed<number>(() => {
    const trackerCount =
      this.store.trackerBindings().length > 0
        ? this.store.trackerBindings().length
        : this.activeTrackerConnectionsCount();
    return trackerCount + this.store.enabledWebhooksCount();
  });

  readonly settingsTooltip = computed<string>(() => {
    const parts: string[] = [];
    if (this.activeTrackerConnectionsCount() > 0 || this.store.trackerBindings().length > 0) {
      parts.push(
        `${this.activeTrackerConnectionsCount()} ClickUp connection(s), ${this.store.trackerBindings().length} binding(s)`,
      );
    }
    if (this.store.enabledWebhooksCount() > 0) {
      parts.push(`${this.store.enabledWebhooksCount()} enabled webhook(s)`);
    }
    return parts.length > 0
      ? parts.join(' · ')
      : 'Configure ClickUp accounts, project bindings, and outbound webhooks';
  });

  selectTab(tab: ScopeTab): void {
    this.store.setScopeTab(tab);
  }

  tabClass(tab: ScopeTab): string {
    return this.store.scopeTab() === tab
      ? 'bg-zinc-200/80 dark:bg-zinc-800/90 text-zinc-900 dark:text-zinc-100 font-medium'
      : 'text-zinc-600 dark:text-zinc-400 hover:bg-zinc-200/40 dark:hover:bg-zinc-900';
  }
}
