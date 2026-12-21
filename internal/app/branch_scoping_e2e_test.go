// File branch_scoping_e2e_test.go verifies end-to-end logical Git branch scoping
// across local SQLite, remote ConnectRPC, CLI auto-detection inside real Git
// worktrees, MCP dynamic CWD branch resolution, Code Mode execution, Web UI
// `/api/ui-config` bootstrap, and peer SyncService roundtrips.
package app

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mindmain/flowsk/internal/adapter/formatter"
	"github.com/mindmain/flowsk/internal/cli"
	domainsync "github.com/mindmain/flowsk/internal/domain/sync"
	"github.com/mindmain/flowsk/internal/transport/mcp"
)

func runGit(t *testing.T, dir string, args ...string) {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	cmd.Env = append(os.Environ(),
		"GIT_AUTHOR_NAME=Flowsk Test",
		"GIT_AUTHOR_EMAIL=test@flowsk.local",
		"GIT_COMMITTER_NAME=Flowsk Test",
		"GIT_COMMITTER_EMAIL=test@flowsk.local",
	)
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("git %v failed in %s: %v\n%s", args, dir, err, string(out))
	}
}

func TestAppBranchScoping_EndToEnd(t *testing.T) {
	ctx := context.Background()
	tmpRoot := t.TempDir()
	dbPath := filepath.Join(tmpRoot, "branch_e2e.db")
	origHome := os.Getenv("FLOWSK_HOME")
	t.Setenv("FLOWSK_HOME", tmpRoot)
	_ = origHome

	rt := NewRuntime()
	defer func() { _ = rt.Close() }()

	opts := cli.GlobalOptions{
		DBPath:      dbPath,
		Workspace:   "default",
		Project:     "PAY",
		Actor:       "e2e-agent",
		AllBranches: true,
	}
	baseCtx := cli.WithGlobalOptions(ctx, opts)
	client := &dualModeClient{rt: rt}

	if _, err := client.CreateProject(baseCtx, cli.CreateProjectInput{
		Workspace: "default",
		Key:       "PAY",
		Name:      "Payments",
	}); err != nil {
		t.Fatalf("CreateProject: %v", err)
	}

	// Seed N:1 goals on feat/payments, 1 goal on feat/search, and 1 unassigned goal.
	gPay1, err := client.CreateObjective(baseCtx, cli.CreateObjectiveInput{
		Workspace: "default", Project: "PAY", Slug: "pay-core", Title: "Payments Core", GitBranch: "feat/payments",
	})
	if err != nil {
		t.Fatalf("CreateObjective pay-core: %v", err)
	}
	if _, err := client.CreateObjective(baseCtx, cli.CreateObjectiveInput{
		Workspace: "default", Project: "PAY", Slug: "pay-ui", Title: "Payments UI", GitBranch: "feat/payments",
	}); err != nil {
		t.Fatalf("CreateObjective pay-ui: %v", err)
	}
	gSearch, err := client.CreateObjective(baseCtx, cli.CreateObjectiveInput{
		Workspace: "default", Project: "PAY", Slug: "search-idx", Title: "Search Index", GitBranch: "feat/search",
	})
	if err != nil {
		t.Fatalf("CreateObjective search-idx: %v", err)
	}
	gUnassigned, err := client.CreateObjective(baseCtx, cli.CreateObjectiveInput{
		Workspace: "default", Project: "PAY", Slug: "general", Title: "General Maintenance",
	})
	if err != nil {
		t.Fatalf("CreateObjective general: %v", err)
	}

	// Seed tasks: inherited from pay-core, explicit override on general -> feat/payments, search, and unassigned.
	tPayInh, err := client.CreateTask(baseCtx, cli.CreateTaskInput{
		Workspace: "default", Project: "PAY", Objective: gPay1.Key, Title: "Stripe webhook handler",
	})
	if err != nil {
		t.Fatalf("CreateTask tPayInh: %v", err)
	}
	tPayDirect, err := client.CreateTask(baseCtx, cli.CreateTaskInput{
		Workspace: "default", Project: "PAY", Objective: gUnassigned.Key, Title: "Payments migration", GitBranch: "feat/payments",
	})
	if err != nil {
		t.Fatalf("CreateTask tPayDirect: %v", err)
	}
	tSearch, err := client.CreateTask(baseCtx, cli.CreateTaskInput{
		Workspace: "default", Project: "PAY", Objective: gSearch.Key, Title: "FTS ranking",
	})
	if err != nil {
		t.Fatalf("CreateTask tSearch: %v", err)
	}
	tUnassigned, err := client.CreateTask(baseCtx, cli.CreateTaskInput{
		Workspace: "default", Project: "PAY", Objective: gUnassigned.Key, Title: "Update README",
	})
	if err != nil {
		t.Fatalf("CreateTask tUnassigned: %v", err)
	}

	// Seed questions: direct feat/payments, inherited from pay-core goal, inherited from tPayDirect task, search, and unassigned.
	qPayDirect, err := client.CreateQuestion(baseCtx, cli.CreateQuestionInput{
		Workspace: "default", Project: "PAY", Title: "Retry backoff for Stripe?", GitBranch: "feat/payments",
	})
	if err != nil {
		t.Fatalf("CreateQuestion qPayDirect: %v", err)
	}
	qPayGoal, err := client.CreateQuestion(baseCtx, cli.CreateQuestionInput{
		Workspace: "default", Project: "PAY", Objective: gPay1.Key, Title: "Idempotency TTL?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion qPayGoal: %v", err)
	}
	qPayTask, err := client.CreateQuestion(baseCtx, cli.CreateQuestionInput{
		Workspace: "default", Project: "PAY", Task: tPayDirect.Key, Title: "Backfill old invoices?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion qPayTask: %v", err)
	}
	if _, err := client.CreateQuestion(baseCtx, cli.CreateQuestionInput{
		Workspace: "default", Project: "PAY", Objective: gSearch.Key, Title: "Stemming locale?",
	}); err != nil {
		t.Fatalf("CreateQuestion search: %v", err)
	}
	qUnassigned, err := client.CreateQuestion(baseCtx, cli.CreateQuestionInput{
		Workspace: "default", Project: "PAY", Objective: gUnassigned.Key, Title: "License header style?",
	})
	if err != nil {
		t.Fatalf("CreateQuestion unassigned: %v", err)
	}

	// 1. Base branches always show all items.
	for _, base := range []string{"", "main", "master", "dev", "develop"} {
		objs, oErr := client.ListObjectives(baseCtx, cli.ListObjectivesInput{Workspace: "default", Project: "PAY", GitBranch: base, Limit: 50})
		if oErr != nil || len(objs.Items) != 4 {
			t.Fatalf("base branch %q objectives = %d err=%v, want 4", base, len(objs.Items), oErr)
		}
		tasks, tErr := client.ListTasks(baseCtx, cli.ListTasksInput{Workspace: "default", Project: "PAY", GitBranch: base, Priority: -1, Limit: 50})
		if tErr != nil || len(tasks.Items) != 4 {
			t.Fatalf("base branch %q tasks = %d err=%v, want 4", base, len(tasks.Items), tErr)
		}
		qs, qErr := client.ListQuestions(baseCtx, cli.ListQuestionsInput{Workspace: "default", Project: "PAY", GitBranch: base, Limit: 50})
		if qErr != nil || len(qs.Items) != 5 {
			t.Fatalf("base branch %q questions = %d err=%v, want 5", base, len(qs.Items), qErr)
		}
	}

	// 2. Strict isolation on feat/payments (N:1 goals, Task & Question inheritance, unassigned hidden).
	objsPay, err := client.ListObjectives(baseCtx, cli.ListObjectivesInput{Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Limit: 50})
	if err != nil {
		t.Fatalf("ListObjectives feat/payments: %v", err)
	}
	var gotObjKeys []string
	for _, o := range objsPay.Items {
		gotObjKeys = append(gotObjKeys, o.Key)
	}
	slices.Sort(gotObjKeys)
	if !slices.Equal(gotObjKeys, []string{"pay-core", "pay-ui"}) {
		t.Fatalf("feat/payments objectives = %v, want [pay-core pay-ui]", gotObjKeys)
	}

	tasksPay, err := client.ListTasks(baseCtx, cli.ListTasksInput{Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Priority: -1, Limit: 50})
	if err != nil {
		t.Fatalf("ListTasks feat/payments: %v", err)
	}
	var gotTaskKeys []string
	for _, tk := range tasksPay.Items {
		gotTaskKeys = append(gotTaskKeys, tk.Key)
	}
	slices.Sort(gotTaskKeys)
	wantPayTasks := []string{tPayInh.Key, tPayDirect.Key}
	slices.Sort(wantPayTasks)
	if !slices.Equal(gotTaskKeys, wantPayTasks) {
		t.Fatalf("feat/payments tasks = %v, want %v", gotTaskKeys, wantPayTasks)
	}

	qsPay, err := client.ListQuestions(baseCtx, cli.ListQuestionsInput{Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Limit: 50})
	if err != nil {
		t.Fatalf("ListQuestions feat/payments: %v", err)
	}
	var gotQKeys []string
	for _, qi := range qsPay.Items {
		gotQKeys = append(gotQKeys, qi.Key)
	}
	slices.Sort(gotQKeys)
	wantPayQs := []string{qPayDirect.Key, qPayGoal.Key, qPayTask.Key}
	slices.Sort(wantPayQs)
	if !slices.Equal(gotQKeys, wantPayQs) {
		t.Fatalf("feat/payments questions = %v, want %v", gotQKeys, wantPayQs)
	}

	// 3. Escape hatches (AllBranches, branch:all, branch:*, branch:none, is:unbranched).
	for _, q := range []string{"branch:all", "branch:*"} {
		res, lErr := client.ListTasks(baseCtx, cli.ListTasksInput{Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Query: q, Priority: -1, Limit: 50})
		if lErr != nil || len(res.Items) != 4 {
			t.Fatalf("query %q tasks = %d err=%v, want 4", q, len(res.Items), lErr)
		}
	}
	for _, q := range []string{"branch:none", "is:unbranched"} {
		res, lErr := client.ListTasks(baseCtx, cli.ListTasksInput{Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Query: q, Priority: -1, Limit: 50})
		if lErr != nil || len(res.Items) != 1 || res.Items[0].Key != tUnassigned.Key {
			t.Fatalf("query %q tasks = %+v err=%v, want [%s]", q, res.Items, lErr, tUnassigned.Key)
		}
	}

	// 4. Real temp Git repo + linked worktree auto-scoping for CLI & MCP dynamic BranchResolver.
	repoDir := filepath.Join(tmpRoot, "repo")
	wtDir := filepath.Join(tmpRoot, "repo-wt-pay")
	if err := os.MkdirAll(repoDir, 0o755); err != nil {
		t.Fatalf("mkdir repoDir: %v", err)
	}
	runGit(t, repoDir, "init", "-b", "main")
	if err := os.WriteFile(filepath.Join(repoDir, "README.md"), []byte("# demo\n"), 0o600); err != nil {
		t.Fatalf("write README: %v", err)
	}
	runGit(t, repoDir, "add", "README.md")
	runGit(t, repoDir, "commit", "-m", "init")
	runGit(t, repoDir, "worktree", "add", "-b", "feat/payments", wtDir, "main")

	mcpRunner := &appMCPRunner{rt: rt}
	bridge := &mcpDepsBridge{
		client: client,
		fmt:    formatter.NewOutputFormatter(),
	}
	// Also exercise dynamic BranchResolver over a live MCP tools/call via HTTP handler? Use stdio test server directly.
	mcpSrv := mcpRunner.NewMCPServer(mcp.Config{
		Transport:          mcp.TransportStdio,
		DefaultWorkspaceID: "default",
		DefaultProjectID:   "PAY",
		DynamicBranchCWD:   true,
	})
	_ = mcpSrv

	// Switch CWD into the linked worktree and verify CLI & MCP auto-scope to feat/payments.
	t.Chdir(wtDir)
	if skel, ok := mcpSrv.(*mcp.ServerSkeleton); ok {
		if br := skel.Config().BranchResolver(ctx); br != "feat/payments" {
			t.Fatalf("expected dynamic MCP BranchResolver inside worktree = feat/payments, got %q", br)
		}
	}
	cliDeps := rt.CLIDependencies()
	var outBuf bytes.Buffer
	rootCmd := cli.NewRootCommand(cliDeps)
	rootCmd.SetOut(&outBuf)
	rootCmd.SetErr(&outBuf)
	rootCmd.SetArgs([]string{"--db-path", dbPath, "--workspace", "default", "--project", "PAY", "board"})
	if err := rootCmd.ExecuteContext(ctx); err != nil {
		t.Fatalf("CLI board in worktree failed: %v\n%s", err, outBuf.String())
	}
	boardOut := outBuf.String()
	if !strings.Contains(boardOut, "feat/payments") || !strings.Contains(boardOut, tPayInh.Key) || strings.Contains(boardOut, tSearch.Key) {
		t.Fatalf("expected CLI board in worktree to auto-scope to feat/payments, got:\n%s", boardOut)
	}

	// Verify MCP bridge digest & search honor branch and all_branches=true.
	digScoped, err := bridge.Digest(baseCtx, mcp.DigestInput{
		WorkspaceID: "default", ProjectID: "PAY", Branch: "feat/payments", Limit: 10,
	})
	if err != nil {
		t.Fatalf("bridge.Digest(feat/payments): %v", err)
	}
	if !strings.Contains(digScoped.FormattedDigest, "branch=feat/payments") || digScoped.OpenQuestions != 3 {
		t.Fatalf("unexpected scoped MCP digest: openQ=%d\n%s", digScoped.OpenQuestions, digScoped.FormattedDigest)
	}
	digAll, err := bridge.Digest(baseCtx, mcp.DigestInput{
		WorkspaceID: "default", ProjectID: "PAY", AllBranches: true, Limit: 10,
	})
	if err != nil {
		t.Fatalf("bridge.Digest(all): %v", err)
	}
	if digAll.OpenQuestions != 5 {
		t.Fatalf("expected all-branches MCP digest OpenQuestions=5, got %d", digAll.OpenQuestions)
	}
	searchScoped, err := bridge.Search(baseCtx, mcp.SearchInput{
		WorkspaceID: "default", ProjectID: "PAY", Scope: "questions", Branch: "feat/payments", Limit: 20,
	})
	if err != nil || searchScoped.QuestionMatches != 3 {
		t.Fatalf("expected scoped MCP question search = 3, got %d err=%v", searchScoped.QuestionMatches, err)
	}
	searchAll, err := bridge.Search(baseCtx, mcp.SearchInput{
		WorkspaceID: "default", ProjectID: "PAY", Scope: "questions", AllBranches: true, Limit: 20,
	})
	if err != nil || searchAll.QuestionMatches != 5 {
		t.Fatalf("expected all-branches MCP question search = 5, got %d err=%v", searchAll.QuestionMatches, err)
	}

	// Switch back to main checkout -> CLI board shows all tasks including search and unassigned.
	t.Chdir(repoDir)
	outBuf.Reset()
	rootMain := cli.NewRootCommand(cliDeps)
	rootMain.SetOut(&outBuf)
	rootMain.SetErr(&outBuf)
	rootMain.SetArgs([]string{"--db-path", dbPath, "--workspace", "default", "--project", "PAY", "board"})
	if err := rootMain.ExecuteContext(ctx); err != nil {
		t.Fatalf("CLI board on main failed: %v\n%s", err, outBuf.String())
	}
	mainBoardOut := outBuf.String()
	if !strings.Contains(mainBoardOut, tSearch.Key) || !strings.Contains(mainBoardOut, tUnassigned.Key) {
		t.Fatalf("expected CLI board on main to show all tasks, got:\n%s", mainBoardOut)
	}

	// 5. Remote ConnectRPC parity + GET /api/ui-config gitBranch + clear_git_branch update.
	srvCtx, cancelSrv := context.WithCancel(ctx)
	defer cancelSrv()
	addrCh := make(chan string, 1)
	errCh := make(chan error, 1)
	go func() {
		errCh <- (&appServerRunner{rt: rt}).RunServer(srvCtx, cli.ServeConfig{
			DBDriver:    "sqlite",
			DBDSN:       dbPath,
			AutoMigrate: true,
			ListenAddr:  "127.0.0.1:0",
			EnableUI:    true,
			UIWorkspace: "default",
			UIProject:   "PAY",
			UIActor:     "web-ui",
			UIBranch:    "feat/payments",
			OnListen: func(addr string) {
				addrCh <- addr
			},
		})
	}()
	var srvAddr string
	select {
	case srvAddr = <-addrCh:
	case sErr := <-errCh:
		t.Fatalf("RunServer failed early: %v", sErr)
	case <-time.After(10 * time.Second):
		t.Fatal("timed out waiting for RunServer")
	}
	serverURL := "http://" + srvAddr

	uiResp, err := http.Get(serverURL + "/api/ui-config")
	if err != nil {
		t.Fatalf("GET /api/ui-config: %v", err)
	}
	defer func() { _ = uiResp.Body.Close() }()
	var uiCfg struct {
		GitBranch string `json:"gitBranch"`
	}
	if err := json.NewDecoder(uiResp.Body).Decode(&uiCfg); err != nil {
		t.Fatalf("decode /api/ui-config: %v", err)
	}
	if uiCfg.GitBranch != "feat/payments" {
		t.Fatalf("GET /api/ui-config gitBranch = %q, want feat/payments", uiCfg.GitBranch)
	}

	remoteOpts := cli.GlobalOptions{
		ServerURL: serverURL,
		Workspace: "default",
		Project:   "PAY",
		Actor:     "remote-agent",
	}
	remoteCtx := cli.WithGlobalOptions(ctx, remoteOpts)
	remoteObjs, err := client.ListObjectives(remoteCtx, cli.ListObjectivesInput{
		Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Limit: 50,
	})
	if err != nil || len(remoteObjs.Items) != 2 {
		t.Fatalf("remote ListObjectives(feat/payments) = %d err=%v, want 2", len(remoteObjs.Items), err)
	}
	remoteTasks, err := client.ListTasks(remoteCtx, cli.ListTasksInput{
		Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Priority: -1, Limit: 50,
	})
	if err != nil || len(remoteTasks.Items) != 2 {
		t.Fatalf("remote ListTasks(feat/payments) = %d err=%v, want 2", len(remoteTasks.Items), err)
	}
	remoteQs, err := client.ListQuestions(remoteCtx, cli.ListQuestionsInput{
		Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Limit: 50,
	})
	if err != nil || len(remoteQs.Items) != 3 {
		t.Fatalf("remote ListQuestions(feat/payments) = %d err=%v, want 3", len(remoteQs.Items), err)
	}
	remoteExec, err := client.ExecuteScript(remoteCtx, cli.ExecuteScriptInput{
		Workspace: "default",
		Project:   "PAY",
		GitBranch: "feat/payments",
		Script:    `return { branch: flowsk.branch(), goals: flowsk.goals.list().length, allQuestions: flowsk.questions.list({ allBranches: true }).length };`,
	})
	if err != nil {
		t.Fatalf("remote ExecuteScript: %v", err)
	}
	if !strings.Contains(remoteExec.FormattedSummary, "feat/payments") || !strings.Contains(remoteExec.FormattedSummary, "allQuestions") {
		t.Fatalf("unexpected remote Code Mode output: %s", remoteExec.FormattedSummary)
	}

	// Clear git_branch on qUnassigned? Clear on qPayDirect and verify it disappears from feat/payments.
	clearedQ, err := client.UpdateQuestion(remoteCtx, cli.UpdateQuestionInput{
		Workspace: "default", Project: "PAY", Question: qPayDirect.Key, ClearGitBranch: true,
	})
	if err != nil || clearedQ.GitBranch != "" {
		t.Fatalf("remote UpdateQuestion clear_git_branch = %+v err=%v", clearedQ, err)
	}
	if qUnassigned.Key == "" {
		t.Fatal("expected non-empty qUnassigned key")
	}
	remoteQsAfter, err := client.ListQuestions(remoteCtx, cli.ListQuestionsInput{
		Workspace: "default", Project: "PAY", GitBranch: "feat/payments", Limit: 50,
	})
	if err != nil || len(remoteQsAfter.Items) != 2 {
		t.Fatalf("expected 2 questions on feat/payments after clear_git_branch, got %d err=%v", len(remoteQsAfter.Items), err)
	}

	// 6. Peer sync roundtrip over SyncService preserves git_branch across SQLite instances.
	peerDBPath := filepath.Join(tmpRoot, "peer.db")
	peerEng, err := newSQLiteEngine(ctx, peerDBPath, true)
	if err != nil {
		t.Fatalf("newSQLiteEngine peer: %v", err)
	}
	defer func() { _ = peerEng.adapter.Close() }()
	srcEng, err := rt.openOrGetLocalEngine(ctx, dbPath)
	if err != nil {
		t.Fatalf("openOrGetLocalEngine src: %v", err)
	}
	srcSync := newSyncServiceFromEngine(srcEng)
	peerSync := newSyncServiceFromEngine(peerEng)
	snap, err := srcSync.ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("srcSync.ExportSnapshot: %v", err)
	}
	res, err := peerSync.ImportSnapshot(ctx, snap, domainsync.ImportOptions{})
	if err != nil {
		t.Fatalf("peerSync.ImportSnapshot: %v", err)
	}
	if !res.Applied {
		t.Fatalf("expected peerSync.ImportSnapshot Applied=true, got %+v", res)
	}
	peerSnap, err := peerSync.ExportSnapshot(ctx, "")
	if err != nil {
		t.Fatalf("peerSync.ExportSnapshot: %v", err)
	}
	var syncedPayGoals, syncedPayTasks int
	for _, o := range peerSnap.Objectives {
		if o.GitBranch == "feat/payments" {
			syncedPayGoals++
		}
	}
	for _, tk := range peerSnap.Tasks {
		if tk.GitBranch == "feat/payments" {
			syncedPayTasks++
		}
	}
	if syncedPayGoals != 2 || syncedPayTasks != 1 {
		t.Fatalf("expected peer sync to preserve 2 feat/payments goals and 1 direct feat/payments task, got goals=%d tasks=%d", syncedPayGoals, syncedPayTasks)
	}

	cancelSrv()
	if sErr := <-errCh; sErr != nil {
		t.Fatalf("RunServer shutdown error: %v", sErr)
	}
}
