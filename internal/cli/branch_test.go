// File branch_test.go verifies branch-first CLI ergonomics across global
// `--branch` / `--all-branches` flags, automatic CWD Git feature-branch
// detection, base-branch show-all semantics, local vs. global `--branch`
// isolation, board headers, UI startup metadata, and MCP config propagation.
package cli_test

import (
	"context"
	"os"
	"os/exec"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/cli"
	"github.com/mindmain/flowsk/internal/transport/mcp"
)

type branchCaptureEnv struct {
	*inMemoryEnv

	lastCreateObj  cli.CreateObjectiveInput
	lastListObj    cli.ListObjectivesInput
	lastUpdateObj  cli.UpdateObjectiveInput
	lastCreateTask cli.CreateTaskInput
	lastListTasks  []cli.ListTasksInput
	lastUpdateTask cli.UpdateTaskInput
	lastNextTask   cli.NextTaskInput
	lastDigest     cli.TaskDigestInput
	lastCreateQ    cli.CreateQuestionInput
	lastListQ      cli.ListQuestionsInput
	lastUpdateQ    cli.UpdateQuestionInput
	lastServe      cli.ServeConfig
	lastMCP        mcp.Config
	lastCode       cli.ExecuteScriptInput
}

func newBranchCaptureEnv(t *testing.T) *branchCaptureEnv {
	t.Helper()
	base := newInMemoryEnv()
	if _, err := base.CreateProject(context.Background(), cli.CreateProjectInput{
		Workspace:       "default",
		Key:             "CORE",
		Name:            "Core Engine",
		DefaultWorkflow: true,
	}); err != nil {
		t.Fatalf("seed project CORE: %v", err)
	}
	return &branchCaptureEnv{inMemoryEnv: base}
}

func (b *branchCaptureEnv) ObjectiveClient() cli.ObjectiveClient { return b }
func (b *branchCaptureEnv) TaskClient() cli.TaskClient           { return b }
func (b *branchCaptureEnv) QuestionClient() cli.QuestionClient   { return b }
func (b *branchCaptureEnv) ServerRunner() cli.ServerRunner       { return b }
func (b *branchCaptureEnv) MCPRunner() cli.MCPRunner             { return b }
func (b *branchCaptureEnv) LanguageClient() cli.LanguageClient   { return b }

func (b *branchCaptureEnv) CreateObjective(ctx context.Context, in cli.CreateObjectiveInput) (cli.ObjectiveView, error) {
	b.lastCreateObj = in
	return b.inMemoryEnv.CreateObjective(ctx, in)
}

func (b *branchCaptureEnv) ListObjectives(ctx context.Context, in cli.ListObjectivesInput) (cli.ObjectiveListResult, error) {
	b.lastListObj = in
	return b.inMemoryEnv.ListObjectives(ctx, in)
}

func (b *branchCaptureEnv) UpdateObjective(ctx context.Context, in cli.UpdateObjectiveInput) (cli.ObjectiveView, error) {
	b.lastUpdateObj = in
	return b.inMemoryEnv.UpdateObjective(ctx, in)
}

func (b *branchCaptureEnv) CreateTask(ctx context.Context, in cli.CreateTaskInput) (cli.TaskView, error) {
	b.lastCreateTask = in
	return b.inMemoryEnv.CreateTask(ctx, in)
}

func (b *branchCaptureEnv) ListTasks(ctx context.Context, in cli.ListTasksInput) (cli.TaskListResult, error) {
	b.lastListTasks = append(b.lastListTasks, in)
	return b.inMemoryEnv.ListTasks(ctx, in)
}

func (b *branchCaptureEnv) UpdateTask(ctx context.Context, in cli.UpdateTaskInput) (cli.TaskView, error) {
	b.lastUpdateTask = in
	return b.inMemoryEnv.UpdateTask(ctx, in)
}

func (b *branchCaptureEnv) NextTask(ctx context.Context, in cli.NextTaskInput) (cli.NextTaskResult, error) {
	b.lastNextTask = in
	return b.inMemoryEnv.NextTask(ctx, in)
}

func (b *branchCaptureEnv) Digest(ctx context.Context, in cli.TaskDigestInput) (cli.ProjectDigestView, error) {
	b.lastDigest = in
	return cli.ProjectDigestView{
		WorkspaceID: in.Workspace,
		ProjectID:   "proj-core",
		ProjectKey:  "CORE",
		ProjectName: "Core Engine",
		GitBranch:   in.GitBranch,
		GeneratedAt: b.now,
	}, nil
}

