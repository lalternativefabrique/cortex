package mcp

import (
	"context"
	"encoding/json"
	"fmt"
	"slices"
	"strings"

	"github.com/lalternativefabrique/cortex/agent"
)

type toolDescriptor struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"inputSchema"`
	Annotations struct {
		ReadOnlyHint bool `json:"readOnlyHint,omitempty"`
	} `json:"annotations,omitzero"`
}

type listToolsResult struct {
	Tools []toolDescriptor `json:"tools"`
}

// textContent is one block of a tool result. The spec allows images and
// resources too; a part with no text form is reported as its type rather
// than dropped silently.
type textContent struct {
	Type string `json:"type"`
	Text string `json:"text"`
}

type callToolResult struct {
	Content           []textContent  `json:"content"`
	StructuredContent map[string]any `json:"structuredContent,omitempty"`
	IsError           bool           `json:"isError"`
}

// ListTools returns the server's tools, adapted to the agent's interface.
//
// Names are prefixed with the server name, both to avoid collisions between
// servers and to make it obvious in a transcript where a capability came
// from.
func (c *Client) ListTools(ctx context.Context) ([]agent.Tool, error) {
	raw, err := c.call(ctx, "tools/list", map[string]any{})
	if err != nil {
		return nil, err
	}
	var result listToolsResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return nil, fmt.Errorf("mcp %s: decode tools/list: %w", c.Name(), err)
	}

	out := make([]agent.Tool, 0, len(result.Tools))
	for _, d := range result.Tools {
		if c.cfg.tools != nil && !slices.Contains(c.cfg.tools, d.Name) {
			continue
		}
		out = append(out, &remoteTool{client: c, descriptor: d})
	}
	return out, nil
}

type remoteTool struct {
	client     *Client
	descriptor toolDescriptor
}

func (t *remoteTool) Name() string {
	if t.client.cfg.bare {
		return t.descriptor.Name
	}
	return t.client.Name() + "__" + t.descriptor.Name
}

// Server is the name of the MCP server the tool belongs to.
func (t *remoteTool) Server() string { return t.client.Name() }

// ReadOnly is the server's word that the tool changes nothing.
func (t *remoteTool) ReadOnly() bool { return t.descriptor.Annotations.ReadOnlyHint }

func (t *remoteTool) Description() string {
	desc := strings.TrimSpace(t.descriptor.Description)
	if desc == "" {
		desc = "No description was provided by the server."
	}
	return fmt.Sprintf("%s\n\n(Provided by the %q MCP server.)", desc, t.client.Name())
}

// InputSchema returns the schema the server published.
//
// rawSchema carries it through the runtime unchanged: re-deriving it from a
// Go type would lose whatever the server actually declared, and the server
// is the only authority on what its own tool accepts.
func (t *remoteTool) InputSchema() any {
	if len(t.descriptor.InputSchema) == 0 {
		return rawSchema(json.RawMessage(`{"type":"object","properties":{}}`))
	}
	return rawSchema(t.descriptor.InputSchema)
}

func (t *remoteTool) Execute(ctx context.Context, args json.RawMessage) (agent.ToolResult, error) {
	if len(args) == 0 {
		args = json.RawMessage(`{}`)
	}
	var arguments any
	if err := json.Unmarshal(args, &arguments); err != nil {
		return agent.ToolResult{
			Content: fmt.Sprintf("error: could not parse arguments: %v", err),
		}, nil
	}

	raw, err := t.client.call(ctx, "tools/call", map[string]any{
		"name":      t.descriptor.Name,
		"arguments": arguments,
	})
	if err != nil {
		// A server-side failure is something the model can react to — a bad
		// query, a missing record — so it comes back as a result rather than
		// ending the run.
		return agent.ToolResult{
			Content:  "error: " + err.Error(),
			Metadata: map[string]any{"ok": false, "server": t.client.Name()},
		}, nil
	}

	var result callToolResult
	if err := json.Unmarshal(raw, &result); err != nil {
		return agent.ToolResult{
			Content: fmt.Sprintf("error: could not decode the server's reply: %v", err),
		}, nil
	}

	var b strings.Builder
	for _, part := range result.Content {
		if part.Text == "" {
			// Image and resource parts have no text form; say so rather than
			// emitting nothing and leaving the model to guess.
			fmt.Fprintf(&b, "[%s content omitted: this harness handles text only]\n", part.Type)
			continue
		}
		b.WriteString(part.Text)
		b.WriteByte('\n')
	}
	content := strings.TrimRight(b.String(), "\n")
	if content == "" {
		content = "(the tool returned no content)"
	}
	if result.IsError {
		content = "error: " + content
	}

	meta := map[string]any{}
	for k, v := range result.StructuredContent {
		meta[k] = v
	}
	meta["ok"], meta["server"], meta["tool"] = !result.IsError && meta["ok"] != false, t.client.Name(), t.descriptor.Name
	return agent.ToolResult{Content: content, Metadata: meta}, nil
}

// rawSchema is a JSON Schema that is already encoded, passed through the
// runtime without being re-derived.
type rawSchema json.RawMessage

func (r rawSchema) MarshalJSON() ([]byte, error) { return r, nil }
