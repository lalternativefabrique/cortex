package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"
)

// Callback receives progress events. Every method may be called from the
// goroutine running the loop and from tool goroutines, so implementations
// must be safe for concurrent use.
//
// A nil Callback field is never called; embed NopCallback to implement only
// what you need.
type Callback interface {
	OnStepStart(step int)
	OnModelEnd(step int, text string, reasoning string, toolCalls []ToolCall, usage Usage)
	OnToolStart(name string, args json.RawMessage)
	OnToolEnd(trace ToolCallTrace)
	OnTextDelta(text string)
	OnEvict(freedTokens int)
	OnCompactStart(usedTokens, thresholdTokens int)
	OnCompactEnd(beforeTokens, afterTokens int)
	OnError(err error)
}

// NopCallback implements Callback with no-ops.
// SteerCallback is the optional part of a Callback that hears what the
// person added to a running turn, so a window can show where it landed.
type SteerCallback interface {
	OnSteer(step int, messages []string)
}

type NopCallback struct{}

func (NopCallback) OnStepStart(int)                                   {}
func (NopCallback) OnModelEnd(int, string, string, []ToolCall, Usage) {}
func (NopCallback) OnToolStart(string, json.RawMessage)               {}
func (NopCallback) OnToolEnd(ToolCallTrace)                           {}
func (NopCallback) OnTextDelta(string)                                {}
func (NopCallback) OnEvict(int)                                       {}
func (NopCallback) OnCompactStart(int, int)                           {}
func (NopCallback) OnCompactEnd(int, int)                             {}
func (NopCallback) OnError(error)                                     {}

// Config parameterises a Runner.
type Config struct {
	Client Client
	Tools  []Tool
	// Deferred are tool sets offered only once the model loads them through
	// load_tools; their names must not clash with Tools.
	Deferred []Toolset
	// System is the stable prefix. It is sent first on every step and must
	// not embed volatile values — a timestamp or a git hash in here defeats
	// the inference server's prefix cache for the whole run.
	System string
	// MaxSteps bounds model calls per run. A coding task routinely needs
	// dozens; zero means DefaultMaxSteps.
	MaxSteps int
	// MaxInputTokens bounds what a run sends to the model in all, as the
	// provider counts it: the history is re-sent on every step, so a run of
	// n steps costs about n times its window, and this is what bounds the
	// money where MaxSteps only bounds the time. The run ends, with what the
	// model last said, on the step that crosses it. Zero leaves it unbounded.
	MaxInputTokens int
	// StallAfter is how many consecutive steps may repeat, call for call,
	// what the step before them already called before the run ends as
	// Stalled: a model re-running the same tool with the same arguments is
	// making no progress, and each retry re-sends the whole history. The
	// first such step is not executed; the model is told its call is a
	// repeat instead. Zero means DefaultStallAfter; negative never stalls.
	StallAfter int
	// CloseOnBound ends a run cut on MaxSteps, MaxInputTokens or StallAfter
	// with one more model call, without tools, so it answers from what it
	// gathered instead of ending on a tool call that shows the person
	// nothing. The host that already closes such runs itself leaves it off.
	CloseOnBound bool
	// ToolTimeout caps a single tool execution. Zero means DefaultToolTimeout.
	ToolTimeout time.Duration
	// Redact masks secrets in a tool's result before the model, the trace or
	// the history see it, and reports whether it masked any.
	Redact func(string) (string, bool)
	// MaxToolResultBytes caps what a single tool result contributes to the
	// context. Zero means DefaultMaxToolResultBytes.
	MaxToolResultBytes int
	// ForceTool names a tool every step must call, when it is offered; see
	// CompletionRequest.ForceTool.
	ForceTool string
	// ContextWindow is the model's context length in tokens. Zero disables
	// compaction, which is right for short runs and for servers whose window
	// is unknown.
	ContextWindow int
	// CompactAt is the fraction of ContextWindow at which compaction runs.
	// Zero means DefaultCompactAt.
	CompactAt float64
	// CompactBudget adjusts CompactAt for the state of the run so far. Nil
	// installs DefaultCompactBudget; pass NoCompactBudget to keep the fixed
	// CompactAt fraction unmodified instead.
	CompactBudget func(BudgetState) float64
	// Compactor shrinks the history when the threshold is crossed. Nil with
	// a non-zero ContextWindow installs a SummaryCompactor over Client.
	Compactor Compactor
	// WorkState fills the repository section of the handoff a SummaryCompactor
	// writes. Nil leaves that section out.
	WorkState WorkState
	// EvictKeepRecent is how many trailing messages are exempt from
	// eviction. Zero means DefaultEvictKeepRecent.
	EvictKeepRecent int
	// Stream emits model text through Callback.OnTextDelta as it arrives,
	// when the client supports it.
	Stream bool
	// Recorder persists each message as it is produced. Optional.
	Recorder Recorder
	// MemoryRecorder persists what compaction extracts, so it survives past
	// this run instead of only holding the model's attention within it.
	// Optional; nil means an extraction is used in-run and then discarded.
	MemoryRecorder MemoryRecorder
	Callback       Callback
	// Steer returns what the person added while the turn was running: each
	// string is a user message, given to the model before its next step. Nil
	// means nobody can add to a running turn.
	Steer func() []string
	// SourceTools names the tools that read the world for the answer (web
	// search, page fetches). When a run called one, every figure of its
	// answer must appear in what the run read or the person said; the model
	// is asked once to correct the ones that do not, and Result.Figures
	// reports what remains. Nil checks nothing.
	SourceTools []string
	// Logger receives what the run does: model calls, tool calls, compaction
	// and how the turn ended. It never receives message, argument or result
	// content, which belongs to the person the agent acts for. Nil means
	// slog.Default(); a host scopes it with the ids of the turn.
	Logger *slog.Logger
}

