package host

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/a2aproject/a2a-go/a2a"
	"github.com/a2aproject/a2a-go/a2asrv"
	"github.com/a2aproject/a2a-go/a2asrv/eventqueue"
	"github.com/google/uuid"

	"github.com/lalternativefabrique/cortex/agent"
	"github.com/lalternativefabrique/cortex/mcp"
	"github.com/lalternativefabrique/cortex/recall"
)

// executor answers one A2A task as one turn of the agent. The answer is one
// artifact, "answer", streamed in text chunks; every tool call is its own
// "tool-call" artifact carrying what it was asked and what it returned.
type executor struct {
	host *Host
}

var _ a2asrv.AgentExecutor = (*executor)(nil)

func (e *executor) Execute(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue) error {
	turn := Turn{TaskID: reqCtx.TaskID, ContextID: reqCtx.ContextID, Message: reqCtx.Message, Resumed: reqCtx.StoredTask != nil}
	if !turn.Resumed {
		if err := queue.Write(ctx, a2a.NewStatusUpdateEvent(turn, a2a.TaskStateSubmitted, nil)); err != nil {
			return err
		}
	}
	ctx, stop := untilCallerLeaves(ctx)
	defer stop()
	emit := func(ctx context.Context, ev a2a.Event) error { return queue.Write(ctx, ev) }
	err := e.host.turns.Dispatch(ctx, turn, emit)
	if err == nil || ctx.Err() != nil {
		return err
	}
	turnLogger(e.host, turn).WarnContext(ctx, "cortex: turn not run", "error", err)
	return finish(ctx, emit, turn, a2a.TaskStateFailed, err.Error())
}

