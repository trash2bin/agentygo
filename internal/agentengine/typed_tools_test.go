// Типизированный реестр потребителя как провайдер тулов сессии.
package agentengine

import (
	"context"
	"sync/atomic"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

type typedLookupInput struct {
	Query string `json:"query" jsonschema:"minLength=2"`
}

type typedLookupOutput struct {
	Echo string `json:"echo"`
}

// Лимит вызовов, объявленный в Typed, исчерпывается на границе вызова: второй вызов
// возвращает модели ошибку лимита и закрывается событием с причиной call_limit.
func TestTypedProviderToolCallLimitIsEnforced(t *testing.T) {
	registry := tools.NewRegistry()
	var calls atomic.Int32
	err := tools.Register(registry, tools.Typed[typedLookupInput, typedLookupOutput]{
		Name:          "lookup",
		Description:   "Echo the query.",
		TimeoutMillis: 30_000,
		CallLimit:     1,
		Handler: func(_ context.Context, _ string, in typedLookupInput) (typedLookupOutput, error) {
			calls.Add(1)
			return typedLookupOutput{Echo: in.Query}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	storage := store.NewMemory(core.Budget{MaxTurns: 5, MaxToolCalls: 10, MaxDurationMillis: 10_000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("lookup", "c1", `{"query":"one"}`)},
		{Message: toolMessage("lookup", "c2", `{"query":"two"}`)},
		{Message: answerMessage("done")},
	}}
	service := newServiceWithProvider(t, model, tools.NewProvider(registry), storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-typed", Text: "find"})
	if err != nil {
		t.Fatal(err)
	}
	finished := map[string]core.Event{}
	for _, event := range collectAllEvents(t, session.Events) {
		if event.Kind == core.EventToolFinished {
			finished[event.ToolCallID] = event
		}
	}
	if first, ok := finished["c1"]; !ok || first.Failure != "" || first.Error != "" {
		t.Fatalf("first call = %+v (present %v), want a clean success", first, ok)
	}
	if second, ok := finished["c2"]; !ok || second.Failure != core.ToolFailureCallLimit || second.Error == "" {
		t.Fatalf("second call = %+v (present %v), want a call_limit failure", second, ok)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want the limited call never reaching the handler", calls.Load())
	}
	if result := toolResultFor(historyOf(t, storage, session.ID), "c2"); result == nil || result.Error == "" {
		t.Fatalf("history result of the limited call = %+v", result)
	}
}
