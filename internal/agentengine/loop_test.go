// Турн loop: отбрасывание недоставленных событий, учёт usage, лимиты и запасные турны,
// финализация и форма истории для провайдера.
package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"math"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/store"
)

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

const usageTotalsRegistry = `{
	"models": {"fake": {"id":"fake","provider":"p1","capabilities":{"streaming":true},"pricing":{"input_per_million":1000}}},
	"providers": {"p1": {"name":"p1","pool":"free","retries":2,"timeout_ms":1000}}
}`

// usageScriptClient отдаёт usage вместе с ошибкой, как адаптер, у которого провайдер
// уже начислил токены, но стрим завершился сбоем.
type usageScriptClient struct {
	mu        sync.Mutex
	responses []llm.Response
	errors    []error
	calls     int
}

func (c *usageScriptClient) Stream(_ context.Context, _ llm.Request, emit func(llm.StreamEvent) error) (llm.Response, error) {
	c.mu.Lock()
	index := c.calls
	c.calls++
	c.mu.Unlock()
	if index >= len(c.responses) {
		return llm.Response{}, errors.New("usage script exhausted")
	}
	response := c.responses[index]
	for _, part := range response.Message.Parts {
		if part.Text == "" {
			continue
		}
		if err := emit(llm.StreamEvent{Kind: core.EventText, Text: part.Text}); err != nil {
			return llm.Response{}, err
		}
	}
	if index < len(c.errors) && c.errors[index] != nil {
		return response, c.errors[index]
	}
	return response, nil
}

func newUsageTotalsService(t *testing.T, client llm.Client, storage *store.Memory) *Engine {
	t.Helper()
	registry, err := llm.DecodeRegistry(strings.NewReader(usageTotalsRegistry))
	if err != nil {
		t.Fatal(err)
	}
	router, err := llm.NewRouter(registry, map[string]llm.Client{"p1": client}, storage, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := newTestService(t, router, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	return service
}

func recordUsageTotal(records []store.UsageRecord) core.Usage {
	var total core.Usage
	for _, record := range records {
		total.InputTokens += record.Usage.InputTokens
		total.OutputTokens += record.Usage.OutputTokens
		total.ReasoningTokens += record.Usage.ReasoningTokens
		total.CacheReadTokens += record.Usage.CacheReadTokens
		total.CacheWriteTokens += record.Usage.CacheWriteTokens
		total.CostUSD += record.Usage.CostUSD
	}
	return total
}

func TestFailedCallUsageReachesSessionTotal(t *testing.T) {
	storage := testMemoryStore()
	const maxCostUSD = 0.05
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxCostUSD: maxCostUSD, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	client := &usageScriptClient{
		responses: []llm.Response{{Usage: core.Usage{InputTokens: 100}}, {Usage: core.Usage{InputTokens: 100}}},
		errors:    []error{errors.New("upstream stalled"), errors.New("upstream stalled")},
	}
	service := newUsageTotalsService(t, client, storage)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find a laptop"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil {
		t.Fatal("failed event carries no result")
	}
	records := storage.UsageRecords()
	if len(records) != 2 {
		t.Fatalf("attempt records = %+v, want both spent attempts", records)
	}
	want := recordUsageTotal(records)
	if failed.Result.InputTokens != want.InputTokens || math.Abs(failed.Result.CostUSD-want.CostUSD) > 1e-12 {
		t.Fatalf("session total = %+v, records sum = %+v", failed.Result, want)
	}
	if failed.Result.InputTokens != 200 {
		t.Fatalf("session total input tokens = %d, want the spent 200", failed.Result.InputTokens)
	}
	if failed.Result.CostUSD < maxCostUSD {
		t.Fatalf("session cost = %v, want the max_cost_usd limit %v to see the spent attempt", failed.Result.CostUSD, maxCostUSD)
	}
}

func TestCostBudgetCountsFailedAttemptUsage(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxCostUSD: 0.05, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	client := &usageScriptClient{
		responses: []llm.Response{
			{Usage: core.Usage{InputTokens: 100}},
			{Message: toolMessage("search_market", "search-1", `{"query":"laptop"}`)},
		},
		errors: []error{errors.New("upstream stalled")},
	}
	service := newUsageTotalsService(t, client, storage)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find a laptop"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if !strings.Contains(failed.Error, "session cost budget exhausted") {
		t.Fatalf("failed event error = %q, want the cost budget to stop the loop", failed.Error)
	}
	records := storage.UsageRecords()
	if len(records) != 2 || records[0].Error == "" {
		t.Fatalf("attempt records = %+v, want the failed and the successful attempt", records)
	}
	want := recordUsageTotal(records)
	if math.Abs(failed.Result.CostUSD-want.CostUSD) > 1e-12 {
		t.Fatalf("session cost = %v, records sum = %v", failed.Result.CostUSD, want.CostUSD)
	}
	if failed.Result.CostUSD < 0.05 {
		t.Fatalf("session cost = %v, want the failed attempt to reach the 0.05 budget", failed.Result.CostUSD)
	}
}

