package agent

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Client is the model transport. The loop depends on this interface only, so
// a test can drive Run with a scripted client and no network.
type Client interface {
	Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error)
}

// CompletionRequest is one model call.
//
// Field order in the wire payload is fixed by the marshalling in this file
// and messages are only ever appended, which is what lets an inference
// server reuse its KV cache across the steps of a run.
type CompletionRequest struct {
	System   string
	Messages []Message
	Tools    []Tool
	// ForceTool names the one tool the model must call on this step: the
	// server constrains its output to that call, which a model that ignores
	// an instruction to call it cannot escape.
	ForceTool string
	// MaxTokens overrides Provider.MaxTokens for this call when non-zero.
	MaxTokens int
}

// CompletionResponse is a single model turn.
type CompletionResponse struct {
	Text      string
	ToolCalls []ToolCall
	Usage     Usage
	// Reasoning is what a thinking model worked through before answering.
	Reasoning string
	// StopReason is the provider's raw finish_reason, kept for diagnostics.
	StopReason string
}

// Provider is the config needed to reach an OpenAI-compatible endpoint:
// vLLM, SGLang and llama.cpp locally, Mistral, DeepSeek or any hosted
// gateway remotely.
type Provider struct {
	BaseURL string
	APIKey  string
	Model   string
	Headers map[string]string
	// Temperature is sent only when non-nil, so the server's own default
	// applies otherwise.
	Temperature *float64
	MaxTokens   int
	// ReasoningEffort controls how much a reasoning model thinks before
	// answering. Empty leaves the server's default alone; "none" turns
	// reasoning off, which matters because reasoning is billed as output
	// tokens — the dearest kind.
	ReasoningEffort string
	// Contract, when the host knows it, says how this provider takes this
	// model's effort and temperature. Without it the effort is put on the
	// wire by a guess from the model's name.
	Contract *Contract
	// OnFit is told each parameter the server refused and cortex fitted to
	// a value it takes, so the host can correct its contract.
	OnFit   func(param, asked, used string)
	Timeout time.Duration
	// MaxRetries bounds retries on 429 and 5xx. Zero means defaultMaxRetries.
	MaxRetries int
	// OnRetry is told each wait before a call is sent again, so a person
	// watching sees why the agent is quiet.
	OnRetry    func(wait time.Duration, cause error)
	HTTPClient *http.Client
}

const (
	defaultTimeout    = 10 * time.Minute
	defaultMaxRetries = 4
)

type httpClient struct {
	provider Provider
	http     *http.Client
	endpoint string
}

// NewClient returns a Client speaking the OpenAI chat-completions protocol.
//
// BaseURL must include the API version segment, e.g. http://localhost:8000/v1.
func NewClient(p Provider) (Client, error) {
	if p.BaseURL == "" {
		return nil, errors.New("provider: BaseURL is required")
	}
	if p.Model == "" {
		return nil, errors.New("provider: Model is required")
	}
	if p.Timeout == 0 {
		p.Timeout = defaultTimeout
	}
	if p.MaxRetries == 0 {
		p.MaxRetries = defaultMaxRetries
	}
	hc := p.HTTPClient
	if hc == nil {
		hc = &http.Client{Timeout: p.Timeout}
	}
	return &httpClient{
		provider: p,
		http:     hc,
		endpoint: strings.TrimRight(p.BaseURL, "/") + "/chat/completions",
	}, nil
}

type wireRequest struct {
	Model       string        `json:"model"`
	Messages    []wireMessage `json:"messages"`
	Tools       []wireTool    `json:"tools,omitempty"`
	ToolChoice  *wireChoice   `json:"tool_choice,omitempty"`
	Temperature *float64      `json:"temperature,omitempty"`
	MaxTokens   int           `json:"max_tokens,omitempty"`
	// ReasoningEffort is ignored by servers that do not serve reasoning
	// models, so it is safe to send wherever the operator asked for it.
	ReasoningEffort    string         `json:"reasoning_effort,omitempty"`
	ChatTemplateKwargs map[string]any `json:"chat_template_kwargs,omitempty"`
	Stream             bool           `json:"stream"`
	// StreamOptions asks the server to include a final usage chunk, which
	// most OpenAI-compatible servers omit from a stream otherwise.
	StreamOptions *wireStreamOptions `json:"stream_options,omitempty"`
	Extra         map[string]any     `json:"-"`
}

type wireChoice struct {
	Type     string             `json:"type"`
	Function wireChoiceFunction `json:"function"`
}

type wireChoiceFunction struct {
	Name string `json:"name"`
}

type wireStreamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type wireMessage struct {
	Role       string         `json:"role"`
	Content    string         `json:"content"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []wireToolCall `json:"tool_calls,omitempty"`
	// Sent back only when the model produced some, so a provider that never
	// reasons never sees the field.
	ReasoningContent string `json:"reasoning_content,omitempty"`
}

type wireToolCall struct {
	ID       string           `json:"id"`
	Type     string           `json:"type"`
	Function wireToolCallFunc `json:"function"`
}

type wireToolCallFunc struct {
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type wireTool struct {
	Type     string       `json:"type"`
	Function wireFunction `json:"function"`
}

type wireFunction struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	Parameters  json.RawMessage `json:"parameters"`
}

type wireResponse struct {
	Choices []struct {
		Message struct {
			Content wireContent `json:"content"`
			// A reasoning model puts its thinking here and leaves content
			// empty until it is done. Cut short — by a step budget, or a
			// max_tokens — that is the whole of what it said, and dropping it
			// leaves an answer that looks blank for no stated reason.
			Reasoning        string         `json:"reasoning"`
			ReasoningContent string         `json:"reasoning_content"`
			ToolCalls        []wireToolCall `json:"tool_calls"`
		} `json:"message"`
		FinishReason string `json:"finish_reason"`
	} `json:"choices"`
	Usage wireUsage `json:"usage"`
	Error *struct {
		Message string `json:"message"`
		Type    string `json:"type"`
	} `json:"error"`
}

// firstNonEmpty picks the field a provider actually filled: they disagree on
// whether reasoning arrives as "reasoning" or "reasoning_content".
func firstNonEmpty(values ...string) string {
	for _, v := range values {
		if v != "" {
			return v
		}
	}
	return ""
}

func (c *httpClient) Complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	var resp CompletionResponse
	err := c.withFitted(func() error {
		var err error
		resp, err = c.complete(ctx, req)
		return err
	})
	return resp, err
}

func (c *httpClient) complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	payload, err := c.buildPayload(req)
	if err != nil {
		return CompletionResponse{}, err
	}
	body, err := json.Marshal(payload)
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("marshal request: %w", err)
	}

	var resp CompletionResponse
	err = c.retrying(ctx, func() error {
		resp, err = c.do(ctx, body)
		return err
	})
	return resp, err
}

func (c *httpClient) retrying(ctx context.Context, call func() error) error {
	var lastErr error
	for attempt := 0; attempt <= c.provider.MaxRetries; attempt++ {
		if attempt > 0 {
			delay := backoff(attempt, lastErr)
			if c.provider.OnRetry != nil {
				c.provider.OnRetry(delay, lastErr)
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(delay):
			}
		}
		err := call()
		if err == nil {
			return nil
		}
		lastErr = err
		if !isRetryable(err) {
			return err
		}
	}
	return fmt.Errorf("after %d retries: %w", c.provider.MaxRetries, lastErr)
}

// wireRole maps a Role to what the provider accepts. RoleMemory is an
// in-process marker with no equivalent on the wire.
func wireRole(r Role) Role {
	if r == RoleMemory {
		return RoleUser
	}
	return r
}

func (c *httpClient) buildPayload(req CompletionRequest) (wireRequest, error) {
	msgs := make([]wireMessage, 0, len(req.Messages)+1)
	if req.System != "" {
		msgs = append(msgs, wireMessage{Role: string(RoleSystem), Content: req.System})
	}
	for _, m := range req.Messages {
		wm := wireMessage{
			Role:       string(wireRole(m.Role)),
			Content:    m.Content,
			ToolCallID: m.ToolCallID,
		}
		if m.Role == RoleAssistant {
			wm.ReasoningContent = m.Reasoning
		}
		for _, tc := range m.ToolCalls {
			wm.ToolCalls = append(wm.ToolCalls, wireToolCall{
				ID:   tc.ID,
				Type: "function",
				Function: wireToolCallFunc{
					Name:      tc.Name,
					Arguments: string(tc.Arguments),
				},
			})
		}
		msgs = append(msgs, wm)
	}

	tools := make([]wireTool, 0, len(req.Tools))
	for _, t := range req.Tools {
		params, err := SchemaFor(t.InputSchema())
		if err != nil {
			return wireRequest{}, fmt.Errorf("schema for tool %q: %w", t.Name(), err)
		}
		tools = append(tools, wireTool{
			Type: "function",
			Function: wireFunction{
				Name:        t.Name(),
				Description: t.Description(),
				Parameters:  params,
			},
		})
	}

	out := wireRequest{
		Model:       c.provider.Model,
		Messages:    msgs,
		Tools:       tools,
		Temperature: c.provider.Temperature,
		MaxTokens:   c.provider.MaxTokens,
		Stream:      false,
	}
	if req.MaxTokens > 0 {
		out.MaxTokens = req.MaxTokens
	}
	if req.ForceTool != "" && slices.ContainsFunc(req.Tools, func(t Tool) bool { return t.Name() == req.ForceTool }) {
		out.ToolChoice = &wireChoice{Type: "function", Function: wireChoiceFunction{Name: req.ForceTool}}
	}
	contract := c.provider.Contract
	if contract != nil {
		contract.capTemperature(&out)
	}
	if contract != nil && contract.Efforts != nil {
		contract.applyEffort(c.provider.ReasoningEffort, &out)
	} else {
		reasonerFor(c.provider.Model).Apply(c.provider.ReasoningEffort, &out)
	}
	return out, nil
}

func (c *httpClient) do(ctx context.Context, body []byte) (CompletionResponse, error) {
	httpReq, err := http.NewRequestWithContext(ctx, http.MethodPost, c.endpoint, bytes.NewReader(body))
	if err != nil {
		return CompletionResponse{}, fmt.Errorf("build request: %w", err)
	}
	httpReq.Header.Set("Content-Type", "application/json")
	if c.provider.APIKey != "" {
		httpReq.Header.Set("Authorization", "Bearer "+c.provider.APIKey)
	}
	for k, v := range c.provider.Headers {
		httpReq.Header.Set(k, v)
	}

	httpResp, err := c.http.Do(httpReq)
	if err != nil {
		return CompletionResponse{}, &transportError{err: err}
	}
	defer httpResp.Body.Close()

	raw, err := io.ReadAll(io.LimitReader(httpResp.Body, 32<<20))
	if err != nil {
		return CompletionResponse{}, &transportError{err: err}
	}

	if httpResp.StatusCode != http.StatusOK {
		return CompletionResponse{}, statusError(httpResp, raw, c.provider.APIKey != "")
	}

	var wr wireResponse
	if err := json.Unmarshal(raw, &wr); err != nil {
		return CompletionResponse{}, fmt.Errorf("decode response: %w", err)
	}
	if wr.Error != nil {
		return CompletionResponse{}, fmt.Errorf("provider error: %s", wr.Error.Message)
	}
	if len(wr.Choices) == 0 {
		return CompletionResponse{}, errors.New("provider returned no choices")
	}

	choice := wr.Choices[0]
	out := CompletionResponse{
		Text:       string(choice.Message.Content),
		Reasoning:  firstNonEmpty(choice.Message.Reasoning, choice.Message.ReasoningContent),
		StopReason: choice.FinishReason,
		Usage:      wr.Usage.usage(),
	}
	for _, tc := range choice.Message.ToolCalls {
		args := tc.Function.Arguments
		if strings.TrimSpace(args) == "" {
			args = "{}"
		}
		out.ToolCalls = append(out.ToolCalls, ToolCall{
			ID:        tc.ID,
			Name:      tc.Function.Name,
			Arguments: json.RawMessage(args),
		})
	}
	return out, nil
}

// ErrUnreachable is what every network-level failure to reach the model
// endpoint matches with errors.Is, whatever the underlying cause.
var ErrUnreachable = errors.New("the model endpoint could not be reached")

// transportError marks a network-level failure, always retryable.
type transportError struct{ err error }

func (e *transportError) Error() string        { return "transport: " + e.err.Error() }
func (e *transportError) Unwrap() error        { return e.err }
func (e *transportError) Is(target error) bool { return target == ErrUnreachable }

// APIError is a non-2xx response from the provider.
type APIError struct {
	StatusCode int
	Body       string
	RetryAfter time.Duration
	// hadKey distinguishes a rejected key from an absent one, which call for
	// different fixes.
	hadKey bool
}

func (e *APIError) Error() string {
	// A 401 is nearly always a missing or wrong key, and the provider's own
	// JSON says less about that than saying so.
	if e.StatusCode == http.StatusUnauthorized {
		if e.hadKey {
			return "the model endpoint rejected the provider's API key"
		}
		return "the provider has no API key, and the model endpoint requires one"
	}
	return fmt.Sprintf("provider returned %d: %s", e.StatusCode, truncateForError(e.Body))
}

func statusError(resp *http.Response, body []byte, hadKey bool) error {
	e := &APIError{StatusCode: resp.StatusCode, Body: string(body), hadKey: hadKey}
	if v := resp.Header.Get("Retry-After"); v != "" {
		if secs, err := strconv.Atoi(v); err == nil {
			e.RetryAfter = time.Duration(secs) * time.Second
		} else if t, err := http.ParseTime(v); err == nil {
			if d := time.Until(t); d > 0 {
				e.RetryAfter = d
			}
		}
	}
	return e
}

func isRetryable(err error) bool {
	var te *transportError
	if errors.As(err, &te) {
		return true
	}
	var ae *APIError
	if errors.As(err, &ae) {
		return ae.StatusCode == http.StatusTooManyRequests || ae.StatusCode >= 500
	}
	return false
}

// backoff honors a server-provided Retry-After when present, and otherwise
// doubles the delay per attempt up to a minute.
func backoff(attempt int, err error) time.Duration {
	var ae *APIError
	if errors.As(err, &ae) && ae.RetryAfter > 0 {
		return ae.RetryAfter
	}
	d := time.Duration(1<<uint(attempt-1)) * time.Second
	if d > time.Minute {
		d = time.Minute
	}
	return d
}

func truncateForError(s string) string {
	const max = 500
	if len(s) <= max {
		return s
	}
	return s[:max] + "..."
}