// Recorder persists conversation messages as a run proceeds, so an
// interrupted session can be resumed.
type Recorder interface {
	Append(Message) error
}

// MemoryRecorder persists a MemoryExtraction produced by compaction.
type MemoryRecorder interface {
	Append(MemoryExtraction) error
}

const (
	DefaultMaxSteps           = 60
	DefaultStallAfter         = 2
	DefaultToolTimeout        = 2 * time.Minute
	DefaultMaxToolResultBytes = 16000
	DefaultCompactAt          = 0.75
	DefaultEvictKeepRecent    = 8
	// maxLeakRecoveries bounds retries of a model that keeps writing tool
	// calls as text. Past a couple of attempts it is not going to correct
	// itself, and the run should end with what it said rather than loop.
	maxLeakRecoveries = 2
)

// Runner executes the agentic loop.
type Runner struct {
	cfg   Config
	tools map[string]Tool
	// toolTokens is the cost of the always-offered tool definitions and
	// deferredTokens that of each deferred set, computed once.
	toolTokens     int
	deferredTokens []int
}

// NewRunner validates cfg and returns a Runner. Tool names must be unique.
func NewRunner(cfg Config) (*Runner, error) {
	if cfg.Client == nil {
		return nil, errors.New("config: Client is required")
	}
	if cfg.MaxSteps == 0 {
		cfg.MaxSteps = DefaultMaxSteps
	}
	if cfg.StallAfter == 0 {
		cfg.StallAfter = DefaultStallAfter
	}
	if cfg.ToolTimeout == 0 {
		cfg.ToolTimeout = DefaultToolTimeout
	}
	if cfg.MaxToolResultBytes == 0 {
		cfg.MaxToolResultBytes = DefaultMaxToolResultBytes
	}
	if cfg.CompactAt == 0 {
		cfg.CompactAt = DefaultCompactAt
	}
	if cfg.CompactBudget == nil {
		cfg.CompactBudget = DefaultCompactBudget
	}
	if cfg.EvictKeepRecent == 0 {
		cfg.EvictKeepRecent = DefaultEvictKeepRecent
	}
	if cfg.Compactor == nil && cfg.ContextWindow > 0 {
		cfg.Compactor = &SummaryCompactor{Client: cfg.Client, WorkState: cfg.WorkState}
	}
	if sc, ok := cfg.Compactor.(*SummaryCompactor); ok && sc.WorkState == nil && cfg.WorkState != nil {
		withState := *sc
		withState.WorkState = cfg.WorkState
		cfg.Compactor = &withState
	}
	if cfg.Callback == nil {
		cfg.Callback = NopCallback{}
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.Default()
	}
	if len(cfg.Deferred) > 0 {
		cfg.Tools = append(slices.Clone(cfg.Tools), loadTools{sets: cfg.Deferred})
	}
	tools := make(map[string]Tool, len(cfg.Tools))
	register := func(t Tool) error {
		if _, dup := tools[t.Name()]; dup {
			return fmt.Errorf("duplicate tool name %q", t.Name())
		}
		tools[t.Name()] = t
		return nil
	}
	for _, t := range cfg.Tools {
		if err := register(t); err != nil {
			return nil, err
		}
	}
	deferredTokens := make([]int, len(cfg.Deferred))
	for i, s := range cfg.Deferred {
		for _, t := range s.Tools {
			if err := register(t); err != nil {
				return nil, err
			}
		}
		deferredTokens[i] = EstimateTools(s.Tools)
	}
	return &Runner{cfg: cfg, tools: tools, toolTokens: EstimateTools(cfg.Tools), deferredTokens: deferredTokens}, nil
}

