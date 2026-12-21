import {
  ChangeDetectionStrategy,
  Component,
  computed,
  effect,
  inject,
  input,
  output,
  signal,
  untracked,
} from '@angular/core';
import { FormsModule } from '@angular/forms';
import {
  CANONICAL_STATUS_COLUMNS,
  ObjectiveKind,
  ObjectiveModel,
  ObjectiveStatus,
  QuestionAnswerMode,
  QuestionOptionModel,
  TaskKind,
  TaskModel,
  TaskPriority,
  TaskStatus,
  isObjectiveOpen,
} from '../../core/models/flowsk.models';
import { FlowskStore } from '../../core/store/flowsk.store';
import { MarkdownViewerComponent } from '../markdown-viewer/markdown-viewer.component';

/**
 * Discriminated modal dialog identifier displayed by DialogsComponent.
 */
export type ActiveDialogType =
  | null
  | 'new-task'
  | 'new-project'
  | 'project-charter'
  | 'new-objective'
  | 'edit-objective'
  | 'new-question'
  | 'purge-archive'
  | 'prune-orphans';

/**
 * Signal-driven OnPush modal dialogs for creating tasks, projects, charters,
 * strategic objectives, archive purges, and memory orphan pruning.
 */
@Component({
  selector: 'app-dialogs',
  standalone: true,
  imports: [FormsModule, MarkdownViewerComponent],
  changeDetection: ChangeDetectionStrategy.OnPush,
  template: `
    @if (dialog() !== null) {
      <div
        class="fixed inset-0 z-50 bg-black/45 backdrop-blur-[1px] flex items-center justify-center p-4"
        (click)="close.emit()"
      >
        <div
          (click)="$event.stopPropagation()"
          class="w-full rounded-xl bg-white dark:bg-zinc-950 border border-zinc-200 dark:border-zinc-800 shadow-2xl p-5 space-y-4"
          [class]="dialog() === 'project-charter' ? 'max-w-2xl' : 'max-w-lg'"
        >
          <!-- 1. Create Task -->
          @if (dialog() === 'new-task') {
            <div class="flex items-center justify-between">
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">New Task</h2>
              <button type="button" (click)="close.emit()" class="text-xs text-zinc-400 hover:text-zinc-700 dark:hover:text-zinc-200">✕</button>
            </div>

            <div class="space-y-3">
              @if (!store.activeProjectId() && store.visibleProjects().length > 1) {
                <select
                  [ngModel]="taskProjectId()"
                  (ngModelChange)="onTaskProjectChange($event)"
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  @for (p of store.visibleProjects(); track p.id) {
                    <option [value]="p.id">{{ p.keyPrefix }} — {{ p.name }}</option>
                  }
                </select>
              }

              <input
                type="text"
                [ngModel]="taskTitle()"
                (ngModelChange)="taskTitle.set($event)"
                placeholder="Task title (e.g. Implement WAL snapshot compaction)"
                class="w-full px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
              />

              <div class="grid grid-cols-3 gap-2">
                <select
                  [ngModel]="taskStatus()"
                  (ngModelChange)="taskStatus.set($event)"
                  class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  @for (col of statusColumns; track col.status) {
                    <option [value]="col.status">{{ col.label }}</option>
                  }
                </select>

                <select
                  [ngModel]="taskPriority()"
                  (ngModelChange)="taskPriority.set($event)"
                  class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="TASK_PRIORITY_URGENT">P1 · Urgent</option>
                  <option value="TASK_PRIORITY_HIGH">P2 · High</option>
                  <option value="TASK_PRIORITY_MEDIUM">P3 · Medium</option>
                  <option value="TASK_PRIORITY_LOW">P4 · Low</option>
                  <option value="TASK_PRIORITY_NONE">Unprioritized</option>
                </select>

                <select
                  [ngModel]="taskKind()"
                  (ngModelChange)="taskKind.set($event)"
                  class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="TASK_KIND_FEATURE">Feature</option>
                  <option value="TASK_KIND_TASK">Task</option>
                  <option value="TASK_KIND_BUG">Bug</option>
                  <option value="TASK_KIND_EPIC">Epic</option>
                  <option value="TASK_KIND_ISSUE">Research</option>
                </select>
              </div>

              @if (objectivesForTaskForm().length > 0) {
                <select
                  [ngModel]="taskObjectiveId()"
                  (ngModelChange)="taskObjectiveId.set($event)"
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="">No linked objective</option>
                  @for (obj of objectivesForTaskForm(); track obj.id) {
                    <option [value]="obj.id">{{ obj.title }}</option>
                  }
                </select>
              }

              <div class="space-y-1">
                <label for="flowsk-new-task-branch" class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
                  Git Branch (optional)
                </label>
                <div class="flex items-center gap-2">
                  <input
                    id="flowsk-new-task-branch"
                    type="text"
                    list="flowsk-new-task-branches"
                    [ngModel]="taskGitBranch()"
                    (ngModelChange)="taskGitBranch.set($event)"
                    placeholder="e.g. feat/branch-selector (empty inherits from goal)"
                    class="flex-1 px-2.5 py-1.5 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 placeholder:font-sans placeholder:text-zinc-400 focus:outline-none"
                  />
                  <datalist id="flowsk-new-task-branches">
                    @for (b of store.availableBranches(); track b) {
                      <option [value]="b"></option>
                    }
                  </datalist>
                  @if (taskGitBranch().trim().length > 0) {
                    <button
                      type="button"
                      (click)="taskGitBranch.set('')"
                      class="px-2 py-1.5 rounded-md text-[11px] border border-zinc-200 dark:border-zinc-800 text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                    >
                      Clear
                    </button>
                  }
                </div>
              </div>

              <textarea
                rows="3"
                [ngModel]="taskDescription()"
                (ngModelChange)="taskDescription.set($event)"
                placeholder="Short summary..."
                class="w-full px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
              ></textarea>

              <textarea
                rows="4"
                [ngModel]="taskMarkdownDoc()"
                (ngModelChange)="taskMarkdownDoc.set($event)"
                placeholder="Optional Task .md document saved in ~/.flowsk/tasks/ (leave empty if not needed)..."
                class="w-full px-3 py-2 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
              ></textarea>
            </div>

            <div class="flex justify-end gap-2">
              <button type="button" (click)="close.emit()" class="px-3 py-1.5 rounded text-xs text-zinc-500">
                Cancel
              </button>
              <button
                type="button"
                (click)="submitNewTask()"
                [disabled]="!taskTitle().trim() || store.saving()"
                class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium disabled:opacity-50"
              >
                Create Task
              </button>
            </div>
          }

          <!-- 2. Create Project -->
          @if (dialog() === 'new-project') {
            <div class="flex items-center justify-between">
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">New Logical Project</h2>
              <button type="button" (click)="close.emit()" class="text-xs text-zinc-400">✕</button>
            </div>

            <div class="space-y-3">
              <div class="grid grid-cols-3 gap-2">
                <input
                  type="text"
                  [ngModel]="projKey()"
                  (ngModelChange)="projKey.set($event)"
                  placeholder="KEY (e.g. CORE)"
                  maxlength="10"
                  class="px-3 py-2 rounded-md text-xs font-mono uppercase bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                />
                <input
                  type="text"
                  [ngModel]="projName()"
                  (ngModelChange)="projName.set($event)"
                  placeholder="Project Name"
                  class="col-span-2 px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
                />
              </div>

              @if (store.visibleProjects().length > 0) {
                <div class="grid grid-cols-2 gap-2">
                  <select
                    [ngModel]="projParentId()"
                    (ngModelChange)="onProjParentChange($event)"
                    class="px-2.5 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                  >
                    <option value="">Standalone Root Project</option>
                    @for (p of store.visibleProjects(); track p.id) {
                      <option [value]="p.id">Subproject of {{ p.keyPrefix }} — {{ p.name }}</option>
                    }
                  </select>
                  <input
                    type="text"
                    [ngModel]="projScopeSubpath()"
                    (ngModelChange)="projScopeSubpath.set($event)"
                    [disabled]="!projParentId()"
                    placeholder="Relative subpath (e.g. apps/web)"
                    class="px-3 py-2 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 disabled:opacity-45"
                  />
                </div>
              }

              <textarea
                rows="3"
                [ngModel]="projDescription()"
                (ngModelChange)="projDescription.set($event)"
                placeholder="Logical project scope (never contains host filesystem paths)..."
                class="w-full px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              ></textarea>
            </div>

            <div class="flex justify-end gap-2">
              <button type="button" (click)="close.emit()" class="px-3 py-1.5 rounded text-xs text-zinc-500">
                Cancel
              </button>
              <button
                type="button"
                (click)="submitNewProject()"
                [disabled]="!projName().trim() || store.saving()"
                class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium disabled:opacity-50"
              >
                Create Project
              </button>
            </div>
          }

          <!-- 3. Project Charter (.md in ~/.flowsk/projects) -->
          @if (dialog() === 'project-charter' && store.activeProject(); as proj) {
            <div class="flex items-center justify-between gap-3">
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">
                Project .md Document — {{ proj.keyPrefix }}
              </h2>
              <div class="flex items-center gap-2">
                <div class="inline-flex items-center p-0.5 rounded-md bg-zinc-200/70 dark:bg-zinc-800 border border-zinc-300/60 dark:border-zinc-700 text-xs">
                  <button
                    type="button"
                    (click)="setCharterViewMode('preview')"
                    class="px-2.5 py-1 rounded transition-colors"
                    [class]="
                      charterViewMode() === 'preview'
                        ? 'bg-white dark:bg-zinc-950 text-zinc-900 dark:text-zinc-100 font-medium shadow-xs'
                        : 'text-zinc-600 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200'
                    "
                  >
                    Preview
                  </button>
                  <button
                    type="button"
                    (click)="setCharterViewMode('edit')"
                    class="px-2.5 py-1 rounded transition-colors"
                    [class]="
                      charterViewMode() === 'edit'
                        ? 'bg-white dark:bg-zinc-950 text-zinc-900 dark:text-zinc-100 font-medium shadow-xs'
                        : 'text-zinc-600 dark:text-zinc-400 hover:text-zinc-900 dark:hover:text-zinc-200'
                    "
                  >
                    Edit Raw
                  </button>
                </div>
                <button type="button" (click)="close.emit()" class="text-xs text-zinc-400">✕</button>
              </div>
            </div>
            <p class="text-xs text-zinc-500 dark:text-zinc-400">
              Saved inside <code class="font-mono text-[11px]">~/.flowsk/projects/</code> alongside
              <code class="font-mono text-[11px]">~/.flowsk/tasks/</code>. Clear text and save to remove the file.
            </p>
            @if (store.activeProjectMarkdownLoading()) {
              <div class="py-8 text-center text-xs text-zinc-400 font-mono">
                Loading Project .md charter...
              </div>
            } @else if (charterViewMode() === 'preview') {
              @if (projectCharterMd().trim()) {
                <div class="max-h-[60vh] overflow-y-auto p-4 rounded-lg bg-zinc-50/40 dark:bg-zinc-900/40 border border-zinc-200 dark:border-zinc-800">
                  <app-markdown-viewer [markdown]="projectCharterMd()" />
                </div>
              } @else {
                <div class="p-8 rounded-lg border border-dashed border-zinc-200 dark:border-zinc-800 text-center space-y-2">
                  <div class="text-xs text-zinc-500 dark:text-zinc-400">No Project .md charter saved yet.</div>
                  <button
                    type="button"
                    (click)="setCharterViewMode('edit')"
                    class="px-3 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium"
                  >
                    Write Project .md Charter
                  </button>
                </div>
              }
            } @else {
              <textarea
                rows="12"
                [ngModel]="projectCharterMd()"
                (ngModelChange)="onCharterChange($event)"
                placeholder="# {{ proj.name }} Charter&#10;&#10;Architecture invariants and goals..."
                class="w-full p-3 rounded-lg text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              ></textarea>
            }
            <div class="flex justify-end gap-2">
              <button type="button" (click)="close.emit()" class="px-3 py-1.5 rounded text-xs text-zinc-500">
                {{ charterViewMode() === 'preview' && !charterDirtyView() ? 'Close' : 'Cancel' }}
              </button>
              @if (charterViewMode() === 'edit' || charterDirtyView()) {
                <button
                  type="button"
                  (click)="submitProjectCharter(proj.id)"
                  [disabled]="store.saving() || store.activeProjectMarkdownLoading()"
                  class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium disabled:opacity-50"
                >
                  Save Project .md
                </button>
              }
            </div>
          }

          <!-- 4. New Objective (Goal / Milestone / Cycle) -->
          @if (dialog() === 'new-objective') {
            <div class="flex items-center justify-between">
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">New Strategic Goal / Milestone</h2>
              <button type="button" (click)="close.emit()" class="text-xs text-zinc-400">✕</button>
            </div>

            <div class="space-y-3">
              @if (!store.activeProjectId() && store.visibleProjects().length > 1) {
                <select
                  [ngModel]="objProjectId()"
                  (ngModelChange)="objProjectId.set($event)"
                  class="w-full px-2.5 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  @for (p of store.visibleProjects(); track p.id) {
                    <option [value]="p.id">{{ p.keyPrefix }} — {{ p.name }}</option>
                  }
                </select>
              }

              <div class="grid grid-cols-3 gap-2">
                <select
                  [ngModel]="objKind()"
                  (ngModelChange)="objKind.set($event)"
                  class="px-2.5 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="goal">Goal</option>
                  <option value="milestone">Milestone</option>
                  <option value="cycle">Cycle</option>
                </select>

                <select
                  [ngModel]="objStatus()"
                  (ngModelChange)="objStatus.set($event)"
                  class="px-2.5 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="active">Active</option>
                  <option value="planned">Planned</option>
                  <option value="at_risk">At Risk</option>
                </select>

                <input
                  type="date"
                  [ngModel]="objTargetDate()"
                  (ngModelChange)="objTargetDate.set($event)"
                  class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                />
              </div>

              <input
                type="text"
                [ngModel]="objTitle()"
                (ngModelChange)="objTitle.set($event)"
                placeholder="Objective headline (e.g. Ship Real-Time Streaming & Structured Goals)"
                class="w-full px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              />

              <div class="space-y-1">
                <label for="flowsk-new-obj-branch" class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
                  Git Branch (optional)
                </label>
                <div class="flex items-center gap-2">
                  <input
                    id="flowsk-new-obj-branch"
                    type="text"
                    list="flowsk-new-obj-branches"
                    [ngModel]="objGitBranch()"
                    (ngModelChange)="objGitBranch.set($event)"
                    placeholder="e.g. feat/branch-selector"
                    class="flex-1 px-2.5 py-1.5 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 placeholder:font-sans placeholder:text-zinc-400 focus:outline-none"
                  />
                  <datalist id="flowsk-new-obj-branches">
                    @for (b of store.availableBranches(); track b) {
                      <option [value]="b"></option>
                    }
                  </datalist>
                  @if (objGitBranch().trim().length > 0) {
                    <button
                      type="button"
                      (click)="objGitBranch.set('')"
                      class="px-2 py-1.5 rounded-md text-[11px] border border-zinc-200 dark:border-zinc-800 text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                    >
                      Clear
                    </button>
                  }
                </div>
              </div>

              <textarea
                rows="2"
                [ngModel]="objSummary()"
                (ngModelChange)="objSummary.set($event)"
                placeholder="Strategic context & scope..."
                class="w-full px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              ></textarea>

              <textarea
                rows="3"
                [ngModel]="objCriteria()"
                (ngModelChange)="objCriteria.set($event)"
                placeholder="Verifiable success criteria (one per line)..."
                class="w-full px-3 py-2 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              ></textarea>
            </div>

            <div class="flex justify-end gap-2">
              <button type="button" (click)="close.emit()" class="px-3 py-1.5 rounded text-xs text-zinc-500">
                Cancel
              </button>
              <button
                type="button"
                (click)="submitObjective()"
                [disabled]="!objTitle().trim() || store.saving()"
                class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium disabled:opacity-50"
              >
                Create Goal
              </button>
            </div>
          }

          <!-- 4b. Edit Objective -->
          @if (dialog() === 'edit-objective' && editingObjective(); as editObj) {
            <div class="flex items-center justify-between">
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">
                Edit {{ editObj.kind }} — {{ editObj.title }}
              </h2>
              <button type="button" (click)="close.emit()" class="text-xs text-zinc-400">✕</button>
            </div>

            <div class="space-y-3">
              <input
                type="text"
                [ngModel]="objTitle()"
                (ngModelChange)="objTitle.set($event)"
                placeholder="Objective headline"
                class="w-full px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              />

              <div class="grid grid-cols-2 gap-2">
                <select
                  [ngModel]="objStatus()"
                  (ngModelChange)="objStatus.set($event)"
                  class="px-2.5 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="planned">Planned</option>
                  <option value="active">Active</option>
                  <option value="at_risk">At Risk</option>
                  <option value="achieved">Achieved</option>
                  <option value="dropped">Dropped</option>
                </select>

                <input
                  type="date"
                  [ngModel]="objTargetDate()"
                  (ngModelChange)="objTargetDate.set($event)"
                  class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                />
              </div>

              <div class="space-y-1">
                <label for="flowsk-edit-obj-branch" class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
                  Git Branch (optional)
                </label>
                <div class="flex items-center gap-2">
                  <input
                    id="flowsk-edit-obj-branch"
                    type="text"
                    list="flowsk-edit-obj-branches"
                    [ngModel]="objGitBranch()"
                    (ngModelChange)="objGitBranch.set($event)"
                    placeholder="e.g. feat/branch-selector (empty clears assignment)"
                    class="flex-1 px-2.5 py-1.5 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 placeholder:font-sans placeholder:text-zinc-400 focus:outline-none"
                  />
                  <datalist id="flowsk-edit-obj-branches">
                    @for (b of store.availableBranches(); track b) {
                      <option [value]="b"></option>
                    }
                  </datalist>
                  @if (objGitBranch().trim().length > 0) {
                    <button
                      type="button"
                      (click)="objGitBranch.set('')"
                      class="px-2 py-1.5 rounded-md text-[11px] border border-zinc-200 dark:border-zinc-800 text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                    >
                      Clear
                    </button>
                  }
                </div>
              </div>

              <textarea
                rows="3"
                [ngModel]="objSummary()"
                (ngModelChange)="objSummary.set($event)"
                placeholder="Strategic context & scope..."
                class="w-full px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              ></textarea>

              <textarea
                rows="4"
                [ngModel]="objCriteria()"
                (ngModelChange)="objCriteria.set($event)"
                placeholder="Verifiable success criteria (one per line)..."
                class="w-full px-3 py-2 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100"
              ></textarea>
            </div>

            <div class="flex justify-end gap-2">
              <button type="button" (click)="close.emit()" class="px-3 py-1.5 rounded text-xs text-zinc-500">
                Cancel
              </button>
              <button
                type="button"
                (click)="submitEditObjective(editObj.id)"
                [disabled]="!objTitle().trim() || store.saving()"
                class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium disabled:opacity-50"
              >
                Save Changes
              </button>
            </div>
          }

          <!-- 4c. Ask Question -->
          @if (dialog() === 'new-question') {
            <div class="flex items-center justify-between">
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">Ask Question</h2>
              <button type="button" (click)="close.emit()" class="text-xs text-zinc-400 hover:text-zinc-700 dark:hover:text-zinc-200">✕</button>
            </div>

            <div class="space-y-3">
              @if (!store.activeProjectId() && store.visibleProjects().length > 1) {
                <select
                  aria-label="Question project"
                  [ngModel]="qProjectId()"
                  (ngModelChange)="onQuestionProjectChange($event)"
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  @for (p of store.visibleProjects(); track p.id) {
                    <option [value]="p.id">{{ p.keyPrefix }} — {{ p.name }}</option>
                  }
                </select>
              }

              <input
                type="text"
                [ngModel]="qTitle()"
                (ngModelChange)="onQuestionTitleChange($event)"
                maxlength="300"
                placeholder="Compact single-decision headline (zero preamble)..."
                class="w-full px-3 py-2 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
              />

              <div class="grid grid-cols-1 sm:grid-cols-3 gap-2">
                <select
                  aria-label="Question priority"
                  [ngModel]="qPriorityRank()"
                  (ngModelChange)="onQuestionPriorityChange($event)"
                  class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option [ngValue]="1">P1 · Urgent</option>
                  <option [ngValue]="2">P2 · High</option>
                  <option [ngValue]="3">P3 · Medium</option>
                  <option [ngValue]="4">P4 · Low</option>
                  <option [ngValue]="0">Unprioritized</option>
                </select>

                <select
                  aria-label="Answer mode"
                  [ngModel]="qAnswerMode()"
                  (ngModelChange)="onQuestionAnswerModeChange($event)"
                  class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="single_select">Option Box (Single Select)</option>
                  <option value="multi_select">Checkboxes (Multi Select)</option>
                  <option value="text">Free Text</option>
                </select>

                <select
                  aria-label="Linked goal or phase"
                  [ngModel]="qObjectiveId()"
                  (ngModelChange)="qObjectiveId.set($event)"
                  class="px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="">No linked goal</option>
                  @for (obj of objectivesForQuestionForm(); track obj.id) {
                    <option [value]="obj.id">{{ obj.title }}{{ isObjectiveOpen(obj) ? '' : ' (' + obj.status + ')' }}</option>
                  }
                </select>
              </div>

              <div class="space-y-1">
                <label for="flowsk-new-q-branch" class="block text-[11px] font-medium text-zinc-500 dark:text-zinc-400">
                  Git Branch (optional)
                </label>
                <div class="flex items-center gap-2">
                  <input
                    id="flowsk-new-q-branch"
                    type="text"
                    list="flowsk-new-q-branches"
                    [ngModel]="qGitBranch()"
                    (ngModelChange)="qGitBranch.set($event)"
                    placeholder="e.g. feat/branch-selector (empty inherits from goal/task)"
                    class="flex-1 px-2.5 py-1.5 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 placeholder:font-sans placeholder:text-zinc-400 focus:outline-none"
                  />
                  <datalist id="flowsk-new-q-branches">
                    @for (b of store.availableBranches(); track b) {
                      <option [value]="b"></option>
                    }
                  </datalist>
                  @if (qGitBranch().trim().length > 0) {
                    <button
                      type="button"
                      (click)="qGitBranch.set('')"
                      class="px-2 py-1.5 rounded-md text-[11px] border border-zinc-200 dark:border-zinc-800 text-zinc-500 hover:text-zinc-900 dark:hover:text-zinc-100"
                    >
                      Clear
                    </button>
                  }
                </div>
              </div>

              <!-- Multi-task Link Picker -->
              <div class="space-y-1.5">
                <select
                  aria-label="Add linked task"
                  [ngModel]="''"
                  (ngModelChange)="addQuestionTask($event)"
                  class="w-full px-2.5 py-1.5 rounded-md text-xs bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-800 dark:text-zinc-200"
                >
                  <option value="">+ Link a task to this question...</option>
                  @for (t of availableTasksForQuestionForm(); track t.id) {
                    <option [value]="t.id">{{ t.identifier }} — {{ t.title }}</option>
                  }
                </select>

                @if (selectedQuestionTasks().length > 0) {
                  <div class="flex flex-wrap items-center gap-1.5">
                    @for (t of selectedQuestionTasks(); track t.id) {
                      <span
                        class="inline-flex items-center gap-1 px-2 py-0.5 rounded-md text-[11px] bg-sky-500/10 border border-sky-500/30 text-sky-700 dark:text-sky-300"
                      >
                        <span class="font-mono font-medium">{{ t.identifier }}</span>
                        <button
                          type="button"
                          (click)="removeQuestionTask(t.id)"
                          class="hover:text-rose-500 ml-0.5"
                          title="Remove {{ t.identifier }}"
                        >
                          ✕
                        </button>
                      </span>
                    }
                  </div>
                }
              </div>

              <!-- Dynamic Options Editor (single_select / multi_select) -->
              @if (qAnswerMode() !== 'text') {
                <div class="rounded-lg border border-zinc-200 dark:border-zinc-800 bg-zinc-50/70 dark:bg-zinc-950/60 p-3 space-y-2.5">
                  <div class="flex items-center justify-between">
                    <span class="text-[11px] font-medium text-zinc-700 dark:text-zinc-300">
                      Choices (2–12 options)
                    </span>
                    <button
                      type="button"
                      (click)="addQuestionOption()"
                      [disabled]="qOptions().length >= 12"
                      class="px-2 py-0.5 rounded text-[11px] border border-zinc-300 dark:border-zinc-700 text-zinc-700 dark:text-zinc-200 hover:bg-zinc-100 dark:hover:bg-zinc-800 disabled:opacity-40"
                    >
                      + Add Option
                    </button>
                  </div>

                  <div class="space-y-2 max-h-56 overflow-y-auto pr-0.5">
                    @for (opt of qOptions(); track $index; let idx = $index) {
                      <div class="grid grid-cols-1 sm:grid-cols-[1fr_1fr_auto_auto] gap-1.5 items-center">
                        <input
                          type="text"
                          [ngModel]="opt.label"
                          (ngModelChange)="updateQuestionOption(idx, 'label', $event)"
                          placeholder="Option label"
                          class="px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
                        />
                        <input
                          type="text"
                          [ngModel]="opt.description"
                          (ngModelChange)="updateQuestionOption(idx, 'description', $event)"
                          placeholder="Short description (optional)"
                          class="px-2.5 py-1.5 rounded-md text-xs bg-white dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
                        />
                        <button
                          type="button"
                          (click)="toggleQuestionOptionRecommended(idx)"
                          class="px-2 py-1 rounded text-[10px] font-mono border transition-colors"
                          [class]="
                            opt.recommended
                              ? 'border-emerald-500/50 bg-emerald-500/15 text-emerald-700 dark:text-emerald-300'
                              : 'border-zinc-200 dark:border-zinc-700 text-zinc-500 hover:text-zinc-800 dark:hover:text-zinc-200'
                          "
                          title="Mark as recommended choice"
                        >
                          ★ Rec
                        </button>
                        <button
                          type="button"
                          (click)="removeQuestionOption(idx)"
                          [disabled]="qOptions().length <= 2"
                          class="px-2 py-1 rounded text-xs text-zinc-400 hover:text-rose-500 disabled:opacity-30"
                          title="Remove option"
                        >
                          ✕
                        </button>
                      </div>
                    }
                  </div>

                  <label class="flex items-center gap-2 text-[11px] text-zinc-600 dark:text-zinc-300 cursor-pointer pt-0.5">
                    <input
                      type="checkbox"
                      [ngModel]="qAllowCustomAnswer()"
                      (ngModelChange)="qAllowCustomAnswer.set($event)"
                      class="rounded border-zinc-300 dark:border-zinc-700"
                    />
                    <span>Allow custom note / "Other" answer</span>
                  </label>
                </div>
              }

              <textarea
                rows="3"
                [ngModel]="qContext()"
                (ngModelChange)="qContext.set($event)"
                placeholder="Optional terse context (avoid restating options)..."
                class="w-full px-3 py-2 rounded-md text-xs font-mono bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 text-zinc-900 dark:text-zinc-100 focus:outline-none"
              ></textarea>

              @if (qDuplicateWarning(); as warn) {
                <div
                  class="rounded-lg border border-amber-500/40 bg-amber-500/10 p-3 space-y-2 text-xs text-amber-800 dark:text-amber-200"
                >
                  <div class="leading-snug">{{ warn }}</div>
                  <div class="flex justify-end gap-2">
                    <button
                      type="button"
                      (click)="qDuplicateWarning.set(null)"
                      class="px-2.5 py-1 rounded text-[11px] hover:bg-amber-500/10"
                    >
                      Edit Question
                    </button>
                    <button
                      type="button"
                      (click)="submitNewQuestion(true)"
                      [disabled]="!canSubmitNewQuestion() || store.saving()"
                      class="px-3 py-1 rounded-md bg-amber-500 text-zinc-950 text-[11px] font-semibold hover:bg-amber-400 disabled:opacity-50"
                    >
                      Create Anyway
                    </button>
                  </div>
                </div>
              }
            </div>

            <div class="flex justify-end gap-2">
              <button type="button" (click)="close.emit()" class="px-3 py-1.5 rounded text-xs text-zinc-500">
                Cancel
              </button>
              <button
                type="button"
                (click)="submitNewQuestion()"
                [disabled]="!canSubmitNewQuestion() || store.saving()"
                class="px-4 py-1.5 rounded-md bg-zinc-900 dark:bg-zinc-100 text-zinc-50 dark:text-zinc-950 text-xs font-medium disabled:opacity-50"
              >
                Ask Question
              </button>
            </div>
          }

          <!-- 5. Purge Archived Tasks (Global Workspace Hard-Delete) -->
          @if (dialog() === 'purge-archive') {
            <div class="flex items-center justify-between">
              <h2 class="text-sm font-semibold text-rose-600 dark:text-rose-400">
                Permanently Delete All Archived Tasks
              </h2>
              <button type="button" (click)="close.emit()" class="text-xs text-zinc-400">✕</button>
            </div>

            <p class="text-xs text-zinc-600 dark:text-zinc-300 leading-relaxed">
              This will permanently remove all
              <strong class="font-semibold">{{ store.workspaceArchivedCount() }}</strong>
              archived task(s) across the current workspace from the database along with any
              associated <code class="font-mono">.md</code> resource files in
              <code class="font-mono">~/.flowsk/tasks/</code>. This action cannot be undone.
            </p>

            <div class="flex justify-end gap-2 pt-2">
              <button type="button" (click)="close.emit()" class="px-3 py-1.5 rounded text-xs text-zinc-500">
                Cancel
              </button>
              <button
                type="button"
                (click)="confirmPurgeArchive()"
                [disabled]="store.saving()"
                class="px-4 py-1.5 rounded-md bg-rose-600 text-white text-xs font-medium hover:bg-rose-500 disabled:opacity-50"
              >
                Delete All Archived Permanently
              </button>
            </div>
          }

          <!-- 6. Prune Orphan Resources -->
          @if (dialog() === 'prune-orphans') {
            <div class="flex items-center justify-between">
              <h2 class="text-sm font-semibold text-zinc-900 dark:text-zinc-100">
                Memory Integrity & Prune (~/.flowsk)
              </h2>
              <button type="button" (click)="close.emit()" class="text-xs text-zinc-400">✕</button>
            </div>

            <div class="grid grid-cols-2 gap-2 text-xs">
              <div class="p-2.5 rounded-lg bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800">
                <div class="text-zinc-400 text-[11px]">Orphan task .md on disk</div>
                <div class="text-base font-mono font-semibold text-zinc-900 dark:text-zinc-100">
                  {{ store.orphanReport().orphanTaskFilesCount }}
                </div>
              </div>
              <div class="p-2.5 rounded-lg bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800">
                <div class="text-zinc-400 text-[11px]">DB tasks missing .md file</div>
                <div class="text-base font-mono font-semibold text-zinc-900 dark:text-zinc-100">
                  {{ store.orphanReport().missingTaskFilesCount }}
                </div>
              </div>
              <div class="p-2.5 rounded-lg bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800">
                <div class="text-zinc-400 text-[11px]">Orphan project .md on disk</div>
                <div class="text-base font-mono font-semibold text-zinc-900 dark:text-zinc-100">
                  {{ store.orphanReport().orphanProjectFilesCount }}
                </div>
              </div>
              <div class="p-2.5 rounded-lg bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800">
                <div class="text-zinc-400 text-[11px]">DB projects missing .md file</div>
                <div class="text-base font-mono font-semibold text-zinc-900 dark:text-zinc-100">
                  {{ store.orphanReport().missingProjectFilesCount }}
                </div>
              </div>
            </div>

            @if (store.orphanReport().issueSummaries.length > 0) {
              <div class="max-h-36 overflow-y-auto p-2.5 rounded-lg bg-amber-500/10 border border-amber-500/30 text-[11px] font-mono text-amber-700 dark:text-amber-300 space-y-1">
                @for (item of store.orphanReport().issueSummaries; track $index) {
                  <div>• {{ item }}</div>
                }
              </div>
            } @else {
              <div class="p-3 rounded-lg bg-emerald-500/10 border border-emerald-500/30 text-xs text-emerald-600 dark:text-emerald-300">
                Zero orphan files or broken Markdown references detected.
              </div>
            }

            @if (store.lastPruneResult(); as pruneRes) {
              <div class="p-2.5 rounded-lg bg-zinc-50 dark:bg-zinc-900 border border-zinc-200 dark:border-zinc-800 space-y-1.5">
                <div class="flex items-center justify-between text-[11px] font-medium text-zinc-700 dark:text-zinc-300">
                  <span>{{ pruneRes.dryRun ? 'Dry-Run Check Summary' : 'Pruned Resources Summary' }}</span>
                  <span class="font-mono">{{ pruneRes.totalCleaned }} item(s)</span>
                </div>
                @if (pruneRes.cleanedSummaries.length > 0) {
                  <div class="max-h-32 overflow-y-auto text-[11px] font-mono text-zinc-600 dark:text-zinc-400 space-y-0.5">
                    @for (summaryItem of pruneRes.cleanedSummaries; track $index) {
                      <div>• {{ summaryItem }}</div>
                    }
                  </div>
                } @else {
                  <div class="text-[11px] text-zinc-500 dark:text-zinc-400">
                    No orphan items required cleanup.
                  </div>
                }
              </div>
            }

            <div class="flex items-center justify-between pt-2">
              <button
                type="button"
                (click)="runPrune(true)"
                [disabled]="store.saving()"
                class="px-3 py-1.5 rounded-md border border-zinc-200 dark:border-zinc-800 text-xs text-zinc-600 dark:text-zinc-300 hover:bg-zinc-100 dark:hover:bg-zinc-900 disabled:opacity-40"
              >
                Dry-Run Check
              </button>

              <div class="flex gap-2">
                <button type="button" (click)="close.emit()" class="px-3 py-1.5 rounded text-xs text-zinc-500">
                  Close
                </button>
                <button
                  type="button"
                  (click)="runPrune(false)"
                  [disabled]="store.saving() || store.orphanReport().totalIssues === 0"
                  class="px-4 py-1.5 rounded-md bg-amber-500 text-zinc-950 text-xs font-semibold hover:bg-amber-400 disabled:opacity-40"
                >
                  Run Prune Now
                </button>
              </div>
            </div>
          }
        </div>
      </div>
    }
  `,
})
export class DialogsComponent {
  readonly store = inject(FlowskStore);
  readonly dialog = input.required<ActiveDialogType>();
  readonly defaultTaskStatus = input<TaskStatus>('ready');
  readonly presetObjectiveId = input<string>('');
  readonly presetProjectId = input<string>('');
  readonly presetTaskId = input<string>('');
  readonly editingObjective = input<ObjectiveModel | null>(null);
  readonly close = output<void>();