func TestAskUserRejectsChoiceQuestionWithoutOptions(t *testing.T) {
	provider := &fakeProvider{}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("ask_user", "ask-1", `{"choices":[{"id":"color","title":"Pick a color"}]}`)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "done"}}}},
	}}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u9", Text: "pick"})
	if err != nil {
		t.Fatal(err)
	}
	events := collectUntilCompleted(t, session.Events)
	var completed core.Event
	for _, event := range events {
		switch event.Kind {
		case core.EventCompleted:
			completed = event
		case core.EventInteraction:
			t.Fatal("questionnaire without options reached the front")
		case core.EventWarning, core.EventToolFinished, core.EventToolStarted:
			t.Fatalf("control tool rejection reached the front: %+v", event)
		}
	}
	if completed.Result.Status != core.StatusSucceeded || completed.Result.Turns != 2 {
		t.Fatalf("completion = %+v", completed.Result)
	}
	history := historyOf(t, storage, completed.SessionID)
	var rejected bool
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.Name == "ask_user" && strings.Contains(part.ToolResult.Error, "missing property 'options'") {
				rejected = true
			}
		}
	}
	if !rejected {
		t.Fatalf("model did not receive rejection: %+v", history)
	}
}

func TestWrapUpPromptAppendedOnce(t *testing.T) {
	provider := &fakeProvider{}
	storage := store.NewMemory(core.Budget{MaxTurns: 1, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "a", `{"query":"one"}`)},
		{Message: toolMessage("search_market", "b", `{"query":"two"}`)},
		{Message: toolMessage("search_market", "c", `{"query":"three"}`)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "finished"}}}},
	}}
	service := newTestService(t, model, provider, storage)
	service.deps.Loop.WrapUpPrompt = "finish without tools"
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u5", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result.Status != core.StatusSucceeded || completed.Result.Turns != 4 {
		t.Fatalf("completion = %+v", completed.Result)
	}
	if len(model.Requests) != 4 {
		t.Fatalf("requests = %d, want 4", len(model.Requests))
	}
	history := historyOf(t, storage, completed.SessionID)
	count := 0
	for _, message := range history {
		if message.Role == core.RoleSystem && strings.Contains(messageText(message), "finish without tools") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("wrap-up prompt appears %d times in history, want 1", count)
	}
}