// Run drives the loop until the model answers without requesting tools, the
// step budget is exhausted, or ctx is cancelled.
//
// Messages carries the conversation so far and is not mutated; the returned
// Result reports what the run produced.
func (r *Runner) Run(ctx context.Context, messages []Message) (Result, error) {
	ctx = withPersonRequest(withWebRefs(ctx), messages)
	started := time.Now()
	r.cfg.Logger.InfoContext(ctx, "agent: turn started", "history_messages", len(messages), "tools", len(r.tools))
	res, err := r.run(ctx, messages)
	attrs := []any{
		"steps", res.Steps,
		"tool_calls", len(res.ToolCalls),
		"compactions", res.Compactions,
		"closed", res.Closed,
		"tokens_in", res.Usage.Input,
		"tokens_out", res.Usage.Output,
		"tokens_cached", res.Usage.CachedInput,
		"duration_ms", time.Since(started).Milliseconds(),
	}
	switch {
	case err != nil:
		r.cfg.Logger.ErrorContext(ctx, "agent: turn failed", append(attrs, "error", err)...)
	case res.Truncated:
		r.cfg.Logger.WarnContext(ctx, "agent: turn truncated", append(attrs, "max_steps", r.cfg.MaxSteps)...)
	case res.Exhausted:
		r.cfg.Logger.WarnContext(ctx, "agent: turn exhausted", append(attrs, "max_input_tokens", r.cfg.MaxInputTokens)...)
	case res.Stalled:
		r.cfg.Logger.WarnContext(ctx, "agent: turn stalled", append(attrs, "stall_after", r.cfg.StallAfter)...)
	default:
		r.cfg.Logger.InfoContext(ctx, "agent: turn ended", attrs...)
	}
	return res, err
}

