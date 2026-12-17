// File board_watch_test.go verifies live terminal dashboard behavior for
// `flowsk board --watch` (`--interval` validation, offscreen ANSI redraws,
// periodic refresh picking up new tasks, goal progress, and ticking lease
// timers, immediate resize redraws, and graceful Ctrl-C / context exit).
package cli

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type watchTestSignal string

func (s watchTestSignal) String() string { return string(s) }
func (s watchTestSignal) Signal()        {}

type syncFrameRecorder struct {
	mu     sync.Mutex
	frames []string
	buf    bytes.Buffer
	notify chan struct{}
}

func newSyncFrameRecorder() *syncFrameRecorder {
	return &syncFrameRecorder{
		notify: make(chan struct{}, 32),
	}
}

func (r *syncFrameRecorder) Write(p []byte) (int, error) {
	r.mu.Lock()
	r.frames = append(r.frames, string(p))
	_, _ = r.buf.Write(p)
	r.mu.Unlock()
	select {
	case r.notify <- struct{}{}:
	default:
	}
	return len(p), nil
}

func (r *syncFrameRecorder) FrameCount() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.frames)
}

func (r *syncFrameRecorder) FrameAt(idx int) string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.frames[idx]
}

func (r *syncFrameRecorder) String() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.buf.String()
}

type watchMockProjectClient struct {
	ProjectClient
	deps *watchMockDeps
}

func (c watchMockProjectClient) ListProjects(context.Context, ListProjectsInput) (ProjectListResult, error) {
	c.deps.mu.Lock()
	defer c.deps.mu.Unlock()
	if c.deps.fetchErr != nil {
		return ProjectListResult{}, c.deps.fetchErr
	}
	return ProjectListResult{Items: []ProjectView{c.deps.project}}, nil
}

func (c watchMockProjectClient) GetProject(context.Context, string, string) (ProjectView, error) {
	c.deps.mu.Lock()
	defer c.deps.mu.Unlock()
	if c.deps.fetchErr != nil {
		return ProjectView{}, c.deps.fetchErr
	}
	return c.deps.project, nil
}

func (c watchMockProjectClient) ListProjectBindings(context.Context, ListProjectBindingsInput) ([]ProjectBindingView, error) {
	return nil, nil
}

func (c watchMockProjectClient) ListStates(context.Context, string, string) ([]WorkflowStateView, error) {
	c.deps.mu.Lock()
	defer c.deps.mu.Unlock()
	return append([]WorkflowStateView(nil), c.deps.states...), nil
}

type watchMockObjectiveClient struct {
	ObjectiveClient
	deps *watchMockDeps
}

func (c watchMockObjectiveClient) ListObjectives(context.Context, ListObjectivesInput) (ObjectiveListResult, error) {
	c.deps.mu.Lock()
	defer c.deps.mu.Unlock()
	return ObjectiveListResult{Items: append([]ObjectiveView(nil), c.deps.objectives...)}, nil
}

type watchMockTaskClient struct {
	TaskClient
	deps *watchMockDeps
}

func (c watchMockTaskClient) ListTasks(context.Context, ListTasksInput) (TaskListResult, error) {
	c.deps.mu.Lock()
	defer c.deps.mu.Unlock()
	if c.deps.fetchErr != nil {
		return TaskListResult{}, c.deps.fetchErr
	}
	return TaskListResult{Items: append([]TaskSummaryView(nil), c.deps.tasks...)}, nil
}

func (c watchMockTaskClient) InspectOrphans(context.Context, string) (OrphanReportView, error) {
	return OrphanReportView{}, nil
}

type watchMockDeps struct {
	mu sync.Mutex

	project    ProjectView
	states     []WorkflowStateView
	objectives []ObjectiveView
	tasks      []TaskSummaryView
	fetchErr   error
}