  protected readonly isObjectiveOpen = isObjectiveOpen;
  readonly statusColumns = CANONICAL_STATUS_COLUMNS;

  readonly taskProjectId = signal<string>('');
  readonly taskTitle = signal<string>('');
  readonly taskDescription = signal<string>('');
  readonly taskMarkdownDoc = signal<string>('');
  readonly taskStatus = signal<TaskStatus>('ready');
  readonly taskPriority = signal<TaskPriority>('TASK_PRIORITY_MEDIUM');
  readonly taskKind = signal<TaskKind>('TASK_KIND_FEATURE');
  readonly taskObjectiveId = signal<string>('');
  readonly taskGitBranch = signal<string>('');

  readonly projKey = signal<string>('');
  readonly projName = signal<string>('');
  readonly projDescription = signal<string>('');
  readonly projParentId = signal<string>('');
  readonly projScopeSubpath = signal<string>('');
  readonly projectCharterMd = signal<string>('');
  readonly charterViewMode = signal<'preview' | 'edit'>('preview');
  private charterModeChosen = false;
  private readonly charterDirty = signal<boolean>(false);
  readonly charterDirtyView = this.charterDirty.asReadonly();

  readonly objProjectId = signal<string>('');
  readonly objKind = signal<ObjectiveKind>('goal');
  readonly objStatus = signal<ObjectiveStatus>('active');
  readonly objTargetDate = signal<string>('');
  readonly objTitle = signal<string>('');
  readonly objSummary = signal<string>('');
  readonly objCriteria = signal<string>('');
  readonly objGitBranch = signal<string>('');