func (r *Runner) run(ctx context.Context, messages []Message) (Result, error) {
	history := make([]Message, len(messages))
	copy(history, messages)

	var result Result
	var previous calledSet
	stalled := 0
	var read []source
	for _, m := range messages {
		switch m.Role {
		case RoleUser:
			read = append(read, source{Text: m.Content})
		case RoleTool:
			read = append(read, sourcesOf(m.Content)...)
		}
	}
	consulted, figuresRetried := false, false
	for step := 1; step <= r.cfg.MaxSteps; step++ {
		result.Steps = step
		r.cfg.Callback.OnStepStart(step)

		history = r.evict(ctx, history, step)

		compacted, did, compactUsage, err := r.maybeCompact(ctx, history, step)
		// Counted whether or not the compaction succeeded: a summarisation that
		// failed late still burned the tokens it sent.
		result.Usage.Add(compactUsage)
		if err != nil {
			// A failed compaction is not fatal on its own: the next model
			// call may still fit. Report it and carry on with the history
			// as it stands.
			r.cfg.Logger.WarnContext(ctx, "agent: compaction failed", "step", step, "error", err)
			r.cfg.Callback.OnError(fmt.Errorf("compaction: %w", err))
		} else if did {
			history = compacted
			result.Compactions++
		}

		history = r.steer(ctx, history, step)

		offered, _ := r.offered(history)
		called := time.Now()
		resp, err := r.complete(ctx, CompletionRequest{
			System:    r.cfg.System,
			Messages:  history,
			Tools:     offered,
			ForceTool: r.cfg.ForceTool,
		})
		if err != nil {
			r.cfg.Callback.OnError(err)
			return result, fmt.Errorf("step %d: %w", step, err)
		}
		result.Usage.Add(resp.Usage)
		r.cfg.Logger.InfoContext(ctx, "agent: model answered",
			"step", step,
			"tool_calls", len(resp.ToolCalls),
			"answer_bytes", len(resp.Text),
			"tokens_in", resp.Usage.Input,
			"tokens_out", resp.Usage.Output,
			"tokens_cached", resp.Usage.CachedInput,
			"duration_ms", time.Since(called).Milliseconds(),
		)
		// Kept from the last step only: what it worked through on the way to
		// the answer it gave, not every step's thinking piled up.
		result.Reasoning = resp.Reasoning
		r.cfg.Callback.OnModelEnd(step, resp.Text, resp.Reasoning, resp.ToolCalls, resp.Usage)

		assistant := Message{
			Role:      RoleAssistant,
			Content:   resp.Text,
			ToolCalls: resp.ToolCalls,
			Reasoning: resp.Reasoning,
		}
		history = append(history, assistant)
		r.record(assistant)

		if len(resp.ToolCalls) == 0 {
			// A model that wrote its tool call as text was not finished; it
			// fell back to the dialect it was trained on and the server did
			// not parse it. Ending here would abandon a run mid-thought.
			if LeakedToolCall(resp.Text) && result.Recoveries < maxLeakRecoveries {
				result.Recoveries++
				r.cfg.Logger.WarnContext(ctx, "agent: tool call written as text", "step", step, "marker", firstLeakedMarker(resp.Text), "recovery", result.Recoveries)
				r.cfg.Callback.OnError(fmt.Errorf("model wrote a tool call as text (%s); asking it to retry", firstLeakedMarker(resp.Text)))
				notice := Message{Role: RoleUser, Content: leakedCallNotice}
				history = append(history, notice)
				r.record(notice)
				continue
			}
			// What the person added while this answer was written has not been
			// read yet: answering it is the rest of the turn.
			if added := r.pendingSteer(); len(added) > 0 {
				history = r.appendSteer(ctx, history, added, step)
				continue
			}
			if consulted {
				check := checkFigures(resp.Text, read)
				if len(check.Unsourced) > 0 && !figuresRetried {
					figuresRetried = true
					r.cfg.Logger.WarnContext(ctx, "agent: answer has unsourced figures", "step", step, "unsourced", len(check.Unsourced), "checked", check.Checked)
					notice := Message{Role: RoleUser, Content: unsourcedMessage(check.Unsourced)}
					history = append(history, notice)
					r.record(notice)
					continue
				}
				result.Figures = check
				result.Citations = citations(resp.Text, read, check)
			}
			result.Text = resp.Text
			result.Messages = history
			return result, nil
		}

		if r.cfg.MaxInputTokens > 0 && result.Usage.Input >= r.cfg.MaxInputTokens {
			result.Text = resp.Text
			result.Exhausted = true
			return r.closeBounded(ctx, answerPending(history, resp.ToolCalls), result, boundTokens)
		}

		current := calledSetOf(resp.ToolCalls)
		if r.cfg.StallAfter > 0 && previous.covers(current) {
			stalled++
			result.Repeats++
			if stalled >= r.cfg.StallAfter {
				result.Text = resp.Text
				result.Stalled = true
				return r.closeBounded(ctx, answerPending(history, resp.ToolCalls), result, boundRepeated)
			}
			r.cfg.Logger.WarnContext(ctx, "agent: step repeats the previous step's calls", "step", step, "stalled", stalled)
			for _, tc := range resp.ToolCalls {
				notice := Message{Role: RoleTool, ToolCallID: tc.ID, Content: repeatedCallNotice}
				history = append(history, notice)
				r.record(notice)
			}
			continue
		}
		stalled = 0
		previous = current

		results := r.executeAll(ctx, resp.ToolCalls)
		ended := false
		for i, tc := range resp.ToolCalls {
			ended = ended || results[i].ends
			result.ToolCalls = append(result.ToolCalls, results[i].trace)
			toolMsg := Message{
				Role:       RoleTool,
				ToolCallID: tc.ID,
				Content:    results[i].content,
			}
			history = append(history, toolMsg)
			r.record(toolMsg)
			read = append(read, sourcesOf(results[i].content)...)
			if slices.Contains(r.cfg.SourceTools, tc.Name) && results[i].trace.Err == "" {
				consulted = true
			}
		}
		if ended {
			result.Text = resp.Text
			result.Messages = history
			return result, nil
		}
	}

	result.Truncated = true
	return r.closeBounded(ctx, answerPending(history, nil), result, boundSteps)
}

