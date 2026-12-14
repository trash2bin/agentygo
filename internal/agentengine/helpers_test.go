package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

type countingStore struct {
	*store.Memory
	mu       sync.Mutex
	saved    []core.SessionState
	failPlan atomic.Bool
	failNext atomic.Bool
}

func (s *countingStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if s.failNext.Swap(false) {
		return errors.New("save state failed")
	}
	s.mu.Lock()
	s.saved = append(s.saved, state)
	s.mu.Unlock()
	return s.Memory.CommitTurn(ctx, state, messages)
}

func (s *countingStore) ResolveBudget(ctx context.Context, userID string) (core.Budget, error) {
	if s.failPlan.Load() {
		return core.Budget{}, errors.New("plan resolver unavailable")
	}
	return s.Memory.ResolveBudget(ctx, userID)
}

func (s *countingStore) savedStates() []core.SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]core.SessionState(nil), s.saved...)
}

type gatedResultSink struct {
	testStore
	sessionID string
	armed     atomic.Bool
	entered   chan struct{}
	release   chan struct{}
}

func (sink *gatedResultSink) AppendSession(ctx context.Context, record store.SessionRecord) error {
	if record.ID == sink.sessionID && sink.armed.Swap(false) {
		close(sink.entered)
		<-sink.release
	}
	return sink.testStore.AppendSession(ctx, record)
}

type blockingDiscoverProvider struct {
	started chan struct{}
	once    sync.Once
}