  readonly qProjectId = signal<string>('');
  readonly qObjectiveId = signal<string>('');
  readonly qTaskIds = signal<string[]>([]);
  readonly qGitBranch = signal<string>('');
  readonly qPriorityRank = signal<number>(2);
  readonly qAnswerMode = signal<QuestionAnswerMode>('single_select');
  readonly qOptions = signal<QuestionOptionModel[]>([
    { id: '', label: '', description: '', recommended: false },
    { id: '', label: '', description: '', recommended: false },
  ]);
  readonly qAllowCustomAnswer = signal<boolean>(true);
  readonly qDuplicateWarning = signal<string | null>(null);
  readonly qTitle = signal<string>('');
  readonly qContext = signal<string>('');

  readonly objectivesForTaskForm = computed<ObjectiveModel[]>(() => {
    const pid = this.store.activeProjectId() || this.taskProjectId();
    const presetId = this.presetObjectiveId();
    const base = pid ? this.store.objectives().filter((o) => o.projectId === pid) : this.store.scopedObjectives();
    return base.filter((o) => isObjectiveOpen(o) || o.id === presetId);
  });

  readonly objectivesForQuestionForm = computed<ObjectiveModel[]>(() => {
    const pid = this.store.activeProjectId() || this.qProjectId();
    const presetId = this.presetObjectiveId();
    const base = pid ? this.store.objectives().filter((o) => o.projectId === pid) : this.store.scopedObjectives();
    return base.filter((o) => isObjectiveOpen(o) || o.id === presetId);
  });

