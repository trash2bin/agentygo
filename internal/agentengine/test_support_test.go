// Фейки, фикстуры и общие проверки тестов агента: один набор на весь пакет.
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

type fakeProvider struct {
	executes     atomic.Int32
	defs         []core.ToolDef
	failDiscover int
	mu           sync.Mutex
	discovered   []string
	// delay имитирует медленный внешний тул.
	delay time.Duration
}

type testStore interface {
	store.PlanResolver
	store.SessionStore
	store.SessionSink
	store.UsageSink
	store.ConversationStore
}

type failWaitingStore struct {
	*store.Memory
}

// cancelledContextStore хранит как настоящая СУБД: запись по отменённому контексту
// отклоняется. На store.Memory регрессия «результаты пишутся контекстом отменённой
// сессии» невидима, поэтому тесты отмены идут через эту обёртку.
type cancelledContextStore struct {
	*store.Memory
}

func (s *cancelledContextStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

// failingToolResultStore отклоняет запись результатов тулов: проверка запасного
// пути — висящие вызовы закрываются как прерванные при следующем запуске диалога.
type failingToolResultStore struct {
	*store.Memory
}

func (s *failingToolResultStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.ToolResult != nil {
				return errors.New("append tool results failed")
			}
		}
	}
	return s.Memory.CommitTurn(ctx, state, messages)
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

type blockingClient struct {
	once    sync.Once
	started chan struct{}
}

func (c *blockingClient) Stream(ctx context.Context, _ llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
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

// newServiceWithOptions тот же движок, но с настройками сборки сервиса.
func newServiceWithOptions(t *testing.T, model llm.Client, provider tools.ToolProvider, storage testStore, options Options) *Engine {
	t.Helper()
	return newEngine(t, Deps{
		LLM: model, Tools: staticProvider(provider), Sessions: storage, Plans: storage, Conversations: storage, SessionSink: storage, UsageSink: storage,
		Guard: passGuard{}, Meter: meter.NewMemory(), Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2}, Options: options,
	})
}

// staticProvider фабрика для тестов: одна и та же реализация обслуживает любую сессию.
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

type failReplyResultAppendStore struct {
	*store.Memory
}

type failNextSaveStore struct {
	*store.Memory
	failNext atomic.Bool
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

type scriptedErrClient struct {
	err     error
	started chan struct{}
	proceed chan struct{}
	once    sync.Once
}

func (c *scriptedErrClient) Stream(context.Context, llm.Request, func(llm.StreamEvent) error) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	<-c.proceed
	return llm.Response{}, c.err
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

func (p *fakeProvider) Discover(_ context.Context, sources []string) ([]core.ToolDef, error) {
	p.mu.Lock()
	p.discovered = append([]string(nil), sources...)
	p.mu.Unlock()
	if p.failDiscover > 0 {
		p.failDiscover--
		return nil, errors.New("parser unavailable")
	}
	if p.defs != nil {
		return p.defs, nil
	}
	return []core.ToolDef{{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 30_000,
	}}, nil
}

func (p *fakeProvider) Execute(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	p.executes.Add(1)
	if p.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.delay):
		}
	}
	return json.RawMessage(`{"listings":[{"price":42}]}`), nil
}

func (s *failWaitingStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if state.Status == core.StatusWaiting {
		return errors.New("save waiting state failed")
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

func (s *failReplyResultAppendStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.Name == "ask_user" {
				return errors.New("append reply result failed")
			}
		}
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

func (s *failNextSaveStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if s.failNext.Swap(false) {
		return errors.New("save state failed")
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

// commitState раскладывает фикстуру той же дверью, что и агент: состояние и
// сообщения одной фиксацией. Как и агент, фикстура приносит номер больше
// сохранённого — иначе store отклонил бы её как повтор.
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

// noAskEngine поднимает движок, собранный без control-тула ask_user.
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

type testToolProvider struct{}

func (testToolProvider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return []core.ToolDef{{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 30_000,
	}}, nil
}

func (testToolProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"listings":[]}`), nil
}

func newParkedService(t *testing.T, model llm.Client) (*Engine, *store.Memory) {
	t.Helper()
	storage := testMemoryStore()
	return newStoreService(t, storage, model), storage
}

// newStoreService поднимает ещё один процесс над тем же store: канала событий
// и памяти о сессии у него нет.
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

// logSink потокобезопасный приёмник логов: finalize пишет из горутины loop.
type logSink struct {
	mu  sync.Mutex
	out strings.Builder
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.Write(p)
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.String()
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

// storedParkedState полное состояние паузы: ровно один висящий вызов,
// он же ожидаемый ввод, и один отработанный турн. История живёт отдельно.
func storedParkedState() core.SessionState {
	return core.SessionState{
		ID: "s1", UserID: "u1", ConversationID: "c1", Status: core.StatusWaiting,
		Budget:        core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
		Turns:         1,
		PendingInput:  &core.Interaction{ID: "ask-1", FreeText: []core.FreeTextQuestion{{ID: "q", Title: "Question?"}}},
		PendingCallID: "ask-1",
	}
}

// storedParkedHistory история диалога той же паузы: запрос пользователя и
// висящий вызов опроса.
func storedParkedHistory() []core.Message {
	return []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(questionArgs)}}}},
	}
}

// historyOf читает историю диалога сессии из store.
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