func (b *branchCaptureEnv) CreateQuestion(ctx context.Context, in cli.CreateQuestionInput) (cli.QuestionView, error) {
	b.lastCreateQ = in
	return b.inMemoryEnv.CreateQuestion(ctx, in)
}

func (b *branchCaptureEnv) ListQuestions(ctx context.Context, in cli.ListQuestionsInput) (cli.QuestionListResult, error) {
	b.lastListQ = in
	return b.inMemoryEnv.ListQuestions(ctx, in)
}

func (b *branchCaptureEnv) UpdateQuestion(ctx context.Context, in cli.UpdateQuestionInput) (cli.QuestionView, error) {
	b.lastUpdateQ = in
	return b.inMemoryEnv.UpdateQuestion(ctx, in)
}

func (b *branchCaptureEnv) RunServer(_ context.Context, cfg cli.ServeConfig) error {
	b.lastServe = cfg
	if cfg.OnListen != nil {
		cfg.OnListen("127.0.0.1:1616")
	}
	return nil
}

func (b *branchCaptureEnv) NewMCPServer(cfg mcp.Config) mcp.Server {
	b.lastMCP = cfg
	return mockMCPServer{}
}

func (b *branchCaptureEnv) ExecuteScript(_ context.Context, in cli.ExecuteScriptInput) (cli.ExecuteScriptResult, error) {
	b.lastCode = in
	return cli.ExecuteScriptResult{FormattedSummary: "ok"}, nil
}

func initTempGitBranch(t *testing.T, branch string) string {
	t.Helper()
	dir := t.TempDir()
	run := func(args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-C", dir}, args...)...)
		cmd.Env = append(os.Environ(),
			"GIT_AUTHOR_NAME=Test",
			"GIT_AUTHOR_EMAIL=test@example.com",
			"GIT_COMMITTER_NAME=Test",
			"GIT_COMMITTER_EMAIL=test@example.com",
		)
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v failed: %v\n%s", args, err, string(out))
		}
	}
	run("init", "-b", branch)
	run("commit", "--allow-empty", "-m", "initial")
	return dir
}

func runBranchCLI(t *testing.T, env cli.Dependencies, args ...string) (string, error) {
	t.Helper()
	stdout, _, err := execCLI(t, env, "", args...)
	return stdout, err
}