  readonly tasksForQuestionForm = computed<TaskModel[]>(() => {
    const pid = this.store.activeProjectId() || this.qProjectId();
    const presetTid = this.presetTaskId();
    return this.store
      .workspaceTasks()
      .filter(
        (t) =>
          (!pid || t.projectId === pid) &&
          ((t.status !== 'archived' && t.status !== 'cancelled') || t.id === presetTid),
      )
      .slice()
      .sort((a, b) => a.sequenceNumber - b.sequenceNumber);
  });

  readonly availableTasksForQuestionForm = computed<TaskModel[]>(() => {
    const selected = new Set(this.qTaskIds());
    return this.tasksForQuestionForm().filter((t) => !selected.has(t.id));
  });

  readonly selectedQuestionTasks = computed<TaskModel[]>(() => {
    const byId = this.store.taskMapById();
    const out: TaskModel[] = [];
    for (const tid of this.qTaskIds()) {
      const t = byId[tid];
      if (t) {
        out.push(t);
      }
    }
    return out;
  });

  readonly canSubmitNewQuestion = computed<boolean>(() => {
    if (!this.qTitle().trim()) {
      return false;
    }
    if (this.qAnswerMode() !== 'text') {
      const nonEmptyCount = this.qOptions().filter((o) => o.label.trim().length > 0).length;
      return nonEmptyCount >= 2;
    }
    return true;
  });

