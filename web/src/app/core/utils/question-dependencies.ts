import type {
  ObjectiveModel,
  QuestionModel,
  TaskModel,
  TaskRelationModel,
} from '../models/flowsk.models';

/**
 * Classifies how an unresolved question attaches to a Task or Objective/Goal.
 */
export type QuestionLinkOrigin =
  | 'direct'
  | 'goal_task'
  | 'blocker'
  | 'parent_task'
  | 'subtask'
  | 'related'
  | 'goal';

/**
 * One resolved unresolved question entry attached to a Task or Objective,
 * including human-readable origin attribution and linked Task/Goal references.
 */
export interface LinkedQuestionEntry {
  readonly question: QuestionModel;
  readonly origin: QuestionLinkOrigin;
  readonly reasonLabel: string;
  readonly viaTasks: readonly TaskModel[];
  readonly sourceTasks: readonly TaskModel[];
  readonly sourceGoal: ObjectiveModel | null;
  readonly depth: number;
}

/**
 * Aggregated unresolved question counts and ordered entries for a Task or Objective.
 */
export interface EntityOpenQuestionsSummary {
  readonly totalUnresolvedCount: number;
  readonly openCount: number;
  readonly submittedCount: number;
  readonly directUnresolvedCount: number;
  readonly inheritedUnresolvedCount: number;
  readonly entries: readonly LinkedQuestionEntry[];
}

/**
 * Complete workspace graph mapping Tasks and Objectives to their direct and
 * co-dependent unresolved questions, plus objective filter membership IDs.
 */
export interface OpenQuestionsGraph {
  readonly byTaskId: Readonly<Record<string, EntityOpenQuestionsSummary>>;
  readonly byObjectiveId: Readonly<Record<string, EntityOpenQuestionsSummary>>;
  readonly allQuestionIdsByObjectiveId: Readonly<Record<string, ReadonlySet<string>>>;
}

/**
 * Shared empty summary returned when an entity has no unresolved questions.
 */
export const EMPTY_OPEN_QUESTIONS_SUMMARY: EntityOpenQuestionsSummary = {
  totalUnresolvedCount: 0,
  openCount: 0,
  submittedCount: 0,
  directUnresolvedCount: 0,
  inheritedUnresolvedCount: 0,
  entries: [],
};

const ORIGIN_PRECEDENCE: Readonly<Record<QuestionLinkOrigin, number>> = {
  direct: 0,
  goal_task: 1,
  blocker: 2,
  parent_task: 3,
  subtask: 4,
  related: 5,
  goal: 6,
};

function prioritySortOrder(priorityRank: number): number {
  return priorityRank >= 1 && priorityRank <= 4 ? priorityRank : 5;
}

/**
 * Returns true when a question is still awaiting resolution (`open` or `submitted`).
 */
export function isQuestionUnresolved(q: Pick<QuestionModel, 'status'>): boolean {
  return q.status === 'open' || q.status === 'submitted';
}

/**
 * Returns true when a task is still active (not `done`, `cancelled`, or `archived`).
 * Completed/cancelled/archived tasks neither pulse nor propagate unresolved questions.
 */
export function isTaskActiveForQuestionGlow(task: Pick<TaskModel, 'status'>): boolean {
  return task.status !== 'done' && task.status !== 'cancelled' && task.status !== 'archived';
}

/**
 * Extracts normalized unique task IDs linked to a question (handling legacy `taskId` fallback).
 */
export function getQuestionTaskIds(q: Pick<QuestionModel, 'taskId' | 'taskIds'>): readonly string[] {
  if (q.taskIds.length > 0) {
    const unique: string[] = [];
    const seen = new Set<string>();
    for (const id of q.taskIds) {
      if (id && !seen.has(id)) {
        seen.add(id);
        unique.push(id);
      }
    }
    return unique;
  }
  return q.taskId ? [q.taskId] : [];
}