func (p *blockingDiscoverProvider) Discover(ctx context.Context, _ []string) ([]core.ToolDef, error) {
	p.once.Do(func() { close(p.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *blockingDiscoverProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"listings":[]}`), nil
}

func startSlot(service *Engine, conversationID string) (int, string) {
	service.mu.Lock()
	defer service.mu.Unlock()
	return len(service.sessions), service.byConversation[conversationID]
}

func startTrace(t *testing.T, service *Engine, storage *countingStore) (int, int, int, int) {
	t.Helper()
	service.mu.Lock()
	sessions, slots := len(service.sessions), len(service.byConversation)
	service.mu.Unlock()
	return len(storage.savedStates()), len(storage.SessionRecords()), sessions, slots
}

func startParked(t *testing.T, service *Engine, userID string) Session {
	t.Helper()
	parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: userID, Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, parked.Events, core.EventInteraction)
	return parked
}

func startParkedState(t *testing.T, storage testStore, sessionID string) core.SessionState {
	t.Helper()
	state, err := storage.LoadState(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}
	if state.Status != core.StatusWaiting || state.PendingInput == nil {
		t.Fatalf("session is not parked: status=%q pending=%+v", state.Status, state.PendingInput)
	}
	return state
}

func assertParkedUntouched(t *testing.T, storage testStore, parked Session, before core.SessionState) {
	t.Helper()
	after := startParkedState(t, storage, parked.ID)
	if after.UpdatedAtUnix != before.UpdatedAtUnix || after.ExpiresAtUnixMillis != before.ExpiresAtUnixMillis {
		t.Fatalf("parked session was rewritten: before=%d/%d after=%d/%d", before.UpdatedAtUnix, before.ExpiresAtUnixMillis, after.UpdatedAtUnix, after.ExpiresAtUnixMillis)
	}
	if after.PendingInput.ID != before.PendingInput.ID {
		t.Fatalf("parked pending input = %q, want %q", after.PendingInput.ID, before.PendingInput.ID)
	}
	select {
	case event, ok := <-parked.Events:
		t.Fatalf("parked stream got event %+v (open=%v) while the new session was not started", event, ok)
	default:
	}
}

type startFailureCase struct {
	name       string
	start      func(t *testing.T, model llm.Client) (*Engine, *countingStore)
	wantReason string
}

func startFailureCases() []startFailureCase {
	return []startFailureCase{
		{
			name: "plan resolver fails",
			start: func(t *testing.T, model llm.Client) (*Engine, *countingStore) {
				storage := &countingStore{Memory: testMemoryStore()}
				storage.failPlan.Store(true)
				service := newTestService(t, model, &fakeProvider{}, storage)
				_ = service.RegisterFront("cli")
				return service, storage
			},
			wantReason: "plan resolver unavailable",
		},
		{
			name: "budget is incomplete",
			start: func(t *testing.T, model llm.Client) (*Engine, *countingStore) {
				storage := &countingStore{Memory: store.NewMemory(core.Budget{})}
				service := newTestService(t, model, &fakeProvider{}, storage)
				_ = service.RegisterFront("cli")
				return service, storage
			},
			wantReason: "resolved budget is incomplete",
		},
		{
			name: "tool discovery fails",
			start: func(t *testing.T, model llm.Client) (*Engine, *countingStore) {
				storage := &countingStore{Memory: testMemoryStore()}
				service := newTestService(t, model, &fakeProvider{failDiscover: 1}, storage)
				_ = service.RegisterFront("cli")
				return service, storage
			},
			wantReason: "parser unavailable",
		},
	}
}

func collectUntilCompleted(t *testing.T, events <-chan core.Event) []core.Event {
	t.Helper()
	var collected []core.Event
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("event channel closed before completed: %+v", collected)
			}
			collected = append(collected, event)
			if event.Kind == core.EventFailed {
				t.Fatalf("session failed: %s", event.Error)
			}
			if event.Kind == core.EventCompleted {
				return collected
			}
		case <-deadline:
			t.Fatalf("timed out waiting for completed: %+v", collected)
		}
	}
}

func newTestService(t *testing.T, model llm.Client, provider *fakeProvider, storage testStore) *Engine {
	t.Helper()
	return newTestServiceLoop(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
}

func newTestServiceLoop(t *testing.T, model llm.Client, provider *fakeProvider, storage testStore, loop LoopConfig) *Engine {
	t.Helper()
	return newServiceWithProvider(t, model, provider, storage, loop)
}

func newServiceWithProvider(t *testing.T, model llm.Client, provider tools.ToolProvider, storage testStore, loop LoopConfig) *Engine {
	t.Helper()
	return newServiceWithGuard(t, model, provider, storage, loop, passGuard{})
}

func newServiceWithGuard(t *testing.T, model llm.Client, provider tools.ToolProvider, storage testStore, loop LoopConfig, guard Guard) *Engine {
	t.Helper()
	return newEngine(t, Deps{
		LLM: model, Tools: staticProvider(provider), Sessions: storage, Plans: storage, Conversations: storage, SessionSink: storage, UsageSink: storage,
		Guard: guard, Meter: meter.NewMemory(), Loop: loop,
	})
}

func newServiceWithOptions(t *testing.T, model llm.Client, provider tools.ToolProvider, storage testStore, options Options) *Engine {
	t.Helper()
	return newEngine(t, Deps{
		LLM: model, Tools: staticProvider(provider), Sessions: storage, Plans: storage, Conversations: storage, SessionSink: storage, UsageSink: storage,
		Guard: passGuard{}, Meter: meter.NewMemory(), Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2}, Options: options,
	})
}

func staticProvider(provider tools.ToolProvider) func(core.SessionRef) tools.ToolProvider {
	return func(core.SessionRef) tools.ToolProvider { return provider }
}

func newEngine(t *testing.T, deps Deps) *Engine {
	t.Helper()
	service, err := New(deps)
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func testMemoryStore() *store.Memory {
	return store.NewMemory(core.Budget{MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 60000, Thinking: core.ThinkingMedium, Model: "fake", Pool: "free"})
}

func toolMessage(name, id, arguments string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(arguments)}}}}
}

func assertToolCallsHaveResults(t *testing.T, history []core.Message) {
	t.Helper()
	for i, message := range history {
		if message.Role == core.RoleAssistant && len(toolCalls(message)) > 0 {
			if i+1 == len(history) || history[i+1].Role != core.RoleTool {
				t.Fatalf("tool calls at %d are not immediately followed by results: %+v", i, history)
			}
		}
	}
}

func assertTerminalNotWaiting(t *testing.T, runtime *runtimeSession, storage testStore, status core.SessionStatus) {
	t.Helper()
	runtime.mu.Lock()
	phase, runtimeStatus, pending := runtime.phase, runtime.state.Status, runtime.state.PendingInput
	runtime.mu.Unlock()
	if phase != phaseDone || pending != nil || runtimeStatus != status {
		t.Fatalf("runtime phase=%s status=%q pending=%+v", phase, runtimeStatus, pending)
	}
	stored, err := storage.LoadState(context.Background(), runtime.id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != status || stored.PendingInput != nil {
		t.Fatalf("stored state = %+v", stored)
	}
}

func readTerminal(t *testing.T, events <-chan core.Event) core.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("event channel closed before terminal event")
			}
			if event.Kind == core.EventCompleted || event.Kind == core.EventFailed || event.Kind == core.EventCancelled {
				return event
			}
		case <-deadline:
			t.Fatal("timed out waiting for terminal event")
		}
	}
}

func readKind(t *testing.T, events <-chan core.Event, kind core.EventKind) core.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("event channel closed before %q", kind)
			}
			if event.Kind == kind {
				return event
			}
			if event.Kind == core.EventFailed {
				t.Fatalf("session failed before %q: %s", kind, event.Error)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q", kind)
		}
	}
}

func commitState(t *testing.T, storage store.SessionStore, state core.SessionState, messages []core.Message) {
	t.Helper()
	stored, err := storage.LoadState(context.Background(), state.ID)
	switch {
	case err == nil && stored.CommitSeq >= state.CommitSeq:
		state.CommitSeq = stored.CommitSeq + 1
	case err != nil && !errors.Is(err, store.ErrNotFound):
		t.Fatalf("load stored state: %v", err)
	}
	if err := storage.CommitTurn(context.Background(), state, messages); err != nil {
		t.Fatalf("commit state: %v", err)
	}
}

func noAskEngine(t *testing.T, model llm.Client, provider tools.ToolProvider, storage testStore) *Engine {
	t.Helper()
	return newEngine(t, Deps{
		LLM: model, Tools: staticProvider(provider), Sessions: storage, Plans: storage, Conversations: storage,
		SessionSink: storage, UsageSink: storage, Guard: passGuard{}, Meter: meter.NewMemory(),
		Loop:    LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
		Options: Options{DisableAskUser: true},
	})
}

func offeredToolNames(request llm.Request) map[string]bool {
	names := make(map[string]bool, len(request.Tools))
	for _, definition := range request.Tools {
		names[definition.Name] = true
	}
	return names
}

func assertToolNotOffered(t *testing.T, requests []llm.Request, name string) {
	t.Helper()
	if len(requests) == 0 {
		t.Fatal("model was not called")
	}
	for i, request := range requests {
		if offeredToolNames(request)[name] {
			t.Fatalf("request %d offers tool %q", i, name)
		}
	}
}

func toolResultFor(history []core.Message, callID string) *core.ToolResult {
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.CallID == callID {
				return part.ToolResult
			}
		}
	}
	return nil
}

const questionArgs = `{"free_text":[{"id":"category","title":"Which category?","required":true}]}`

func newParkedService(t *testing.T, model llm.Client) (*Engine, *store.Memory) {
	t.Helper()
	storage := testMemoryStore()
	return newStoreService(t, storage, model), storage
}

func newStoreService(t *testing.T, storage testStore, model llm.Client) *Engine {
	t.Helper()
	guard := passGuard{}
	service, err := New(Deps{
		LLM: model, Tools: staticProvider(testToolProvider{}), Sessions: storage, Plans: storage, Conversations: storage,
		SessionSink: storage, UsageSink: storage, Guard: guard,
		Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	return service
}

func askUserCall(callID string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
		Kind:     "tool_call",
		ToolCall: &core.ToolCall{ID: callID, Name: "ask_user", Arguments: json.RawMessage(questionArgs)},
	}}}
}

func answerMessage(text string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: text}}}
}

func awaitCondition(timeout time.Duration, condition func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if condition() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitParked(t *testing.T, storage *store.Memory, sessionID string, timeout time.Duration) core.SessionState {
	t.Helper()
	var state core.SessionState
	loaded := awaitCondition(timeout, func() bool {
		current, err := storage.LoadState(context.Background(), sessionID)
		if err != nil {
			return false
		}
		state = current
		return current.Status != "running"
	})
	if !loaded {
		state, _ = storage.LoadState(context.Background(), sessionID)
	}
	return state
}

func askUserPair(first, second string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: first, Name: "ask_user", Arguments: json.RawMessage(questionArgs)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: second, Name: "ask_user", Arguments: json.RawMessage(questionArgs)}},
	}}
}

func newServiceWithSink(t *testing.T, model llm.Client, provider tools.ToolProvider, sink store.SessionSink, storage testStore) *Engine {
	t.Helper()
	guard := passGuard{}
	service, err := New(Deps{
		LLM: model, Tools: staticProvider(provider), Sessions: storage, Plans: storage, Conversations: storage,
		SessionSink: sink, UsageSink: storage, Guard: guard,
		Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	return service
}

func textChunks(count int) []llm.StreamEvent {
	chunks := make([]llm.StreamEvent, 0, count)
	for range count {
		chunks = append(chunks, llm.StreamEvent{Kind: core.EventText, Text: "chunk"})
	}
	return chunks
}

func drainKinds(t *testing.T, events <-chan core.Event) []core.EventKind {
	t.Helper()
	kinds := make([]core.EventKind, 0, 4)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return kinds
			}
			kinds = append(kinds, event.Kind)
		case <-deadline:
			t.Fatalf("event stream is not closed after %v: %v", 5*time.Second, kinds)
		}
	}
}

func assertHistoryShape(t *testing.T, history []core.Message) {
	t.Helper()
	closed := make(map[string]int)
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil {
				closed[part.ToolResult.CallID]++
			}
		}
	}
	for i, message := range history {
		if message.Role == core.RoleTool && (i == 0 || history[i-1].Role != core.RoleAssistant && history[i-1].Role != core.RoleTool) {
			t.Errorf("tool message at %d does not follow an assistant message: %+v", i, history)
		}
		if message.Role != core.RoleAssistant {
			continue
		}
		pending := make(map[string]bool)
		for _, call := range toolCalls(message) {
			pending[call.ID] = false
			if count := closed[call.ID]; count != 1 {
				t.Errorf("tool call %q is closed %d times, want exactly once", call.ID, count)
			}
		}
		if len(pending) == 0 {
			continue
		}
		for j := i + 1; j < len(history) && history[j].Role == core.RoleTool; j++ {
			for _, part := range history[j].Parts {
				if part.ToolResult != nil && !pending[part.ToolResult.CallID] {
					pending[part.ToolResult.CallID] = true
				}
			}
		}
		for callID, seen := range pending {
			if !seen {
				t.Errorf("tool call %q is not closed by the tool messages right after its assistant message: %+v", callID, history)
			}
		}
	}
	for callID := range closed {
		found := false
		for _, message := range history {
			for _, part := range message.Parts {
				if part.ToolCall != nil && part.ToolCall.ID == callID {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("tool result %q closes no call: history is invalid for the provider", callID)
		}
	}
}

func resultCount(history []core.Message, callID string) int {
	count := 0
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.CallID == callID {
				count++
			}
		}
	}
	return count
}

func historyText(history []core.Message) string {
	var text strings.Builder
	for _, message := range history {
		for _, part := range message.Parts {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

func storedParkedState() core.SessionState {
	return core.SessionState{
		ID: "s1", UserID: "u1", ConversationID: "c1", Status: core.StatusWaiting,
		Budget:        core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
		Turns:         1,
		PendingInput:  &core.Interaction{ID: "ask-1", FreeText: []core.FreeTextQuestion{{ID: "q", Title: "Question?"}}},
		PendingCallID: "ask-1",
	}
}

func storedParkedHistory() []core.Message {
	return []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(questionArgs)}}}},
	}
}

func historyOf(t *testing.T, storage testStore, sessionID string) []core.Message {
	t.Helper()
	state, err := storage.LoadState(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("load session state %q: %v", sessionID, err)
	}
	history, err := storage.LoadHistory(context.Background(), state.ConversationID)
	if err != nil {
		t.Fatalf("load conversation history: %v", err)
	}
	return history
}