  private lastDialog: ActiveDialogType = null;
  private lastEditedObjectiveId: string | null = null;

  constructor() {
    effect(() => {
      const current = this.dialog();
      const presetStatus = this.defaultTaskStatus();
      const presetObj = this.presetObjectiveId();
      const presetProj = this.presetProjectId();
      const editObj = this.editingObjective();

      if (current === null) {
        this.lastDialog = null;
        this.lastEditedObjectiveId = null;
        this.charterDirty.set(false);
        return;
      }

      if (current === 'new-task' && this.lastDialog !== 'new-task') {
        const activePid = untracked(() => this.store.activeProjectId());
        const firstVisible = untracked(() => this.store.visibleProjects()[0]?.id ?? '');
        const resolvedProj = presetProj || activePid || firstVisible;
        const validObj =
          presetObj &&
          untracked(() =>
            this.store.objectives().some((o) => o.id === presetObj && (!resolvedProj || o.projectId === resolvedProj)),
          )
            ? presetObj
            : '';
        this.taskTitle.set('');
        this.taskDescription.set('');
        this.taskMarkdownDoc.set('');
        this.taskStatus.set(presetStatus);
        this.taskPriority.set('TASK_PRIORITY_MEDIUM');
        this.taskKind.set('TASK_KIND_FEATURE');
        this.taskProjectId.set(resolvedProj);
        this.taskObjectiveId.set(validObj);
        this.taskGitBranch.set(this.activeConcreteBranch());
      }

      if (current === 'new-project' && this.lastDialog !== 'new-project') {
        this.projKey.set('');
        this.projName.set('');
        this.projDescription.set('');
        this.projParentId.set('');
        this.projScopeSubpath.set('');
      }

      if (current === 'new-objective' && this.lastDialog !== 'new-objective') {
        const activePid = untracked(() => this.store.activeProjectId());
        const firstVisible = untracked(() => this.store.visibleProjects()[0]?.id ?? '');
        this.objProjectId.set(activePid || firstVisible);
        this.objKind.set('goal');
        this.objStatus.set('active');
        this.objTargetDate.set('');
        this.objTitle.set('');
        this.objSummary.set('');
        this.objCriteria.set('');
        this.objGitBranch.set(this.activeConcreteBranch());
      }

      if (
        current === 'edit-objective' &&
        editObj &&
        (this.lastDialog !== 'edit-objective' || this.lastEditedObjectiveId !== editObj.id)
      ) {
        this.lastEditedObjectiveId = editObj.id;
        this.objProjectId.set(editObj.projectId);
        this.objKind.set(editObj.kind);
        this.objStatus.set(editObj.status);
        this.objTargetDate.set(editObj.targetDate ? editObj.targetDate.slice(0, 10) : '');
        this.objTitle.set(editObj.title);
        this.objSummary.set(editObj.description);
        this.objCriteria.set(editObj.successCriteria.join('\n'));
        this.objGitBranch.set(editObj.gitBranch ?? '');
      }

      if (current === 'new-question' && this.lastDialog !== 'new-question') {
        const activePid = untracked(() => this.store.activeProjectId());
        const firstVisible = untracked(() => this.store.visibleProjects()[0]?.id ?? '');
        const presetTask = this.presetTaskId();
        const linkedTask = presetTask ? untracked(() => this.store.taskMapById()[presetTask]) : undefined;
        const linkedObj = presetObj ? untracked(() => this.store.objectiveMapById()[presetObj]) : undefined;
        const resolvedProj =
          presetProj || linkedTask?.projectId || linkedObj?.projectId || activePid || firstVisible;
        const validObj =
          presetObj &&
          untracked(() =>
            this.store.objectives().some((o) => o.id === presetObj && (!resolvedProj || o.projectId === resolvedProj)),
          )
            ? presetObj
            : linkedTask?.objectiveId && (!resolvedProj || linkedTask.projectId === resolvedProj)
              ? linkedTask.objectiveId
              : '';
        const validTask =
          presetTask &&
          untracked(() =>
            this.store.workspaceTasks().some((t) => t.id === presetTask && (!resolvedProj || t.projectId === resolvedProj)),
          )
            ? presetTask
            : '';
        this.qProjectId.set(resolvedProj);
        this.qObjectiveId.set(validObj);
        this.qTaskIds.set(validTask ? [validTask] : []);
        this.qGitBranch.set(this.activeConcreteBranch());
        this.qPriorityRank.set(2);
        this.qAnswerMode.set('single_select');
        this.qOptions.set([
          { id: '', label: '', description: '', recommended: false },
          { id: '', label: '', description: '', recommended: false },
        ]);
        this.qAllowCustomAnswer.set(true);
        this.qDuplicateWarning.set(null);
        this.qTitle.set('');
        this.qContext.set('');
      }

      if (current === 'project-charter' && this.lastDialog !== 'project-charter') {
        this.charterDirty.set(false);
        this.charterModeChosen = false;
        const hasDoc = Boolean(untracked(() => this.store.activeProject()?.hasMarkdownDoc));
        this.charterViewMode.set(hasDoc ? 'preview' : 'edit');
      }

      this.lastDialog = current;
    });

    effect(() => {
      const current = this.dialog();
      const loading = this.store.activeProjectMarkdownLoading();
      const loadedMd = this.store.activeProjectMarkdown();

      if (current !== 'project-charter') {
        return;
      }
      if (loading) {
        this.projectCharterMd.set('');
        return;
      }
      if (!untracked(() => this.charterDirty())) {
        this.projectCharterMd.set(loadedMd);
        if (!this.charterModeChosen) {
          this.charterViewMode.set(loadedMd.trim().length > 0 ? 'preview' : 'edit');
        }
      }
    });
  }

