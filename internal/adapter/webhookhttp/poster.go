// File poster.go implements webhook.HTTPPoster using Go's standard library
// net/http client with bounded timeouts, safe response body reads, and UTF-8
// safe excerpt truncation.
package webhookhttp

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/mindmain/flowsk/internal/domain/webhook"
)

const (
	// DefaultTimeout bounds each outbound webhook HTTP POST request.
	DefaultTimeout = 10 * time.Second

	// maxResponseReadBytes caps body bytes read from a webhook listener response.
	maxResponseReadBytes int64 = 4096

	// maxResponseExcerptRunes caps UTF-8 runes stored in WebhookDelivery.ResponseExcerpt.
	maxResponseExcerptRunes = 512
)

// Poster delivers outbound signed JSON webhook requests over stdlib net/http.
type Poster struct {
	client *http.Client
}

// Compile-time check ensuring *Poster satisfies webhook.HTTPPoster.
var _ webhook.HTTPPoster = (*Poster)(nil)

// NewPoster constructs a webhook HTTPPoster backed by client (or a default
// timeout-bounded *http.Client when client is nil).
func NewPoster(client *http.Client) *Poster {
	if client == nil {
		client = &http.Client{
			Timeout: DefaultTimeout,
		}
	}
	return &Poster{client: client}
}

// Post executes one outbound HTTP POST request carrying req.Headers and req.Body,
// returning a bounded response status, excerpt, and latency in milliseconds.
func (p *Poster) Post(ctx context.Context, req webhook.PostRequest) (webhook.PostResponse, error) {
	if p == nil || p.client == nil {
		return webhook.PostResponse{}, fmt.Errorf("webhookhttp.Poster.Post: client is nil")
	}
	if ctx == nil {
		ctx = context.Background()
	}
	if err := ctx.Err(); err != nil {
		return webhook.PostResponse{}, fmt.Errorf("webhookhttp.Poster.Post: %w", err)
	}

	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, req.URL, bytes.NewReader(req.Body))
	if err != nil {
		return webhook.PostResponse{}, fmt.Errorf("webhookhttp.Poster.Post build request: %w", err)
	}
	for k, v := range req.Headers {
		if strings.TrimSpace(k) == "" {
			continue
		}
		httpReq.Header.Set(k, v)
	}

	start := time.Now()
	resp, err := p.client.Do(httpReq)
	durationMS := time.Since(start).Milliseconds()
	if durationMS < 0 {
		durationMS = 0
	}
	if err != nil {
		return webhook.PostResponse{DurationMS: durationMS}, fmt.Errorf("webhookhttp.Poster.Post send request: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()

	limited := io.LimitReader(resp.Body, maxResponseReadBytes)
	rawBody, readErr := io.ReadAll(limited)
	excerpt := ""
	if len(rawBody) > 0 {
		excerpt = webhook.TruncateRunes(strings.TrimSpace(string(rawBody)), maxResponseExcerptRunes)
	}
	if readErr != nil && excerpt == "" {
		excerpt = webhook.TruncateRunes(readErr.Error(), maxResponseExcerptRunes)
	}

	return webhook.PostResponse{
		StatusCode:      resp.StatusCode,
		ResponseExcerpt: excerpt,
		DurationMS:      durationMS,
	}, nil
}