func newWatchMockDeps(baseNow time.Time) *watchMockDeps {
	exp := baseNow.Add(28*time.Minute + 14*time.Second)
	return &watchMockDeps{
		project: ProjectView{
			ID:          "proj-core",
			WorkspaceID: "ws-default",
			Slug:        "core",
			Key:         "CORE",
			Name:        "Core Engine",
			Status:      "active",
		},
		states: []WorkflowStateView{
			{ID: "st-todo", ProjectID: "proj-core", Name: "Todo", Category: "todo", Position: 10},
			{ID: "st-prog", ProjectID: "proj-core", Name: "In Progress", Category: "in_progress", Position: 20},
			{ID: "st-done", ProjectID: "proj-core", Name: "Done", Category: "done", Position: 30},
		},
		objectives: []ObjectiveView{
			{
				ID:             "obj-1",
				WorkspaceID:    "ws-default",
				ProjectID:      "proj-core",
				Key:            "CORE-O1",
				Kind:           "goal",
				Title:          "Ship Live Dashboard",
				Status:         "active",
				Priority:       1,
				CompletedTasks: 0,
				TotalTasks:     2,
			},
		},
		tasks: []TaskSummaryView{
			{
				ID:             "tsk-1",
				Key:            "CORE-1",
				Title:          "Render ANSI board frames",
				State:          "In Progress",
				Category:       "in_progress",
				Priority:       1,
				ObjectiveKey:   "CORE-O1",
				Holder:         "claude-dev",
				LeaseExpiresAt: &exp,
			},
			{
				ID:           "tsk-2",
				Key:          "CORE-2",
				Title:        "Wire SIGWINCH handler",
				State:        "Todo",
				Category:     "todo",
				Priority:     2,
				ObjectiveKey: "CORE-O1",
			},
		},
	}
}

func (m *watchMockDeps) ServerRunner() ServerRunner           { return nil }
func (m *watchMockDeps) MCPRunner() MCPRunner                 { return nil }
func (m *watchMockDeps) WorkspaceClient() WorkspaceClient     { return nil }
func (m *watchMockDeps) ProjectClient() ProjectClient         { return watchMockProjectClient{deps: m} }
func (m *watchMockDeps) LocalPathRegistry() LocalPathRegistry { return nil }
func (m *watchMockDeps) ObjectiveClient() ObjectiveClient {
	return watchMockObjectiveClient{deps: m}
}
func (m *watchMockDeps) TaskClient() TaskClient           { return watchMockTaskClient{deps: m} }
func (m *watchMockDeps) QuestionClient() QuestionClient   { return nil }
func (m *watchMockDeps) LanguageClient() LanguageClient   { return nil }
func (m *watchMockDeps) AuditClient() AuditClient         { return nil }
func (m *watchMockDeps) DatabaseAdmin() DatabaseAdmin     { return nil }
func (m *watchMockDeps) OutputFormatter() OutputFormatter { return nil }

func waitForFrame(t *testing.T, ch <-chan int, want int) {
	t.Helper()
	timeout := time.NewTimer(3 * time.Second)
	defer timeout.Stop()
	for {
		select {
		case got := <-ch:
			if got >= want {
				return
			}
		case <-timeout.C:
			t.Fatalf("timed out waiting for watch frame %d", want)
		}
	}
}