  onCharterChange(value: string): void {
    this.charterDirty.set(true);
    this.projectCharterMd.set(value);
  }

  setCharterViewMode(mode: 'preview' | 'edit'): void {
    this.charterModeChosen = true;
    this.charterViewMode.set(mode);
  }

  onProjParentChange(parentId: string): void {
    this.projParentId.set(parentId);
    if (!parentId) {
      this.projScopeSubpath.set('');
    }
  }

  onTaskProjectChange(projectId: string): void {
    this.taskProjectId.set(projectId);
    const currentObjId = this.taskObjectiveId();
    if (currentObjId) {
      const stillMatches = this.store
        .objectives()
        .some((o) => o.id === currentObjId && o.projectId === projectId);
      if (!stillMatches) {
        this.taskObjectiveId.set('');
      }
    }
  }

  onQuestionProjectChange(projectId: string): void {
    this.qProjectId.set(projectId);
    const currentObjId = this.qObjectiveId();
    if (currentObjId) {
      const stillMatchesObj = this.store
        .objectives()
        .some((o) => o.id === currentObjId && o.projectId === projectId);
      if (!stillMatchesObj) {
        this.qObjectiveId.set('');
      }
    }
    const validIds = this.qTaskIds().filter((tid) =>
      this.store.workspaceTasks().some((t) => t.id === tid && t.projectId === projectId),
    );
    this.qTaskIds.set(validIds);
  }