function normalizeRelationType(raw: string): string {
  return raw.replace(/^TASK_RELATION_TYPE_/i, '').trim().toUpperCase();
}

function addToAdjacency(map: Map<string, Set<string>>, from: string, to: string): void {
  if (!from || !to || from === to) {
    return;
  }
  let set = map.get(from);
  if (!set) {
    set = new Set<string>();
    map.set(from, set);
  }
  set.add(to);
}

function addToLabeledAdjacency(
  map: Map<string, Map<string, 'Related to' | 'Duplicates'>>,
  from: string,
  to: string,
  label: 'Related to' | 'Duplicates',
): void {
  if (!from || !to || from === to) {
    return;
  }
  let inner = map.get(from);
  if (!inner) {
    inner = new Map();
    map.set(from, inner);
  }
  if (!inner.has(to)) {
    inner.set(to, label);
  }
}

function addQuestionToBucket(map: Map<string, QuestionModel[]>, key: string, q: QuestionModel): void {
  if (!key) {
    return;
  }
  let list = map.get(key);
  if (!list) {
    list = [];
    map.set(key, list);
  }
  list.push(q);
}

function maybeInsertEntry(entriesMap: Map<string, LinkedQuestionEntry>, candidate: LinkedQuestionEntry): void {
  const existing = entriesMap.get(candidate.question.id);
  if (!existing) {
    entriesMap.set(candidate.question.id, candidate);
    return;
  }
  const candRank = ORIGIN_PRECEDENCE[candidate.origin];
  const existRank = ORIGIN_PRECEDENCE[existing.origin];
  if (candRank < existRank || (candRank === existRank && candidate.depth < existing.depth)) {
    entriesMap.set(candidate.question.id, candidate);
  }
}

function finalizeSummary(entriesMap: Map<string, LinkedQuestionEntry>): EntityOpenQuestionsSummary {
  if (entriesMap.size === 0) {
    return EMPTY_OPEN_QUESTIONS_SUMMARY;
  }
  const entries = Array.from(entriesMap.values()).sort((a, b) => {
    const originDiff = ORIGIN_PRECEDENCE[a.origin] - ORIGIN_PRECEDENCE[b.origin];
    if (originDiff !== 0) {
      return originDiff;
    }
    const aStatus = a.question.status === 'open' ? 0 : 1;
    const bStatus = b.question.status === 'open' ? 0 : 1;
    if (aStatus !== bStatus) {
      return aStatus - bStatus;
    }
    const prioDiff = prioritySortOrder(a.question.priorityRank) - prioritySortOrder(b.question.priorityRank);
    if (prioDiff !== 0) {
      return prioDiff;
    }
    if (a.depth !== b.depth) {
      return a.depth - b.depth;
    }
    return b.question.sequenceNumber - a.question.sequenceNumber;
  });

  let openCount = 0;
  let submittedCount = 0;
  let directCount = 0;
  for (const e of entries) {
    if (e.question.status === 'open') {
      openCount++;
    } else if (e.question.status === 'submitted') {
      submittedCount++;
    }
    if (e.origin === 'direct') {
      directCount++;
    }
  }
  return {
    totalUnresolvedCount: entries.length,
    openCount,
    submittedCount,
    directUnresolvedCount: directCount,
    inheritedUnresolvedCount: entries.length - directCount,
    entries,
  };
}

function resolveQuestionSources(
  q: QuestionModel,
  taskById: Map<string, TaskModel>,
  objectiveById: Map<string, ObjectiveModel>,
): { sourceTasks: readonly TaskModel[]; sourceGoal: ObjectiveModel | null } {
  const sourceTasks: TaskModel[] = [];
  for (const tid of getQuestionTaskIds(q)) {
    const t = taskById.get(tid);
    if (t) {
      sourceTasks.push(t);
    }
  }
  let sourceGoal: ObjectiveModel | null = q.objectiveId ? (objectiveById.get(q.objectiveId) ?? null) : null;
  if (!sourceGoal) {
    for (const st of sourceTasks) {
      if (st.objectiveId) {
        const obj = objectiveById.get(st.objectiveId);
        if (obj) {
          sourceGoal = obj;
          break;
        }
      }
    }
  }
  return { sourceTasks, sourceGoal };
}

