package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/store"
)

const usageTotalsRegistry = `{
	"models": {"fake": {"id":"fake","provider":"p1","capabilities":{"streaming":true},"pricing":{"input_per_million":1000}}},
	"providers": {"p1": {"name":"p1","retries":2,"timeout_ms":1000}},
	"pools": {"free": ["p1"]}
}`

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
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result.Status != core.StatusFailed || failed.Result.Reason != core.StopReasonBudget ||
		failed.Result.BudgetResource != core.ResourceTurns || failed.Result.Turns != 2 {
		t.Fatalf("result = %+v, want budget turns exhaustion on the final call", failed.Result)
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
			if event.Budget == nil || event.Budget.Resource != core.ResourceTurns ||
				event.Budget.Limit != 1 || event.Budget.Used != 1 {
				t.Fatalf("budget event fields = %+v", event.Budget)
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
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result.Status != core.StatusFailed || failed.Result.Reason != core.StopReasonBudget ||
		failed.Result.BudgetResource != core.ResourceTurns {
		t.Fatalf("result = %+v, want turns budget exhaustion", failed.Result)
	}
	history := historyOf(t, storage, failed.SessionID)
	assertToolCallsHaveResults(t, history)
	last := history[len(history)-1]
	if last.Role != core.RoleTool || last.Parts[0].ToolResult == nil || last.Parts[0].ToolResult.Error != prompts.ToolUnavailableFinal() {
		t.Fatalf("final turn call must get a rejection result: %+v", last)
	}
}

func TestFinalTurnWithoutTextExhaustsTurns(t *testing.T) {
	storage := store.NewMemory(core.Budget{MaxTurns: 1, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "a", `{"query":"one"}`)},
		{Message: core.Message{Role: core.RoleAssistant}},
	}}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 2})
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-empty-final", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result.Status != core.StatusFailed || failed.Result.Reason != core.StopReasonBudget ||
		failed.Result.BudgetResource != core.ResourceTurns {
		t.Fatalf("result = %+v, want turns budget exhaustion for an empty final answer", failed.Result)
	}
	if len(model.Requests) != 2 || !model.Requests[1].Final {
		t.Fatalf("requests = %+v, want the final call", model.Requests)
	}
}

const currencyRegistry = `{
	"currency": "RUB",
	"models": {"fake": {"id":"fake","provider":"p1","capabilities":{"streaming":true},"pricing":{"input_per_million":1000}}},
	"providers": {"p1": {"name":"p1","retries":1,"timeout_ms":1000}},
	"pools": {"free": ["p1"]}
}`

func TestSessionResultCarriesRegistryCurrency(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	registry, err := llm.DecodeRegistry(strings.NewReader(currencyRegistry))
	if err != nil {
		t.Fatal(err)
	}
	client := &llm.ScriptedClient{Responses: []llm.Response{{
		Message: answerMessage("done"),
		Usage:   core.Usage{InputTokens: 1000},
	}}}
	router, err := llm.NewRouter(registry, map[string]llm.Client{"p1": client}, storage, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := newTestService(t, router, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hi"})
	if err != nil {
		t.Fatal(err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result == nil || completed.Result.Currency != "RUB" {
		t.Fatalf("completed result = %+v, want currency RUB", completed.Result)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Currency != "RUB" {
		t.Fatalf("stored session records = %+v, want currency RUB", records)
	}
	usageRecords := storage.UsageRecords()
	if len(usageRecords) != 1 || usageRecords[0].Usage.Currency != "RUB" {
		t.Fatalf("usage records = %+v, want currency RUB", usageRecords)
	}
}
