package host

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/lalternativefabrique/cortex/agent"
)

type namedTool struct {
	agent.Tool
	name string
}

func (t namedTool) Name() string { return t.name }
func (t namedTool) Execute(context.Context, json.RawMessage) (agent.ToolResult, error) {
	return agent.ToolResult{}, nil
}

type servedTool struct {
	namedTool
	server string
}

func (t servedTool) Server() string { return t.server }

func TestAnMCPToolIsGatedUnderItsServer(t *testing.T) {
	if got := serverOf(servedTool{namedTool{name: "create_note"}, "kaiin"}); got != "kaiin" {
		t.Fatalf("bare tool gated under %q", got)
	}
	if got := serverOf(namedTool{name: "orbit__read_page"}); got != "orbit" {
		t.Fatalf("prefixed tool gated under %q", got)
	}
}