const (
	boundSteps    = "step budget"
	boundTokens   = "input token budget"
	boundRepeated = "repeated tool call"
)

// closingNotice is what the model reads once its run is cut on a bound.
const closingNotice = "You have used everything this answer may take (%s). Do not call any tool now. Answer from what is above: give what you established, say plainly what you could not find or finish and why, and suggest what the person could do next (a precision, a narrower question). Answer in their language."

// skippedCallNotice answers a call the run was cut before running: a
// provider refuses a history where a tool call has no result.
const skippedCallNotice = "Not run: this answer reached its budget before this call."

func answerPending(history []Message, calls []ToolCall) []Message {
	out := append([]Message(nil), history...)
	for _, tc := range calls {
		out = append(out, Message{Role: RoleTool, ToolCallID: tc.ID, Content: skippedCallNotice})
	}
	return out
}

func (r *Runner) closeBounded(ctx context.Context, history []Message, result Result, bound string) (Result, error) {
	result.Messages = history
	if !r.cfg.CloseOnBound {
		return result, nil
	}
	notice := Message{Role: RoleUser, Content: fmt.Sprintf(closingNotice, bound)}
	asked := append(slices.Clone(history), notice)
	resp, err := r.complete(ctx, CompletionRequest{
		System:   r.cfg.System,
		Messages: asked,
	})
	result.Usage.Add(resp.Usage)
	if err != nil || strings.TrimSpace(resp.Text) == "" {
		if err == nil {
			err = errors.New("the model answered nothing")
		}
		r.cfg.Logger.WarnContext(ctx, "agent: closing answer failed", "bound", bound, "error", err)
		r.cfg.Callback.OnError(fmt.Errorf("closing answer: %w", err))
		return result, nil
	}
	closing := Message{Role: RoleAssistant, Content: resp.Text}
	r.record(closing)
	result.Messages = append(asked, closing)
	result.Text = resp.Text
	result.Closed = true
	return result, nil
}

func (r *Runner) pendingSteer() []string {
	if r.cfg.Steer == nil {
		return nil
	}
	return r.cfg.Steer()
}

func (r *Runner) steer(ctx context.Context, history []Message, step int) []Message {
	if added := r.pendingSteer(); len(added) > 0 {
		r.cfg.Logger.InfoContext(ctx, "agent: steered", "step", step, "messages", len(added))
		return r.appendSteer(ctx, history, added, step)
	}
	return history
}

