package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"sync/atomic"
	"testing"
	"time"
)

func TestAThrottledStreamIsSentAgainAfterTheWaitItWasGiven(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			w.Header().Set("Retry-After", "1")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = io.WriteString(w, `{"error":{"message":"rate limited"}}`)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	var waits []time.Duration
	c, err := NewClient(Provider{BaseURL: srv.URL, Model: "m", OnRetry: func(wait time.Duration, _ error) { waits = append(waits, wait) }})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.(StreamingClient).CompleteStream(context.Background(), CompletionRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatalf("a throttled stream ended the call: %v", err)
	}
	if resp.Text != "ok" || calls.Load() != 2 {
		t.Fatalf("content %q after %d calls", resp.Text, calls.Load())
	}
	if len(waits) != 1 || waits[0] != time.Second {
		t.Fatalf("waits %v, want the provider's 1s", waits)
	}
}

func TestAStreamThatStartedIsNeverSentAgain(t *testing.T) {
	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.Header().Set("Content-Length", "1000")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"half\"}}]}\n\n")
	}))
	defer srv.Close()

	c, err := NewClient(Provider{BaseURL: srv.URL, Model: "m"})
	if err != nil {
		t.Fatal(err)
	}
	var seen string
	_, _ = c.(StreamingClient).CompleteStream(context.Background(), CompletionRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(d string) { seen += d })
	if calls.Load() != 1 || seen != "half" {
		t.Fatalf("%d calls, text seen %q", calls.Load(), seen)
	}
}
