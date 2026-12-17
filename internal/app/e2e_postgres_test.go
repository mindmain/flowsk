// File e2e_postgres_test.go provides an environment-gated end-to-end integration
// test suite verifying the full containerized Flowsk + PostgreSQL 17 stack
// across HTTP/Web UI security, ConnectRPC multi-context workflows, real-time
// SSE streaming, and remote MCP stdio Code Mode execution.
package app_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/cookiejar"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"connectrpc.com/connect"
	"github.com/google/uuid"
	flowsk_audit_pb "github.com/mindmain/flowsk/gen/go/flowsk/audit/v1"
	flowsk_language_pb "github.com/mindmain/flowsk/gen/go/flowsk/language/v1"
	flowsk_objective_pb "github.com/mindmain/flowsk/gen/go/flowsk/objective/v1"
	flowsk_project_pb "github.com/mindmain/flowsk/gen/go/flowsk/project/v1"
	flowsk_question_pb "github.com/mindmain/flowsk/gen/go/flowsk/question/v1"
	flowsk_task_pb "github.com/mindmain/flowsk/gen/go/flowsk/task/v1"
	flowsk_workspace_pb "github.com/mindmain/flowsk/gen/go/flowsk/workspace/v1"
	"github.com/mindmain/flowsk/internal/adapter/client"
	"github.com/mindmain/flowsk/internal/domain/task"
	"github.com/mindmain/flowsk/internal/transport/connectrpc"
	"github.com/mindmain/flowsk/internal/transport/mcp"
)

type e2eJSONRPCEnvelope struct {
	JSONRPC string          `json:"jsonrpc"`
	ID      json.RawMessage `json:"id"`
	Result  json.RawMessage `json:"result"`
	Error   *struct {
		Code    int    `json:"code"`
		Message string `json:"message"`
	} `json:"error"`
}