func TestFormatLeaseRemainingAndCompactTaskLine(t *testing.T) {
	now := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)

	if got := formatLeaseRemaining(nil, now); got != "" {
		t.Fatalf("expected empty string for nil expiry, got %q", got)
	}
	zero := time.Time{}
	if got := formatLeaseRemaining(&zero, now); got != "" {
		t.Fatalf("expected empty string for zero expiry, got %q", got)
	}

	exp28m := now.Add(28*time.Minute + 14*time.Second)
	if got := formatLeaseRemaining(&exp28m, now); got != "28m14s" {
		t.Fatalf("expected 28m14s, got %q", got)
	}
	exp45s := now.Add(45 * time.Second)
	if got := formatLeaseRemaining(&exp45s, now); got != "45s" {
		t.Fatalf("expected 45s, got %q", got)
	}
	expSubSec := now.Add(400 * time.Millisecond)
	if got := formatLeaseRemaining(&expSubSec, now); got != "1s" {
		t.Fatalf("expected 1s for sub-second positive duration, got %q", got)
	}
	expPast := now.Add(-5 * time.Second)
	if got := formatLeaseRemaining(&expPast, now); got != "expired" {
		t.Fatalf("expected expired, got %q", got)
	}

	// Nil LeaseExpiresAt MUST stay identical to existing `@<holder>` format.
	withoutExpiry := TaskSummaryView{
		Key:      "CORE-1",
		Priority: 1,
		State:    "In Progress",
		Title:    "Legacy claim",
		Holder:   "claude-dev",
	}
	if got := compactTaskLineAt(withoutExpiry, now); got != "CORE-1 [P1|In Progress] Legacy claim @claude-dev" {
		t.Fatalf("unexpected compact line without lease expiry: %q", got)
	}

	// Non-nil LeaseExpiresAt appends `(<remaining>)` after `@<holder>`.
	withExpiry := withoutExpiry
	withExpiry.LeaseExpiresAt = &exp28m
	if got := compactTaskLineAt(withExpiry, now); got != "CORE-1 [P1|In Progress] Legacy claim @claude-dev(28m14s)" {
		t.Fatalf("unexpected compact line with lease expiry: %q", got)
	}

	// JSON serialization includes lease_expires_at only when present.
	rawWithout, err := json.Marshal(withoutExpiry)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(rawWithout), "lease_expires_at") {
		t.Fatalf("expected lease_expires_at omitted when nil, got %s", rawWithout)
	}
	rawWith, err := json.Marshal(withExpiry)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(rawWith), "lease_expires_at") {
		t.Fatalf("expected lease_expires_at serialized when set, got %s", rawWith)
	}
}

func TestBoardWatchInitialRedrawPeriodicRefreshAndCtrlC(t *testing.T) {
	baseNow := time.Date(2026, 12, 16, 10, 0, 0, 0, time.UTC)
	deps := newWatchMockDeps(baseNow)

	var clockMu sync.Mutex
	curNow := baseNow
	nowFn := func() time.Time {
		clockMu.Lock()
		defer clockMu.Unlock()
		return curNow
	}

	tickCh := make(chan time.Time, 4)
	resizeCh := make(chan os.Signal, 4)
	sigIntCh := make(chan os.Signal, 1)
	frameCh := make(chan int, 16)
	rec := newSyncFrameRecorder()

	h := &boardHandler{
		opts:       &GlobalOptions{Workspace: "default", Project: "CORE", Format: FormatAuto},
		projects:   deps.ProjectClient(),
		objectives: deps.ObjectiveClient(),
		tasks:      deps.TaskClient(),
	}
	cfg := boardFetchConfig{maxTasksPerCol: 15}

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.runBoardWatch(context.Background(), rec, cfg, boardWatchOptions{
			interval: 2 * time.Second,
			now:      nowFn,
			resizeCh: resizeCh,
			tickCh:   tickCh,
			sigIntCh: sigIntCh,
			sizeFn:   func(io.Writer) (int, int) { return 120, 40 },
			afterFrame: func(frame int) {
				frameCh <- frame
			},
		})
	}()

	// 1. Initial ANSI clear/home redraw with active lease countdown and goal progress.
	waitForFrame(t, frameCh, 1)
	frame1 := rec.FrameAt(0)
	if !strings.HasPrefix(frame1, ansiClearAndHome) {
		t.Fatalf("expected frame 1 to start with ANSI clear+home %q, got %q", ansiClearAndHome, frame1[:min(len(frame1), 24)])
	}
	for _, want := range []string{
		"FLOWSK WATCH",
		"10:00:00",
		"every 2s",
		"120x40",
		"Ctrl-C to exit",
		"CORE",
		"CORE-O1",
		"0/2 (0%)",
		"CORE-1",
		"@claude-dev(28m14s)",
	} {
		if !strings.Contains(frame1, want) {
			t.Fatalf("expected %q in frame 1, got:\n%s", want, frame1)
		}
	}

	// 2. Mutate backend state + advance clock by 5s, then trigger periodic tick.
	clockMu.Lock()
	curNow = baseNow.Add(5 * time.Second)
	clockMu.Unlock()

	deps.mu.Lock()
	deps.objectives[0].CompletedTasks = 1
	deps.objectives[0].TotalTasks = 3
	deps.tasks[1].State = "Done"
	deps.tasks[1].Category = "done"
	deps.tasks = append(deps.tasks, TaskSummaryView{
		ID:           "tsk-3",
		Key:          "CORE-3",
		Title:        "Live Added Task",
		State:        "Todo",
		Category:     "todo",
		Priority:     1,
		ObjectiveKey: "CORE-O1",
	})
	deps.mu.Unlock()

	tickCh <- baseNow.Add(5 * time.Second)
	waitForFrame(t, frameCh, 2)
	frame2 := rec.FrameAt(1)
	if !strings.HasPrefix(frame2, ansiClearAndHome) {
		t.Fatalf("expected frame 2 to start with ANSI clear+home, got %q", frame2[:min(len(frame2), 24)])
	}
	for _, want := range []string{
		"10:00:05",
		"1/3 (33%)",
		"CORE-3",
		"Live Added Task",
		"@claude-dev(28m9s)",
	} {
		if !strings.Contains(frame2, want) {
			t.Fatalf("expected %q in frame 2 after tick refresh, got:\n%s", want, frame2)
		}
	}

	// 3. Ctrl-C (os.Interrupt) exits cleanly with nil error.
	sigIntCh <- os.Interrupt
	if err := <-errCh; err != nil {
		t.Fatalf("expected nil exit on Ctrl-C, got: %v", err)
	}
	if rec.FrameCount() != 2 {
		t.Fatalf("expected exactly 2 frames written (1 write per frame), got %d", rec.FrameCount())
	}
}

