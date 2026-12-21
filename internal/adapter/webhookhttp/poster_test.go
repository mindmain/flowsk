// File poster_test.go verifies outbound webhook HTTP POST delivery, header
// forwarding, UTF-8 safe response truncation, and context cancellation handling.
package webhookhttp_test

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/mindmain/flowsk/internal/adapter/webhookhttp"
	"github.com/mindmain/flowsk/internal/domain/webhook"
)

func TestPoster_SendsHeadersBodyAndTruncatesResponse(t *testing.T) {
	var (
		gotMethod string
		gotToken  string
		gotSig    string
		gotEvent  string
		gotBody   string
	)
	largeResp := strings.Repeat("à", 700)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotMethod = r.Method
		gotToken = r.Header.Get("X-Flowsk-Token")
		gotSig = r.Header.Get("X-Flowsk-Signature-256")
		gotEvent = r.Header.Get("X-Flowsk-Event")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)
		w.WriteHeader(http.StatusAccepted)
		_, _ = w.Write([]byte(largeResp))
	}))
	defer srv.Close()

	body := []byte(`{"event":"webhook.test"}`)
	headers := webhook.BuildHeaders("webhook.test", "del-1", 1700000000, "FLW", "flw_whsec_test", body)
	poster := webhookhttp.NewPoster(nil)

	resp, err := poster.Post(context.Background(), webhook.PostRequest{
		URL:     srv.URL,
		Headers: headers,
		Body:    body,
	})
	if err != nil {
		t.Fatalf("Post failed: %v", err)
	}
	if gotMethod != http.MethodPost {
		t.Fatalf("expected POST, got %q", gotMethod)
	}
	if gotToken != "flw_whsec_test" || gotEvent != "webhook.test" || gotSig != webhook.SignPayload("flw_whsec_test", body) {
		t.Fatalf("unexpected headers: token=%q event=%q sig=%q", gotToken, gotEvent, gotSig)
	}
	if gotBody != string(body) {
		t.Fatalf("expected body %q, got %q", string(body), gotBody)
	}
	if resp.StatusCode != http.StatusAccepted {
		t.Fatalf("expected 202, got %d", resp.StatusCode)
	}
	if len([]rune(resp.ResponseExcerpt)) != 512 {
		t.Fatalf("expected 512 runes excerpt, got %d", len([]rune(resp.ResponseExcerpt)))
	}
}

func TestPoster_RespectsContextCancellation(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		select {
		case <-time.After(2 * time.Second):
			w.WriteHeader(http.StatusOK)
		case <-r.Context().Done():
		}
	}))
	defer srv.Close()

	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Millisecond)
	defer cancel()

	poster := webhookhttp.NewPoster(nil)
	if _, err := poster.Post(ctx, webhook.PostRequest{
		URL:  srv.URL,
		Body: []byte(`{}`),
	}); err == nil {
		t.Fatal("expected timeout error on canceled context")
	}
}