func TestUnknownToolCallNotCountedAgainstQuota(t *testing.T) {
	provider := &fakeProvider{}
	storage := store.NewMemory(core.Budget{MaxTurns: 5, MaxToolCalls: 1, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("ghost_tool", "ghost-1", `{"query":"x"}`)},
		{Message: toolMessage("search_market", "search-1", `{"query":"laptop"}`)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "done"}}}},
	}}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u12", Text: "find"})
	if err != nil {
		t.Fatal(err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result.Status != core.StatusSucceeded || completed.Result.ToolCalls != 1 {
		t.Fatalf("completion = %+v", completed.Result)
	}
	if provider.executes.Load() != 1 {
		t.Fatalf("provider executes = %d, want 1", provider.executes.Load())
	}
	history := historyOf(t, storage, completed.SessionID)
	var unknownRejected bool
	unknownText := prompts.ToolUnknown("ghost_tool")
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.Name == "ghost_tool" && part.ToolResult.Error == unknownText {
				unknownRejected = true
			}
		}
	}
	if !unknownRejected {
		t.Fatalf("unknown tool result missing: %+v", history)
	}
}

func TestZeroExtraTurnsDisablesExtraTurns(t *testing.T) {
	provider := &fakeProvider{}
	storage := store.NewMemory(core.Budget{MaxTurns: 1, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "a", `{"query":"one"}`)},
		{Message: toolMessage("search_market", "b", `{"query":"two"}`)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "leftover"}}}},
	}}
	service := newTestServiceLoop(t, model, provider, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 2, WrapUpPrompt: "finish without tools"})
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u13", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result.Status != core.StatusSucceeded || completed.Result.Turns != 2 {
		t.Fatalf("completion = %+v", completed.Result)
	}
	if len(model.Requests) != 2 {
		t.Fatalf("requests = %d, want 2 (wrap-up turn + forced final)", len(model.Requests))
	}
	if !strings.Contains(messageText(model.Requests[0].Messages[len(model.Requests[0].Messages)-1]), "finish without tools") {
		t.Fatal("wrap-up prompt missing from the wrap-up turn")
	}
	final := model.Requests[1]
	if !final.Final || len(final.Tools) != 0 {
		t.Fatalf("final request = %+v", final)
	}
	if provider.executes.Load() != 1 {
		t.Fatalf("provider executes = %d, want 1", provider.executes.Load())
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
	runtime := &runtimeSession{id: "s1", userID: "u1", cancel: func(error) {}, events: events, state: core.SessionState{ID: "s1"}}
	service.finalize(runtime, core.StatusFailed, nil)
	event := <-events
	if event.Kind != core.EventFailed || event.Error != "Could not complete the request." {
		t.Fatalf("terminal event = %+v", event)
	}
}

func TestServiceWrapUpExtraTurnAndForcedFinalCall(t *testing.T) {
	provider := &fakeProvider{}
	storage := store.NewMemory(core.Budget{MaxTurns: 1, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "a", `{"query":"one"}`)},
		{Message: toolMessage("search_market", "b", `{"query":"two"}`)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "finished"}}}},
	}}
	service := newTestService(t, model, provider, storage)
	service.deps.Loop.ExtraTurns = 1
	service.deps.Loop.WrapUpPrompt = "finish without tools"
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u5", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	var budgetWarning bool
	for event := range session.Events {
		if event.Kind == core.EventBudget {
			if event.Text != "Turn limit is almost exhausted." {
				t.Fatalf("budget event text = %q", event.Text)
			}
			budgetWarning = true
		}
		if event.Kind == core.EventFailed {
			t.Fatalf("session failed: %s", event.Error)
		}
		if event.Kind == core.EventCompleted {
			if event.Result.Turns != 3 || !budgetWarning {
				t.Fatalf("final result = %+v, warning=%v", event.Result, budgetWarning)
			}
		}
	}
	if len(model.Requests) != 3 || !model.Requests[2].Final || len(model.Requests[2].Tools) != 0 {
		t.Fatalf("final LLM request = %+v", model.Requests)
	}
	count := 0
	for _, message := range model.Requests[1].Messages {
		if strings.Contains(messageText(message), "finish without tools") {
			count++
		}
	}
	if count != 1 {
		t.Fatalf("wrap-up prompt appears %d times in extra turn, want 1", count)
	}
}

