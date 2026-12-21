import { ChangeDetectionStrategy, Component, computed, inject, signal } from '@angular/core';
import { FlowskStore } from '../../core/store/flowsk.store';
import { ClickUpSettingsComponent } from './clickup-settings.component';
import { WebhooksSettingsComponent } from './webhooks-settings.component';

type SettingsTab = 'clickup' | 'webhooks';

/**
 * Modular Integrations & Settings shell switching cleanly between ClickUp
 * tracker configuration and per-project outbound HTTP POST Webhooks.
 */
@Component({
  selector: 'app-settings-view',
  standalone: true,
  imports: [ClickUpSettingsComponent, WebhooksSettingsComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    <div class="h-full overflow-y-auto px-6 py-6">
      <div class="max-w-5xl mx-auto space-y-5">
        <!-- Page Header -->
        <div class="flex flex-wrap items-end justify-between gap-4 border-b border-zinc-200 dark:border-zinc-800 pb-4">
          <div>
            <div class="flex items-center gap-2">
              <h1 class="text-lg font-semibold text-zinc-900 dark:text-zinc-100">
                Integrations &amp; Settings
              </h1>
              <span class="text-[11px] font-mono px-2 py-0.5 rounded-full bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-600 dark:text-zinc-400">
                Workspace
              </span>
            </div>
            <p class="mt-1 text-xs text-zinc-500 dark:text-zinc-400 max-w-2xl">
              Manage external issue tracker sync accounts and configure per-project outbound HTTP POST webhooks for workflow automations.
            </p>
          </div>

          <!-- Segmented Tabs -->
          <div
            role="tablist"
            aria-label="Settings sections"
            class="inline-flex items-center p-1 rounded-lg bg-zinc-100 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 gap-1"
          >
            <button
              type="button"
              role="tab"
              [attr.aria-selected]="activeTab() === 'clickup'"
              (click)="activeTab.set('clickup')"
              class="px-3 py-1.5 rounded-md text-xs font-medium flex items-center gap-2 transition-colors"
              [class]="tabClass('clickup')"
            >
              <span>ClickUp</span>
              <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-200/70 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-300 tabular-nums">
                {{ clickUpBadgeCount() }}
              </span>
            </button>

            <button
              type="button"
              role="tab"
              [attr.aria-selected]="activeTab() === 'webhooks'"
              (click)="activeTab.set('webhooks')"
              class="px-3 py-1.5 rounded-md text-xs font-medium flex items-center gap-2 transition-colors"
              [class]="tabClass('webhooks')"
            >
              <span>Webhooks</span>
              <span class="text-[10px] font-mono px-1.5 py-0.5 rounded bg-zinc-200/70 dark:bg-zinc-800 text-zinc-700 dark:text-zinc-300 tabular-nums">
                {{ store.enabledWebhooksCount() }}
              </span>
            </button>
          </div>
        </div>

        @if (activeTab() === 'clickup') {
          <app-clickup-settings />
        } @else {
          <app-webhooks-settings />
        }
      </div>
    </div>
  `,
})
export class SettingsViewComponent {
  readonly store = inject(FlowskStore);
  readonly activeTab = signal<SettingsTab>('clickup');

  readonly clickUpBadgeCount = computed<number>(() => {
    const bindings = this.store.trackerBindings().length;
    if (bindings > 0) {
      return bindings;
    }
    return this.store.trackerConnections().filter((c) => c.enabled && c.hasApiToken).length;
  });

  tabClass(tab: SettingsTab): string {
    return this.activeTab() === tab
      ? 'bg-white dark:bg-zinc-950 text-zinc-900 dark:text-zinc-100 shadow-2xs border border-zinc-200/80 dark:border-zinc-700/80'
      : 'text-zinc-500 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-100 border border-transparent';
  }
}
