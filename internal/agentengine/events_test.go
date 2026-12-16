package agentengine

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
)

type delayedProvider struct {
	started  chan struct{}
	finished chan struct{}
}

func (p *delayedProvider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return []core.ToolDef{
		{Name: "fast_tool", Description: "Fast", InputSchema: emptyObjectSchema, TimeoutMillis: 30_000},
		{Name: "slow_tool", Description: "Slow", InputSchema: emptyObjectSchema, TimeoutMillis: 60_000},
	}, nil
}

func (p *delayedProvider) Execute(ctx context.Context, name string, _ json.RawMessage) (json.RawMessage, error) {
	if name != "slow_tool" {
		close(p.finished)
		return json.RawMessage(`{"ok":true}`), nil
	}
	p.started <- struct{}{}
	<-ctx.Done()
	return nil, ctx.Err()
}

var emptyObjectSchema = json.RawMessage(`{"type":"object","additionalProperties":false}`)

func newDelayedProvider() *delayedProvider {
	return &delayedProvider{started: make(chan struct{}, 1), finished: make(chan struct{})}
}

func (p *delayedProvider) await(t *testing.T) {
	t.Helper()
	select {
	case <-p.started:
	case <-time.After(3 * time.Second):
		t.Fatal("slow tool did not start")
	}
	select {
	case <-p.finished:
	case <-time.After(3 * time.Second):
		t.Fatal("fast tool did not finish before cancellation")
	}
}