  onQuestionTitleChange(value: string): void {
    this.qTitle.set(value);
    if (this.qDuplicateWarning()) {
      this.qDuplicateWarning.set(null);
    }
  }

  onQuestionAnswerModeChange(mode: QuestionAnswerMode): void {
    this.qAnswerMode.set(mode);
    if (mode !== 'text' && this.qOptions().length < 2) {
      this.qOptions.set([
        { id: '', label: '', description: '', recommended: false },
        { id: '', label: '', description: '', recommended: false },
      ]);
    }
  }

  addQuestionTask(taskId: string): void {
    if (!taskId) {
      return;
    }
    const cur = this.qTaskIds();
    if (!cur.includes(taskId)) {
      this.qTaskIds.set([...cur, taskId]);
    }
  }

  removeQuestionTask(taskId: string): void {
    this.qTaskIds.set(this.qTaskIds().filter((id) => id !== taskId));
  }

  addQuestionOption(): void {
    const cur = this.qOptions();
    if (cur.length >= 12) {
      return;
    }
    this.qOptions.set([...cur, { id: '', label: '', description: '', recommended: false }]);
  }

  removeQuestionOption(index: number): void {
    const cur = this.qOptions();
    if (cur.length <= 2) {
      return;
    }
    this.qOptions.set(cur.filter((_, i) => i !== index));
  }