func TestBoardWatchImmediateResizeRedrawAndTransientErrorRecovery(t *testing.T) {
	baseNow := time.Date(2026, 12, 16, 11, 0, 0, 0, time.UTC)
	deps := newWatchMockDeps(baseNow)

	var width atomic.Int32
	var height atomic.Int32
	width.Store(120)
	height.Store(40)

	tickCh := make(chan time.Time, 4)
	resizeCh := make(chan os.Signal, 4)
	sigIntCh := make(chan os.Signal, 1)
	frameCh := make(chan int, 16)
	rec := newSyncFrameRecorder()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	h := &boardHandler{
		opts:       &GlobalOptions{Workspace: "default", Project: "CORE", Format: FormatHuman},
		projects:   deps.ProjectClient(),
		objectives: deps.ObjectiveClient(),
		tasks:      deps.TaskClient(),
	}
	cfg := boardFetchConfig{maxTasksPerCol: 15}

	errCh := make(chan error, 1)
	go func() {
		errCh <- h.runBoardWatch(ctx, rec, cfg, boardWatchOptions{
			interval: 2 * time.Second,
			now:      func() time.Time { return baseNow },
			resizeCh: resizeCh,
			tickCh:   tickCh,
			sigIntCh: sigIntCh,
			sizeFn:   func(io.Writer) (int, int) { return int(width.Load()), int(height.Load()) },
			afterFrame: func(frame int) {
				frameCh <- frame
			},
		})
	}()

	waitForFrame(t, frameCh, 1)
	if !strings.Contains(rec.FrameAt(0), "120x40") {
		t.Fatalf("expected initial dimensions 120x40 in frame 1, got:\n%s", rec.FrameAt(0))
	}

	// Resize terminal dimensions and fire resize signal without advancing ticker.
	width.Store(80)
	height.Store(24)
	resizeCh <- watchTestSignal("SIGWINCH")

	waitForFrame(t, frameCh, 2)
	frame2 := rec.FrameAt(1)
	if !strings.HasPrefix(frame2, ansiClearAndHome) || !strings.Contains(frame2, "80x24") {
		t.Fatalf("expected immediate ANSI redraw with 80x24 on resize, got:\n%s", frame2)
	}

	// Simulate transient backend error on tick, then recovery on subsequent tick.
	deps.mu.Lock()
	deps.fetchErr = errors.New("temporary database busy")
	deps.mu.Unlock()
	tickCh <- baseNow.Add(2 * time.Second)
	waitForFrame(t, frameCh, 3)
	frame3 := rec.FrameAt(2)
	if !strings.Contains(frame3, "temporary database busy") || !strings.Contains(frame3, "CORE-1") {
		t.Fatalf("expected transient warning alongside last known board in frame 3, got:\n%s", frame3)
	}

	deps.mu.Lock()
	deps.fetchErr = nil
	deps.mu.Unlock()
	tickCh <- baseNow.Add(4 * time.Second)
	waitForFrame(t, frameCh, 4)
	if strings.Contains(rec.FrameAt(3), "temporary database busy") {
		t.Fatalf("expected error banner cleared after recovery, got:\n%s", rec.FrameAt(3))
	}

	// Context cancellation terminates cleanly with nil error.
	cancel()
	if err := <-errCh; err != nil {
		t.Fatalf("expected nil exit on context cancellation, got: %v", err)
	}
}

