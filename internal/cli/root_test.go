// File root_test.go verifies root command bootstrap, DefaultDependencies
// sentinel behavior for unwired client ports, self-contained client commands,
// and persistent flag validation.
package cli_test

import (
	"bytes"
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mindmain/flowsk/internal/cli"
	"github.com/spf13/cobra"
)

// TestNewRootCommandDefaultDependenciesSentinelNotImplemented verifies that
// DefaultDependencies returns ErrNotImplemented for unwired client ports.
func TestNewRootCommandDefaultDependenciesSentinelNotImplemented(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	cases := [][]string{
		{"init", "--yes"},
		{"board"},
		{"status", "--format", "human"},
		{"serve", "--listen", "127.0.0.1:18080", "--db-driver", "sqlite"},
		{"mcp", "serve", "--transport", "stdio"},
		{"workspace", "create", "acme", "--name", "Acme"},
		{"workspace", "list"},
		{"workspace", "get"},
		{"workspace", "actor", "register", "claude-dev", "--kind", "agent"},
		{"workspace", "actor", "list"},
		{"project", "create", "CORE", "--name", "Core"},
		{"project", "list"},
		{"project", "get", "CORE"},
		{"project", "update", "CORE", "--name", "Updated"},
		{"project", "archive", "CORE"},
		{"project", "delete", "CORE"},
		{"project", "bind", "CORE", "WEB", "--subpath", "apps/web"},
		{"project", "unbind", "CORE", "WEB"},
		{"project", "bindings"},
		{"project", "link", "/tmp/mario-desktop-repo", "--workspace", "acme", "--project", "CORE"},
		{"project", "unlink", "--all", "--project", "CORE"},
		{"project", "where"},
		{"project", "state", "list"},
		{"project", "state", "create", "QA"},
		{"project", "label", "list"},
		{"project", "label", "create", "storage"},
		{"objective", "create", "Milestone 1", "--kind", "milestone"},
		{"goal", "list", "--kind", "goal"},
		{"objective", "get", "CORE-O1"},
		{"objective", "update", "CORE-O1", "--title", "New"},
		{"objective", "close", "CORE-O1"},
		{"task", "create", "Task 1"},
		{"task", "list"},
		{"task", "get", "CORE-1"},
		{"task", "update", "CORE-1", "--title", "Updated"},
		{"task", "move", "CORE-1", "Done"},
		{"t", "claim", "CORE-1"},
		{"task", "release", "CORE-1"},
		{"task", "block", "CORE-1", "--reason", "waiting"},
		{"task", "unblock", "CORE-1"},
		{"task", "comment", "CORE-1", "-m", "note"},
		{"task", "comments", "CORE-1"},
		{"task", "next", "--claim"},
		{"issue", "digest", "--max-tokens", "300"},
		{"question", "ask", "Why?"},
		{"question", "list"},
		{"q", "get", "FLW-Q1"},
		{"question", "update", "FLW-Q1", "--title", "Clarified"},
		{"question", "answer", "FLW-Q1", "-a", "Because"},
		{"question", "reopen", "FLW-Q1"},
		{"question", "dismiss", "FLW-Q1"},
		{"question", "delete", "FLW-Q1"},
		{"code", "-e", "return flowsk.tasks.ready();", "--dry-run"},
		{"exec", "-e", "return flowsk.goals.list();"},
		{"search", "state:done"},
		{"audit", "list"},
		{"audit", "get", "evt-1"},
		{"db", "migrate", "up"},
		{"db", "migrate", "down"},
		{"db", "migrate", "status"},
		{"db", "ping"},
	}

	for _, args := range cases {
		root := cli.NewRootCommand(cli.DefaultDependencies())
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs(args)

		err := root.ExecuteContext(context.Background())
		if !errors.Is(err, cli.ErrNotImplemented) {
			t.Fatalf("args %v: got err=%v, want errors.Is(_, ErrNotImplemented)", args, err)
		}
	}
}