// run answers one turn as one run of the agent, on the instance that took it.
func (h *Host) run(ctx context.Context, turn Turn, emit Emit) error {
	subject, headers, turnContext := metadata(turn.Message)
	ctx = withTurnToken(ctx, turn.Message)
	log := turnLogger(h, turn).With("subject", subject)
	started := time.Now()
	log.InfoContext(ctx, "cortex: task started", "resumed", turn.Resumed)
	end := func(state a2a.TaskState, why string) error {
		logTaskEnd(ctx, log, state, why, time.Since(started))
		return finish(ctx, emit, turn, state, why)
	}
	fail := func(err error) error {
		logTaskEnd(ctx, log, a2a.TaskStateFailed, err.Error(), time.Since(started))
		return finish(ctx, emit, turn, a2a.TaskStateFailed, callerMessage(err))
	}

	if turn.Message.Role != a2a.MessageRoleUser {
		return end(a2a.TaskStateFailed, "the message must come from the user")
	}

	files, err := messageFiles(turn.Message)
	if err != nil {
		return end(a2a.TaskStateFailed, err.Error())
	}
	ctx = withTurnFiles(ctx, files)
	asked := messageText(turn.Message)
	if asked == "" && len(files) == 0 {
		return end(a2a.TaskStateFailed, "a text message is required")
	}
	if turnTokenExpired(TurnToken(ctx), time.Now()) {
		return end(a2a.TaskStateFailed, "this turn waited longer than the identity lent to it lasts; send it again")
	}
	if err := emit(ctx, a2a.NewStatusUpdateEvent(turn, a2a.TaskStateWorking, nil)); err != nil {
		return err
	}
	log.InfoContext(ctx, "cortex: task working")

	meta := turn.Message.Metadata
	skillName, _ := meta[SkillKey].(string)
	tools, err := h.turnTools(ctx, TurnInfo{
		TaskID: turn.TaskID, ContextID: turn.ContextID, Subject: subject, Token: TurnToken(ctx),
		Skill: strings.TrimSpace(skillName), Metadata: meta, Files: files,
	})
	if err != nil {
		return end(a2a.TaskStateFailed, err.Error())
	}
	var memory *recall.Recorder
	if h.cfg.Recall != nil && subject != "" && recallWanted(meta) {
		scope := recall.Scope{Subject: subject, Agent: h.cfg.Agent.Name}
		tools = append(tools, recall.NewTool(h.cfg.Recall, scope))
		memory = recall.NewRecorder(ctx, h.cfg.Recall, scope, turn.ContextID)
	}
	person := h.personOf(subject, meta)
	provider := h.cfg.Provider
	var upstream string
	bounds := runBounds{steps: h.cfg.MaxSteps, inputTokens: max(h.cfg.MaxInputTokens, 0)}
	base := h.withProfile(ctx, log, instructions(h.cfg.Agent.Instructions, h.appInstructionsNow()), person)
	system := instructions(base, turnContext)
	schema, hasSchema, err := outputSchema(meta)
	if err != nil {
		return end(a2a.TaskStateFailed, err.Error())
	}
	if name := skillName; strings.TrimSpace(name) != "" {
		_, skills := h.declaredSkills()
		declared, ok := skills[strings.TrimSpace(name)]
		if !ok {
			return end(a2a.TaskStateFailed, fmt.Sprintf("this agent declares no skill %q", name))
		}
		if err := declared.checkInput(asked); err != nil {
			return end(a2a.TaskStateFailed, err.Error())
		}
		log = log.With("skill", declared.ID)
		system = instructions(instructions(base, declared.Instructions), turnContext)
		if schema2, ok := declared.outputSchema(); ok {
			schema, hasSchema = schema2, true
		}
		if declared.Model != "" {
			provider.Model = declared.Model
		}
		upstream = declared.Provider
		bounds = bounds.tightened(declared.MaxSteps, declared.MaxInputTokens)
		if declared.ReasoningEffort != "" {
			provider.ReasoningEffort = declared.ReasoningEffort
		}
		if declared.Temperature != nil {
			provider.Temperature = declared.Temperature
		}
	}
	if model, _ := meta[ModelKey].(string); strings.TrimSpace(model) != "" {
		provider.Model = strings.TrimSpace(model)
	}
	provider = h.providerServing(ctx, provider, upstream)
	effort, err := reasoningEffort(meta, provider)
	if err != nil {
		return end(a2a.TaskStateFailed, err.Error())
	}
	provider.ReasoningEffort = effort
	log = log.With("model", provider.Model)
	client, err := agent.NewClient(provider)
	if err == nil {
		client, err = agent.WithFallbacks(client, h.cfg.Fallbacks...)
	}
	if err != nil {
		return end(a2a.TaskStateFailed, err.Error())
	}
	var respond *respondTool
	if hasSchema {
		respond, err = newRespondTool(schema)
		if err != nil {
			return end(a2a.TaskStateFailed, err.Error())
		}
		tools = append(tools, respond)
		system = withRespondInstruction(system)
	}
	stream := &stream{ctx: ctx, emit: emit, task: turn, memory: memory, answer: a2a.NewArtifactID(), usage: a2a.NewArtifactID(), structured: respond != nil}
	runnerFor := func(b runBounds) (*agent.Runner, error) {
		return agent.NewRunner(agent.Config{
			Client:         client,
			Tools:          tools,
			System:         system,
			MaxSteps:       b.steps,
			MaxInputTokens: b.inputTokens,
			ForceTool:      b.forceTool,
			ContextWindow:  h.cfg.ContextWindow,
			Stream:         true,
			Callback:       stream,
			CloseOnBound:   respond == nil,
			SourceTools:    h.cfg.SourceTools,
			Logger:         log,
		})
	}
	runner, err := runnerFor(bounds)
	if err != nil {
		return end(a2a.TaskStateFailed, err.Error())
	}

	asked = withFilesNote(asked, files)
	if bounds.inputTokens > 0 && agent.EstimateTokens(asked) > bounds.inputTokens {
		return end(a2a.TaskStateFailed, fmt.Sprintf("the message alone is about %d tokens, over the %d this turn may send to the model", agent.EstimateTokens(asked), bounds.inputTokens))
	}
	asking := agent.Message{Role: agent.RoleUser, Content: asked}
	conversation := turn.Conversation()
	past, err := h.history.Load(ctx, conversation)
	if err != nil {
		log.WarnContext(ctx, "cortex: history not loaded", "error", err)
	}
	history := append(past, asking)
	memory.Said(turn.Message.ID, "user", asked)
	h.observe(ctx, log, person, turn, asked)
	stream.learn = func() { h.learn(ctx, log, client, person) }

	runWith := withAttacher(mcp.WithHeaders(ctx, headers), stream)
	res, err := runner.Run(runWith, history)
	if respond != nil {
		return h.endStructured(ctx, end, fail, stream, respond, runnerFor, bounds, runWith, conversation, asking, history, res, err)
	}
	if err != nil {
		return fail(err)
	}
	h.remember(ctx, log, conversation, asking, res.Text)
	memory.Said(uuid.NewString(), "assistant", res.Text)
	stream.learn()

	if err := stream.close(res.Text); err != nil {
		return err
	}
	return end(a2a.TaskStateCompleted, "")
}