// TestDockerComposePostgresE2E exercises the live Dockerized Flowsk server backed
// by PostgreSQL 17 when FLOWSK_E2E_SERVER_URL is set, covering Web UI bootstrap,
// bearer authentication, ConnectRPC bounded contexts, real-time SSE events, and
// remote MCP stdio Code Mode persistence.
func TestDockerComposePostgresE2E(t *testing.T) {
	serverURL := strings.TrimRight(strings.TrimSpace(os.Getenv("FLOWSK_E2E_SERVER_URL")), "/")
	if serverURL == "" {
		t.Skip("FLOWSK_E2E_SERVER_URL is unset; skipping Docker Compose PostgreSQL E2E test")
	}
	authToken := strings.TrimSpace(os.Getenv("FLOWSK_E2E_AUTH_TOKEN"))

	tmpDir := t.TempDir()
	isolatedHome := filepath.Join(tmpDir, "home")
	if err := os.MkdirAll(isolatedHome, 0o755); err != nil {
		t.Fatalf("create isolated home: %v", err)
	}
	t.Setenv("FLOWSK_HOME", filepath.Join(isolatedHome, ".flowsk"))

	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Minute)
	defer cancel()

	// -------------------------------------------------------------------------
	// 1. HTTP / Web UI / Healthz verification
	// -------------------------------------------------------------------------
	verifyDockerHTTPAndWebUI(t, ctx, serverURL, authToken)

	// -------------------------------------------------------------------------
	// 2. Bearer Auth Enforcement (when FLOWSK_E2E_AUTH_TOKEN is configured)
	// -------------------------------------------------------------------------
	if authToken != "" {
		unauthProv := client.NewProvider(client.Config{
			BaseURL: serverURL,
			Timeout: 15 * time.Second,
		})
		_, unauthErr := unauthProv.WorkspaceClient().ListWorkspaces(ctx, connect.NewRequest(&flowsk_workspace_pb.ListWorkspacesRequest{}))
		var connErr *connect.Error
		if !errors.As(unauthErr, &connErr) || connErr.Code() != connect.CodeUnauthenticated {
			t.Fatalf("expected CodeUnauthenticated without bearer token, got %v", unauthErr)
		}

		wrongProv := client.NewProvider(client.Config{
			BaseURL:   serverURL,
			AuthToken: "invalid-e2e-bearer-token",
			Timeout:   15 * time.Second,
		})
		_, wrongErr := wrongProv.WorkspaceClient().ListWorkspaces(ctx, connect.NewRequest(&flowsk_workspace_pb.ListWorkspacesRequest{}))
		if !errors.As(wrongErr, &connErr) || connErr.Code() != connect.CodeUnauthenticated {
			t.Fatalf("expected CodeUnauthenticated with wrong bearer token, got %v", wrongErr)
		}
	}

	bootstrapProv, err := client.NewValidatedProvider(client.Config{
		BaseURL:   serverURL,
		AuthToken: authToken,
		Timeout:   15 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewValidatedProvider(bootstrap): %v", err)
	}
	if _, err := bootstrapProv.WorkspaceClient().ListWorkspaces(ctx, connect.NewRequest(&flowsk_workspace_pb.ListWorkspacesRequest{})); err != nil {
		t.Fatalf("authenticated ListWorkspaces failed: %v", err)
	}

	// -------------------------------------------------------------------------
	// 3. Full ConnectRPC Workflow across Bounded Contexts in PostgreSQL 17
	// -------------------------------------------------------------------------
	suffix := strings.ReplaceAll(uuid.NewString(), "-", "")[:8]
	wsSlug := "e2e-pg-" + suffix
	wsResp, err := bootstrapProv.WorkspaceClient().CreateWorkspace(ctx, connect.NewRequest(&flowsk_workspace_pb.CreateWorkspaceRequest{
		Slug:        wsSlug,
		Name:        "E2E Postgres Workspace " + suffix,
		Description: "Automated Docker Compose PostgreSQL 17 E2E verification",
	}))
	if err != nil {
		t.Fatalf("CreateWorkspace(%q): %v", wsSlug, err)
	}
	wsID := wsResp.Msg.GetWorkspace().GetId()
	if wsID == "" {
		t.Fatal("CreateWorkspace returned empty workspace id")
	}

	opBootstrapProv, err := client.NewValidatedProvider(client.Config{
		BaseURL:     serverURL,
		AuthToken:   authToken,
		WorkspaceID: wsID,
		ActorHandle: "e2e-operator",
		ActorKind:   "human",
		Timeout:     15 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewValidatedProvider(opBootstrap): %v", err)
	}
	regHumanResp, err := opBootstrapProv.WorkspaceClient().RegisterActor(ctx, connect.NewRequest(&flowsk_workspace_pb.RegisterActorRequest{
		WorkspaceId: wsID,
		Kind:        flowsk_workspace_pb.ActorKind_ACTOR_KIND_HUMAN,
		Handle:      "e2e-operator",
		DisplayName: "E2E Operator",
		RoleTitle:   "owner",
	}))
	if err != nil {
		t.Fatalf("RegisterActor(e2e-operator): %v", err)
	}
	actorID := regHumanResp.Msg.GetActor().GetId()
	if actorID == "" {
		t.Fatal("RegisterActor returned empty actor id")
	}

	prov, err := client.NewValidatedProvider(client.Config{
		BaseURL:     serverURL,
		AuthToken:   authToken,
		WorkspaceID: wsID,
		ActorID:     actorID,
		ActorHandle: "e2e-operator",
		ActorKind:   "human",
		Timeout:     15 * time.Second,
	})
	if err != nil {
		t.Fatalf("NewValidatedProvider(operator): %v", err)
	}

	if _, err := prov.WorkspaceClient().RegisterActor(ctx, connect.NewRequest(&flowsk_workspace_pb.RegisterActorRequest{
		WorkspaceId: wsID,
		ActorId:     &actorID,
		Kind:        flowsk_workspace_pb.ActorKind_ACTOR_KIND_AGENT,
		Handle:      "e2e-agent",
		DisplayName: "E2E Autonomous Agent",
	})); err != nil {
		t.Fatalf("RegisterActor(e2e-agent): %v", err)
	}

	// Create parent + child projects, BindSubproject DAG edge, custom state, and label.
	parentPrefix := "PGP" + strings.ToUpper(suffix[:3])
	childPrefix := "PGC" + strings.ToUpper(suffix[:3])
	parentProjResp, err := prov.ProjectClient().CreateProject(ctx, connect.NewRequest(&flowsk_project_pb.CreateProjectRequest{
		WorkspaceId:                wsID,
		ActorId:                    actorID,
		KeyPrefix:                  parentPrefix,
		Slug:                       "pg-parent-" + suffix,
		Name:                       "Postgres Parent Project",
		Description:                "Primary E2E project",
		SeedDefaultWorkflowStates: true,
	}))
	if err != nil {
		t.Fatalf("CreateProject(parent): %v", err)
	}
	parentProj := parentProjResp.Msg.GetProject()
	parentProjUUID, err := uuid.Parse(parentProj.GetId())
	if err != nil {
		t.Fatalf("parse parent project UUID: %v", err)
	}

	childProjResp, err := prov.ProjectClient().CreateProject(ctx, connect.NewRequest(&flowsk_project_pb.CreateProjectRequest{
		WorkspaceId:                wsID,
		ActorId:                    actorID,
		KeyPrefix:                  childPrefix,
		Slug:                       "pg-child-" + suffix,
		Name:                       "Postgres Child Subproject",
		Description:                "Bound child module",
		SeedDefaultWorkflowStates: true,
	}))
	if err != nil {
		t.Fatalf("CreateProject(child): %v", err)
	}
	childProj := childProjResp.Msg.GetProject()

	bindResp, err := prov.ProjectClient().BindSubproject(ctx, connect.NewRequest(&flowsk_project_pb.BindSubprojectRequest{
		WorkspaceId:     wsID,
		ActorId:         actorID,
		ParentProjectId: parentProj.GetId(),
		ChildProjectId:  childProj.GetId(),
		ScopeSubpath:    "services/postgres",
	}))
	if err != nil {
		t.Fatalf("BindSubproject: %v", err)
	}
	if bindResp.Msg.GetBinding().GetChildProjectId() != childProj.GetId() {
		t.Fatalf("unexpected binding response: %+v", bindResp.Msg.GetBinding())
	}

	bindingsResp, err := prov.ProjectClient().ListProjectBindings(ctx, connect.NewRequest(&flowsk_project_pb.ListProjectBindingsRequest{
		WorkspaceId:     wsID,
		ActorId:         actorID,
		ParentProjectId: stringPtr(parentProj.GetId()),
	}))
	if err != nil || len(bindingsResp.Msg.GetBindings()) != 1 {
		t.Fatalf("ListProjectBindings: err=%v count=%d", err, len(bindingsResp.Msg.GetBindings()))
	}

	stateResp, err := prov.ProjectClient().CreateWorkflowState(ctx, connect.NewRequest(&flowsk_project_pb.CreateWorkflowStateRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
		Name:        "QA Verification",
		Description: "PostgreSQL E2E custom workflow stage",
		Category:    flowsk_project_pb.WorkflowStateCategory_WORKFLOW_STATE_CATEGORY_STARTED,
		ColorHex:    "#0EA5E9",
		Position:    9,
	}))
	if err != nil {
		t.Fatalf("CreateWorkflowState: %v", err)
	}
	if stateResp.Msg.GetWorkflowState().GetName() != "QA Verification" {
		t.Fatalf("unexpected custom workflow state: %+v", stateResp.Msg.GetWorkflowState())
	}

	statesResp, err := prov.ProjectClient().ListWorkflowStates(ctx, connect.NewRequest(&flowsk_project_pb.ListWorkflowStatesRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
	}))
	if err != nil || !hasWorkflowStateNamed(statesResp.Msg.GetWorkflowStates(), "QA Verification") {
		t.Fatalf("ListWorkflowStates missing custom state: err=%v states=%+v", err, statesResp.Msg.GetWorkflowStates())
	}

	labelResp, err := prov.ProjectClient().CreateLabel(ctx, connect.NewRequest(&flowsk_project_pb.CreateLabelRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
		Name:        "postgres-e2e",
		Description: "Docker Compose PG17 label",
		ColorHex:    "#10B981",
	}))
	if err != nil {
		t.Fatalf("CreateLabel: %v", err)
	}
	labelID := labelResp.Msg.GetLabel().GetId()

	labelsResp, err := prov.ProjectClient().ListLabels(ctx, connect.NewRequest(&flowsk_project_pb.ListLabelsRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
	}))
	if err != nil || len(labelsResp.Msg.GetLabels()) != 1 || labelsResp.Msg.GetLabels()[0].GetId() != labelID {
		t.Fatalf("ListLabels mismatch: err=%v labels=%+v", err, labelsResp.Msg.GetLabels())
	}

	// Create Goal (Objective) with priority & criteria.
	goalResp, err := prov.ObjectiveClient().CreateObjective(ctx, connect.NewRequest(&flowsk_objective_pb.CreateObjectiveRequest{
		WorkspaceId:     wsID,
		ActorId:         actorID,
		ProjectId:       parentProj.GetId(),
		Kind:            flowsk_objective_pb.ObjectiveKind_OBJECTIVE_KIND_GOAL,
		Status:          flowsk_objective_pb.ObjectiveStatus_OBJECTIVE_STATUS_ACTIVE,
		Slug:            "pg17-e2e-goal-" + suffix,
		Title:           "Deliver PostgreSQL 17 E2E Parity",
		Description:     "End-to-end verification across ConnectRPC, SSE, and MCP.",
		SuccessCriteria: "All PostgreSQL E2E gates pass cleanly",
		PriorityRank:    int32Ptr(1),
	}))
	if err != nil {
		t.Fatalf("CreateObjective: %v", err)
	}
	goalID := goalResp.Msg.GetObjective().GetId()

	// Create tasks t1 and t2 (t2 carries external_id), claim t1, add t1->t2 blocks relation, comment on t1.
	t1Resp, err := prov.TaskClient().CreateTask(ctx, connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
		ObjectiveId: &goalID,
		Kind:        flowsk_task_pb.TaskKind_TASK_KIND_FEATURE,
		Priority:    flowsk_task_pb.TaskPriority_TASK_PRIORITY_URGENT,
		Title:       "Initialize PostgreSQL 17 pipeline",
		Description: "Primary prerequisite task",
		LabelIds:    []string{labelID},
		Tags:        []string{"postgres", "e2e"},
	}))
	if err != nil {
		t.Fatalf("CreateTask(t1): %v", err)
	}
	t1 := t1Resp.Msg.GetTask()

	extID := "PG-EXT-" + suffix
	t2Resp, err := prov.TaskClient().CreateTask(ctx, connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
		ObjectiveId: &goalID,
		ExternalId:  extID,
		Kind:        flowsk_task_pb.TaskKind_TASK_KIND_TASK,
		Priority:    flowsk_task_pb.TaskPriority_TASK_PRIORITY_HIGH,
		Title:       "Verify Postgres downstream task unblocking",
		Description: "Blocked by t1 until t1 completes",
		Tags:        []string{"postgres"},
	}))
	if err != nil {
		t.Fatalf("CreateTask(t2): %v", err)
	}
	t2 := t2Resp.Msg.GetTask()

	extLookupResp, err := prov.TaskClient().GetTaskByExternalId(ctx, connect.NewRequest(&flowsk_task_pb.GetTaskByExternalIdRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
		ExternalId:  extID,
	}))
	if err != nil || extLookupResp.Msg.GetTask().GetId() != t2.GetId() {
		t.Fatalf("GetTaskByExternalId(%q): err=%v got=%+v", extID, err, extLookupResp)
	}

	claimResp, err := prov.TaskClient().ClaimTask(ctx, connect.NewRequest(&flowsk_task_pb.ClaimTaskRequest{
		WorkspaceId:     wsID,
		ActorId:         actorID,
		TaskId:          t1.GetId(),
		LeaseTtlSeconds: 600,
	}))
	if err != nil {
		t.Fatalf("ClaimTask(t1): %v", err)
	}
	if claimResp.Msg.GetTask().GetStatus() != string(task.StatusInProgress) || claimResp.Msg.GetTask().GetClaimedByActorId() != actorID {
		t.Fatalf("unexpected claimed t1 state: %+v", claimResp.Msg.GetTask())
	}

	if _, err := prov.TaskClient().AddTaskRelation(ctx, connect.NewRequest(&flowsk_task_pb.AddTaskRelationRequest{
		WorkspaceId:  wsID,
		ActorId:      actorID,
		SourceTaskId: t1.GetId(),
		TargetTaskId: t2.GetId(),
		RelationType: flowsk_task_pb.TaskRelationType_TASK_RELATION_TYPE_BLOCKS,
	})); err != nil {
		t.Fatalf("AddTaskRelation(t1 blocks t2): %v", err)
	}

	// Verify t2 is currently blocked in digest & transition precondition while t1 is open.
	blockedDigest, err := prov.TaskClient().GetProjectDigest(ctx, connect.NewRequest(&flowsk_task_pb.GetProjectDigestRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
	}))
	if err != nil {
		t.Fatalf("GetProjectDigest(blocked): %v", err)
	}
	if !containsBlockedCompactTask(blockedDigest.Msg.GetDigest().GetActiveBlockers(), t2.GetId()) {
		t.Fatalf("expected t2 (%s) to appear blocked in ActiveBlockers while t1 is incomplete, got %+v", t2.GetId(), blockedDigest.Msg.GetDigest().GetActiveBlockers())
	}

	doneStateID := connectrpc.WorkflowStateIDForStatus(parentProjUUID, task.StatusDone).String()
	_, blockedTransErr := prov.TaskClient().TransitionTaskState(ctx, connect.NewRequest(&flowsk_task_pb.TransitionTaskStateRequest{
		WorkspaceId:     wsID,
		ActorId:         actorID,
		TaskId:          t2.GetId(),
		WorkflowStateId: doneStateID,
	}))
	var connErr *connect.Error
	if !errors.As(blockedTransErr, &connErr) || connErr.Code() != connect.CodeFailedPrecondition {
		t.Fatalf("expected CodeFailedPrecondition transitioning blocked t2, got %v", blockedTransErr)
	}

	if _, err := prov.TaskClient().AddTaskComment(ctx, connect.NewRequest(&flowsk_task_pb.AddTaskCommentRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		TaskId:      t1.GetId(),
		Kind:        flowsk_task_pb.TaskCommentKind_TASK_COMMENT_KIND_COMMENT,
		Body:        "PostgreSQL 17 lease, relation, and progress comment verified",
	})); err != nil {
		t.Fatalf("AddTaskComment(t1): %v", err)
	}

	// Mark t1 done -> verify t2 unblocked (UnresolvedBlockerCount == 0 / IsBlocked == false) & goal progress updated!
	doneResp, err := prov.TaskClient().TransitionTaskState(ctx, connect.NewRequest(&flowsk_task_pb.TransitionTaskStateRequest{
		WorkspaceId:     wsID,
		ActorId:         actorID,
		TaskId:          t1.GetId(),
		WorkflowStateId: doneStateID,
		ResolutionNote:  "Pipeline initialized in PostgreSQL 17",
		ReleaseClaim:    true,
	}))
	if err != nil {
		t.Fatalf("TransitionTaskState(t1 -> done): %v", err)
	}
	if doneResp.Msg.GetTask().GetStatus() != string(task.StatusDone) {
		t.Fatalf("expected t1 status done, got %q", doneResp.Msg.GetTask().GetStatus())
	}

	unblockedDigest, err := prov.TaskClient().GetProjectDigest(ctx, connect.NewRequest(&flowsk_task_pb.GetProjectDigestRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   parentProj.GetId(),
	}))
	if err != nil {
		t.Fatalf("GetProjectDigest(unblocked): %v", err)
	}
	if containsCompactTask(unblockedDigest.Msg.GetDigest().GetActiveBlockers(), t2.GetId()) {
		t.Fatalf("expected t2 to be removed from ActiveBlockers after t1 completed, got %+v", unblockedDigest.Msg.GetDigest().GetActiveBlockers())
	}

	queueResp, err := prov.TaskClient().GetAgentWorkQueue(ctx, connect.NewRequest(&flowsk_task_pb.GetAgentWorkQueueRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   stringPtr(parentProj.GetId()),
	}))
	if err != nil {
		t.Fatalf("GetAgentWorkQueue: %v", err)
	}
	t2Ready, foundReady := findCompactTask(queueResp.Msg.GetReadyTasks(), t2.GetId())
	if !foundReady || t2Ready.GetIsBlocked() {
		t.Fatalf("expected t2 in ReadyTasks with IsBlocked=false (UnresolvedBlockerCount == 0), found=%v task=%+v", foundReady, t2Ready)
	}

	goalAfterResp, err := prov.ObjectiveClient().GetObjective(ctx, connect.NewRequest(&flowsk_objective_pb.GetObjectiveRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ObjectiveId: goalID,
	}))
	if err != nil {
		t.Fatalf("GetObjective after t1 done: %v", err)
	}
	if goalAfterResp.Msg.GetObjective().GetId() != goalID || goalAfterResp.Msg.GetObjective().GetPriorityRank() != 1 {
		t.Fatalf("unexpected GetObjective payload: %+v", goalAfterResp.Msg.GetObjective())
	}

	goalTasksResp, err := prov.TaskClient().ListTasks(ctx, connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   stringPtr(parentProj.GetId()),
		ObjectiveId: &goalID,
		PageSize:    50,
	}))
	if err != nil {
		t.Fatalf("ListTasks(objective): %v", err)
	}
	totalGoalTasks, completedGoalTasks := countTaskProgress(goalTasksResp.Msg.GetTasks())
	if totalGoalTasks != 2 || completedGoalTasks != 1 {
		t.Fatalf("expected goal progress 1/2 across linked tasks, got %d/%d", completedGoalTasks, totalGoalTasks)
	}
	if !digestHasCategoryCount(unblockedDigest.Msg.GetDigest().GetCountsByStateCategory(), flowsk_project_pb.WorkflowStateCategory_WORKFLOW_STATE_CATEGORY_COMPLETED, 1) {
		t.Fatalf("expected digest COMPLETED count=1, got %+v", unblockedDigest.Msg.GetDigest().GetCountsByStateCategory())
	}

	// Questions workflow: CreateQuestion -> ListQuestions -> AnswerQuestion -> verify answered.
	qResp, err := prov.QuestionClient().CreateQuestion(ctx, connect.NewRequest(&flowsk_question_pb.CreateQuestionRequest{
		WorkspaceId:  wsID,
		ActorId:      actorID,
		ProjectId:    parentProj.GetId(),
		ObjectiveId:  &goalID,
		TaskId:       stringPtr(t2.GetId()),
		Title:        "Should PG17 E2E verify both SSE and MCP?",
		Context:      "Confirming real-time stream and stdio parity.",
		PriorityRank: int32Ptr(1),
	}))
	if err != nil {
		t.Fatalf("CreateQuestion: %v", err)
	}
	qID := qResp.Msg.GetQuestion().GetId()

	qListResp, err := prov.QuestionClient().ListQuestions(ctx, connect.NewRequest(&flowsk_question_pb.ListQuestionsRequest{
		WorkspaceId:  wsID,
		ActorId:      actorID,
		ProjectId:    stringPtr(parentProj.GetId()),
		StatusFilter: flowsk_question_pb.QuestionStatus_QUESTION_STATUS_OPEN,
	}))
	if err != nil || len(qListResp.Msg.GetQuestions()) != 1 || qListResp.Msg.GetQuestions()[0].GetId() != qID {
		t.Fatalf("ListQuestions mismatch: err=%v items=%+v", err, qListResp.Msg.GetQuestions())
	}

	const wantAnswer = "Yes: verify SSE event frames and MCP stdio persistence against PG17."
	qAnsResp, err := prov.QuestionClient().AnswerQuestion(ctx, connect.NewRequest(&flowsk_question_pb.AnswerQuestionRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		QuestionId:  qID,
		Answer:      wantAnswer,
	}))
	if err != nil {
		t.Fatalf("AnswerQuestion: %v", err)
	}
	if qAnsResp.Msg.GetQuestion().GetStatus() != flowsk_question_pb.QuestionStatus_QUESTION_STATUS_ANSWERED ||
		qAnsResp.Msg.GetQuestion().GetAnswer() != wantAnswer {
		t.Fatalf("unexpected answered question: %+v", qAnsResp.Msg.GetQuestion())
	}

	// Code Mode via ConnectRPC LanguageService: DryRun rolls back, AtomicCommit persists in Postgres.
	dryResp, err := prov.LanguageClient().ExecuteScript(ctx, connect.NewRequest(&flowsk_language_pb.ExecuteScriptRequest{
		WorkspaceId:      wsID,
		ActorId:          actorID,
		DefaultProjectId: stringPtr(parentProj.GetId()),
		Script:           `const t = flowsk.tasks.create({ title: "PG17 DryRun Rollback Task", priority: "low" }); return t.key;`,
		Mode:             flowsk_language_pb.ExecutionMode_EXECUTION_MODE_DRY_RUN,
		OutputDensity:    flowsk_language_pb.OutputDensity_OUTPUT_DENSITY_MINIMAL_TOKENS,
	}))
	if err != nil {
		t.Fatalf("ExecuteScript(DryRun): %v", err)
	}
	if dryResp.Msg.GetCommitted() || dryResp.Msg.GetEffectiveMode() != flowsk_language_pb.ExecutionMode_EXECUTION_MODE_DRY_RUN {
		t.Fatalf("expected rolled-back dry-run response, got %+v", dryResp.Msg)
	}

	commitResp, err := prov.LanguageClient().ExecuteScript(ctx, connect.NewRequest(&flowsk_language_pb.ExecuteScriptRequest{
		WorkspaceId:      wsID,
		ActorId:          actorID,
		DefaultProjectId: stringPtr(parentProj.GetId()),
		Script: fmt.Sprintf(`
			const g = flowsk.goals.get(%q);
			const t = flowsk.tasks.create({ title: "PG17 CodeMode Committed Task", priority: "medium", tags: ["codemode"] });
			return { goalCompleted: g.completedTasks, goalTotal: g.totalTasks, key: t.key };
		`, goalID),
		Mode:             flowsk_language_pb.ExecutionMode_EXECUTION_MODE_ATOMIC_COMMIT,
		OutputDensity:    flowsk_language_pb.OutputDensity_OUTPUT_DENSITY_MINIMAL_TOKENS,
	}))
	if err != nil {
		t.Fatalf("ExecuteScript(Commit): %v", err)
	}
	if !commitResp.Msg.GetCommitted() ||
		commitResp.Msg.GetStatementsExecuted() < 1 ||
		!strings.Contains(commitResp.Msg.GetCompactOutput(), `"goalCompleted":1`) ||
		!strings.Contains(commitResp.Msg.GetCompactOutput(), `"goalTotal":2`) {
		t.Fatalf("expected committed Code Mode response with goal progress 1/2, got %+v", commitResp.Msg)
	}

	tasksAfterCodeMode, err := prov.TaskClient().ListTasks(ctx, connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   stringPtr(parentProj.GetId()),
		PageSize:    50,
	}))
	if err != nil {
		t.Fatalf("ListTasks after Code Mode: %v", err)
	}
	if hasTaskWithTitle(tasksAfterCodeMode.Msg.GetTasks(), "PG17 DryRun Rollback Task") {
		t.Fatal("DryRun Code Mode task unexpectedly persisted in PostgreSQL")
	}
	if !hasTaskWithTitle(tasksAfterCodeMode.Msg.GetTasks(), "PG17 CodeMode Committed Task") {
		t.Fatal("AtomicCommit Code Mode task missing from PostgreSQL")
	}

	// Audit log verification in PostgreSQL.
	auditResp, err := prov.AuditClient().ListAuditEvents(ctx, connect.NewRequest(&flowsk_audit_pb.ListAuditEventsRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		PageSize:    50,
	}))
	if err != nil {
		t.Fatalf("ListAuditEvents: %v", err)
	}
	if len(auditResp.Msg.GetEvents()) == 0 {
		t.Fatal("expected non-empty PostgreSQL audit events")
	}
	if !hasAuditAction(auditResp.Msg.GetEvents(), flowsk_audit_pb.AuditAction_AUDIT_ACTION_BATCH_EXEC) {
		t.Fatalf("expected AUDIT_ACTION_BATCH_EXEC in PostgreSQL audit events, got %+v", auditResp.Msg.GetEvents())
	}

	// -------------------------------------------------------------------------
	// 4. Real-Time SSE (/api/events)
	// -------------------------------------------------------------------------
	verifyDockerSSEStream(t, ctx, prov, serverURL, authToken, wsID, actorID, parentProj.GetId())

	// -------------------------------------------------------------------------
	// 5. Full MCP Stdio Workflow against Dockerized PostgreSQL Server
	// -------------------------------------------------------------------------
	verifyDockerMCPStdio(t, ctx, prov, serverURL, authToken, wsID, actorID, parentProj.GetKeyPrefix(), isolatedHome, tmpDir)
}

