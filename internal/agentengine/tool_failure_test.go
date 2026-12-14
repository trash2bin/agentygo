// Провал вызова тула: завершение вызова с типизированной причиной вместо
// предупреждения с текстом для модели.
package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

func collectAllEvents(t *testing.T, events <-chan core.Event) []core.Event {
	t.Helper()
	var collected []core.Event
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return collected
			}
			collected = append(collected, event)
		case <-deadline:
			t.Fatalf("event stream is not closed after 5s: %+v", collected)
		}
	}
}

func searchDefinition(mutate func(*core.ToolDef)) []core.ToolDef {
	definition := core.ToolDef{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 30_000,
	}
	mutate(&definition)
	return []core.ToolDef{definition}
}

func TestToolFailureComesAsFinishedEventWithCause(t *testing.T) {
	perTool := 1
	budget := func(maxToolCalls int) core.Budget {
		return core.Budget{MaxTurns: 5, MaxToolCalls: maxToolCalls, MaxDurationMillis: 10_000, Model: "fake", Pool: "free"}
	}
	twoCalls := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "c1", Name: "search_market", Arguments: json.RawMessage(`{"query":"one"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "c2", Name: "search_market", Arguments: json.RawMessage(`{"query":"two"}`)}},
	}}
	cases := []struct {
		name      string
		provider  tools.ToolProvider
		budget    core.Budget
		loop      LoopConfig
		responses []llm.Response
		want      map[string]core.ToolFailure
	}{
		{
			name:      "unknown tool",
			provider:  &fakeProvider{},
			responses: []llm.Response{{Message: toolMessage("ghost_tool", "c1", `{}`)}, {Message: answerMessage("done")}},
			want:      map[string]core.ToolFailure{"c1": core.ToolFailureUnknownTool},
		},
		{
			name: "arguments above the declared limit",
			provider: &fakeProvider{defs: searchDefinition(func(d *core.ToolDef) {
				d.MaxArgumentsBytes = 16
			})},
			responses: []llm.Response{
				{Message: toolMessage("search_market", "c1", `{"query":"laptop with extras"}`)},
				{Message: answerMessage("done")},
			},
			want: map[string]core.ToolFailure{"c1": core.ToolFailureArgumentsTooLarge},
		},
		{
			name:      "invalid json arguments",
			provider:  &fakeProvider{},
			responses: []llm.Response{{Message: toolMessage("search_market", "c1", `{"query":`)}, {Message: answerMessage("done")}},
			want:      map[string]core.ToolFailure{"c1": core.ToolFailureArgumentsInvalidJSON},
		},
		{
			name:      "schema violation",
			provider:  &fakeProvider{},
			responses: []llm.Response{{Message: toolMessage("search_market", "c1", `{"query":5}`)}, {Message: answerMessage("done")}},
			want:      map[string]core.ToolFailure{"c1": core.ToolFailureSchemaViolation},
		},
		{
			name:      "tool call limit",
			provider:  &fakeProvider{defs: searchDefinition(func(d *core.ToolDef) { d.CallLimit = &perTool })},
			responses: []llm.Response{{Message: twoCalls}, {Message: answerMessage("done")}},
			want:      map[string]core.ToolFailure{"c2": core.ToolFailureCallLimit},
		},
		{
			name:      "session budget",
			provider:  &fakeProvider{},
			budget:    budget(1),
			responses: []llm.Response{{Message: twoCalls}},
			want:      map[string]core.ToolFailure{"c2": core.ToolFailureBudget},
		},
		{
			name:      "declared tool timeout",
			provider:  &fakeProvider{delay: time.Second, defs: searchDefinition(func(d *core.ToolDef) { d.TimeoutMillis = 20 })},
			responses: []llm.Response{{Message: toolMessage("search_market", "c1", `{"query":"laptop"}`)}, {Message: answerMessage("done")}},
			want:      map[string]core.ToolFailure{"c1": core.ToolFailureTimeout},
		},
		{
			name:      "handler error",
			provider:  failingProvider{"warehouse is closed"},
			responses: []llm.Response{{Message: toolMessage("search_market", "c1", `{"query":"laptop"}`)}, {Message: answerMessage("done")}},
			want:      map[string]core.ToolFailure{"c1": core.ToolFailureToolError},
		},
		{
			name:     "tools unavailable on the final turn",
			provider: &fakeProvider{},
			budget:   core.Budget{MaxTurns: 1, MaxToolCalls: 10, MaxDurationMillis: 10_000, Model: "fake", Pool: "free"},
			loop:     LoopConfig{ExtraTurns: 0, MaxToolParallelism: 2},
			responses: []llm.Response{
				{Message: toolMessage("search_market", "a", `{"query":"one"}`)},
				{Message: toolMessage("search_market", "c1", `{"query":"late"}`)},
			},
			want: map[string]core.ToolFailure{"c1": core.ToolFailureUnavailable},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.budget.MaxTurns == 0 {
				tc.budget = budget(10)
			}
			if tc.loop == (LoopConfig{}) {
				tc.loop = LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2}
			}
			storage := store.NewMemory(tc.budget)
			model := &llm.ScriptedClient{Responses: tc.responses}
			service := newServiceWithProvider(t, model, tc.provider, storage, tc.loop)
			if err := service.RegisterFront("cli"); err != nil {
				t.Fatal(err)
			}
			session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-fail", Text: "hello"})
			if err != nil {
				t.Fatal(err)
			}
			finished := map[string]core.Event{}
			for _, event := range collectAllEvents(t, session.Events) {
				if event.Kind == core.EventWarning {
					t.Fatalf("tool failure delivered as warning: %+v", event)
				}
				if event.Kind != core.EventToolFinished {
					continue
				}
				if event.Text != "" {
					t.Fatalf("tool_finished carries prose in Text: %+v", event)
				}
				if event.Failure != "" && event.Error == "" {
					t.Fatalf("failed tool_finished has no diagnostics: %+v", event)
				}
				finished[event.ToolCallID] = event
			}
			for callID, want := range tc.want {
				event, ok := finished[callID]
				if !ok {
					t.Fatalf("no tool_finished for %s: %+v", callID, finished)
				}
				if event.Failure != want {
					t.Fatalf("failure of %s = %q, want %q (%+v)", callID, event.Failure, want, event)
				}
			}
			assertToolCallsHaveResults(t, historyOf(t, storage, session.ID))
		})
	}
}

// failingProvider отдаёт тул, чей хендлер всегда возвращает доменную ошибку.
type failingProvider struct{ message string }

func (p failingProvider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return searchDefinition(func(*core.ToolDef) {}), nil
}

func (p failingProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New(p.message)
}

func TestCancelledToolCallCarriesCancelledCause(t *testing.T) {
	storage := &cancelledContextStore{Memory: testMemoryStore()}
	provider := newDelayedProvider()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: mixedCallsMessage()}}}
	service := newServiceWithProvider(t, model, provider, storage,
		LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2, StateWriteTimeoutMillis: 1000})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-cancel", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	provider.await(t)
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	finished := map[string]core.Event{}
	for _, event := range collectAllEvents(t, session.Events) {
		if event.Kind == core.EventWarning {
			t.Fatalf("cancelled call delivered as warning: %+v", event)
		}
		if event.Kind == core.EventToolFinished {
			finished[event.ToolCallID] = event
		}
	}
	if event, ok := finished["c1"]; !ok || event.Failure != "" {
		t.Fatalf("finished call = %+v, want a success without a failure cause", event)
	}
	if event, ok := finished["c2"]; !ok || event.Failure != core.ToolFailureCancelled || event.Error == "" {
		t.Fatalf("cancelled call = %+v, want the cancelled cause with diagnostics", event)
	}
}

// Отклонённый второй интерактивный вызов закрывается только результатом-ошибкой
// в истории: фронту событие провала не приходит, у контрольных вызовов нет пары.
func TestSecondControlCallInTurnEmitsNoFailureEvent(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserPair("ask-1", "ask-2")},
		{Message: answerMessage("done")},
	}}
	service, storage := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-two-ask", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	deadline := time.After(3 * time.Second)
	parked := false
	for !parked {
		select {
		case event, ok := <-session.Events:
			if !ok {
				t.Fatal("event stream closed before the interaction")
			}
			switch event.Kind {
			case core.EventInteraction:
				parked = true
			case core.EventWarning, core.EventToolStarted, core.EventToolFinished:
				t.Fatalf("control tool rejection reached the front: %+v", event)
			}
		case <-deadline:
			t.Fatal("timed out waiting for the interaction")
		}
	}
	waitParked(t, storage, session.ID, 2*time.Second)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	results := toolResultsByCall(historyOf(t, storage, session.ID))
	if results["ask-2"].Error == "" {
		t.Fatalf("second control call result = %+v, want the rejection in history", results["ask-2"])
	}
	if results["ask-1"].CallID == "" {
		t.Fatalf("first control call has no result: %+v", results)
	}
}