func (h *Host) remember(ctx context.Context, log *slog.Logger, conversation string, asking agent.Message, answer string) {
	if err := h.history.Append(ctx, conversation, asking, agent.Message{Role: agent.RoleAssistant, Content: answer}); err != nil {
		log.WarnContext(ctx, "cortex: history not saved", "error", err)
	}
}

// endStructured finishes a turn that asked for an output schema: the answer
// is what respond recorded. A turn that ended in text instead is reminded
// to call respond, a bounded number of times, each on the few steps a
// reminder needs and on what is left of the turn's token budget: a reminder
// is not a fresh run.
func (h *Host) endStructured(ctx context.Context, end func(a2a.TaskState, string) error, fail func(error) error, stream *stream, respond *respondTool,
	runnerFor func(runBounds) (*agent.Runner, error), bounds runBounds, runCtx context.Context, conversation string, asking agent.Message, history []agent.Message, res agent.Result, err error,
) error {
	spent := res.Usage.Input
	for reminders := 0; ; reminders++ {
		if answer, ok := respond.recorded(); ok {
			h.remember(ctx, slog.Default(), conversation, asking, string(answer))
			stream.memory.Said(uuid.NewString(), "assistant", string(answer))
			stream.learn()
			if err := stream.data(answer); err != nil {
				return err
			}
			return end(a2a.TaskStateCompleted, "")
		}
		if err != nil {
			return fail(err)
		}
		if reminders == maxRespondReminders {
			return end(a2a.TaskStateFailed, "the agent did not answer in the required format")
		}
		left, ok := bounds.remaining(spent)
		if !ok {
			return end(a2a.TaskStateFailed, "the agent did not answer in the required format within its token budget")
		}
		runner, runnerErr := runnerFor(left)
		if runnerErr != nil {
			return fail(runnerErr)
		}
		history = append(history,
			agent.Message{Role: agent.RoleAssistant, Content: res.Text},
			agent.Message{Role: agent.RoleUser, Content: respondReminder})
		res, err = runner.Run(runCtx, history)
		spent += res.Usage.Input
	}
}

// runBounds is what one run may spend: model calls and input tokens. Zero
// is unbounded, or cortex's default where it has one.
type runBounds struct {
	steps       int
	inputTokens int
	// forceTool is the tool every step of the run must call.
	forceTool string
}

// tightened applies a skill's own bounds over the agent's, where it declares
// them.
func (b runBounds) tightened(steps, inputTokens int) runBounds {
	if steps > 0 {
		b.steps = steps
	}
	if inputTokens > 0 {
		b.inputTokens = inputTokens
	}
	return b
}

// reminderSteps is what a respond reminder may spend in model calls: one to
// answer, one to correct an answer the schema refused.
const reminderSteps = 2

// remaining is the bounds of a reminder after spent input tokens, and false
// once a token budget is used up.
func (b runBounds) remaining(spent int) (runBounds, bool) {
	left := runBounds{steps: reminderSteps, forceTool: respondName}
	if b.inputTokens > 0 {
		left.inputTokens = b.inputTokens - spent
		if left.inputTokens <= 0 {
			return left, false
		}
	}
	return left, true
}

func (e *executor) Cancel(ctx context.Context, reqCtx *a2asrv.RequestContext, queue eventqueue.Queue) error {
	turn := Turn{TaskID: reqCtx.TaskID, ContextID: reqCtx.ContextID}
	turnLogger(e.host, turn).InfoContext(ctx, "cortex: task canceled")
	return finish(ctx, func(ctx context.Context, ev a2a.Event) error { return queue.Write(ctx, ev) }, turn, a2a.TaskStateCanceled, "")
}

func turnLogger(h *Host, turn Turn) *slog.Logger {
	return slog.Default().With(
		"agent", h.cfg.Agent.Name,
		"context_id", turn.ContextID,
		"task_id", string(turn.TaskID),
	)
}