func verifyDockerHTTPAndWebUI(t *testing.T, ctx context.Context, serverURL, authToken string) {
	t.Helper()

	httpClient := &http.Client{Timeout: 10 * time.Second}

	// GET /healthz
	healthReq, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/healthz", nil)
	if err != nil {
		t.Fatalf("build /healthz request: %v", err)
	}
	healthResp, err := httpClient.Do(healthReq)
	if err != nil {
		t.Fatalf("GET /healthz: %v", err)
	}
	healthBody, _ := io.ReadAll(healthResp.Body)
	_ = healthResp.Body.Close()
	if healthResp.StatusCode != http.StatusOK || string(healthBody) != "ok\n" {
		t.Fatalf("GET /healthz = status %d body %q, want 200 %q", healthResp.StatusCode, string(healthBody), "ok\n")
	}

	// GET /api/ui-config
	cfgReq, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/api/ui-config", nil)
	if err != nil {
		t.Fatalf("build /api/ui-config request: %v", err)
	}
	cfgResp, err := httpClient.Do(cfgReq)
	if err != nil {
		t.Fatalf("GET /api/ui-config: %v", err)
	}
	cfgRaw, _ := io.ReadAll(cfgResp.Body)
	_ = cfgResp.Body.Close()
	if cfgResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /api/ui-config status = %d, want 200 (body=%q)", cfgResp.StatusCode, string(cfgRaw))
	}
	var uiCfg struct {
		WorkspaceID   string `json:"workspaceId"`
		WorkspaceSlug string `json:"workspaceSlug"`
		ActorID       string `json:"actorId"`
		AuthRequired  bool   `json:"authRequired"`
		Authenticated bool   `json:"authenticated"`
	}
	if err := json.Unmarshal(cfgRaw, &uiCfg); err != nil {
		t.Fatalf("decode /api/ui-config: %v (raw=%q)", err, string(cfgRaw))
	}
	wantAuthReq := authToken != ""
	if uiCfg.AuthRequired != wantAuthReq {
		t.Fatalf("/api/ui-config authRequired = %v, want %v (raw=%s)", uiCfg.AuthRequired, wantAuthReq, string(cfgRaw))
	}
	if wantAuthReq && (uiCfg.Authenticated || uiCfg.WorkspaceID != "" || uiCfg.ActorID != "") {
		t.Fatalf("unauthenticated /api/ui-config leaked bootstrap state: %s", string(cfgRaw))
	}

	if authToken != "" {
		jar, _ := cookiejar.New(nil)
		browserClient := &http.Client{Jar: jar, Timeout: 10 * time.Second}
		authPayload, _ := json.Marshal(map[string]string{"token": authToken})
		authReq, _ := http.NewRequestWithContext(ctx, http.MethodPost, serverURL+"/api/ui-auth", bytes.NewReader(authPayload))
		authReq.Header.Set("Content-Type", "application/json")
		authResp, err := browserClient.Do(authReq)
		if err != nil {
			t.Fatalf("POST /api/ui-auth: %v", err)
		}
		cookies := authResp.Cookies()
		_ = authResp.Body.Close()
		if authResp.StatusCode != http.StatusOK || len(cookies) == 0 {
			t.Fatalf("POST /api/ui-auth = status %d cookies=%v, want 200 + session cookie", authResp.StatusCode, cookies)
		}
		if cookies[0].Name != "flowsk_ui_session" || !cookies[0].HttpOnly || cookies[0].SameSite != http.SameSiteStrictMode {
			t.Fatalf("unexpected UI session cookie flags: %+v", cookies[0])
		}

		authedCfgReq, _ := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/api/ui-config", nil)
		authedCfgResp, err := browserClient.Do(authedCfgReq)
		if err != nil {
			t.Fatalf("GET /api/ui-config (with cookie): %v", err)
		}
		authedRaw, _ := io.ReadAll(authedCfgResp.Body)
		_ = authedCfgResp.Body.Close()
		if err := json.Unmarshal(authedRaw, &uiCfg); err != nil || !uiCfg.Authenticated {
			t.Fatalf("expected authenticated=true via session cookie, err=%v raw=%s", err, string(authedRaw))
		}
	}

	// GET / (embedded Angular SPA + strict CSP)
	spaReq, err := http.NewRequestWithContext(ctx, http.MethodGet, serverURL+"/", nil)
	if err != nil {
		t.Fatalf("build GET / request: %v", err)
	}
	spaResp, err := httpClient.Do(spaReq)
	if err != nil {
		t.Fatalf("GET /: %v", err)
	}
	spaHTML, _ := io.ReadAll(spaResp.Body)
	_ = spaResp.Body.Close()
	if spaResp.StatusCode != http.StatusOK {
		t.Fatalf("GET / status = %d, want 200", spaResp.StatusCode)
	}
	bodyStr := string(spaHTML)
	if !strings.Contains(bodyStr, "<app-root>") || !strings.Contains(bodyStr, "Flowsk") {
		t.Fatalf("GET / missing embedded Angular SPA markers (<app-root>/Flowsk): %q", bodyStr)
	}
	csp := spaResp.Header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'self'") ||
		!strings.Contains(csp, "script-src 'self'") ||
		!strings.Contains(csp, "frame-ancestors 'none'") {
		t.Fatalf("GET / missing strict Content-Security-Policy header, got %q", csp)
	}
}

