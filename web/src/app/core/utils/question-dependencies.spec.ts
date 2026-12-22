import assert from 'node:assert/strict';
import test from 'node:test';
import type {
  ObjectiveModel,
  QuestionModel,
  TaskModel,
  TaskRelationModel,
} from '../models/flowsk.models';
import {
  buildOpenQuestionsGraph,
  getQuestionTaskIds,
  isQuestionUnresolved,
  isTaskActiveForQuestionGlow,
} from './question-dependencies.ts';

function makeGoal(id: string, title: string, status: ObjectiveModel['status'] = 'active'): ObjectiveModel {
  return {
    id,
    workspaceId: 'ws-1',
    projectId: 'proj-1',
    kind: 'goal',
    status,
    title,
    description: '',
    successCriteria: [],
    gitBranch: '',
  };
}

function makeTask(
  id: string,
  identifier: string,
  overrides: Partial<TaskModel> = {},
): TaskModel {
  return {
    id,
    workspaceId: 'ws-1',
    projectId: 'proj-1',
    identifier,
    externalId: '',
    sequenceNumber: Number(identifier.split('-')[1] ?? 1),
    kind: 'TASK_KIND_TASK',
    priority: 'TASK_PRIORITY_MEDIUM',
    priorityRank: 2,
    workflowStateId: 'st-1',
    status: 'ready',
    title: `Title ${identifier}`,
    description: '',
    acceptanceCriteria: '',
    gitBranch: '',
    labelIds: [],
    tags: [],
    hasMarkdownDoc: false,
    createdAt: '2026-12-22T10:00:00Z',
    updatedAt: '2026-12-22T10:00:00Z',
    ...overrides,
  };
}

function makeQuestion(
  id: string,
  identifier: string,
  overrides: Partial<QuestionModel> = {},
): QuestionModel {
  return {
    id,
    workspaceId: 'ws-1',
    projectId: 'proj-1',
    taskIds: [],
    gitBranch: '',
    identifier,
    sequenceNumber: Number(identifier.split('-Q')[1] ?? 1),
    title: `Question ${identifier}`,
    context: '',
    status: 'open',
    priorityRank: 2,
    answerMode: 'text',
    options: [],
    allowCustomAnswer: true,
    selectedOptionIds: [],
    answer: '',
    submittedNote: '',
    externalReplies: [],
    askedByActorId: 'actor-1',
    createdAt: '2026-12-22T10:00:00Z',
    updatedAt: '2026-12-22T10:00:00Z',
    ...overrides,
  };
}

function makeRelation(
  id: string,
  sourceTaskId: string,
  targetTaskId: string,
  relationType: string,
): TaskRelationModel {
  return { id, sourceTaskId, targetTaskId, relationType };
}

test('helpers classify unresolved questions, active tasks, and deduplicated task IDs', () => {
  assert.equal(isQuestionUnresolved({ status: 'open' }), true);
  assert.equal(isQuestionUnresolved({ status: 'submitted' }), true);
  assert.equal(isQuestionUnresolved({ status: 'answered' }), false);
  assert.equal(isQuestionUnresolved({ status: 'dismissed' }), false);

  assert.equal(isTaskActiveForQuestionGlow({ status: 'backlog' }), true);
  assert.equal(isTaskActiveForQuestionGlow({ status: 'ready' }), true);
  assert.equal(isTaskActiveForQuestionGlow({ status: 'in_progress' }), true);
  assert.equal(isTaskActiveForQuestionGlow({ status: 'in_review' }), true);
  assert.equal(isTaskActiveForQuestionGlow({ status: 'blocked' }), true);
  assert.equal(isTaskActiveForQuestionGlow({ status: 'done' }), false);
  assert.equal(isTaskActiveForQuestionGlow({ status: 'cancelled' }), false);
  assert.equal(isTaskActiveForQuestionGlow({ status: 'archived' }), false);

  assert.deepEqual(getQuestionTaskIds({ taskId: 't1', taskIds: [] }), ['t1']);
  assert.deepEqual(getQuestionTaskIds({ taskId: 't1', taskIds: ['t2', 't2', 't3'] }), ['t2', 't3']);
});