// TestSelfContainedCommandsWorkWithDefaultDependencies verifies local config
// and static MCP guide commands without a backend connection.
func TestSelfContainedCommandsWorkWithDefaultDependencies(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("HOME", tmp)
	t.Setenv("FLOWSK_HOME", "")

	cases := []struct {
		args []string
		want string
	}{
		{args: []string{"config", "paths", "--format", "compact"}, want: "local_paths.json"},
		{args: []string{"config", "init", "--format", "human"}, want: "config.yaml"},
		{args: []string{"workspace", "use", "acme", "--format", "compact"}, want: "acme"},
		{args: []string{"config", "show", "--format", "human"}, want: "acme"},
		{args: []string{"mcp", "tools", "--schema", "--format", "json"}, want: "flowsk_execute"},
		{args: []string{"mcp", "guide", "--client", "antigravity", "--format", "human"}, want: "flowsk mcp serve"},
	}

	for _, tc := range cases {
		root := cli.NewRootCommand(cli.DefaultDependencies())
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs(tc.args)

		if err := root.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("args %v failed: %v (stderr=%s)", tc.args, err, stderr.String())
		}
		if !strings.Contains(stdout.String(), tc.want) {
			t.Fatalf("args %v: stdout=%q, expected substring %q", tc.args, stdout.String(), tc.want)
		}
	}
}

// TestInvalidFormatAndMaxTokensRejectedBeforeRunE verifies persistent flag
// validation prior to subcommand execution.
func TestInvalidFormatAndMaxTokensRejectedBeforeRunE(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	for _, args := range [][]string{
		{"--format", "xml", "project", "list"},
		{"--max-tokens", "-5", "project", "list"},
	} {
		root := cli.NewRootCommand(cli.DefaultDependencies())
		root.SetArgs(args)

		err := root.ExecuteContext(context.Background())
		if err == nil || errors.Is(err, cli.ErrNotImplemented) {
			t.Fatalf("args %v: expected flag validation error, got %v", args, err)
		}
	}
}

// TestCanceledContextPropagated verifies immediate abort on pre-canceled contexts.
func TestCanceledContextPropagated(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	ctx, cancel := context.WithCancel(context.Background())
	cancel()

	root := cli.NewRootCommand(cli.DefaultDependencies())
	root.SetArgs([]string{"config", "paths"})
	if err := root.ExecuteContext(ctx); err == nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("expected context.Canceled, got %v", err)
	}
}

// TestCommandTreeFindAndAliases verifies Cobra command tree structure, direct
// parentage, and canonical aliases via root.Find without executing side effects.
func TestCommandTreeFindAndAliases(t *testing.T) {
	root := cli.NewRootCommand(cli.DefaultDependencies())

	cases := []struct {
		args       []string
		wantName   string
		wantParent string
	}{
		{args: []string{"question", "ask"}, wantName: "ask", wantParent: "question"},
		{args: []string{"q", "create"}, wantName: "ask", wantParent: "question"},
		{args: []string{"questions", "ls"}, wantName: "list", wantParent: "question"},
		{args: []string{"q", "show"}, wantName: "get", wantParent: "question"},
		{args: []string{"q", "view"}, wantName: "get", wantParent: "question"},
		{args: []string{"q", "update"}, wantName: "update", wantParent: "question"},
		{args: []string{"q", "answer"}, wantName: "answer", wantParent: "question"},
		{args: []string{"q", "reopen"}, wantName: "reopen", wantParent: "question"},
		{args: []string{"q", "dismiss"}, wantName: "dismiss", wantParent: "question"},
		{args: []string{"q", "rm"}, wantName: "delete", wantParent: "question"},
		{args: []string{"goal", "bundle"}, wantName: "bundle", wantParent: "objective"},
		{args: []string{"issue", "done"}, wantName: "done", wantParent: "task"},
		{args: []string{"ws", "actor", "list"}, wantName: "list", wantParent: "actor"},
		{args: []string{"proj", "bundle"}, wantName: "bundle", wantParent: "project"},
		{args: []string{"status"}, wantName: "board", wantParent: "flowsk"},
		{args: []string{"web"}, wantName: "ui", wantParent: "flowsk"},
		{args: []string{"s"}, wantName: "search", wantParent: "flowsk"},
		{args: []string{"exec"}, wantName: "code", wantParent: "flowsk"},
	}

	for _, tc := range cases {
		found, rem, err := root.Find(tc.args)
		if err != nil {
			t.Fatalf("root.Find(%v) unexpected error: %v", tc.args, err)
		}
		if len(rem) != 0 {
			t.Fatalf("root.Find(%v) left unconsumed args %v", tc.args, rem)
		}
		if found == nil || found.Name() != tc.wantName {
			t.Fatalf("root.Find(%v): got cmd=%v, want %q", tc.args, found, tc.wantName)
		}
		if found.Parent() == nil || found.Parent().Name() != tc.wantParent {
			t.Fatalf("root.Find(%v): got parent=%v, want %q", tc.args, found.Parent(), tc.wantParent)
		}
	}
}