func TestInvalidToolCallJSONDoesNotPoisonHistory(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "s1", `{"query": "gold`)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "done"}}}},
	}}
	service := newTestService(t, model, &fakeProvider{}, testMemoryStore())
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u30", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	collectUntilCompleted(t, session.Events)
	if len(model.Requests) < 2 {
		t.Fatalf("requests = %d", len(model.Requests))
	}
	request := model.Requests[1]
	if _, err := json.Marshal(request); err != nil {
		t.Fatalf("turn-2 request must marshal: %v", err)
	}
	var args string
	var callErr string
	for _, message := range request.Messages {
		for _, part := range message.Parts {
			if part.Kind == "tool_call" && part.ToolCall != nil {
				args = string(part.ToolCall.Arguments)
			}
			if part.Kind == "tool_result" && part.ToolResult != nil {
				callErr = part.ToolResult.Error
			}
		}
	}
	if args != "{}" {
		t.Fatalf("history arguments = %q, want {}", args)
	}
	invalidPrefix := prompts.ToolArgsInvalidJson(`"{\"query\": \"gold"`)
	if !strings.HasPrefix(callErr, invalidPrefix+": ") {
		t.Fatalf("tool error = %q, want prefix %q", callErr, invalidPrefix)
	}
}

func TestForcedFinalTurnRejectsCallAndKeepsHistoryIntact(t *testing.T) {
	provider := &fakeProvider{}
	storage := store.NewMemory(core.Budget{MaxTurns: 1, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "a", `{"query":"one"}`)},
		{Message: toolMessage("finish", "finish-9", `{"answer":"late answer"}`)},
	}}
	service := newTestServiceLoop(t, model, provider, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 2})
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u21", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	history := historyOf(t, storage, completed.SessionID)
	assertToolCallsHaveResults(t, history)
	last := history[len(history)-1]
	if last.Role != core.RoleTool || last.Parts[0].ToolResult == nil || last.Parts[0].ToolResult.Error != prompts.ToolUnavailableFinal() {
		t.Fatalf("final turn call must get a rejection result: %+v", last)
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
		// отмена сессии не переписывает чужой таймаут: причина сбоя важнее ярлыка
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
		// поток модели заполняет канал событий: к tool-фазе фронт уже не читает
		Events: [][]llm.StreamEvent{textChunks(sessionEventBuffer)},
	}
	// вызовы исполняются последовательно: счётчик провайдера не под мьютексом
	service := newTestServiceLoop(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 1})
	service.deps.Loop.EventSendTimeoutMillis = 25
	_ = service.RegisterFront("cli")

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-tools", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	// финал пишет результат после статуса: ждём запись, а не промежуточный статус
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

// Недоставленный финал пишется в лог, исход работы не переписывается.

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

	// финал пишется в лог после сохранения результата: ждём именно запись, а не статус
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

// Каждый следующий запрос провайдера начинается с предыдущего контекста,
// включая турн после возобновления из паузы.
func TestProviderContextIsAppendOnlyAcrossTurnsAndResume(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "t-1", `{"query":"laptop"}`)},
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	service, _ := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-append", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	if len(model.Requests) < 3 {
		t.Fatalf("provider requests = %d, want 3", len(model.Requests))
	}
	for i := 1; i < len(model.Requests); i++ {
		previous, current := model.Requests[i-1].Messages, model.Requests[i].Messages
		if len(current) < len(previous) {
			t.Fatalf("request %d shrank: %d < %d messages", i, len(current), len(previous))
		}
		if !sameMessages(current[:len(previous)], previous) {
			t.Fatalf("request %d rewrote the context sent by request %d", i, i-1)
		}
	}
}