test('direct task, multi-task, goal-wide vs sibling-task isolation', () => {
  const goalA = makeGoal('g-a', 'Goal A');
  const task1 = makeTask('t-1', 'FLW-1', { objectiveId: 'g-a' });
  const task2 = makeTask('t-2', 'FLW-2', { objectiveId: 'g-a' });
  const task3 = makeTask('t-3', 'FLW-3', { objectiveId: 'g-a' });

  const qGoal = makeQuestion('q-g', 'FLW-Q1', { objectiveId: 'g-a', status: 'open' });
  const qMulti = makeQuestion('q-m', 'FLW-Q2', { taskIds: ['t-1', 't-2'], status: 'submitted' });
  const qAnswered = makeQuestion('q-a', 'FLW-Q3', { taskIds: ['t-3'], objectiveId: 'g-a', status: 'answered' });
  const qDismissed = makeQuestion('q-d', 'FLW-Q4', { taskIds: ['t-3'], objectiveId: 'g-a', status: 'dismissed' });

  const graph = buildOpenQuestionsGraph({
    tasks: [task1, task2, task3],
    relations: [],
    objectives: [goalA],
    questions: [qGoal, qMulti, qAnswered, qDismissed],
  });

  // task1 sees direct qMulti + goal-wide qGoal.
  const t1 = graph.byTaskId['t-1'];
  assert.equal(t1.totalUnresolvedCount, 2);
  assert.equal(t1.openCount, 1);
  assert.equal(t1.submittedCount, 1);
  assert.equal(t1.directUnresolvedCount, 1);
  assert.equal(t1.inheritedUnresolvedCount, 1);
  assert.deepEqual(t1.entries.map((e) => e.question.identifier), ['FLW-Q2', 'FLW-Q1']);

  // task2 also sees direct qMulti + goal-wide qGoal.
  assert.equal(graph.byTaskId['t-2'].totalUnresolvedCount, 2);

  // task3 sees ONLY goal-wide qGoal (NOT sibling qMulti, NOT answered/dismissed).
  const t3 = graph.byTaskId['t-3'];
  assert.equal(t3.totalUnresolvedCount, 1);
  assert.equal(t3.directUnresolvedCount, 0);
  assert.equal(t3.inheritedUnresolvedCount, 1);
  assert.equal(t3.entries[0].question.identifier, 'FLW-Q1');
  assert.equal(t3.entries[0].origin, 'goal');

  // Goal A rolls up qGoal (direct) + qMulti (goal_task even without explicit objectiveId on qMulti!).
  const gSummary = graph.byObjectiveId['g-a'];
  assert.equal(gSummary.totalUnresolvedCount, 2);
  assert.equal(gSummary.directUnresolvedCount, 1);
  assert.equal(gSummary.inheritedUnresolvedCount, 1);
  assert.deepEqual(gSummary.entries.map((e) => e.question.identifier), ['FLW-Q1', 'FLW-Q2']);
  assert.equal(gSummary.entries[1].reasonLabel, 'On task FLW-1, FLW-2');

  // Goal filter membership includes answered/dismissed linked questions too.
  assert.deepEqual(
    Array.from(graph.allQuestionIdsByObjectiveId['g-a']).sort(),
    ['q-a', 'q-d', 'q-g', 'q-m'],
  );
});

test('transitive BLOCKS chain, cross-goal attribution, cycle resilience, and terminal blocker exclusion', () => {
  const goalAuth = makeGoal('g-auth', 'Auth Foundation');
  const goalBilling = makeGoal('g-bill', 'Billing');

  const taskA = makeTask('t-a', 'FLW-10', { objectiveId: 'g-auth' });
  const taskB = makeTask('t-b', 'FLW-11', { objectiveId: 'g-auth' });
  const taskC = makeTask('t-c', 'FLW-12', { objectiveId: 'g-bill' });
  const taskDone = makeTask('t-done', 'FLW-13', { objectiveId: 'g-auth', status: 'done' });
  const taskArchived = makeTask('t-arch', 'FLW-14', { objectiveId: 'g-auth', status: 'archived' });

  const qOnA = makeQuestion('q-on-a', 'FLW-Q10', { taskIds: ['t-a'] });
  const qOnAuthGoal = makeQuestion('q-auth-goal', 'FLW-Q11', { objectiveId: 'g-auth' });
  const qOnDone = makeQuestion('q-done', 'FLW-Q12', { taskIds: ['t-done'] });
  const qOnArchived = makeQuestion('q-arch', 'FLW-Q13', { taskIds: ['t-arch'] });

  const graph = buildOpenQuestionsGraph({
    tasks: [taskA, taskB, taskC, taskDone, taskArchived],
    relations: [
      makeRelation('r1', 't-a', 't-b', 'TASK_RELATION_TYPE_BLOCKS'),
      makeRelation('r2', 't-c', 't-b', 'TASK_RELATION_TYPE_BLOCKED_BY'),
      // Cycle edge should not hang BFS.
      makeRelation('r3', 't-c', 't-a', 'TASK_RELATION_TYPE_BLOCKS'),
      // Completed/archived blockers must not propagate.
      makeRelation('r4', 't-done', 't-c', 'TASK_RELATION_TYPE_BLOCKS'),
      makeRelation('r5', 't-arch', 't-c', 'TASK_RELATION_TYPE_BLOCKS'),
    ],
    objectives: [goalAuth, goalBilling],
    questions: [qOnA, qOnAuthGoal, qOnDone, qOnArchived],
  });

  // taskC inherits qOnA (depth 2 upstream blocker via FLW-11) and goal-wide qOnAuthGoal (cross-goal blocker goal),
  // and ignores terminal taskDone and taskArchived questions.
  const cSummary = graph.byTaskId['t-c'];
  assert.equal(cSummary.totalUnresolvedCount, 2);
  const entryQ10 = cSummary.entries.find((e) => e.question.id === 'q-on-a')!;
  assert.equal(entryQ10.origin, 'blocker');
  assert.equal(entryQ10.reasonLabel, 'Upstream blocker FLW-10 (via FLW-11)');
  assert.equal(entryQ10.sourceGoal?.id, 'g-auth');
  assert.deepEqual(entryQ10.sourceTasks.map((t) => t.identifier), ['FLW-10']);

  const entryQ11 = cSummary.entries.find((e) => e.question.id === 'q-auth-goal')!;
  assert.equal(entryQ11.origin, 'blocker');
  assert.equal(entryQ11.reasonLabel, 'Goal of blocker FLW-11');
  assert.equal(entryQ11.sourceGoal?.id, 'g-auth');

  // Goal Billing receives cross-goal co-dependent questions via FLW-12.
  const billGoal = graph.byObjectiveId['g-bill'];
  assert.equal(billGoal.totalUnresolvedCount, 2);
  assert.equal(billGoal.directUnresolvedCount, 0);
  assert.equal(billGoal.inheritedUnresolvedCount, 2);
  const billQ10 = billGoal.entries.find((e) => e.question.id === 'q-on-a')!;
  assert.equal(billQ10.sourceGoal?.id, 'g-auth');
  assert.equal(billQ10.reasonLabel, 'Via FLW-12 → Upstream blocker FLW-10 (via FLW-11)');
  assert.equal(graph.allQuestionIdsByObjectiveId['g-bill'].has('q-on-a'), true);
  assert.equal(graph.allQuestionIdsByObjectiveId['g-bill'].has('q-auth-goal'), true);
});