type captureRunnerDeps struct {
	cli.Dependencies
	onServe func(cli.ServeConfig)
	onPing  func(driver, dsn string)
	onListQ func(context.Context, cli.ListQuestionsInput)
}

type captureServerRunner struct {
	fn func(cli.ServeConfig)
}

func (r captureServerRunner) RunServer(_ context.Context, cfg cli.ServeConfig) error {
	r.fn(cfg)
	return nil
}

type captureDBAdmin struct {
	pingFn func(driver, dsn string)
}

func (a captureDBAdmin) MigrateUp(context.Context, cli.MigrateUpInput) (cli.MigrationResult, error) {
	return cli.MigrationResult{}, nil
}
func (a captureDBAdmin) MigrateDown(context.Context, cli.MigrateDownInput) (cli.MigrationResult, error) {
	return cli.MigrationResult{}, nil
}
func (a captureDBAdmin) MigrateStatus(context.Context, string, string) ([]cli.MigrationStatusEntry, error) {
	return nil, nil
}
func (a captureDBAdmin) PingDB(_ context.Context, driver, dsn string) error {
	a.pingFn(driver, dsn)
	return nil
}

type captureQuestionClient struct {
	listFn func(context.Context, cli.ListQuestionsInput)
}

func (c captureQuestionClient) CreateQuestion(context.Context, cli.CreateQuestionInput) (cli.QuestionView, error) {
	return cli.QuestionView{}, nil
}
func (c captureQuestionClient) ListQuestions(ctx context.Context, in cli.ListQuestionsInput) (cli.QuestionListResult, error) {
	c.listFn(ctx, in)
	return cli.QuestionListResult{}, nil
}
func (c captureQuestionClient) GetQuestion(context.Context, string, string) (cli.QuestionView, error) {
	return cli.QuestionView{}, nil
}
func (c captureQuestionClient) UpdateQuestion(context.Context, cli.UpdateQuestionInput) (cli.QuestionView, error) {
	return cli.QuestionView{}, nil
}
func (c captureQuestionClient) AnswerQuestion(context.Context, cli.AnswerQuestionInput) (cli.QuestionView, error) {
	return cli.QuestionView{}, nil
}
func (c captureQuestionClient) SubmitQuestion(context.Context, cli.SubmitQuestionInput) (cli.QuestionView, error) {
	return cli.QuestionView{}, nil
}
func (c captureQuestionClient) ReopenQuestion(context.Context, cli.ReopenQuestionInput) (cli.QuestionView, error) {
	return cli.QuestionView{}, nil
}
func (c captureQuestionClient) DismissQuestion(context.Context, cli.DismissQuestionInput) (cli.QuestionView, error) {
	return cli.QuestionView{}, nil
}
func (c captureQuestionClient) DeleteQuestion(context.Context, cli.DeleteQuestionInput) (cli.DeleteQuestionResultView, error) {
	return cli.DeleteQuestionResultView{}, nil
}

