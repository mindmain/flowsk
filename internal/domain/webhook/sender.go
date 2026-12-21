// File sender.go defines the transport-agnostic HTTPPoster port used by
// TestWebhook and Dispatcher to deliver signed outbound POST payloads without
// coupling internal/domain/webhook to net/http.
package webhook

import "context"

// PostRequest describes a single outbound HTTP POST webhook invocation.
type PostRequest struct {
	// URL is the validated http:// or https:// listener endpoint.
	URL string

	// Headers carries canonical X-Flowsk-* and standard Content-Type/User-Agent headers.
	Headers map[string]string

	// Body is the raw serialized UTF-8 JSON payload signed by X-Flowsk-Signature-256.
	Body []byte
}

// PostResponse captures the bounded HTTP outcome returned by an HTTPPoster.
type PostResponse struct {
	// StatusCode is the HTTP status code received from the listener.
	StatusCode int

	// ResponseExcerpt holds a bounded UTF-8 safe excerpt of the response body.
	ResponseExcerpt string

	// DurationMS records elapsed request round-trip latency in milliseconds.
	DurationMS int64
}

// HTTPPoster executes outbound HTTP POST webhook calls against listener endpoints.
type HTTPPoster interface {
	// Post sends req and returns the bounded response metadata or a transport error.
	Post(ctx context.Context, req PostRequest) (PostResponse, error)
}
