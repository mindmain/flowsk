// File poller_test.go verifies optional background polling cadence, error propagation,
// context cancellation behavior, and graceful shutdown for tracker.Poller.

package tracker_test

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/adapter/clickup/clickuptest"
	"github.com/mindmain/flowsk/internal/domain/authctx"
	"github.com/mindmain/flowsk/internal/domain/tracker"
)

func TestTrackerPoller_ManualIdleScheduledExecutionAndGracefulStop(t *testing.T) {
	t.Parallel()
	h := newTrackerTestHarness(t)

	// 1. Default PollIntervalSeconds = 0 -> PollOnce stays idle.
	_, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID:         h.wsID,
		Provider:            tracker.ProviderClickUp,
		APIToken:            clickuptest.DefaultToken,
		APIBaseURL:          h.cuServer.BaseURL(),
		Enabled:             true,
		PollIntervalSeconds: 0,
	})
	if err != nil {
		t.Fatalf("UpsertConnection(0): %v", err)
	}

	binding, err := h.trackerSvc.UpsertProjectBinding(h.ctx, tracker.UpsertProjectBindingInput{
		WorkspaceID:      h.wsID,
		ProjectID:        h.projID,
		Provider:         tracker.ProviderClickUp,
		ExternalListID:   "list-core",
		SyncDirection:    tracker.SyncDirectionPullOnly,
		OnlyAssignedToMe: true,
		Enabled:          true,
	})
	if err != nil {
		t.Fatalf("UpsertProjectBinding: %v", err)
	}

	nowClock := time.Now().UTC()
	var mu sync.Mutex
	var events []tracker.SyncRunSummary

	poller := tracker.NewPoller(h.adapter.TrackerRepository(), h.trackerSvc, tracker.PollerConfig{
		CheckInterval: 20 * time.Millisecond,
		Now:           func() time.Time { return nowClock },
		ResolveActor: func(_ context.Context, wsID uuid.UUID) (authctx.Identity, error) {
			return authctx.Identity{
				WorkspaceID: wsID,
				ActorID:     h.actorID,
				Kind:        authctx.ActorKindHuman,
				Handle:      "operator",
			}, nil
		},
		OnSynced: func(_ uuid.UUID, sum tracker.SyncRunSummary) {
			mu.Lock()
			defer mu.Unlock()
			events = append(events, sum)
		},
		OnError: func(_ uuid.UUID, pollErr error) {
			t.Errorf("unexpected Poller OnError: %v", pollErr)
		},
	})

	runs, err := poller.PollOnce(context.Background())
	if err != nil || len(runs) != 0 {
		t.Fatalf("expected PollOnce idle when PollIntervalSeconds==0, got %+v (err=%v)", runs, err)
	}

	// 2. Enable 60s polling -> first PollOnce runs immediately because LastSyncedAt is nil.
	if _, err := h.trackerSvc.UpsertConnection(h.ctx, tracker.UpsertConnectionInput{
		WorkspaceID:         h.wsID,
		Provider:            tracker.ProviderClickUp,
		APIBaseURL:          h.cuServer.BaseURL(),
		Enabled:             true,
		PollIntervalSeconds: 60,
	}); err != nil {
		t.Fatalf("enable 60s poller: %v", err)
	}

	runs, err = poller.PollOnce(context.Background())
	if err != nil || len(runs) != 1 || runs[0].BindingID != binding.ID || runs[0].Created != 1 {
		t.Fatalf("expected 1 executed poll creating 1 task, got %+v (err=%v)", runs, err)
	}

	// 3. Immediate second PollOnce before 60s elapsed does NOT double-sync.
	runsAgain, err := poller.PollOnce(context.Background())
	if err != nil || len(runsAgain) != 0 {
		t.Fatalf("expected 0 runs before interval elapsed, got %+v (err=%v)", runsAgain, err)
	}

	// 4. Advance clock past 60s -> PollOnce fires again cleanly.
	nowClock = time.Now().UTC().Add(2 * time.Minute)
	runsAfterInterval, err := poller.PollOnce(context.Background())
	if err != nil || len(runsAfterInterval) != 1 {
		t.Fatalf("expected 1 run after 2m interval advance, got %+v (err=%v)", runsAfterInterval, err)
	}

	mu.Lock()
	eventCount := len(events)
	mu.Unlock()
	if eventCount != 2 {
		t.Fatalf("expected 2 OnSynced notifications, got %d", eventCount)
	}

	// 5. Verify Poller.Start exits cleanly upon context cancellation under -race.
	loopCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		poller.Start(loopCtx)
		close(done)
	}()
	time.Sleep(35 * time.Millisecond)
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("Poller.Start did not exit cleanly after context cancellation")
	}
}

type stubPollerRepo struct {
	tracker.Repository
	listPollableErr error
	listBindingsErr error
	conns           []tracker.Connection
	bindings        []tracker.ProjectBinding
}