func verifyDockerSSEStream(
	t *testing.T,
	ctx context.Context,
	prov *client.Provider,
	serverURL, authToken, wsID, actorID, projectID string,
) {
	t.Helper()

	sseCtx, cancelSSE := context.WithTimeout(ctx, 10*time.Second)
	defer cancelSSE()

	sseURL := fmt.Sprintf("%s%s?workspaceId=%s", serverURL, connectrpc.EventsPath, wsID)
	sseReq, err := http.NewRequestWithContext(sseCtx, http.MethodGet, sseURL, nil)
	if err != nil {
		t.Fatalf("build SSE request: %v", err)
	}
	if authToken != "" {
		sseReq.Header.Set("Authorization", "Bearer "+authToken)
	}
	sseClient := &http.Client{}
	sseResp, err := sseClient.Do(sseReq)
	if err != nil {
		t.Fatalf("GET %s: %v", sseURL, err)
	}
	defer func() { _ = sseResp.Body.Close() }()

	if sseResp.StatusCode != http.StatusOK {
		t.Fatalf("GET %s status = %d, want 200", sseURL, sseResp.StatusCode)
	}

	type sseFrame struct {
		event string
		data  string
		err   error
	}
	frameCh := make(chan sseFrame, 16)
	go func() {
		reader := bufio.NewReader(sseResp.Body)
		var curEvent string
		for {
			line, rErr := reader.ReadString('\n')
			if rErr != nil {
				frameCh <- sseFrame{err: rErr}
				return
			}
			line = strings.TrimRight(line, "\r\n")
			switch {
			case strings.HasPrefix(line, "event: "):
				curEvent = strings.TrimSpace(strings.TrimPrefix(line, "event: "))
			case strings.HasPrefix(line, "data: "):
				payload := strings.TrimSpace(strings.TrimPrefix(line, "data: "))
				frameCh <- sseFrame{event: curEvent, data: payload}
				curEvent = ""
			}
		}
	}()

	// Wait for `event: ready`.
	readyDeadline := time.After(5 * time.Second)
	for {
		select {
		case <-readyDeadline:
			t.Fatal("timed out waiting for SSE ready frame")
		case f := <-frameCh:
			if f.err != nil {
				t.Fatalf("reading SSE ready frame: %v", f.err)
			}
			if f.event == "ready" {
				goto readyObserved
			}
		}
	}

readyObserved:
	// Trigger a live ConnectRPC mutation in the subscribed workspace.
	sseTaskResp, err := prov.TaskClient().CreateTask(ctx, connect.NewRequest(&flowsk_task_pb.CreateTaskRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		ProjectId:   projectID,
		Kind:        flowsk_task_pb.TaskKind_TASK_KIND_TASK,
		Priority:    flowsk_task_pb.TaskPriority_TASK_PRIORITY_MEDIUM,
		Title:       "PG17 Live SSE Verification Task",
	}))
	if err != nil {
		t.Fatalf("CreateTask(SSE target): %v", err)
	}
	wantTaskID := sseTaskResp.Msg.GetTask().GetId()

	mutDeadline := time.After(6 * time.Second)
	for {
		select {
		case <-mutDeadline:
			t.Fatalf("timed out waiting for SSE mutation frame for task %s", wantTaskID)
		case f := <-frameCh:
			if f.err != nil {
				t.Fatalf("reading SSE mutation frame: %v", f.err)
			}
			if f.event != "mutation" && f.event != "flowsk" {
				continue
			}
			var evt connectrpc.StreamEvent
			if uErr := json.Unmarshal([]byte(f.data), &evt); uErr != nil {
				continue
			}
			if evt.WorkspaceID == wsID && evt.ResourceID == wantTaskID {
				return
			}
		}
	}
}