func TestCLIBranch_AutoDetectOverridesCreateUpdateAndBoard(t *testing.T) {
	// Not parallel because os.Chdir modifies process CWD.
	home := t.TempDir()
	t.Setenv("FLOWSK_HOME", home)
	t.Setenv("FLOWSK_BRANCH", "")
	t.Setenv("FLOWSK_ALL_BRANCHES", "")

	repoDir := initTempGitBranch(t, "feat/branch-views")
	origWD, err := os.Getwd()
	if err != nil {
		t.Fatalf("Getwd: %v", err)
	}
	if err := os.Chdir(repoDir); err != nil {
		t.Fatalf("Chdir(%s): %v", repoDir, err)
	}
	t.Cleanup(func() { _ = os.Chdir(origWD) })

	env := newBranchCaptureEnv(t)
	// Seed a couple of tasks so board shows filtered/unfiltered header ratio.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "task", "create", "Branch Task"); err != nil {
		t.Fatalf("task create auto branch: %v", err)
	}
	if env.lastCreateTask.GitBranch != "feat/branch-views" {
		t.Fatalf("expected auto-tagged task branch feat/branch-views, got %q", env.lastCreateTask.GitBranch)
	}

	// --no-branch suppresses auto-tagging.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "task", "create", "Unbranched", "--no-branch"); err != nil {
		t.Fatalf("task create --no-branch: %v", err)
	}
	if env.lastCreateTask.GitBranch != "" {
		t.Fatalf("expected empty branch with --no-branch, got %q", env.lastCreateTask.GitBranch)
	}

	// Explicit local --branch overrides CWD detection without polluting global flag.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "task", "create", "Custom Branch", "--branch", "refs/heads/feat/custom"); err != nil {
		t.Fatalf("task create --branch: %v", err)
	}
	if env.lastCreateTask.GitBranch != "feat/custom" {
		t.Fatalf("expected normalized branch feat/custom, got %q", env.lastCreateTask.GitBranch)
	}

	// Global --branch before subcommand propagates cleanly even when subcommand defines local --branch.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "--branch", "feat/global-flag", "task", "create", "Global Flag Task"); err != nil {
		t.Fatalf("global --branch task create: %v", err)
	}
	if env.lastCreateTask.GitBranch != "feat/global-flag" {
		t.Fatalf("expected global flag branch feat/global-flag, got %q", env.lastCreateTask.GitBranch)
	}

	// Update --clear-branch and --branch.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "task", "update", "CORE-1", "--clear-branch"); err != nil {
		t.Fatalf("task update --clear-branch: %v", err)
	}
	if !env.lastUpdateTask.ClearGitBranch || env.lastUpdateTask.GitBranch == nil || *env.lastUpdateTask.GitBranch != "" {
		t.Fatalf("expected ClearGitBranch=true and empty pointer, got %+v", env.lastUpdateTask)
	}

	// Objective create/list/update.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "goal", "create", "Branch Goal"); err != nil {
		t.Fatalf("goal create: %v", err)
	}
	if env.lastCreateObj.GitBranch != "feat/branch-views" {
		t.Fatalf("expected goal auto-tagged feat/branch-views, got %q", env.lastCreateObj.GitBranch)
	}
	if _, err := runBranchCLI(t, env, "--project", "CORE", "goal", "list"); err != nil {
		t.Fatalf("goal list: %v", err)
	}
	if env.lastListObj.GitBranch != "feat/branch-views" || env.lastListObj.AllBranches {
		t.Fatalf("expected goal list filtered to feat/branch-views, got %+v", env.lastListObj)
	}
	if _, err := runBranchCLI(t, env, "--project", "CORE", "goal", "update", env.lastCreateObj.Slug, "--clear-branch"); err != nil {
		if err := func() error {
			// Fall back to created key in inMemoryEnv ("CORE-O1").
			_, uErr := runBranchCLI(t, env, "--project", "CORE", "goal", "update", "CORE-O1", "--clear-branch")
			return uErr
		}(); err != nil {
			t.Fatalf("goal update --clear-branch: %v", err)
		}
	}
	if !env.lastUpdateObj.ClearGitBranch {
		t.Fatalf("expected objective ClearGitBranch=true, got %+v", env.lastUpdateObj)
	}

	// Question ask/list/search/update.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "--actor", "agent-1", "q", "ask", "Which branch?"); err != nil {
		t.Fatalf("question ask: %v", err)
	}
	if env.lastCreateQ.GitBranch != "feat/branch-views" {
		t.Fatalf("expected question auto-tagged feat/branch-views, got %q", env.lastCreateQ.GitBranch)
	}
	if _, err := runBranchCLI(t, env, "--project", "CORE", "q", "list"); err != nil {
		t.Fatalf("question list: %v", err)
	}
	if env.lastListQ.GitBranch != "feat/branch-views" || env.lastListQ.AllBranches {
		t.Fatalf("expected question list filtered to feat/branch-views, got %+v", env.lastListQ)
	}
	if _, err := runBranchCLI(t, env, "--project", "CORE", "q", "search", "branch:all", "which"); err != nil {
		t.Fatalf("question search branch:all: %v", err)
	}
	if env.lastListQ.GitBranch != "" || !env.lastListQ.AllBranches {
		t.Fatalf("expected branch:all to disable filter on question search, got %+v", env.lastListQ)
	}
	if _, err := runBranchCLI(t, env, "--project", "CORE", "q", "update", "CORE-Q1", "--clear-branch"); err != nil {
		t.Fatalf("question update --clear-branch: %v", err)
	}
	if !env.lastUpdateQ.ClearGitBranch {
		t.Fatalf("expected question ClearGitBranch=true, got %+v", env.lastUpdateQ)
	}

	// Task next & digest auto-filter; --all-branches disables filter.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "task", "next"); err != nil {
		t.Fatalf("task next: %v", err)
	}
	if env.lastNextTask.GitBranch != "feat/branch-views" {
		t.Fatalf("expected next task branch feat/branch-views, got %+v", env.lastNextTask)
	}
	digestOut, err := runBranchCLI(t, env, "--project", "CORE", "--format", "human", "task", "digest")
	if err != nil {
		t.Fatalf("task digest: %v", err)
	}
	if env.lastDigest.GitBranch != "feat/branch-views" || !strings.Contains(digestOut, "Branch: feat/branch-views") {
		t.Fatalf("unexpected digest branch: in=%+v out=%q", env.lastDigest, digestOut)
	}

	// Board human output shows active branch banner and unfiltered total ratio.
	boardOut, err := runBranchCLI(t, env, "--project", "CORE", "--format", "human", "board")
	if err != nil {
		t.Fatalf("board: %v", err)
	}
	if !strings.Contains(boardOut, "Branch: feat/branch-views (4/4 tasks — pass --all-branches for all)") {
		t.Fatalf("expected board branch banner with task ratio and --all-branches hint, got:\n%s", boardOut)
	}

	// Search respects branch:all override and code forwards DefaultBranch.
	env.lastListTasks = nil
	if _, err := runBranchCLI(t, env, "--project", "CORE", "search", "branch:all", "task"); err != nil {
		t.Fatalf("search branch:all: %v", err)
	}
	if len(env.lastListTasks) == 0 || env.lastListTasks[0].GitBranch != "" || !env.lastListTasks[0].AllBranches {
		t.Fatalf("expected search branch:all to pass AllBranches=true, got %+v", env.lastListTasks)
	}
	if _, err := runBranchCLI(t, env, "--project", "CORE", "code", "-e", "return 1;"); err != nil {
		t.Fatalf("code: %v", err)
	}
	if env.lastCode.GitBranch != "feat/branch-views" || env.lastCode.AllBranches {
		t.Fatalf("expected code GitBranch=feat/branch-views, got %+v", env.lastCode)
	}

	// UI sets UIBranch and prints branch=... in startup banner.
	uiOut, err := runBranchCLI(t, env, "--project", "CORE", "ui", "--no-open")
	if err != nil {
		t.Fatalf("ui: %v", err)
	}
	if env.lastServe.UIBranch != "feat/branch-views" || !strings.Contains(uiOut, ", branch=feat/branch-views") {
		t.Fatalf("expected ui branch metadata and startup banner, cfg=%+v out=%q", env.lastServe, uiOut)
	}

	// MCP stdio auto-detect sets DefaultBranch and DynamicBranchCWD=true.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "mcp", "serve", "--transport", "stdio"); err != nil {
		t.Fatalf("mcp serve stdio: %v", err)
	}
	if env.lastMCP.DefaultBranch != "feat/branch-views" || !env.lastMCP.DynamicBranchCWD {
		t.Fatalf("expected stdio MCP DefaultBranch=feat/branch-views & DynamicBranchCWD=true, got %+v", env.lastMCP)
	}

	// MCP stdio with --all-branches disables both DefaultBranch and DynamicBranchCWD.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "--all-branches", "mcp", "serve", "--transport", "stdio"); err != nil {
		t.Fatalf("mcp serve --all-branches: %v", err)
	}
	if env.lastMCP.DefaultBranch != "" || env.lastMCP.DynamicBranchCWD {
		t.Fatalf("expected --all-branches to disable DefaultBranch & DynamicBranchCWD, got %+v", env.lastMCP)
	}

	// Host path rejected on global --branch.
	if _, err := runBranchCLI(t, env, "--project", "CORE", "--branch", "/Users/alice/repo", "task", "list"); err == nil {
		t.Fatal("expected host path in global --branch to fail")
	}

	// Base branch repo shows all (empty effective filter) and does not auto-tag creates.
	mainDir := initTempGitBranch(t, "main")
	if err := os.Chdir(mainDir); err != nil {
		t.Fatalf("Chdir(%s): %v", mainDir, err)
	}
	if _, err := runBranchCLI(t, env, "--project", "CORE", "task", "create", "Main Task"); err != nil {
		t.Fatalf("task create on main: %v", err)
	}
	if env.lastCreateTask.GitBranch != "" {
		t.Fatalf("expected no auto-tag on main branch, got %q", env.lastCreateTask.GitBranch)
	}
	// --branch none requests unbranchedOnly.
	env.lastListTasks = nil
	if _, err := runBranchCLI(t, env, "--project", "CORE", "--branch", "none", "task", "list"); err != nil {
		t.Fatalf("task list --branch none: %v", err)
	}
	if len(env.lastListTasks) == 0 || !env.lastListTasks[0].UnbranchedOnly || env.lastListTasks[0].GitBranch != "" {
		t.Fatalf("expected --branch none to set UnbranchedOnly=true, got %+v", env.lastListTasks)
	}
}