func (d *captureRunnerDeps) ServerRunner() cli.ServerRunner     { return captureServerRunner{fn: d.onServe} }
func (d *captureRunnerDeps) DatabaseAdmin() cli.DatabaseAdmin   { return captureDBAdmin{pingFn: d.onPing} }
func (d *captureRunnerDeps) QuestionClient() cli.QuestionClient { return captureQuestionClient{listFn: d.onListQ} }

// TestDualRootCommandNoSharedFlagState constructs two separate Cobra root trees
// and executes conflicting flags across roots and between `serve` and `db` to
// guarantee zero shared flag or Viper state.
func TestDualRootCommandNoSharedFlagState(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))
	t.Setenv("FLOWSK_DB_DRIVER", "")
	t.Setenv("FLOWSK_DB_DSN", "")
	t.Setenv("FLOWSK_SQLITE_PATH", "")
	t.Setenv("FLOWSK_POSTGRES_DSN", "")

	var serveCfg1, serveCfg2 cli.ServeConfig
	var pingDriver1, pingDriver2 string
	var listIn1, listIn2 cli.ListQuestionsInput
	var fmt1, fmt2 cli.OutputFormat

	deps1 := &captureRunnerDeps{
		Dependencies: cli.DefaultDependencies(),
		onServe:      func(cfg cli.ServeConfig) { serveCfg1 = cfg },
		onPing:       func(driver, _ string) { pingDriver1 = driver },
		onListQ: func(ctx context.Context, in cli.ListQuestionsInput) {
			listIn1 = in
			if opts, ok := cli.GlobalOptionsFromContext(ctx); ok {
				fmt1 = opts.Format
			}
		},
	}
	deps2 := &captureRunnerDeps{
		Dependencies: cli.DefaultDependencies(),
		onServe:      func(cfg cli.ServeConfig) { serveCfg2 = cfg },
		onPing:       func(driver, _ string) { pingDriver2 = driver },
		onListQ: func(ctx context.Context, in cli.ListQuestionsInput) {
			listIn2 = in
			if opts, ok := cli.GlobalOptionsFromContext(ctx); ok {
				fmt2 = opts.Format
			}
		},
	}

	root1 := cli.NewRootCommand(deps1)
	root2 := cli.NewRootCommand(deps2)

	runOn := func(r *cobra.Command, args ...string) string {
		t.Helper()
		var out, errBuf bytes.Buffer
		r.SetOut(&out)
		r.SetErr(&errBuf)
		r.SetArgs(args)
		if err := r.ExecuteContext(context.Background()); err != nil {
			t.Fatalf("root %v failed: %v (stderr=%s)", args, err, errBuf.String())
		}
		return out.String()
	}

	// Execute `serve --db-driver postgres` on root1 and verify `db ping` on the SAME root1 still defaults to sqlite (no BindPFlag collision!).
	runOn(root1, "--format", "json", "--project", "ALPHA", "serve", "--db-driver", "postgres", "--db-dsn", "postgres://localhost/a")
	runOn(root1, "--format", "json", "--project", "ALPHA", "db", "ping")
	out1 := runOn(root1, "--format", "json", "--project", "ALPHA", "question", "list", "--status", "open")

	// Execute distinct flags on root2.
	runOn(root2, "--format", "compact", "--project", "BETA", "serve", "--db-driver", "sqlite", "--db-dsn", "/tmp/b.db")
	runOn(root2, "--format", "compact", "--project", "BETA", "db", "--db-driver", "postgres", "--db-dsn", "postgres://localhost/b", "ping")
	out2 := runOn(root2, "--format", "compact", "--project", "BETA", "question", "list", "--status", "answered")

	if fmt1 != cli.FormatJSON || fmt2 != cli.FormatCompact {
		t.Fatalf("unexpected format isolation: fmt1=%q fmt2=%q", fmt1, fmt2)
	}
	if !strings.Contains(out1, `"items"`) || !strings.Contains(out2, "questions none") {
		t.Fatalf("unexpected rendered format output: out1=%q out2=%q", out1, out2)
	}
	if serveCfg1.DBDriver != "postgres" || serveCfg2.DBDriver != "sqlite" {
		t.Fatalf("unexpected serve DBDriver isolation: cfg1=%q cfg2=%q", serveCfg1.DBDriver, serveCfg2.DBDriver)
	}
	if pingDriver1 != "sqlite" || pingDriver2 != "postgres" {
		t.Fatalf("unexpected db ping driver isolation (possible BindPFlag collision): ping1=%q ping2=%q", pingDriver1, pingDriver2)
	}
	if listIn1.Project != "ALPHA" || listIn1.Status != "open" || listIn2.Project != "BETA" || listIn2.Status != "answered" {
		t.Fatalf("unexpected question list isolation: in1=%+v in2=%+v", listIn1, listIn2)
	}
}

