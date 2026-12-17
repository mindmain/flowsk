// File poller.go implements the optional background synchronization scheduler for external trackers.

package tracker

import (
	"context"
	"errors"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/mindmain/flowsk/internal/domain/authctx"
)

const defaultPollerCheckInterval = 30 * time.Second

// PollerConfig configures the optional background synchronization scheduler for external trackers.
type PollerConfig struct {
	// CheckInterval sets how often PollOnce scans pollable connections (defaults to 30s).
	CheckInterval time.Duration

	// Now overrides time.Now for deterministic polling schedule unit tests.
	Now func() time.Time

	// ResolveActor resolves a persisted workspace identity used when running scheduled syncs
	// so task creation and audit entries satisfy foreign key and ownership invariants.
	ResolveActor func(ctx context.Context, workspaceID uuid.UUID) (authctx.Identity, error)

	// OnSynced is invoked cleanly after a scheduled binding sync completes (with workspaceID and summary)
	// so runtime servers can emit real-time SSE workspace notifications.
	OnSynced func(workspaceID uuid.UUID, summary SyncRunSummary)

	// OnError optionally receives non-fatal background poll errors for logging or metrics.
	OnError func(workspaceID uuid.UUID, err error)
}

// Poller executes optional scheduled background synchronizations across workspaces whose
// tracker connections specify `Enabled == true` and `PollIntervalSeconds >= 60`.
// When `PollIntervalSeconds == 0` (the default), connections remain strictly manual and idle.
type Poller struct {
	repo  Repository
	svc   Service
	cfg   PollerConfig
	tick  time.Duration
	nowFn func() time.Time
	runMu sync.Mutex
}

// NewPoller constructs a background external tracker scheduler backed by repo and svc.
func NewPoller(repo Repository, svc Service, cfg PollerConfig) *Poller {
	tick := cfg.CheckInterval
	if tick <= 0 {
		tick = defaultPollerCheckInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Poller{
		repo:  repo,
		svc:   svc,
		cfg:   cfg,
		tick:  tick,
		nowFn: nowFn,
	}
}

// Start runs the background polling loop until ctx is cancelled, returning cleanly once
// any active PollOnce pass exits.
func (p *Poller) Start(ctx context.Context) {
	if p == nil || p.repo == nil || p.svc == nil || ctx == nil {
		return
	}
	ticker := time.NewTicker(p.tick)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			if _, pErr := p.PollOnce(ctx); pErr != nil && ctx.Err() == nil && p.cfg.OnError != nil {
				p.cfg.OnError(uuid.Nil, pErr)
			}
		}
	}
}

// PollOnce scans all active pollable connections (`enabled == true && poll_interval_seconds >= 60`)
// and runs `TriggerSync` for each enabled binding whose cadence elapsed since `last_synced_at`.
// Returns the list of SyncRunSummary results executed during this pass.
func (p *Poller) PollOnce(ctx context.Context) ([]SyncRunSummary, error) {
	if p == nil || p.repo == nil || p.svc == nil {
		return nil, nil
	}
	if ctx == nil {
		return nil, errors.New("tracker.Poller.PollOnce: context must not be nil")
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	// Ensure PollOnce itself never overlaps two passes on the same Poller instance.
	p.runMu.Lock()
	defer p.runMu.Unlock()

	conns, err := p.repo.ListPollableConnections(ctx)
	if err != nil {
		return nil, err
	}
	now := p.nowFn().UTC()
	var executed []SyncRunSummary

	for _, conn := range conns {
		if err := ctx.Err(); err != nil {
			return executed, err
		}
		if !conn.Enabled || conn.PollIntervalSeconds < 60 || strings.TrimSpace(conn.APIToken) == "" {
			continue
		}

		interval := time.Duration(conn.PollIntervalSeconds) * time.Second
		bindings, bErr := p.repo.ListEnabledBindingsByConnection(ctx, conn.WorkspaceID, conn.ID)
		if bErr != nil {
			if ctx.Err() != nil {
				return executed, ctx.Err()
			}
			if p.cfg.OnError != nil {
				p.cfg.OnError(conn.WorkspaceID, bErr)
			}
			continue
		}
		if len(bindings) == 0 {
			continue
		}

		var due []ProjectBinding
		for _, b := range bindings {
			if !b.Enabled {
				continue
			}
			if b.LastSyncedAt != nil && now.Sub(b.LastSyncedAt.UTC()) < interval {
				continue
			}
			due = append(due, b)
		}
		if len(due) == 0 {
			continue
		}

		callerCtx := ctx
		if p.cfg.ResolveActor != nil {
			id, aErr := p.cfg.ResolveActor(ctx, conn.WorkspaceID)
			if aErr != nil {
				if ctx.Err() != nil {
					return executed, ctx.Err()
				}
				if p.cfg.OnError != nil {
					p.cfg.OnError(conn.WorkspaceID, aErr)
				}
				continue
			}
			callerCtx = authctx.WithIdentity(ctx, id)
		}

		for _, b := range due {
			if err := ctx.Err(); err != nil {
				return executed, err
			}
			res, sErr := p.svc.TriggerSync(callerCtx, TriggerSyncInput{
				WorkspaceID: conn.WorkspaceID,
				Provider:    conn.Provider,
				BindingID:   &b.ID,
			})
			if sErr != nil {
				if ctx.Err() != nil {
					return executed, ctx.Err()
				}
				if p.cfg.OnError != nil {
					p.cfg.OnError(conn.WorkspaceID, sErr)
				}
				continue
			}
			executed = append(executed, res.Summary)
			if p.cfg.OnSynced != nil {
				p.cfg.OnSynced(conn.WorkspaceID, res.Summary)
			}
		}
	}

	return executed, nil
}
