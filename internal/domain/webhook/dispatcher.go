// File dispatcher.go implements the background outbound webhook delivery worker
// with atomic claim acquisition, bounded concurrency, exponential retry backoff,
// stale-delivering recovery, and delivery history retention pruning.
package webhook

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"
	"time"

	"github.com/google/uuid"
)

const (
	defaultPollInterval    = 1 * time.Second
	defaultBatchLimit      = int32(32)
	defaultMaxConcurrency  = 4
	defaultStaleAfter      = 60 * time.Second
	defaultPruneInterval   = 5 * time.Minute
	defaultPerAttemptWait  = 15 * time.Second
)

// DispatcherConfig tunes background webhook delivery worker timing and bounds.
type DispatcherConfig struct {
	// PollInterval controls how often the dispatcher scans for due pending rows (default 1s).
	PollInterval time.Duration
	// BatchLimit caps due deliveries inspected per DispatchOnce call (default 32).
	BatchLimit int32
	// MaxConcurrency bounds parallel outbound HTTP POST calls (default 4).
	MaxConcurrency int
	// StaleAfter controls recovery age for stuck `delivering` rows (default 60s).
	StaleAfter time.Duration
	// RetentionKeepCount sets max deliveries kept per project during pruning (default 200).
	RetentionKeepCount int32
	// PruneInterval sets how often retention pruning runs inside Start (default 5m).
	PruneInterval time.Duration
	// Now overrides clock reads for deterministic unit tests.
	Now func() time.Time
	// OnError optionally logs non-fatal background dispatch errors.
	OnError func(err error)
}

// Dispatcher delivers queued pending `webhook_deliveries` rows to their target
// HTTP(S) endpoints using the shared per-project security token and HMAC header.
type Dispatcher struct {
	repo   Repository
	poster HTTPPoster
	cfg    DispatcherConfig
	nowFn  func() time.Time
	wakeCh chan struct{}
	runMu  sync.Mutex
}

// NewDispatcher constructs a webhook Dispatcher backed by repo and poster.
func NewDispatcher(repo Repository, poster HTTPPoster, cfg DispatcherConfig) *Dispatcher {
	if cfg.PollInterval <= 0 {
		cfg.PollInterval = defaultPollInterval
	}
	if cfg.BatchLimit <= 0 {
		cfg.BatchLimit = defaultBatchLimit
	}
	if cfg.MaxConcurrency <= 0 {
		cfg.MaxConcurrency = defaultMaxConcurrency
	}
	if cfg.StaleAfter <= 0 {
		cfg.StaleAfter = defaultStaleAfter
	}
	if cfg.RetentionKeepCount <= 0 {
		cfg.RetentionKeepCount = DefaultRetentionKeepCount
	}
	if cfg.PruneInterval <= 0 {
		cfg.PruneInterval = defaultPruneInterval
	}
	nowFn := cfg.Now
	if nowFn == nil {
		nowFn = func() time.Time { return time.Now().UTC() }
	}
	return &Dispatcher{
		repo:   repo,
		poster: poster,
		cfg:    cfg,
		nowFn:  nowFn,
		wakeCh: make(chan struct{}, 32),
	}
}

// Wake notifies Start non-blockingly that fresh deliveries are waiting in the outbox.
func (d *Dispatcher) Wake() {
	if d == nil {
		return
	}
	select {
	case d.wakeCh <- struct{}{}:
	default:
	}
}

// Start runs the background webhook dispatcher loop until ctx is canceled.
func (d *Dispatcher) Start(ctx context.Context) {
	if d == nil || d.repo == nil || d.poster == nil || ctx == nil {
		return
	}
	ticker := time.NewTicker(d.cfg.PollInterval)
	pruneTicker := time.NewTicker(d.cfg.PruneInterval)
	defer ticker.Stop()
	defer pruneTicker.Stop()

	// Immediately drain any due rows left over from a previous run.
	_, _ = d.DispatchOnce(ctx)

	for {
		select {
		case <-ctx.Done():
			return
		case <-d.wakeCh:
			if _, err := d.DispatchOnce(ctx); err != nil && ctx.Err() == nil && d.cfg.OnError != nil {
				d.cfg.OnError(err)
			}
		case <-ticker.C:
			if _, err := d.DispatchOnce(ctx); err != nil && ctx.Err() == nil && d.cfg.OnError != nil {
				d.cfg.OnError(err)
			}
		case <-pruneTicker.C:
			if _, err := d.repo.PruneOldDeliveries(ctx, d.cfg.RetentionKeepCount); err != nil && ctx.Err() == nil && d.cfg.OnError != nil {
				d.cfg.OnError(err)
			}
		}
	}
}