  updateQuestionOption(index: number, field: 'label' | 'description', value: string): void {
    this.qOptions.set(
      this.qOptions().map((opt, i) => (i === index ? { ...opt, [field]: value } : opt)),
    );
  }

  toggleQuestionOptionRecommended(index: number): void {
    this.qOptions.set(
      this.qOptions().map((opt, i) => (i === index ? { ...opt, recommended: !opt.recommended } : opt)),
    );
  }

  onQuestionPriorityChange(raw: number | string): void {
    const parsed = Number(raw);
    this.qPriorityRank.set(Number.isFinite(parsed) ? parsed : 2);
  }

  submitNewTask(): void {
    this.store.createTask({
      payload: {
        projectId: this.store.activeProjectId() || this.taskProjectId() || undefined,
        title: this.taskTitle(),
        description: this.taskDescription(),
        acceptanceCriteria: '',
        kind: this.taskKind(),
        priority: this.taskPriority(),
        initialStatus: this.taskStatus(),
        objectiveId: this.taskObjectiveId() || undefined,
        gitBranch: this.taskGitBranch().trim() || undefined,
        markdownDoc: this.taskMarkdownDoc(),
      },
      onSuccess: () => {
        this.taskTitle.set('');
        this.taskDescription.set('');
        this.taskGitBranch.set('');
        this.taskMarkdownDoc.set('');
        this.close.emit();
      },
    });
  }

  submitNewProject(): void {
    const name = this.projName();
    const keyInput = this.projKey();
    const parentId = this.projParentId();
    this.store.createProject({
      payload: {
        keyPrefix: keyInput || name.slice(0, 4),
        name,
        description: this.projDescription(),
        parentProjectId: parentId || undefined,
        scopeSubpath: parentId ? this.projScopeSubpath() : undefined,
      },
      onSuccess: () => {
        this.projKey.set('');
        this.projName.set('');
        this.projDescription.set('');
        this.projParentId.set('');
        this.projScopeSubpath.set('');
        this.close.emit();
      },
    });
  }

  submitProjectCharter(projectId: string): void {
    if (this.store.activeProjectMarkdownLoading()) {
      return;
    }
    this.store.saveProjectMarkdown({
      payload: { projectId, markdown: this.projectCharterMd() },
      onSuccess: () => {
        this.charterDirty.set(false);
        this.close.emit();
      },
    });
  }

  submitObjective(): void {
    this.store.createObjective({
      payload: {
        projectId: this.store.activeProjectId() || this.objProjectId() || undefined,
        kind: this.objKind(),
        status: this.objStatus(),
        title: this.objTitle(),
        description: this.objSummary(),
        successCriteria: this.objCriteria(),
        gitBranch: this.objGitBranch().trim() || undefined,
        targetDate: this.objTargetDate() || undefined,
      },
      onSuccess: () => {
        this.objTitle.set('');
        this.objSummary.set('');
        this.objCriteria.set('');
        this.objGitBranch.set('');
        this.objTargetDate.set('');
        this.close.emit();
      },
    });
  }

  submitEditObjective(objectiveId: string): void {
    const trimmedDate = this.objTargetDate().trim();
    const trimmedBranch = this.objGitBranch().trim();
    this.store.updateObjective({
      payload: {
        objectiveId,
        title: this.objTitle(),
        description: this.objSummary(),
        successCriteria: this.objCriteria(),
        status: this.objStatus(),
        gitBranch: trimmedBranch || undefined,
        clearGitBranch: trimmedBranch === '',
        targetDate: trimmedDate,
        clearTargetDate: trimmedDate === '',
      },
      onSuccess: () => {
        this.close.emit();
      },
    });
  }

  submitNewQuestion(force = false): void {
    const title = this.qTitle().trim();
    if (!title || !this.canSubmitNewQuestion()) {
      return;
    }
    const mode = this.qAnswerMode();
    const cleanedOptions: QuestionOptionModel[] =
      mode === 'text'
        ? []
        : this.qOptions()
            .filter((o) => o.label.trim().length > 0)
            .map((o) => ({
              id: o.id.trim(),
              label: o.label.trim(),
              description: o.description.trim(),
              recommended: o.recommended,
            }));
    const taskIds = this.qTaskIds();
    this.store.createQuestion({
      payload: {
        projectId: this.store.activeProjectId() || this.qProjectId() || undefined,
        objectiveId: this.qObjectiveId() || undefined,
        taskId: taskIds[0] || undefined,
        taskIds,
        gitBranch: this.qGitBranch().trim() || undefined,
        title,
        context: this.qContext(),
        priorityRank: this.qPriorityRank(),
        answerMode: mode,
        options: cleanedOptions,
        allowCustomAnswer: mode === 'text' ? true : this.qAllowCustomAnswer(),
        force,
      },
      onSuccess: () => {
        this.qTitle.set('');
        this.qContext.set('');
        this.qTaskIds.set([]);
        this.qGitBranch.set('');
        this.qPriorityRank.set(2);
        this.qAnswerMode.set('single_select');
        this.qOptions.set([
          { id: '', label: '', description: '', recommended: false },
          { id: '', label: '', description: '', recommended: false },
        ]);
        this.qAllowCustomAnswer.set(true);
        this.qDuplicateWarning.set(null);
        this.close.emit();
      },
      onError: (msg) => {
        if (msg.toLowerCase().includes('similar question')) {
          this.qDuplicateWarning.set(msg);
        }
      },
    });
  }

  confirmPurgeArchive(): void {
    this.store.purgeArchivedTasks({
      payload: undefined,
      onSuccess: () => this.close.emit(),
    });
  }

  runPrune(dryRun: boolean): void {
    this.store.pruneOrphans({
      payload: { dryRun },
    });
  }

  private activeConcreteBranch(): string {
    const bf = untracked(() => this.store.branchFilter()).trim();
    return bf && bf !== 'all' && bf !== 'unassigned' ? bf : '';
  }
}