// callerMessage is what a failed turn tells its caller: a model endpoint's
// address and its error bodies stay in the log.
func callerMessage(err error) string {
	var api *agent.APIError
	switch {
	case errors.Is(err, agent.ErrUnreachable):
		return agent.ErrUnreachable.Error()
	case errors.As(err, &api) && api.StatusCode != http.StatusUnauthorized:
		return fmt.Sprintf("the model endpoint returned HTTP %d", api.StatusCode)
	}
	return err.Error()
}

func logTaskEnd(ctx context.Context, log *slog.Logger, state a2a.TaskState, why string, took time.Duration) {
	ms := took.Milliseconds()
	if state == a2a.TaskStateFailed {
		log.ErrorContext(ctx, "cortex: task failed", "duration_ms", ms, "error", why)
		return
	}
	log.InfoContext(ctx, "cortex: task "+string(state), "duration_ms", ms)
}

// finish closes the task; a2a-go ends a stream on a final event only.
func finish(ctx context.Context, emit Emit, turn Turn, state a2a.TaskState, why string) error {
	var msg *a2a.Message
	if why != "" {
		msg = a2a.NewMessageForTask(a2a.MessageRoleAgent, turn, a2a.TextPart{Text: why})
	}
	ev := a2a.NewStatusUpdateEvent(turn, state, msg)
	ev.Final = true
	return emit(ctx, ev)
}

func messageText(msg *a2a.Message) string {
	if msg == nil {
		return ""
	}
	var parts []string
	for _, p := range msg.Parts {
		if t, ok := p.(a2a.TextPart); ok {
			parts = append(parts, t.Text)
		}
	}
	return strings.TrimSpace(strings.Join(parts, "\n"))
}

func instructions(base, turnContext string) string {
	if turnContext == "" {
		return base
	}
	return strings.TrimSpace(base + "\n\n" + turnContext)
}

func metadata(msg *a2a.Message) (string, mcp.Headers, string) {
	if msg == nil {
		return "", nil, ""
	}
	subject, _ := msg.Metadata[SubjectKey].(string)
	turnContext, _ := msg.Metadata[TurnContextKey].(string)
	return strings.TrimSpace(subject), mcpHeaders(msg.Metadata[MCPHeadersKey]), strings.TrimSpace(turnContext)
}

// mcpHeaders reads the caller's headers: a map of header to value goes to
// every server; a map of server to such a map goes to that server only.
func mcpHeaders(raw any) mcp.Headers {
	m, _ := raw.(map[string]any)
	out := mcp.Headers{}
	for k, v := range m {
		switch v := v.(type) {
		case string:
			if out["*"] == nil {
				out["*"] = map[string]string{}
			}
			out["*"][k] = v
		case map[string]any:
			for h, hv := range v {
				if s, ok := hv.(string); ok {
					if out[k] == nil {
						out[k] = map[string]string{}
					}
					out[k][h] = s
				}
			}
		}
	}
	return out
}

// stream writes the turn to the task as it happens.
type stream struct {
	agent.NopCallback
	ctx    context.Context
	emit   Emit
	task   Turn
	memory *recall.Recorder
	// learn derives the person's profile once the answer is recorded.
	learn  func()
	answer a2a.ArtifactID
	// usage is the one artifact the running total replaces after each call.
	usage a2a.ArtifactID
	// structured holds text back: the answer is what respond records.
	structured bool

	mu        sync.Mutex
	stepStart time.Time
	started   bool
	// pending is the latest chunk, held back so the last one can be marked
	// lastChunk without an empty part after it.
	pending string
	spent   agent.Usage
	calls   int
}

func (s *stream) OnStepStart(int) {
	s.mu.Lock()
	s.stepStart = time.Now()
	s.mu.Unlock()
}