test('parent/subtask and strictly 1-hop RELATES_TO / DUPLICATES propagation with deduplication precedence', () => {
  const parent = makeTask('t-p', 'FLW-20');
  const child = makeTask('t-ch', 'FLW-21', { parentTaskId: 't-p' });
  const peer = makeTask('t-peer', 'FLW-22');
  const peerOfPeer = makeTask('t-peer2', 'FLW-23');
  const dupTarget = makeTask('t-dup', 'FLW-24');

  const qParent = makeQuestion('q-p', 'FLW-Q20', { taskIds: ['t-p'] });
  const qChild = makeQuestion('q-ch', 'FLW-Q21', { taskIds: ['t-ch'] });
  const qPeer = makeQuestion('q-peer', 'FLW-Q22', { taskIds: ['t-peer'] });
  const qPeer2 = makeQuestion('q-peer2', 'FLW-Q23', { taskIds: ['t-peer2'] });
  const qDup = makeQuestion('q-dup', 'FLW-Q24', { taskIds: ['t-dup'] });
  const qDirectAndBlocker = makeQuestion('q-both', 'FLW-Q25', { taskIds: ['t-p', 't-ch'] });

  const graph = buildOpenQuestionsGraph({
    tasks: [parent, child, peer, peerOfPeer, dupTarget],
    relations: [
      makeRelation('r-rel1', 't-ch', 't-peer', 'TASK_RELATION_TYPE_RELATES_TO'),
      makeRelation('r-rel2', 't-peer', 't-peer2', 'TASK_RELATION_TYPE_RELATES_TO'),
      makeRelation('r-dup', 't-ch', 't-dup', 'TASK_RELATION_TYPE_DUPLICATES'),
      makeRelation('r-blk', 't-p', 't-ch', 'TASK_RELATION_TYPE_BLOCKS'),
    ],
    objectives: [],
    questions: [qParent, qChild, qPeer, qPeer2, qDup, qDirectAndBlocker],
  });

  const childSummary = graph.byTaskId['t-ch'];
  assert.deepEqual(
    childSummary.entries.map((e) => [e.question.identifier, e.origin, e.reasonLabel]),
    [
      ['FLW-Q25', 'direct', 'Direct'],
      ['FLW-Q21', 'direct', 'Direct'],
      ['FLW-Q20', 'blocker', 'Blocked by FLW-20'],
      ['FLW-Q24', 'related', 'Duplicates FLW-24'],
      ['FLW-Q22', 'related', 'Related to FLW-22'],
    ],
  );
  // RELATES_TO is strictly 1 hop: FLW-Q23 on t-peer2 must NOT propagate to t-ch.
  assert.equal(childSummary.entries.some((e) => e.question.id === 'q-peer2'), false);

  // Parent sees direct + child subtask question.
  const parentSummary = graph.byTaskId['t-p'];
  assert.equal(parentSummary.entries.some((e) => e.question.id === 'q-ch' && e.origin === 'subtask'), true);
});