func verifyDockerMCPStdio(
	t *testing.T,
	ctx context.Context,
	prov *client.Provider,
	serverURL, authToken, wsID, actorID, projKey, isolatedHome, tmpDir string,
) {
	t.Helper()

	binPath := filepath.Join(tmpDir, "flowsk-e2e")
	buildCmd := exec.CommandContext(ctx, "go", "build", "-o", binPath, "../../cmd/flowsk")
	buildCmd.Env = append(os.Environ(), "CGO_ENABLED=0")
	if buildOut, err := buildCmd.CombinedOutput(); err != nil {
		t.Fatalf("go build ../../cmd/flowsk failed: %v\n%s", err, string(buildOut))
	}

	mcpCmd := exec.CommandContext(
		ctx,
		binPath,
		"mcp",
		"serve",
		"--transport", "stdio",
		"--server-url", serverURL,
		"--workspace", wsID,
		"--actor", "mcp-e2e",
	)
	env := append([]string{}, os.Environ()...)
	env = append(env,
		"HOME="+isolatedHome,
		"FLOWSK_HOME="+filepath.Join(isolatedHome, ".flowsk"),
		"FLOWSK_AUTH_TOKEN="+authToken,
	)
	mcpCmd.Env = env

	stdinPipe, err := mcpCmd.StdinPipe()
	if err != nil {
		t.Fatalf("mcp StdinPipe: %v", err)
	}
	stdoutPipe, err := mcpCmd.StdoutPipe()
	if err != nil {
		t.Fatalf("mcp StdoutPipe: %v", err)
	}
	var stderrBuf bytes.Buffer
	mcpCmd.Stderr = &stderrBuf

	if err := mcpCmd.Start(); err != nil {
		t.Fatalf("start flowsk mcp serve: %v", err)
	}

	stdoutScanner := bufio.NewScanner(stdoutPipe)
	stdoutScanner.Buffer(make([]byte, 0, 64*1024), 4<<20)

	sendLine := func(frame string) {
		t.Helper()
		if _, wErr := io.WriteString(stdinPipe, frame+"\n"); wErr != nil {
			t.Fatalf("write MCP frame %s: %v (stderr=%s)", frame, wErr, stderrBuf.String())
		}
	}
	readResponse := func() e2eJSONRPCEnvelope {
		t.Helper()
		if !stdoutScanner.Scan() {
			t.Fatalf("MCP stdout closed prematurely: scanErr=%v stderr=%s", stdoutScanner.Err(), stderrBuf.String())
		}
		line := strings.TrimSpace(stdoutScanner.Text())
		var env e2eJSONRPCEnvelope
		if uErr := json.Unmarshal([]byte(line), &env); uErr != nil {
			t.Fatalf("unmarshal MCP response %q: %v", line, uErr)
		}
		if env.JSONRPC != "2.0" {
			t.Fatalf("unexpected jsonrpc version %q in %q", env.JSONRPC, line)
		}
		if env.Error != nil {
			t.Fatalf("unexpected JSON-RPC error in %q: %+v (stderr=%s)", line, env.Error, stderrBuf.String())
		}
		return env
	}

	// 1. initialize + notifications/initialized
	sendLine(`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-03-26","capabilities":{},"clientInfo":{"name":"e2e-pg-mcp","version":"1.0"}}}`)
	_ = readResponse()
	sendLine(`{"jsonrpc":"2.0","method":"notifications/initialized"}`)

	// 2. tools/list
	sendLine(`{"jsonrpc":"2.0","id":2,"method":"tools/list"}`)
	toolsEnv := readResponse()
	var toolsList struct {
		Tools []mcp.ToolSpec `json:"tools"`
	}
	if err := json.Unmarshal(toolsEnv.Result, &toolsList); err != nil {
		t.Fatalf("decode tools/list: %v", err)
	}
	for _, requiredTool := range []string{
		mcp.ToolNameDigest,
		mcp.ToolNameSearch,
		mcp.ToolNameExecute,
		mcp.ToolNameLanguageGuide,
	} {
		if !hasMCPTool(toolsList.Tools, requiredTool) {
			t.Fatalf("tools/list missing %q: %+v", requiredTool, toolsList.Tools)
		}
	}

	// 3. resources/read (flowsk://language/guide)
	sendLine(`{"jsonrpc":"2.0","id":3,"method":"resources/read","params":{"uri":"flowsk://language/guide"}}`)
	guideResEnv := readResponse()
	var resRead struct {
		Contents []mcp.ResourceContents `json:"contents"`
	}
	if err := json.Unmarshal(guideResEnv.Result, &resRead); err != nil ||
		len(resRead.Contents) != 1 ||
		resRead.Contents[0].URI != mcp.ResourceURILanguageGuide ||
		strings.TrimSpace(resRead.Contents[0].Text) == "" {
		t.Fatalf("unexpected resources/read result: err=%v contents=%+v", err, resRead.Contents)
	}

	// 4. tools/call flowsk_digest
	digestArgs, _ := json.Marshal(map[string]any{"project_id": projKey})
	sendLine(`{"jsonrpc":"2.0","id":4,"method":"tools/call","params":{"name":"flowsk_digest","arguments":` + string(digestArgs) + `}}`)
	digestEnv := readResponse()
	var digestToolRes mcp.ToolResult
	if err := json.Unmarshal(digestEnv.Result, &digestToolRes); err != nil ||
		digestToolRes.IsError ||
		len(digestToolRes.Content) == 0 ||
		!strings.Contains(digestToolRes.Content[0].Text, projKey) {
		t.Fatalf("unexpected flowsk_digest result: err=%v res=%+v", err, digestToolRes)
	}

	// 5. tools/call flowsk_search (tasks + sdk)
	taskSearchArgs, _ := json.Marshal(map[string]any{
		"scope":      "tasks",
		"project_id": projKey,
		"query":      "Postgres",
	})
	sendLine(`{"jsonrpc":"2.0","id":5,"method":"tools/call","params":{"name":"flowsk_search","arguments":` + string(taskSearchArgs) + `}}`)
	taskSearchEnv := readResponse()
	var taskSearchRes mcp.ToolResult
	if err := json.Unmarshal(taskSearchEnv.Result, &taskSearchRes); err != nil ||
		taskSearchRes.IsError ||
		len(taskSearchRes.Content) == 0 ||
		!strings.Contains(taskSearchRes.Content[0].Text, projKey+"-") {
		t.Fatalf("unexpected flowsk_search(tasks) result: err=%v res=%+v", err, taskSearchRes)
	}

	sdkSearchArgs, _ := json.Marshal(map[string]any{
		"scope": "sdk",
		"query": "claim",
	})
	sendLine(`{"jsonrpc":"2.0","id":6,"method":"tools/call","params":{"name":"flowsk_search","arguments":` + string(sdkSearchArgs) + `}}`)
	sdkSearchEnv := readResponse()
	var sdkSearchRes mcp.ToolResult
	if err := json.Unmarshal(sdkSearchEnv.Result, &sdkSearchRes); err != nil ||
		sdkSearchRes.IsError ||
		len(sdkSearchRes.Content) == 0 ||
		!strings.Contains(sdkSearchRes.Content[0].Text, "flowsk.tasks.claim") {
		t.Fatalf("unexpected flowsk_search(sdk) result: err=%v res=%+v", err, sdkSearchRes)
	}

	// 6. tools/call flowsk_execute creating a task + comment atomically on the remote Postgres server
	execArgs, _ := json.Marshal(map[string]any{
		"project_id": projKey,
		"script": `
			const created = flowsk.tasks.create({
				title: "MCP Stdio PG17 Persisted Task",
				priority: "high",
				tags: ["mcp", "pg17"]
			});
			flowsk.tasks.comment(created.key, "Comment persisted via MCP stdio against PG17", "progress");
			return created.key;
		`,
	})
	sendLine(`{"jsonrpc":"2.0","id":7,"method":"tools/call","params":{"name":"flowsk_execute","arguments":` + string(execArgs) + `}}`)
	execEnv := readResponse()
	var execToolRes mcp.ToolResult
	if err := json.Unmarshal(execEnv.Result, &execToolRes); err != nil ||
		execToolRes.IsError ||
		len(execToolRes.Content) == 0 ||
		!strings.Contains(execToolRes.Content[0].Text, projKey+"-") {
		t.Fatalf("unexpected flowsk_execute result: err=%v res=%+v", err, execToolRes)
	}

	_ = stdinPipe.Close()
	if err := mcpCmd.Wait(); err != nil {
		t.Fatalf("flowsk mcp serve exited with error: %v (stderr=%s)", err, stderrBuf.String())
	}

	// Verify via ConnectRPC that the MCP-created task and comment persisted in PostgreSQL.
	listResp, err := prov.TaskClient().ListTasks(ctx, connect.NewRequest(&flowsk_task_pb.ListTasksRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		SearchQuery: "MCP Stdio PG17 Persisted Task",
		PageSize:    20,
	}))
	if err != nil {
		t.Fatalf("ListTasks(verify MCP persistence): %v", err)
	}
	if len(listResp.Msg.GetTasks()) != 1 {
		t.Fatalf("expected 1 MCP-persisted task in PostgreSQL, got %d (%+v)", len(listResp.Msg.GetTasks()), listResp.Msg.GetTasks())
	}
	mcpTask := listResp.Msg.GetTasks()[0]

	gotResp, err := prov.TaskClient().GetTaskByIdentifier(ctx, connect.NewRequest(&flowsk_task_pb.GetTaskByIdentifierRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		Identifier:  mcpTask.GetIdentifier(),
	}))
	if err != nil || gotResp.Msg.GetTask().GetId() != mcpTask.GetId() {
		t.Fatalf("GetTaskByIdentifier(%s): err=%v resp=%+v", mcpTask.GetIdentifier(), err, gotResp)
	}

	commentsResp, err := prov.TaskClient().ListTaskComments(ctx, connect.NewRequest(&flowsk_task_pb.ListTaskCommentsRequest{
		WorkspaceId: wsID,
		ActorId:     actorID,
		TaskId:      mcpTask.GetId(),
	}))
	if err != nil || len(commentsResp.Msg.GetComments()) == 0 ||
		!strings.Contains(commentsResp.Msg.GetComments()[0].GetBody(), "Comment persisted via MCP stdio against PG17") {
		t.Fatalf("expected MCP-created comment persisted in PostgreSQL, err=%v comments=%+v", err, commentsResp)
	}
}