// appendSteer adds the person's messages after the last step. A tool result
// must directly follow the call that asked for it, so the messages come
// after every result of that step, which is where the loop stands.
func (r *Runner) appendSteer(ctx context.Context, history []Message, added []string, step int) []Message {
	for _, text := range added {
		text = strings.TrimSpace(text)
		if text == "" {
			continue
		}
		setPersonRequest(ctx, text)
		m := Message{Role: RoleUser, Content: text}
		history = append(history, m)
		r.record(m)
	}
	if cb, ok := r.cfg.Callback.(SteerCallback); ok {
		cb.OnSteer(step, added)
	}
	return history
}

// repeatedCallNotice stands in for the result of a call the model already
// made, with the same arguments, on the step before. The result it got then
// is still in the history; running the tool again would only send it twice.
const repeatedCallNotice = "This is the same call, with the same arguments, as your previous step. Its result has not changed and is above. Use it, or do something else."

// calledSet is what one step asked for, by tool name and arguments.
type calledSet map[string]struct{}

func calledSetOf(calls []ToolCall) calledSet {
	s := make(calledSet, len(calls))
	for _, c := range calls {
		s[c.Name+string(c.Arguments)] = struct{}{}
	}
	return s
}

// covers reports whether every call in next was already in s: the step
// asked for nothing it had not asked for the step before.
func (s calledSet) covers(next calledSet) bool {
	if len(s) == 0 || len(next) == 0 {
		return false
	}
	for k := range next {
		if _, ok := s[k]; !ok {
			return false
		}
	}
	return true
}

type toolOutcome struct {
	content string
	trace   ToolCallTrace
	ends    bool
}

// executeAll runs the calls of one model turn concurrently and returns the
// outcomes in request order, which is the order the provider requires the
// tool messages to appear in.
func (r *Runner) executeAll(ctx context.Context, calls []ToolCall) []toolOutcome {
	out := make([]toolOutcome, len(calls))
	var wg sync.WaitGroup
	for i, call := range calls {
		wg.Add(1)
		go func(i int, call ToolCall) {
			defer wg.Done()
			out[i] = r.executeOne(ctx, call)
		}(i, call)
	}
	wg.Wait()
	return out
}

func (r *Runner) executeOne(ctx context.Context, call ToolCall) toolOutcome {
	r.cfg.Callback.OnToolStart(call.Name, call.Arguments)
	started := time.Now()

	trace := ToolCallTrace{
		Name:      call.Name,
		Arguments: string(call.Arguments),
	}
	finish := func(content string, err error) toolOutcome {
		hit := false
		content, hit = r.redact(content, hit)
		trace.Metadata, hit = r.redactValue(trace.Metadata, hit)
		if hit {
			r.cfg.Logger.ErrorContext(ctx, "🔴 SECRET: masked a secret in a tool result", "tool", call.Name)
		}
		trace.DurationMs = time.Since(started).Milliseconds()
		trace.Result = content
		if err != nil {
			trace.Err, _ = r.redact(err.Error(), false)
			r.cfg.Logger.WarnContext(ctx, "agent: tool failed", "tool", call.Name, "duration_ms", trace.DurationMs, "error", err)
		} else {
			r.cfg.Logger.InfoContext(ctx, "agent: tool called", "tool", call.Name, "duration_ms", trace.DurationMs, "result_bytes", len(content))
		}
		r.cfg.Callback.OnToolEnd(trace)
		return toolOutcome{content: content, trace: trace}
	}

	tool, ok := r.tools[call.Name]
	if !ok {
		r.cfg.Logger.WarnContext(ctx, "agent: unknown tool requested", "tool", call.Name)
		return finish(fmt.Sprintf("error: unknown tool %q", call.Name), nil)
	}

	tctx, cancel := context.WithTimeout(ctx, r.cfg.ToolTimeout)
	defer cancel()

	res, err := tool.Execute(tctx, call.Arguments)
	if err != nil {
		// A tool error is reported to the model as a result rather than
		// raised: the model can then correct its arguments instead of the
		// run dying on a recoverable mistake.
		return finish(fmt.Sprintf("error: %v", err), err)
	}
	trace.Metadata = res.Metadata

	content, truncated := TruncateMiddle(res.Content, r.cfg.MaxToolResultBytes)
	if truncated {
		trace.Result = content
	}
	out := finish(content, nil)
	out.ends = res.Ends
	return out
}

