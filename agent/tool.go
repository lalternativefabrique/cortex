// Package agent implements a coding-agent loop over an OpenAI-compatible
// chat endpoint: the model alternates between requesting tools and emitting
// text until it produces a final answer or the step budget is exhausted.
//
// The package is transport-agnostic above the Client interface and emits
// progress through Callback, so the same loop drives a CLI, a service, or a
// test harness without change.
package agent

import (
	"context"
	"encoding/json"
)

// Tool is a capability exposed to the model.
//
// Implementations MUST honor ctx.Done() and return ctx.Err() promptly when
// cancelled: the loop relies on this to abort in-flight tools when the
// session is closed or a timeout fires.
//
// InputSchema returns a Go value — typically a zero struct — annotated with
// `jsonschema:"..."` tags. The runtime converts it to JSON Schema and ships
// it to the provider.
//
// Execute reserves its error return for failures that must abort the run.
// Anything the model can recover from — a missing file, a non-zero exit, a
// malformed argument — belongs in ToolResult.Content as a readable message,
// so the model can correct itself instead of the loop dying.
type Tool interface {
	Name() string
	Description() string
	InputSchema() any
	Execute(ctx context.Context, args json.RawMessage) (ToolResult, error)
}

// ToolResult is the output of a Tool.Execute call.
//
// Content is fed back to the model and costs tokens. Metadata stays
// runtime-side: it reaches Callback for audit, logging and metrics, and is
// never injected into the model context.
type ToolResult struct {
	Content  string
	Metadata map[string]any
	// Ends closes the run once this step's calls are answered: the tool
	// delivered the turn's answer, so no further model call is made.
	Ends bool
}

// Role identifies the author of a Message.
type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
	// RoleMemory marks a message the compactor pinned: structured decisions,
	// constraints and facts extracted from turns it summarised away. It is
	// only meaningful within the agent package — the wire layer sends it as
	// RoleUser, since no provider has a "memory" role.
	RoleMemory Role = "memory"
)

// Message is one entry in the conversation history.
//
// ToolCallID is set when Role is RoleTool and references the assistant turn
// that requested the call. ToolCalls is set when Role is RoleAssistant and
// the model decided to invoke one or more tools.
type Message struct {
	Role       Role
	Content    string
	ToolCallID string
	ToolCalls  []ToolCall
	// Reasoning is the assistant's own thinking on that step. Thinking models
	// that call tools (DeepSeek) expect it back on every later request of the
	// run; without it each step rebuilds its plan from scratch.
	Reasoning string
	// Task marks the message that states the task. Compaction keeps it
	// verbatim, wherever it sits in the history.
	Task bool `json:",omitempty"`
	// Handoff is set on the message a compaction left in place of the turns
	// it summarised; Content is its rendering.
	Handoff *Handoff `json:",omitempty"`
}

// ToolCall is a tool invocation requested by the model.
type ToolCall struct {
	ID        string
	Name      string
	Arguments json.RawMessage
}

// Usage reports token consumption, summed across every model call in a run.
//
// CachedInput counts prompt-cache hits. It is the signal that the stable
// prefix is holding: a run whose CachedInput stays near zero after the first
// step has a prefix churning somewhere.
//
// CostEURMicros is what the providers said the calls cost, from the
// cost_eur_micros a gateway adds to its usage; Unpriced counts the calls whose
// provider said nothing, for which CostEURMicros falls short.
type Usage struct {
	Input         int
	Output        int
	CachedInput   int
	CostEURMicros int64
	Unpriced      int
}

// Add accumulates another Usage into u.
func (u *Usage) Add(other Usage) {
	u.Input += other.Input
	u.Output += other.Output
	u.CachedInput += other.CachedInput
	u.CostEURMicros += other.CostEURMicros
	u.Unpriced += other.Unpriced
}

// ReportedCost is the run's cost as its providers reported it, when every
// call that consumed tokens carried one.
func (u Usage) ReportedCost() (int64, bool) {
	if u.Unpriced > 0 || u.Input+u.Output == 0 {
		return 0, false
	}
	return u.CostEURMicros, true
}

type wireUsage struct {
	PromptTokens        int `json:"prompt_tokens"`
	CompletionTokens    int `json:"completion_tokens"`
	PromptTokensDetails struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"prompt_tokens_details"`
	// PromptCacheHitTokens is where DeepSeek's API reports the cache hit
	// instead of prompt_tokens_details.
	PromptCacheHitTokens int    `json:"prompt_cache_hit_tokens"`
	CostEURMicros        *int64 `json:"cost_eur_micros"`
}

func (w wireUsage) usage() Usage {
	cached := w.PromptTokensDetails.CachedTokens
	if cached == 0 {
		cached = w.PromptCacheHitTokens
	}
	u := Usage{Input: w.PromptTokens, Output: w.CompletionTokens, CachedInput: cached}
	switch {
	case w.CostEURMicros != nil:
		u.CostEURMicros = *w.CostEURMicros
	case u.Input+u.Output > 0:
		u.Unpriced = 1
	}
	return u
}

// ToolCallTrace records what happened during a single tool invocation.
//
// Err is stored as a string so a trace survives serialization to JSONB or a
// message bus. An empty Err means the tool succeeded.
type ToolCallTrace struct {
	Name       string
	Arguments  string
	Result     string
	DurationMs int64
	Err        string
	// Metadata carries a tool's ToolResult.Metadata through to Callback, for a
	// caller that renders something richer than the result text (a card
	// linking to what the tool acted on).
	Metadata map[string]any
}

// Result is the outcome of a Run.
type Result struct {
	Text      string
	ToolCalls []ToolCallTrace
	Usage     Usage
	Steps     int
	// Reasoning is what the model worked through on its last step, for a
	// model that reports it. It is not part of the answer and is not fed
	// back — a turn that ends with nothing else has at least this to show.
	Reasoning string
	// Truncated reports that the loop stopped on the step budget rather than
	// on a final answer from the model.
	Truncated bool
	// Exhausted reports that the loop stopped on the input-token budget,
	// Config.MaxInputTokens, with what the model said on that step.
	Exhausted bool
	// Stalled reports that the loop stopped because the model kept repeating
	// the previous step's calls, Config.StallAfter steps in a row.
	Stalled bool
	// Closed reports that a bounded run's answer came from the closing call
	// Config.CloseOnBound adds, not from a step of the loop.
	Closed bool
	// Repeats counts steps whose every call repeated the step before, which
	// were answered with a notice instead of being run.
	Repeats int
	// Messages is the history the run ended on, compactions included, for a
	// host that carries the conversation into its next turn. Every tool call
	// in it has its result. Nil when the run failed.
	Messages []Message
	// Compactions counts how many times the history was summarised.
	Compactions int
	// Recoveries counts turns where the model wrote a tool call as text and
	// was asked to retry.
	Recoveries int
	// Figures checks the answer's figures against what the run read, when
	// Config.SourceTools is set and the run called one of them.
	Figures FigureCheck
	// Citations are the web pages the answer rests on, under the same
	// condition as Figures.
	Citations []Citation
}