func (r *stubPollerRepo) ListPollableConnections(_ context.Context) ([]tracker.Connection, error) {
	if r.listPollableErr != nil {
		return nil, r.listPollableErr
	}
	return r.conns, nil
}

func (r *stubPollerRepo) ListEnabledBindingsByConnection(_ context.Context, _, _ uuid.UUID) ([]tracker.ProjectBinding, error) {
	if r.listBindingsErr != nil {
		return nil, r.listBindingsErr
	}
	return r.bindings, nil
}

type stubPollerSvc struct {
	tracker.Service
	triggerErr error
}

func (s *stubPollerSvc) TriggerSync(_ context.Context, _ tracker.TriggerSyncInput) (tracker.TriggerSyncResult, error) {
	if s.triggerErr != nil {
		return tracker.TriggerSyncResult{}, s.triggerErr
	}
	return tracker.TriggerSyncResult{}, nil
}

func TestTrackerPoller_StartReportsPollErrorsAndContextCancel(t *testing.T) {
	t.Parallel()

	wsID := uuid.New()
	connID := uuid.New()
	bindingID := uuid.New()

	// 1. Start(ctx) forwards non-context PollOnce errors to OnError(uuid.Nil, err).
	pollErr := errors.New("db unavailable")
	var mu sync.Mutex
	var gotErrors []struct {
		ws  uuid.UUID
		err error
	}
	p1 := tracker.NewPoller(&stubPollerRepo{listPollableErr: pollErr}, &stubPollerSvc{}, tracker.PollerConfig{
		CheckInterval: 10 * time.Millisecond,
		OnError: func(id uuid.UUID, err error) {
			mu.Lock()
			gotErrors = append(gotErrors, struct {
				ws  uuid.UUID
				err error
			}{ws: id, err: err})
			mu.Unlock()
		},
	})

	ctx1, cancel1 := context.WithCancel(context.Background())
	done1 := make(chan struct{})
	go func() {
		p1.Start(ctx1)
		close(done1)
	}()
	deadline := time.After(2 * time.Second)
	for {
		mu.Lock()
		n := len(gotErrors)
		mu.Unlock()
		if n > 0 {
			break
		}
		select {
		case <-deadline:
			cancel1()
			<-done1
			t.Fatal("expected Start(ctx) to invoke OnError on PollOnce failure")
		default:
			time.Sleep(5 * time.Millisecond)
		}
	}
	cancel1()
	<-done1

	mu.Lock()
	firstErr := gotErrors[0]
	mu.Unlock()
	if firstErr.ws != uuid.Nil || !errors.Is(firstErr.err, pollErr) {
		t.Fatalf("expected OnError(uuid.Nil, pollErr), got (%s, %v)", firstErr.ws, firstErr.err)
	}

	// 2. When ctx is NOT cancelled, inner wrapped context.Canceled errors still hit OnError instead of returning nil.
	innerCancelErr := errors.Join(errors.New("downstream cancelled"), context.Canceled)
	conn := tracker.Connection{
		ID:                  connID,
		WorkspaceID:         wsID,
		Provider:            tracker.ProviderClickUp,
		APIToken:            "pk_test_12345678",
		Enabled:             true,
		PollIntervalSeconds: 60,
	}
	binding := tracker.ProjectBinding{
		ID:          bindingID,
		WorkspaceID: wsID,
		Enabled:     true,
	}

	for _, tc := range []struct {
		name string
		repo *stubPollerRepo
		svc  *stubPollerSvc
		cfg  tracker.PollerConfig
	}{
		{
			name: "ListEnabledBindingsByConnection",
			repo: &stubPollerRepo{conns: []tracker.Connection{conn}, listBindingsErr: innerCancelErr},
			svc:  &stubPollerSvc{},
		},
		{
			name: "ResolveActor",
			repo: &stubPollerRepo{conns: []tracker.Connection{conn}, bindings: []tracker.ProjectBinding{binding}},
			svc:  &stubPollerSvc{},
			cfg: tracker.PollerConfig{
				ResolveActor: func(_ context.Context, _ uuid.UUID) (authctx.Identity, error) {
					return authctx.Identity{}, innerCancelErr
				},
			},
		},
		{
			name: "TriggerSync",
			repo: &stubPollerRepo{conns: []tracker.Connection{conn}, bindings: []tracker.ProjectBinding{binding}},
			svc:  &stubPollerSvc{triggerErr: innerCancelErr},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			reported := 0
			cfg := tc.cfg
			cfg.OnError = func(id uuid.UUID, err error) {
				if id == wsID && errors.Is(err, innerCancelErr) {
					reported++
				}
			}
			p := tracker.NewPoller(tc.repo, tc.svc, cfg)
			if _, err := p.PollOnce(context.Background()); err != nil {
				t.Fatalf("PollOnce unexpected return err: %v", err)
			}
			if reported != 1 {
				t.Fatalf("expected 1 OnError report when ctx.Err()==nil, got %d", reported)
			}
		})
	}
}