func mixedCallsMessage() core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "c1", Name: "fast_tool", Arguments: json.RawMessage(`{}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "c2", Name: "slow_tool", Arguments: json.RawMessage(`{}`)}},
	}}
}

func toolResultsByCall(history []core.Message) map[string]core.ToolResult {
	results := make(map[string]core.ToolResult)
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil {
				results[part.ToolResult.CallID] = *part.ToolResult
			}
		}
	}
	return results
}

func TestTurnCancelKeepsFinishedToolResults(t *testing.T) {
	storage := &cancelledContextStore{Memory: testMemoryStore()}
	provider := newDelayedProvider()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: mixedCallsMessage()}}}
	service := newServiceWithProvider(t, model, provider, storage,
		LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2, StateWriteTimeoutMillis: 1000})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	provider.await(t)
	if err := service.Stop(context.Background(), session.ID, "u1"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if terminal := readTerminal(t, session.Events); terminal.Kind != core.EventCancelled {
		t.Fatalf("terminal event = %q, want cancellation", terminal.Kind)
	}

	results := toolResultsByCall(historyOf(t, storage, session.ID))
	if got, ok := results["c1"]; !ok || string(got.Output) != `{"ok":true}` {
		t.Fatalf("finished call result = %+v, want the output that already happened", got)
	}
	if got := results["c2"]; !strings.Contains(got.Error, "outcome is unknown") {
		t.Fatalf("interrupted call error = %q, want the cancellation report to the model", got.Error)
	}
	if open := OpenToolCalls(historyOf(t, storage, session.ID)); len(open) != 0 {
		t.Fatalf("history has dangling calls %v after cancellation, want every call closed once", open)
	}
}

// Отвязанная запись не удалась: турн падает ошибкой, а вызовы без результатов
// закрываются как прерванные при следующем запуске диалога.
func TestTurnCancelKeepsDanglingCallsWhenWriteFails(t *testing.T) {
	storage := &failingToolResultStore{Memory: testMemoryStore()}
	provider := newDelayedProvider()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: mixedCallsMessage()}}}
	service := newServiceWithProvider(t, model, provider, storage,
		LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2, StateWriteTimeoutMillis: 1000})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	provider.await(t)
	if err := service.Stop(context.Background(), session.ID, "u1"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if terminal := readTerminal(t, session.Events); terminal.Kind != core.EventFailed {
		t.Fatalf("terminal event = %q, want the write failure reported as a session failure", terminal.Kind)
	}
	history := historyOf(t, storage, session.ID)
	if len(toolResultsByCall(history)) != 0 {
		t.Fatalf("results written despite the failing store: %+v", history)
	}
	if open := OpenToolCalls(history); len(open) != 2 {
		t.Fatalf("dangling calls = %v, want both calls left for the interrupted close", open)
	}
}

func droppedEvents(t *testing.T, service *Engine) float64 {
	t.Helper()
	metrics, ok := service.deps.Meter.(*meter.Memory)
	if !ok {
		t.Fatal("service is not wired to an in-memory meter")
	}
	return metrics.Value("events_dropped")
}

// Первый таймаут ждётся, дальше события дропаются без ожидания.
func TestStalledFrontDoesNotSlowEmit(t *testing.T) {
	const timeoutMillis = 40
	timeout := time.Duration(timeoutMillis) * time.Millisecond
	service := newTestService(t, &llm.ScriptedClient{}, &fakeProvider{}, testMemoryStore())
	service.deps.Loop.EventSendTimeoutMillis = timeoutMillis
	session := &runtimeSession{id: "s-stalled", ctx: context.Background(), cancel: func(error) {}, events: make(chan core.Event, 1)}

	if err := service.emit(session, core.Event{Kind: core.EventText, Text: "buffered"}); err != nil {
		t.Fatalf("emit into a free buffer = %v", err)
	}
	started := time.Now()
	if err := service.emit(session, core.Event{Kind: core.EventText, Text: "dropped"}); err != nil {
		t.Fatalf("emit on a stalled front = %v, want the event dropped instead of an error", err)
	}
	if waited := time.Since(started); waited < timeout {
		t.Fatalf("the first stalled emit returned in %v, want the send timeout %v to pass first", waited, timeout)
	}

	const burst = 200
	started = time.Now()
	for i := range burst {
		if err := service.emit(session, core.Event{Kind: core.EventText, Text: "dropped"}); err != nil {
			t.Fatalf("emit %d on a stalled front = %v", i, err)
		}
	}
	elapsed := time.Since(started)
	if limit := time.Duration(burst) * timeout / 10; elapsed > limit {
		t.Fatalf("%d dropped events took %v, want well under %v: a dead front slows the loop", burst, elapsed, limit)
	}
	if dropped := droppedEvents(t, service); dropped != burst+1 {
		t.Errorf("events_dropped = %v, want %d", dropped, burst+1)
	}

	if event := <-session.events; event.Text != "buffered" {
		t.Fatalf("buffered event = %+v, want the first one", event)
	}
	if err := service.emit(session, core.Event{Kind: core.EventText, Text: "after resume"}); err != nil {
		t.Fatalf("emit after the front resumed = %v", err)
	}
	if event := <-session.events; event.Text != "after resume" {
		t.Fatalf("delivered event = %+v, want the event sent after the front resumed", event)
	}
}

func TestDroppedEventsAreLoggedAndKeepOutcome(t *testing.T) {
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: answerMessage("finished work")}},
		Events:    [][]llm.StreamEvent{textChunks(2 * sessionEventBuffer)},
	}
	service, storage := newParkedService(t, model)
	service.deps.Loop.EventSendTimeoutMillis = 20
	service.deps.Meter = meter.NewMemory()
	logged := &logSink{}
	service.deps.Logger = slog.New(slog.NewTextHandler(logged, nil))

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-drops", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	finalized := awaitCondition(5*time.Second, func() bool { return len(storage.SessionRecords()) == 1 })
	if !finalized {
		state, _ := storage.LoadState(context.Background(), session.ID)
		t.Fatalf("session is not finalized while its event stream is unread, status = %q", state.Status)
	}
	if dropped := droppedEvents(t, service); dropped < 1 {
		t.Errorf("events_dropped = %v, want the undelivered events counted", dropped)
	}
	logs := logged.String()
	if !strings.Contains(logs, "session event dropped") {
		t.Errorf("undelivered event is not logged:\n%s", logs)
	}
	if !strings.Contains(logs, "level=WARN") {
		t.Errorf("undelivered event is not logged as a warning:\n%s", logs)
	}
	if !strings.Contains(logs, session.ID) {
		t.Errorf("log entry does not carry the session id:\n%s", logs)
	}

	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != core.StatusSucceeded {
		t.Errorf("status after dropped events = %q, want %q", state.Status, core.StatusSucceeded)
	}
	if records := storage.SessionRecords(); records[0].Result.Status != core.StatusSucceeded {
		t.Errorf("session result = %+v, want the succeeded record kept", records[0].Result)
	}
	if _, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-contract-drops", ConversationID: session.ConversationID, Text: "again",
	}); err != nil {
		t.Errorf("conversation slot is not released after a stalled front: %v", err)
	}
}

func TestFinalTextEvent(t *testing.T) {
	provider := &fakeProvider{}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "final answer"}}}}},
		Events:    [][]llm.StreamEvent{{{Kind: core.EventText, Text: "final answer"}}},
	}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u42", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	collected := collectUntilCompleted(t, session.Events)
	kinds := make([]core.EventKind, 0, len(collected))
	for _, event := range collected {
		kinds = append(kinds, event.Kind)
	}
	if want := []core.EventKind{core.EventText, core.EventFinalText, core.EventCompleted}; !slices.Equal(kinds, want) {
		t.Fatalf("event sequence = %v, want %v", kinds, want)
	}
	completed := collected[len(collected)-1]
	if completed.Text != "" {
		t.Fatalf("completed carries text %q, want flag only", completed.Text)
	}
	if collected[1].Text != "final answer" {
		t.Fatalf("final_text = %+v", collected[1])
	}
}

func TestFailedSessionWithoutRunErrorUsesGenericReason(t *testing.T) {
	service := newTestService(t, &llm.ScriptedClient{}, &fakeProvider{}, testMemoryStore())
	events := make(chan core.Event, 4)
	runtime := &runtimeSession{id: "s1", userID: "u1", cancel: func(error) {}, events: events, state: core.SessionState{ID: "s1"}, budget: newSessionBudget(core.Budget{MaxTurns: 1, Model: "m", MaxDurationMillis: 1000})}
	service.finalize(runtime, core.StatusFailed, nil)
	event := <-events
	if event.Kind != core.EventFailed || event.Error != "Could not complete the request." {
		t.Fatalf("terminal event = %+v", event)
	}
}

func TestFailedEventCarriesReason(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{}
	service := newTestService(t, model, &fakeProvider{}, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u43", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if !strings.Contains(failed.Error, "scripted LLM has no response remaining") {
		t.Fatalf("failed event error = %q, want provider reason", failed.Error)
	}
	if failed.Result == nil || failed.Result.Reason != core.StopReasonLLMError {
		t.Fatalf("failed event result = %+v, want reason llm_error", failed.Result)
	}
}

func TestStreamedToolArgumentFragmentsReachFront(t *testing.T) {
	storage := testMemoryStore()
	fragment := func(text string) []llm.StreamEvent {
		return []llm.StreamEvent{{Kind: core.EventToolArgsDelta, Text: text, ToolCall: &core.ToolCall{ID: "call-1", Name: "search_market"}}}
	}
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "ok"}}}}},
		Events:    [][]llm.StreamEvent{append(fragment(`{"query":`), fragment(`"laptop"}`)...)},
	}
	service := newTestService(t, model, &fakeProvider{}, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find a laptop"})
	if err != nil {
		t.Fatal(err)
	}
	var fragments []core.Event
	for _, event := range collectUntilCompleted(t, session.Events) {
		if event.Kind == core.EventToolArgsDelta {
			fragments = append(fragments, event)
		}
	}
	if len(fragments) != 2 || fragments[0].Text != `{"query":` || fragments[1].Text != `"laptop"}` {
		t.Fatalf("tool argument fragments = %+v", fragments)
	}
	for _, fragment := range fragments {
		if fragment.ToolCallID != "call-1" || fragment.ToolName != "search_market" {
			t.Fatalf("fragment call identity = %+v", fragment)
		}
	}
}

func TestTurnSurvivesWhenFrontStopsReadingDuringTools(t *testing.T) {
	provider := &fakeProvider{}
	storage := testMemoryStore()
	firstTurn := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"one"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-2", Name: "search_market", Arguments: json.RawMessage(`{"query":"two"}`)}},
	}}
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: firstTurn}, {Message: answerMessage("listed both queries")}},
		Events:    [][]llm.StreamEvent{textChunks(sessionEventBuffer)},
	}
	service := newTestServiceLoop(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 1})
	service.deps.Loop.EventSendTimeoutMillis = 25
	_ = service.RegisterFront("cli")

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-tools", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	finalized := awaitCondition(5*time.Second, func() bool {
		records := storage.SessionRecords()
		return len(records) == 1
	})
	if !finalized {
		state, _ := storage.LoadState(context.Background(), session.ID)
		t.Fatalf("the session did not reach a terminal result, status = %q, records = %+v", state.Status, storage.SessionRecords())
	}
	if records := storage.SessionRecords(); records[0].Result.Status != core.StatusSucceeded {
		t.Fatalf("session result = %+v, want %q: an unread stream must not abort the turn", records[0].Result, core.StatusSucceeded)
	}
	if provider.executes.Load() != 2 {
		t.Errorf("tool executions = %d, want 2: every call of the turn must run", provider.executes.Load())
	}

	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusSucceeded || state.PendingInput != nil {
		t.Fatalf("stored state = %q pending %v, want %q", state.Status, state.PendingInput, core.StatusSucceeded)
	}
	history := historyOf(t, storage, session.ID)
	assertHistoryShape(t, history)
	for _, callID := range []string{"t-1", "t-2"} {
		if count := resultCount(history, callID); count != 1 {
			t.Errorf("history closes %s %d times, want exactly once: %+v", callID, count, history)
		}
	}
	if !strings.Contains(historyText(history), "listed both queries") {
		t.Errorf("history misses the final answer: %+v", history)
	}
}

func TestFinalEventNotDeliveredKeepsOutcome(t *testing.T) {
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: answerMessage("finished work")}},
		Events:    [][]llm.StreamEvent{textChunks(sessionEventBuffer)},
	}
	service, storage := newParkedService(t, model)
	service.deps.Loop.EventSendTimeoutMillis = 25
	logged := &logSink{}
	service.deps.Logger = slog.New(slog.NewTextHandler(logged, nil))

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-final", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	notDelivered := awaitCondition(5*time.Second, func() bool {
		logs := logged.String()
		return strings.Contains(logs, "terminal event not delivered") && strings.Contains(logs, "kind="+string(core.EventCompleted))
	})
	if !notDelivered {
		t.Fatalf("undelivered terminal event is not logged as an error:\n%s", logged.String())
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != core.StatusSucceeded {
		t.Errorf("status after an undelivered final = %q, want %q: delivery must not rewrite the outcome", state.Status, core.StatusSucceeded)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.StatusSucceeded {
		t.Errorf("session result records = %+v, want the succeeded record kept", records)
	}
	logs := logged.String()
	if !strings.Contains(logs, "level=ERROR") {
		t.Errorf("undelivered terminal event is not logged at error level:\n%s", logs)
	}
	if !strings.Contains(logs, "kind="+string(core.EventCompleted)) {
		t.Errorf("log entry does not carry the event kind:\n%s", logs)
	}
}

func TestRunStatusForCancellationErrorsDependsOnSessionContext(t *testing.T) {
	cases := []struct {
		name     string
		err      error
		cancel   bool
		want     core.SessionStatus
		wantKind core.EventKind
	}{
		{"canceled with live session context", context.Canceled, false, core.StatusFailed, core.EventFailed},
		{"canceled with cancelled session context", context.Canceled, true, core.StatusCancelled, core.EventCancelled},
		{"deadline with live session context", context.DeadlineExceeded, false, core.StatusFailed, core.EventFailed},
		{"inner deadline with cancelled session context", context.DeadlineExceeded, true, core.StatusFailed, core.EventFailed},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			client := &scriptedErrClient{err: tc.err, started: make(chan struct{}), proceed: make(chan struct{})}
			storage := testMemoryStore()
			service := newTestService(t, client, &fakeProvider{}, storage)
			_ = service.RegisterFront("cli")
			session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u40", Text: "hello"})
			if err != nil {
				t.Fatal(err)
			}
			select {
			case <-client.started:
			case <-time.After(3 * time.Second):
				t.Fatal("model call did not start")
			}
			runtime, ok := service.session(session.ID)
			if !ok {
				t.Fatal("session missing")
			}
			if tc.cancel {
				runtime.cancel(nil)
			}
			close(client.proceed)
			terminal := readTerminal(t, session.Events)
			if terminal.Kind != tc.wantKind || terminal.Result == nil || terminal.Result.Status != tc.want {
				t.Fatalf("terminal event = %+v, want status %s", terminal, tc.want)
			}
			stored, err := storage.LoadState(context.Background(), session.ID)
			if err != nil {
				t.Fatal(err)
			}
			if stored.Status != tc.want {
				t.Fatalf("stored status = %q, want %q", stored.Status, tc.want)
			}
		})
	}
}