// evict blanks tool results a later call has superseded. It runs before
// compaction because it is nearly free and preserves the exact wording of
// what remains, where a summary does not — and because dropping stale bytes
// may keep the history under the compaction threshold entirely.
func (r *Runner) evict(ctx context.Context, history []Message, step int) []Message {
	if r.cfg.ContextWindow <= 0 {
		return history
	}
	out, freed := EvictStale(history, r.cfg.EvictKeepRecent)
	if freed > 0 {
		r.cfg.Logger.InfoContext(ctx, "agent: stale tool results evicted", "step", step, "freed_tokens", freed)
		r.cfg.Callback.OnEvict(freed)
	}
	return out
}

// BudgetState is what maybeCompact knows about the run when it decides
// whether the fixed CompactAt fraction still applies.
type BudgetState struct {
	Steps      int
	MaxSteps   int
	ToolErrors int
	// Repeats is how many of the trailing tool calls repeat an earlier call
	// (same name and arguments) within the same window ToolErrors is counted
	// over. A run stuck retrying the same call is making no progress, and the
	// repeated results are the least valuable bytes in the window.
	Repeats int
}

// NoCompactBudget keeps Config.CompactAt as a fixed fraction, disabling the
// reactive adjustments DefaultCompactBudget makes. Pass it explicitly — a nil
// Config.CompactBudget installs DefaultCompactBudget instead.
func NoCompactBudget(BudgetState) float64 { return DefaultCompactAt }

// DefaultCompactBudget lowers the trigger fraction as MaxSteps approaches, so
// a run that is about to be truncated compacts proactively rather than being
// cut off holding a full window it never used again. It also lowers the
// fraction when the run is producing tool errors or repeating the same call,
// since that stretch of history is the least worth keeping. It is installed
// automatically by NewRunner; pass NoCompactBudget to opt out.
func DefaultCompactBudget(s BudgetState) float64 {
	frac := DefaultCompactAt
	if s.MaxSteps > 0 {
		remaining := float64(s.MaxSteps-s.Steps) / float64(s.MaxSteps)
		if remaining < 0.25 {
			frac = 0.6
		}
	}
	if s.ToolErrors >= 3 {
		frac -= 0.05
	}
	if s.Repeats >= 2 {
		frac -= 0.05
	}
	return frac
}

// maybeCompact shrinks the history when it approaches the context window,
// reporting whether it did and what the summarisation itself cost.
func (r *Runner) maybeCompact(ctx context.Context, history []Message, step int) ([]Message, bool, Usage, error) {
	if r.cfg.ContextWindow <= 0 || r.cfg.Compactor == nil {
		return history, false, Usage{}, nil
	}
	_, toolTokens := r.offered(history)
	used := EstimateMessages(r.cfg.System, history) + toolTokens
	fraction := r.cfg.CompactAt
	if r.cfg.CompactBudget != nil {
		fraction = r.cfg.CompactBudget(BudgetState{
			Steps:      step,
			MaxSteps:   r.cfg.MaxSteps,
			ToolErrors: toolErrorsIn(history, r.cfg.EvictKeepRecent),
			Repeats:    repeatedToolCallsIn(history, r.cfg.EvictKeepRecent),
		})
	}
	threshold := int(float64(r.cfg.ContextWindow) * fraction)
	if used < threshold {
		return history, false, Usage{}, nil
	}

	r.cfg.Callback.OnCompactStart(used, threshold)
	compacted, mem, usage, err := r.cfg.Compactor.Compact(ctx, r.cfg.System, history)
	if err != nil {
		return history, false, usage, err
	}
	if mem != nil && !mem.IsEmpty() && r.cfg.MemoryRecorder != nil {
		if err := r.cfg.MemoryRecorder.Append(*mem); err != nil {
			r.cfg.Logger.WarnContext(ctx, "agent: memory not recorded", "step", step, "error", err)
			r.cfg.Callback.OnError(fmt.Errorf("record memory: %w", err))
		}
	}
	_, toolTokens = r.offered(compacted)
	after := EstimateMessages(r.cfg.System, compacted) + toolTokens
	r.cfg.Logger.InfoContext(ctx, "agent: history compacted", "step", step, "tokens_before", used, "tokens_after", after, "threshold_tokens", threshold)
	if cb, ok := r.cfg.Callback.(HandoffCallback); ok {
		if h, found := HandoffOf(compacted); found {
			cb.OnHandoff(h)
		}
	}
	r.cfg.Callback.OnCompactEnd(used, after)
	return compacted, true, usage, nil
}