// DispatchOnce recovers stale `delivering` rows, claims due `pending` deliveries
// atomically, and dispatches them concurrently up to MaxConcurrency.
func (d *Dispatcher) DispatchOnce(ctx context.Context) (int, error) {
	if d == nil || d.repo == nil || d.poster == nil {
		return 0, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return 0, err
	}

	d.runMu.Lock()
	defer d.runMu.Unlock()

	now := d.nowFn().UTC()
	_, _ = d.repo.RecoverStaleDelivering(ctx, now.Add(-d.cfg.StaleAfter), now)

	due, err := d.repo.ListDueDeliveries(ctx, now, d.cfg.BatchLimit)
	if err != nil {
		return 0, err
	}
	if len(due) == 0 {
		return 0, nil
	}

	var claimed []Delivery
	for _, row := range due {
		if ctx.Err() != nil {
			break
		}
		ok, cErr := d.repo.ClaimDelivery(ctx, row.ID, now)
		if cErr != nil || !ok {
			continue
		}
		c := row.Clone()
		c.AttemptCount++
		c.Status = DeliveryStatusDelivering
		claimed = append(claimed, c)
	}
	if len(claimed) == 0 {
		return 0, nil
	}

	sem := make(chan struct{}, d.cfg.MaxConcurrency)
	var wg sync.WaitGroup
	for _, item := range claimed {
		if ctx.Err() != nil {
			break
		}
		wg.Add(1)
		sem <- struct{}{}
		go func(del Delivery) {
			defer wg.Done()
			defer func() { <-sem }()
			d.deliverOne(ctx, del)
		}(item)
	}
	wg.Wait()
	return len(claimed), nil
}

func (d *Dispatcher) deliverOne(ctx context.Context, del Delivery) {
	now := d.nowFn().UTC()
	cfg, err := d.repo.GetProjectConfig(ctx, del.WorkspaceID, del.ProjectID)
	if err != nil {
		// Retry if config lookup transiently fails, unless retries are exhausted.
		d.recordFailure(ctx, del, 0, "", "load project webhook token: "+err.Error(), 0, false, now)
		return
	}

	projectKey := extractProjectKeyFromPayload(del.PayloadJSON)
	if projectKey == "" {
		if proj, pErr := d.repo.GetProjectSummary(ctx, del.WorkspaceID, del.ProjectID); pErr == nil {
			projectKey = proj.Key
		}
	}

	body := []byte(del.PayloadJSON)
	headers := BuildHeaders(del.EventType, del.ID.String(), now.Unix(), projectKey, cfg.SigningToken, body)

	attemptCtx, cancel := context.WithTimeout(ctx, defaultPerAttemptWait)
	defer cancel()

	resp, postErr := d.poster.Post(attemptCtx, PostRequest{
		URL:     del.TargetURL,
		Headers: headers,
		Body:    body,
	})
	finishedAt := d.nowFn().UTC()

	if postErr == nil && resp.StatusCode >= 200 && resp.StatusCode < 300 {
		_, _ = d.repo.MarkDeliverySucceeded(ctx, del.WorkspaceID, del.ID, int32(resp.StatusCode), resp.ResponseExcerpt, resp.DurationMS, finishedAt)
		_ = d.repo.UpdateWebhookDeliveryStatus(ctx, del.WorkspaceID, del.WebhookID, "ok", int32(resp.StatusCode), &finishedAt, "", finishedAt)
		return
	}

	retryable := true
	errMsg := ""
	if postErr != nil {
		errMsg = TruncateRunes(postErr.Error(), 512)
	} else {
		errMsg = fmt.Sprintf("listener returned HTTP %d", resp.StatusCode)
		if resp.StatusCode >= 400 && resp.StatusCode < 500 && resp.StatusCode != 408 && resp.StatusCode != 429 {
			retryable = false
		}
	}

	d.recordFailure(ctx, del, int32(resp.StatusCode), resp.ResponseExcerpt, errMsg, resp.DurationMS, !retryable, finishedAt)
}

func (d *Dispatcher) recordFailure(
	ctx context.Context,
	del Delivery,
	httpStatus int32,
	excerpt string,
	errMsg string,
	durationMS int64,
	permanent bool,
	now time.Time,
) {
	if permanent || del.AttemptCount >= del.MaxAttempts {
		finishedAt := now.UTC()
		_, _ = d.repo.MarkDeliveryFailed(ctx, del.WorkspaceID, del.ID, DeliveryStatusFailed, finishedAt, httpStatus, excerpt, errMsg, durationMS, &finishedAt, finishedAt)
		_ = d.repo.UpdateWebhookDeliveryStatus(ctx, del.WorkspaceID, del.WebhookID, "failed", httpStatus, &finishedAt, errMsg, finishedAt)
		return
	}
	backoff := retryBackoff(del.AttemptCount)
	nextAt := now.UTC().Add(backoff)
	_, _ = d.repo.MarkDeliveryFailed(ctx, del.WorkspaceID, del.ID, DeliveryStatusPending, nextAt, httpStatus, excerpt, errMsg, durationMS, nil, now.UTC())
}

func retryBackoff(attemptCount int32) time.Duration {
	switch attemptCount {
	case 1:
		return 5 * time.Second
	case 2:
		return 30 * time.Second
	default:
		return 60 * time.Second
	}
}

func extractProjectKeyFromPayload(raw string) string {
	var env struct {
		Project struct {
			Key string `json:"key"`
		} `json:"project"`
	}
	if err := json.Unmarshal([]byte(raw), &env); err != nil {
		return ""
	}
	return env.Project.Key
}

// Compile-time safety check ensuring uuid package import stays useful across future helpers.
var _ = uuid.Nil