func TestBoardWatchIntervalValidationAndCobraCommand(t *testing.T) {
	baseNow := time.Date(2026, 12, 16, 12, 0, 0, 0, time.UTC)
	deps := newWatchMockDeps(baseNow)

	// 1. Reject --interval < 250ms when --watch is enabled.
	root := NewRootCommand(deps)
	var out bytes.Buffer
	root.SetOut(&out)
	root.SetErr(&out)
	root.SetArgs([]string{"board", "--watch", "--interval", "100ms"})
	err := root.ExecuteContext(context.Background())
	if err == nil || !strings.Contains(err.Error(), "250ms") {
		t.Fatalf("expected --interval < 250ms validation error, got err=%v out=%q", err, out.String())
	}

	// 2. End-to-end Cobra `status -w --all --interval 250ms` renders global overview
	// and exits cleanly with nil on context cancellation.
	rec := newSyncFrameRecorder()
	watchRoot := NewRootCommand(deps)
	watchRoot.SetOut(rec)
	watchRoot.SetErr(io.Discard)
	watchRoot.SetArgs([]string{"status", "-w", "--all", "--interval", "250ms"})

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	doneCh := make(chan error, 1)
	go func() {
		doneCh <- watchRoot.ExecuteContext(ctx)
	}()

	waitTimer := time.NewTimer(3 * time.Second)
	defer waitTimer.Stop()
	select {
	case <-rec.notify:
	case err := <-doneCh:
		t.Fatalf("watch command exited prematurely before rendering frame: err=%v out=%q", err, rec.String())
	case <-waitTimer.C:
		t.Fatal("timed out waiting for Cobra status --watch initial frame")
	}

	cancel()
	if execErr := <-doneCh; execErr != nil {
		t.Fatalf("expected nil error on canceled status --watch, got: %v", execErr)
	}

	rendered := rec.String()
	for _, want := range []string{ansiClearAndHome, "FLOWSK WATCH", "FLOWSK STATUS", "CORE", "Core Engine"} {
		if !strings.Contains(rendered, want) {
			t.Fatalf("expected %q in Cobra status --watch output, got:\n%s", want, rendered)
		}
	}

	// 3. Environment fallback for terminal dimensions.
	t.Setenv("COLUMNS", "96")
	t.Setenv("LINES", "32")
	w, h := detectTerminalSizeFromEnv()
	if w != 96 || h != 32 {
		t.Fatalf("expected 96x32 from env, got %dx%d", w, h)
	}
	t.Setenv("COLUMNS", "invalid")
	t.Setenv("LINES", fmt.Sprintf("%d", -5))
	w, h = detectTerminalSizeFromEnv()
	if w != defaultTermWidth || h != defaultTermHeight {
		t.Fatalf("expected default %dx%d for invalid env, got %dx%d", defaultTermWidth, defaultTermHeight, w, h)
	}
}