// toolErrorsIn counts tool results prefixed "error: " within the last
// keepRecent messages — the stretch a budget decision should react to, not
// errors from earlier in a long-since-recovered run.
func toolErrorsIn(history []Message, keepRecent int) int {
	start := len(history) - keepRecent
	if start < 0 {
		start = 0
	}
	n := 0
	for _, m := range history[start:] {
		if m.Role == RoleTool && strings.HasPrefix(m.Content, "error: ") {
			n++
		}
	}
	return n
}

// repeatedToolCallsIn counts tool calls within the last keepRecent messages
// whose name and arguments match an earlier call in that same window — the
// model re-running something it already tried, rather than making progress.
func repeatedToolCallsIn(history []Message, keepRecent int) int {
	start := len(history) - keepRecent
	if start < 0 {
		start = 0
	}
	seen := map[string]bool{}
	repeats := 0
	for _, m := range history[start:] {
		for _, call := range m.ToolCalls {
			key := call.Name + string(call.Arguments)
			if seen[key] {
				repeats++
				continue
			}
			seen[key] = true
		}
	}
	return repeats
}

// complete streams the model call when both the client and the caller
// support it, and otherwise falls back to a single blocking call.
func (r *Runner) complete(ctx context.Context, req CompletionRequest) (CompletionResponse, error) {
	if !r.cfg.Stream {
		return r.cfg.Client.Complete(ctx, req)
	}
	sc, ok := r.cfg.Client.(StreamingClient)
	if !ok {
		return r.cfg.Client.Complete(ctx, req)
	}
	return sc.CompleteStream(ctx, req, r.cfg.Callback.OnTextDelta)
}

// record persists a message, reporting a failure without ending the run:
// losing the ability to resume is worse than losing the work in progress.
func (r *Runner) record(m Message) {
	if r.cfg.Recorder == nil {
		return
	}
	if err := r.cfg.Recorder.Append(m); err != nil {
		r.cfg.Callback.OnError(fmt.Errorf("record message: %w", err))
	}
}

func (r *Runner) redact(text string, hit bool) (string, bool) {
	if r.cfg.Redact == nil {
		return text, hit
	}
	masked, found := r.cfg.Redact(text)
	return masked, hit || found
}

// redactValue masks every string inside a tool's metadata, which the window
// shows as it is.
func (r *Runner) redactValue(v map[string]any, hit bool) (map[string]any, bool) {
	if r.cfg.Redact == nil || v == nil {
		return v, hit
	}
	out := make(map[string]any, len(v))
	for k, val := range v {
		out[k], hit = r.redactAny(val, hit)
	}
	return out, hit
}

func (r *Runner) redactAny(v any, hit bool) (any, bool) {
	switch t := v.(type) {
	case string:
		return r.redact(t, hit)
	case []string:
		out := make([]string, len(t))
		for i, s := range t {
			out[i], hit = r.redact(s, hit)
		}
		return out, hit
	case []any:
		out := make([]any, len(t))
		for i, e := range t {
			out[i], hit = r.redactAny(e, hit)
		}
		return out, hit
	case map[string]any:
		return r.redactValue(t, hit)
	}
	return v, hit
}