/**
 * Resolves direct and co-dependent unresolved (`open` / `submitted`) questions for every
 * Task and Objective/Goal across the workspace dependency graph.
 *
 * Propagation rules:
 * - Only active tasks (`!done`, `!cancelled`, `!archived`) act as propagation relays/sources.
 * - `BLOCKS` / `BLOCKED_BY` edges propagate transitively (cycle-safe BFS), including
 *   goal-wide questions on upstream blocker tasks belonging to another goal.
 * - `parent_task` / `subtask` edges (`parentTaskId` or `SUBTASK_OF`) propagate 1 hop.
 * - `RELATES_TO` and `DUPLICATES` edges propagate strictly 1 hop (non-transitive).
 * - Goal-wide questions (no linked tasks) attach to tasks belonging to that goal.
 * - Sibling tasks in the same goal do NOT propagate task-specific questions to each other
 *   unless connected by a dependency, parent/subtask, or relation edge.
 */
export function buildOpenQuestionsGraph(input: {
  readonly tasks: readonly TaskModel[];
  readonly relations: readonly TaskRelationModel[];
  readonly objectives: readonly ObjectiveModel[];
  readonly questions: readonly QuestionModel[];
}): OpenQuestionsGraph {
  const taskById = new Map<string, TaskModel>();
  for (const t of input.tasks) {
    taskById.set(t.id, t);
  }

  const objectiveById = new Map<string, ObjectiveModel>();
  for (const o of input.objectives) {
    objectiveById.set(o.id, o);
  }

  // Adjacency maps across tasks.
  const blockersByTask = new Map<string, Set<string>>();
  const parentsByTask = new Map<string, Set<string>>();
  const subtasksByTask = new Map<string, Set<string>>();
  const relatedByTask = new Map<string, Map<string, 'Related to' | 'Duplicates'>>();

  for (const t of input.tasks) {
    if (t.parentTaskId && taskById.has(t.parentTaskId)) {
      addToAdjacency(parentsByTask, t.id, t.parentTaskId);
      addToAdjacency(subtasksByTask, t.parentTaskId, t.id);
    }
  }

  for (const rel of input.relations) {
    const src = rel.sourceTaskId;
    const tgt = rel.targetTaskId;
    if (!src || !tgt || src === tgt || !taskById.has(src) || !taskById.has(tgt)) {
      continue;
    }
    const kind = normalizeRelationType(rel.relationType);
    if (kind === 'BLOCKS') {
      addToAdjacency(blockersByTask, tgt, src);
    } else if (kind === 'BLOCKED_BY') {
      addToAdjacency(blockersByTask, src, tgt);
    } else if (kind === 'SUBTASK_OF') {
      addToAdjacency(parentsByTask, src, tgt);
      addToAdjacency(subtasksByTask, tgt, src);
    } else if (kind === 'RELATES_TO') {
      addToLabeledAdjacency(relatedByTask, src, tgt, 'Related to');
      addToLabeledAdjacency(relatedByTask, tgt, src, 'Related to');
    } else if (kind === 'DUPLICATES') {
      addToLabeledAdjacency(relatedByTask, src, tgt, 'Duplicates');
      addToLabeledAdjacency(relatedByTask, tgt, src, 'Duplicates');
    }
  }

  // Index unresolved questions and precompute sources.
  const directUnresolvedByTask = new Map<string, QuestionModel[]>();
  const goalWideUnresolvedByObjective = new Map<string, QuestionModel[]>();
  const taskLinkedUnresolvedByObjective = new Map<string, QuestionModel[]>();
  const sourceCache = new Map<string, { sourceTasks: readonly TaskModel[]; sourceGoal: ObjectiveModel | null }>();

  const allQuestionIdsByObjectiveMutable = new Map<string, Set<string>>();
  const ensureObjectiveQuestionSet = (objId: string): Set<string> => {
    let set = allQuestionIdsByObjectiveMutable.get(objId);
    if (!set) {
      set = new Set<string>();
      allQuestionIdsByObjectiveMutable.set(objId, set);
    }
    return set;
  };

  for (const q of input.questions) {
    const qTaskIds = getQuestionTaskIds(q);
    if (q.objectiveId) {
      ensureObjectiveQuestionSet(q.objectiveId).add(q.id);
    }
    for (const tid of qTaskIds) {
      const linkedTask = taskById.get(tid);
      if (linkedTask?.objectiveId) {
        ensureObjectiveQuestionSet(linkedTask.objectiveId).add(q.id);
      }
    }

    if (!isQuestionUnresolved(q)) {
      continue;
    }

    sourceCache.set(q.id, resolveQuestionSources(q, taskById, objectiveById));

    if (qTaskIds.length === 0) {
      if (q.objectiveId) {
        addQuestionToBucket(goalWideUnresolvedByObjective, q.objectiveId, q);
      }
      continue;
    }

    const touchedObjectives = new Set<string>();
    if (q.objectiveId) {
      touchedObjectives.add(q.objectiveId);
    }
    for (const tid of qTaskIds) {
      addQuestionToBucket(directUnresolvedByTask, tid, q);
      const linkedTask = taskById.get(tid);
      if (linkedTask?.objectiveId) {
        touchedObjectives.add(linkedTask.objectiveId);
      }
    }
    for (const objId of touchedObjectives) {
      addQuestionToBucket(taskLinkedUnresolvedByObjective, objId, q);
    }
  }

  const getSources = (q: QuestionModel) =>
    sourceCache.get(q.id) ?? { sourceTasks: [] as readonly TaskModel[], sourceGoal: null };

  // Build Task -> EntityOpenQuestionsSummary.
  const byTaskId: Record<string, EntityOpenQuestionsSummary> = {};
  for (const task of input.tasks) {
    const entriesMap = new Map<string, LinkedQuestionEntry>();

    // 1. Direct unresolved questions on this task.
    for (const q of directUnresolvedByTask.get(task.id) ?? []) {
      const src = getSources(q);
      maybeInsertEntry(entriesMap, {
        question: q,
        origin: 'direct',
        reasonLabel: 'Direct',
        viaTasks: [],
        sourceTasks: src.sourceTasks,
        sourceGoal: src.sourceGoal,
        depth: 0,
      });
    }

    // Only active tasks inherit co-dependent and goal-wide unresolved questions.
    if (isTaskActiveForQuestionGlow(task)) {
      // 2. Upstream active BLOCKS / BLOCKED_BY chain (cycle-safe BFS).
      interface BfsNode {
        readonly id: string;
        readonly depth: number;
        readonly firstHopId: string;
      }
      const visited = new Set<string>([task.id]);
      const queue: BfsNode[] = [];
      for (const bId of blockersByTask.get(task.id) ?? []) {
        const bTask = taskById.get(bId);
        if (!bTask || !isTaskActiveForQuestionGlow(bTask) || visited.has(bId)) {
          continue;
        }
        visited.add(bId);
        queue.push({ id: bId, depth: 1, firstHopId: bId });
      }

      while (queue.length > 0) {
        const node = queue.shift()!;
        const blockerTask = taskById.get(node.id);
        if (!blockerTask) {
          continue;
        }
        const firstHopTask = taskById.get(node.firstHopId);
        const viaTasks =
          node.depth === 1 || !firstHopTask
            ? [blockerTask]
            : [firstHopTask, blockerTask];
        const reason =
          node.depth === 1
            ? `Blocked by ${blockerTask.identifier}`
            : `Upstream blocker ${blockerTask.identifier} (via ${firstHopTask?.identifier ?? node.firstHopId.slice(0, 8)})`;

        for (const q of directUnresolvedByTask.get(blockerTask.id) ?? []) {
          const src = getSources(q);
          maybeInsertEntry(entriesMap, {
            question: q,
            origin: 'blocker',
            reasonLabel: reason,
            viaTasks,
            sourceTasks: src.sourceTasks,
            sourceGoal: src.sourceGoal,
            depth: node.depth,
          });
        }

        if (blockerTask.objectiveId && blockerTask.objectiveId !== task.objectiveId) {
          for (const q of goalWideUnresolvedByObjective.get(blockerTask.objectiveId) ?? []) {
            const src = getSources(q);
            maybeInsertEntry(entriesMap, {
              question: q,
              origin: 'blocker',
              reasonLabel: `Goal of blocker ${blockerTask.identifier}`,
              viaTasks,
              sourceTasks: src.sourceTasks,
              sourceGoal: src.sourceGoal,
              depth: node.depth,
            });
          }
        }

        for (const nextId of blockersByTask.get(blockerTask.id) ?? []) {
          const nextTask = taskById.get(nextId);
          if (!nextTask || !isTaskActiveForQuestionGlow(nextTask) || visited.has(nextId)) {
            continue;
          }
          visited.add(nextId);
          queue.push({ id: nextId, depth: node.depth + 1, firstHopId: node.firstHopId });
        }
      }

      // 3. Active parent task direct questions (1 hop).
      for (const pId of parentsByTask.get(task.id) ?? []) {
        const parentTask = taskById.get(pId);
        if (!parentTask || !isTaskActiveForQuestionGlow(parentTask)) {
          continue;
        }
        for (const q of directUnresolvedByTask.get(parentTask.id) ?? []) {
          const src = getSources(q);
          maybeInsertEntry(entriesMap, {
            question: q,
            origin: 'parent_task',
            reasonLabel: `Parent ${parentTask.identifier}`,
            viaTasks: [parentTask],
            sourceTasks: src.sourceTasks,
            sourceGoal: src.sourceGoal,
            depth: 1,
          });
        }
      }

      // 4. Active child subtask direct questions (1 hop).
      for (const cId of subtasksByTask.get(task.id) ?? []) {
        const childTask = taskById.get(cId);
        if (!childTask || !isTaskActiveForQuestionGlow(childTask)) {
          continue;
        }
        for (const q of directUnresolvedByTask.get(childTask.id) ?? []) {
          const src = getSources(q);
          maybeInsertEntry(entriesMap, {
            question: q,
            origin: 'subtask',
            reasonLabel: `Subtask ${childTask.identifier}`,
            viaTasks: [childTask],
            sourceTasks: src.sourceTasks,
            sourceGoal: src.sourceGoal,
            depth: 1,
          });
        }
      }

      // 5. Active RELATES_TO / DUPLICATES peer direct questions (strictly 1 hop).
      for (const [peerId, relLabel] of relatedByTask.get(task.id)?.entries() ?? []) {
        const peerTask = taskById.get(peerId);
        if (!peerTask || !isTaskActiveForQuestionGlow(peerTask)) {
          continue;
        }
        for (const q of directUnresolvedByTask.get(peerTask.id) ?? []) {
          const src = getSources(q);
          maybeInsertEntry(entriesMap, {
            question: q,
            origin: 'related',
            reasonLabel: `${relLabel} ${peerTask.identifier}`,
            viaTasks: [peerTask],
            sourceTasks: src.sourceTasks,
            sourceGoal: src.sourceGoal,
            depth: 1,
          });
        }
      }

      // 6. Goal-wide unresolved questions on this task's parent objective.
      if (task.objectiveId) {
        const goalObj = objectiveById.get(task.objectiveId);
        const goalTitle = goalObj?.title ?? 'Goal';
        for (const q of goalWideUnresolvedByObjective.get(task.objectiveId) ?? []) {
          const src = getSources(q);
          maybeInsertEntry(entriesMap, {
            question: q,
            origin: 'goal',
            reasonLabel: `Goal: ${goalTitle}`,
            viaTasks: [],
            sourceTasks: src.sourceTasks,
            sourceGoal: src.sourceGoal ?? goalObj ?? null,
            depth: 1,
          });
        }
      }
    }

    const summary = finalizeSummary(entriesMap);
    if (summary.totalUnresolvedCount > 0) {
      byTaskId[task.id] = summary;
    }
  }

  // Group tasks by objective for goal rollup and cross-goal propagation.
  const tasksByObjective = new Map<string, TaskModel[]>();
  for (const t of input.tasks) {
    if (!t.objectiveId) {
      continue;
    }
    let list = tasksByObjective.get(t.objectiveId);
    if (!list) {
      list = [];
      tasksByObjective.set(t.objectiveId, list);
    }
    list.push(t);
  }

  // Build Objective -> EntityOpenQuestionsSummary.
  const byObjectiveId: Record<string, EntityOpenQuestionsSummary> = {};
  for (const obj of input.objectives) {
    const entriesMap = new Map<string, LinkedQuestionEntry>();

    // 1. Direct goal-wide unresolved questions.
    for (const q of goalWideUnresolvedByObjective.get(obj.id) ?? []) {
      const src = getSources(q);
      maybeInsertEntry(entriesMap, {
        question: q,
        origin: 'direct',
        reasonLabel: 'Direct on goal',
        viaTasks: [],
        sourceTasks: src.sourceTasks,
        sourceGoal: src.sourceGoal ?? obj,
        depth: 0,
      });
    }

    // 2. Unresolved questions linked to this goal or to tasks belonging to this goal.
    for (const q of taskLinkedUnresolvedByObjective.get(obj.id) ?? []) {
      const src = getSources(q);
      const taskKeys = src.sourceTasks.map((t) => t.identifier).join(', ');
      const reason = taskKeys ? `On task ${taskKeys}` : 'On goal task';
      maybeInsertEntry(entriesMap, {
        question: q,
        origin: 'goal_task',
        reasonLabel: reason,
        viaTasks: src.sourceTasks,
        sourceTasks: src.sourceTasks,
        sourceGoal: src.sourceGoal ?? obj,
        depth: 1,
      });
    }

    // 3. Cross-goal co-dependencies inherited through active tasks belonging to this goal.
    for (const t of tasksByObjective.get(obj.id) ?? []) {
      if (!isTaskActiveForQuestionGlow(t)) {
        continue;
      }
      const taskSummary = byTaskId[t.id];
      if (!taskSummary) {
        continue;
      }
      for (const entry of taskSummary.entries) {
        if (entriesMap.has(entry.question.id)) {
          continue;
        }
        const viaTasks = [t, ...entry.viaTasks.filter((v) => v.id !== t.id)];
        maybeInsertEntry(entriesMap, {
          question: entry.question,
          origin: entry.origin,
          reasonLabel: `Via ${t.identifier} → ${entry.reasonLabel}`,
          viaTasks,
          sourceTasks: entry.sourceTasks,
          sourceGoal: entry.sourceGoal,
          depth: entry.depth + 1,
        });
        ensureObjectiveQuestionSet(obj.id).add(entry.question.id);
      }
    }

    const summary = finalizeSummary(entriesMap);
    if (summary.totalUnresolvedCount > 0) {
      byObjectiveId[obj.id] = summary;
    }
  }

  const allQuestionIdsByObjectiveId: Record<string, ReadonlySet<string>> = {};
  for (const [objId, set] of allQuestionIdsByObjectiveMutable.entries()) {
    allQuestionIdsByObjectiveId[objId] = set;
  }

  return {
    byTaskId,
    byObjectiveId,
    allQuestionIdsByObjectiveId,
  };
}