// TestInvalidInputsRejectedBeforeDependencyNilCheck ensures invalid arguments,
// out-of-range numeric flags, invalid enums, and conflicting options fail with
// validation errors BEFORE hitting ErrNotImplemented on DefaultDependencies().
func TestInvalidInputsRejectedBeforeDependencyNilCheck(t *testing.T) {
	t.Setenv("FLOWSK_HOME", filepath.Join(t.TempDir(), ".flowsk"))

	cases := [][]string{
		{"question", "ask", "   "},
		{"question", "ask", "Valid?", "--priority", "5"},
		{"question", "ask", "Valid?", "--context", "inline", "--stdin"},
		{"question", "list", "--limit", "0"},
		{"question", "list", "--status", "bogus"},
		{"question", "get", "   "},
		{"question", "update", "FLW-Q1"},
		{"question", "update", "FLW-Q1", "--priority", "9"},
		{"question", "update", "FLW-Q1", "--objective", "O1", "--clear-objective"},
		{"question", "update", "FLW-Q1", "--task", "FLW-1", "--clear-task"},
		{"question", "answer", "FLW-Q1"},
		{"question", "answer", "FLW-Q1", "-a", "yes", "--stdin"},
		{"question", "reopen", "  "},
		{"question", "dismiss", "  "},
		{"question", "delete", "  "},
		{"objective", "create", "Goal", "--priority", "7"},
		{"objective", "list", "--limit", "0"},
		{"objective", "update", "O1"},
		{"objective", "update", "O1", "--status", "nonsense"},
		{"objective", "close", "O1", "--resolution", "bogus"},
		{"task", "create", "Task", "--priority", "-1"},
		{"task", "list", "--limit", "0"},
		{"task", "list", "--done", "--todo"},
		{"task", "update", "FLW-1"},
		{"task", "comment", "FLW-1"},
		{"project", "update", "CORE"},
		{"project", "doc", "CORE", "--bundle", "--clear"},
		{"workspace", "list", "--limit", "0"},
		{"serve", "--db-driver", "mysql"},
		{"serve", "--listen", ""},
		{"ui", "--db-driver", "oracle"},
		{"db", "--db-driver", "mysql", "ping"},
		{"db", "migrate", "down", "--steps", "0"},
		{"db", "ping", "--timeout", "0s"},
		{"audit", "list", "--since", "bad-duration"},
		{"board", "--limit-per-state", "0"},
		{"code"},
		{"code", "-e", "return 1;", "--stdin"},
	}

	for _, args := range cases {
		root := cli.NewRootCommand(cli.DefaultDependencies())
		var stdout, stderr bytes.Buffer
		root.SetOut(&stdout)
		root.SetErr(&stderr)
		root.SetArgs(args)

		err := root.ExecuteContext(context.Background())
		if err == nil {
			t.Fatalf("args %v: expected validation error, got nil", args)
		}
		if errors.Is(err, cli.ErrNotImplemented) {
			t.Fatalf("args %v: hit ErrNotImplemented instead of failing input validation first (err=%v)", args, err)
		}
	}
}
