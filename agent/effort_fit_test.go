package agent

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const refusedMedium = `{"object":"error","message":"reasoning_effort 'medium' is not supported for this model; supported values: ['low', 'high', 'max']","type":"invalid_request_invalid_args"}`

func TestAnEffortTheModelRefusesIsSentAgainAsTheClosestItTakes(t *testing.T) {
	var mu sync.Mutex
	var sent []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		mu.Lock()
		sent = append(sent, string(body))
		first := len(sent) == 1
		mu.Unlock()
		if first {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = io.WriteString(w, refusedMedium)
			return
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = io.WriteString(w, "data: {\"choices\":[{\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n")
	}))
	defer srv.Close()

	c, err := NewClient(Provider{BaseURL: srv.URL, Model: "zai-glm-5-3", ReasoningEffort: "medium"})
	if err != nil {
		t.Fatal(err)
	}
	resp, err := c.(StreamingClient).CompleteStream(context.Background(), CompletionRequest{Messages: []Message{{Role: RoleUser, Content: "hi"}}}, func(string) {})
	if err != nil {
		t.Fatalf("a refused effort ended the call: %v", err)
	}
	if resp.Text != "ok" || len(sent) != 2 || !strings.Contains(sent[1], `"reasoning_effort":"low"`) {
		t.Fatalf("text %q, requests %v: want a second call asking for low", resp.Text, sent)
	}
	if c.(*httpClient).ReasoningEffort() != "low" {
		t.Fatalf("the fitted effort must stay for later calls, got %q", c.(*httpClient).ReasoningEffort())
	}
}

func TestFittedEffort(t *testing.T) {
	for _, tc := range []struct {
		asked, body, want string
		ok                bool
	}{
		{"medium", refusedMedium, "low", true},
		{"none", refusedMedium, "low", true},
		{"high", `reasoning_effort 'high' bad; supported values: ["none", "low"]`, "low", true},
		{"low", `some other 400 about temperature`, "", false},
		{"", refusedMedium, "", false},
	} {
		got, ok := fittedEffort(&APIError{StatusCode: http.StatusBadRequest, Body: tc.body}, tc.asked)
		if got != tc.want || ok != tc.ok {
			t.Errorf("asked %q: got %q %v, want %q %v", tc.asked, got, ok, tc.want, tc.ok)
		}
	}
}
