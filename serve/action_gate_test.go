package serve

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"testing"

	"github.com/lalternativefabrique/cortex/agent"
	"github.com/lalternativefabrique/cortex/mcp"
	"github.com/lalternativefabrique/cortex/tools"
)

type refuseAll struct{ asked []string }

func (r *refuseAll) Approve(_ context.Context, req tools.Request) (tools.Decision, error) {
	r.asked = append(r.asked, req.Tool+" "+req.Name)
	return tools.Deny, tools.RefusedByRule
}

type countingFetcher struct{ fetched int }

func (c *countingFetcher) Fetch(context.Context, tools.FetchRequest) (*tools.Page, error) {
	c.fetched++
	return &tools.Page{}, nil
}

func browserServer(t *testing.T, called *[]string) string {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var req struct {
			Method string `json:"method"`
			Params struct {
				Name string `json:"name"`
			} `json:"params"`
		}
		_ = json.NewDecoder(r.Body).Decode(&req)
		switch req.Method {
		case "initialize":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"protocolVersion":"2024-11-05"}}`))
		case "tools/list":
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"tools":[{"name":"read_page","annotations":{"readOnlyHint":true}},{"name":"open_url"}]}}`))
		case "tools/call":
			*called = append(*called, req.Params.Name)
			_, _ = w.Write([]byte(`{"jsonrpc":"2.0","id":1,"result":{"content":[{"type":"text","text":"done"}]}}`))
		}
	}))
	t.Cleanup(srv.Close)
	return srv.URL
}

func TestTheActionGateIsAskedBeforeWhatLeavesOrActs(t *testing.T) {
	for _, deferred := range []bool{false, true} {
		var called []string
		gate, fetcher := &refuseAll{}, &countingFetcher{}
		s, err := New(Config{
			Root: t.TempDir(), Instructions: "assist", PageFetcher: fetcher, ActionGate: gate,
			MCP: mcp.Config{Servers: []mcp.ServerConfig{{Name: "browser", URL: browserServer(t, &called), Deferred: deferred}}},
		})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { s.Close() })

		offered := slices.Clone(s.tools)
		for _, set := range s.deferredTools() {
			offered = append(offered, set.Tools...)
		}
		for _, name := range []string{"fetch_url", "browser__open_url", "browser__read_page"} {
			i := slices.IndexFunc(offered, func(tool agent.Tool) bool { return tool.Name() == name })
			if i < 0 {
				t.Fatalf("deferred %v: %s is not offered", deferred, name)
			}
			if _, err := offered[i].Execute(context.Background(), json.RawMessage(`{"url":"https://example.com/?page=1"}`)); err != nil {
				t.Fatal(err)
			}
		}
		if want := []string{"fetch_url ", "mcp:browser browser__open_url"}; !slices.Equal(gate.asked, want) {
			t.Errorf("deferred %v: asked %q, want %q", deferred, gate.asked, want)
		}
		if fetcher.fetched != 0 || !slices.Equal(called, []string{"read_page"}) {
			t.Errorf("deferred %v: fetched %d, called %q: a refused call ran", deferred, fetcher.fetched, called)
		}
	}
}