func stringPtr(v string) *string { return &v }

func int32Ptr(v int32) *int32 { return &v }

func hasWorkflowStateNamed(states []*flowsk_project_pb.WorkflowState, name string) bool {
	for _, st := range states {
		if strings.EqualFold(st.GetName(), name) {
			return true
		}
	}
	return false
}

func containsCompactTask(items []*flowsk_task_pb.CompactTaskSummary, taskID string) bool {
	_, ok := findCompactTask(items, taskID)
	return ok
}

func containsBlockedCompactTask(items []*flowsk_task_pb.CompactTaskSummary, taskID string) bool {
	item, ok := findCompactTask(items, taskID)
	return ok && item.GetIsBlocked()
}

func findCompactTask(items []*flowsk_task_pb.CompactTaskSummary, taskID string) (*flowsk_task_pb.CompactTaskSummary, bool) {
	for _, item := range items {
		if item.GetId() == taskID {
			return item, true
		}
	}
	return nil, false
}

func hasTaskWithTitle(tasks []*flowsk_task_pb.Task, title string) bool {
	for _, t := range tasks {
		if t.GetTitle() == title {
			return true
		}
	}
	return false
}

func hasAuditAction(events []*flowsk_audit_pb.AuditEvent, action flowsk_audit_pb.AuditAction) bool {
	for _, ev := range events {
		if ev.GetAction() == action {
			return true
		}
	}
	return false
}

func hasMCPTool(tools []mcp.ToolSpec, name string) bool {
	for _, tool := range tools {
		if tool.Name == name {
			return true
		}
	}
	return false
}

func countTaskProgress(tasks []*flowsk_task_pb.Task) (total, completed int) {
	total = len(tasks)
	for _, t := range tasks {
		if t.GetStateCategory() == flowsk_project_pb.WorkflowStateCategory_WORKFLOW_STATE_CATEGORY_COMPLETED {
			completed++
		}
	}
	return total, completed
}

func digestHasCategoryCount(counts []*flowsk_task_pb.StateCategoryCount, category flowsk_project_pb.WorkflowStateCategory, want int32) bool {
	for _, c := range counts {
		if c.GetCategory() == category && c.GetCount() == want {
			return true
		}
	}
	return false
}