// OnModelEnd reports each model step as a "step" artifact: what the model
// reasoned, which tools it asked for, what it cost in tokens and how long it
// took, so a caller can follow the turn's thinking.
func (s *stream) OnModelEnd(step int, _ string, reasoning string, toolCalls []agent.ToolCall, usage agent.Usage) {
	names := make([]string, 0, len(toolCalls))
	for _, c := range toolCalls {
		names = append(names, c.Name)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	data := map[string]any{
		"step":                step,
		"reasoning":           reasoning,
		"tool_calls":          names,
		"input_tokens":        usage.Input,
		"cached_input_tokens": usage.CachedInput,
		"output_tokens":       usage.Output,
	}
	if !s.stepStart.IsZero() {
		data["duration_ms"] = time.Since(s.stepStart).Milliseconds()
	}
	ev := a2a.NewArtifactEvent(s.task, a2a.DataPart{Data: data})
	ev.Artifact.Name = "step"
	if err := s.emit(s.ctx, ev); err != nil {
		slog.Warn("host: step not reported", "step", step, "error", err)
	}
	s.spent.Add(usage)
	s.calls++
	total := a2a.NewArtifactUpdateEvent(s.task, s.usage, a2a.DataPart{Data: map[string]any{
		"model_calls":         s.calls,
		"input_tokens":        s.spent.Input,
		"cached_input_tokens": s.spent.CachedInput,
		"output_tokens":       s.spent.Output,
		"total_tokens":        s.spent.Input + s.spent.Output,
	}})
	total.Artifact.Name = "usage"
	total.Append = false
	if err := s.emit(s.ctx, total); err != nil {
		slog.Warn("host: running usage not reported", "step", step, "error", err)
	}
}

func (s *stream) OnTextDelta(text string) {
	if text == "" || s.structured {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != "" {
		_ = s.emit(s.ctx, s.chunk(s.pending, false))
	}
	s.pending = text
}

func (s *stream) chunk(text string, last bool) *a2a.TaskArtifactUpdateEvent {
	ev := a2a.NewArtifactUpdateEvent(s.task, s.answer, a2a.TextPart{Text: text})
	ev.Artifact.Name = "answer"
	ev.Append = s.started
	ev.LastChunk = last
	s.started = true
	return ev
}

// close sends the held-back chunk as the last one, or the whole text when
// the model streamed none.
func (s *stream) close(text string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.pending != "" {
		text, s.pending = s.pending, ""
	} else if s.started {
		return nil
	}
	return s.emit(s.ctx, s.chunk(text, true))
}

// data sends a structured answer as the answer artifact's one data part.
func (s *stream) data(answer json.RawMessage) error {
	var decoded any
	if err := json.Unmarshal(answer, &decoded); err != nil {
		return err
	}
	part := a2a.DataPart{Data: map[string]any{"value": decoded}}
	if object, ok := decoded.(map[string]any); ok {
		part = a2a.DataPart{Data: object}
	}
	ev := a2a.NewArtifactEvent(s.task, part)
	ev.Artifact.Name = "answer"
	ev.LastChunk = true
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.emit(s.ctx, ev)
}

func (s *stream) OnToolEnd(trace agent.ToolCallTrace) {
	if s.structured && trace.Name == respondName {
		return
	}
	s.memory.OnToolEnd(trace)
	var args any = trace.Arguments
	var decoded any
	if json.Unmarshal([]byte(trace.Arguments), &decoded) == nil {
		args = decoded
	}
	data := map[string]any{"tool": trace.Name, "arguments": args, "result": trace.Result}
	if trace.Err != "" {
		data["error"] = trace.Err
	}
	ev := a2a.NewArtifactEvent(s.task, a2a.DataPart{Data: data})
	ev.Artifact.Name = "tool-call"
	s.mu.Lock()
	defer s.mu.Unlock()
	if err := s.emit(s.ctx, ev); err != nil {
		slog.Warn("host: tool call not reported", "tool", trace.Name, "error", err)
	}
}

func (h *Host) providerServing(ctx context.Context, p agent.Provider, upstream string) agent.Provider {
	if p.Model != h.cfg.Provider.Model {
		p.Contract = nil
	}
	if h.cfg.ProviderFor == nil || (upstream == "" && p.Model == h.cfg.Provider.Model) {
		return p
	}
	other, ok := h.cfg.ProviderFor(ctx, p.Model, upstream)
	if !ok {
		return p
	}
	if other.Model == "" {
		other.Model = p.Model
	}
	if other.ReasoningEffort == "" {
		other.ReasoningEffort = p.ReasoningEffort
	}
	if other.Temperature == nil {
		other.Temperature = p.Temperature
	}
	return other
}