// Системный промпт — отдельный вход запроса, а не сообщение истории: история
// остаётся историей диалога, продолжение несёт промпт запроса.
func TestSystemPromptStaysOutOfHistory(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("first")},
		{Message: answerMessage("second")},
	}}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 1})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-sys", Text: "one", SystemPrompt: "SYS"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	collectUntilCompleted(t, first.Events)
	second, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-sys", Text: "two", ConversationID: first.ConversationID, SystemPrompt: "SYS",
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	collectUntilCompleted(t, second.Events)

	for i, request := range model.Requests {
		if request.SystemPrompt != "SYS" {
			t.Fatalf("request %d system prompt = %q, want %q", i, request.SystemPrompt, "SYS")
		}
		if system := countSystem(request.Messages); system != 0 {
			t.Fatalf("request %d history carries %d system messages, want none: %+v", i, system, request.Messages)
		}
	}
	history := historyOf(t, storage, second.ID)
	if system := countSystem(history); system != 0 {
		t.Fatalf("stored history carries %d system messages, want none: %+v", system, history)
	}
	if !historyHasText(history, "one") || !historyHasText(history, "two") {
		t.Fatalf("stored history misses user messages: %+v", history)
	}
}

// Промпт уходит отдельным входом запроса; пустой промпт не передаётся.
func TestSystemPromptTravelsAsRequestInput(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("without")},
		{Message: answerMessage("with")},
	}}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 1})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	silent, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-plain", Text: "one"})
	if err != nil {
		t.Fatalf("start without prompt: %v", err)
	}
	collectUntilCompleted(t, silent.Events)
	silentRequest := model.Requests[len(model.Requests)-1]
	if silentRequest.SystemPrompt != "" {
		t.Fatalf("request without a prompt carries %q", silentRequest.SystemPrompt)
	}
	if system := countSystem(silentRequest.Messages); system != 0 {
		t.Fatalf("system messages without a prompt = %d, want none", system)
	}

	withPrompt, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-prompt", Text: "two", SystemPrompt: "PERSONA",
	})
	if err != nil {
		t.Fatalf("start with prompt: %v", err)
	}
	collectUntilCompleted(t, withPrompt.Events)
	request := model.Requests[len(model.Requests)-1]
	if request.SystemPrompt != "PERSONA" {
		t.Fatalf("request system prompt = %q, want %q", request.SystemPrompt, "PERSONA")
	}
	if len(request.Messages) == 0 || request.Messages[0].Role != core.RoleUser || request.Messages[0].Parts[0].Text != "two" {
		t.Fatalf("history opens with %+v, want the user text without a system message", request.Messages)
	}
}

// Смена промпта при продолжении диалога истории не касается: новый промпт идёт
// входом запроса, записанные сообщения не меняются и не дублируются.
func TestChangedSystemPromptReplacesRequestInput(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("first")},
		{Message: answerMessage("second")},
	}}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 1})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	first, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-change", Text: "one", SystemPrompt: "FIRST",
	})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	collectUntilCompleted(t, first.Events)
	second, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-change", Text: "two", ConversationID: first.ConversationID, SystemPrompt: "SECOND",
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	collectUntilCompleted(t, second.Events)

	request := model.Requests[len(model.Requests)-1]
	if request.SystemPrompt != "SECOND" {
		t.Fatalf("continued request system prompt = %q, want %q", request.SystemPrompt, "SECOND")
	}
	if system := countSystem(request.Messages); system != 0 {
		t.Fatalf("continued history carries %d system messages, want none: %+v", system, request.Messages)
	}
	history := historyOf(t, storage, second.ID)
	if countSystem(history) != 0 {
		t.Fatalf("stored history carries system messages: %+v", history)
	}
	if len(history) != 4 {
		t.Fatalf("history = %d messages, want the two turns of the dialogue: %+v", len(history), history)
	}
}

func countSystem(messages []core.Message) int {
	count := 0
	for _, message := range messages {
		if message.Role == core.RoleSystem {
			count++
		}
	}
	return count
}

func sameMessages(left, right []core.Message) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}
