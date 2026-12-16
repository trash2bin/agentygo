package agentengine

import (
	"bytes"
	"context"
	"encoding/json"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

type outputProvider struct {
	output json.RawMessage
	err    error
}

func (p outputProvider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return searchDefinition(func(*core.ToolDef) {}), nil
}

func (p outputProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return p.output, p.err
}

func finishedEventFor(t *testing.T, events []core.Event, callID string) core.Event {
	t.Helper()
	for _, event := range events {
		if event.Kind == core.EventToolFinished && event.ToolCallID == callID {
			return event
		}
	}
	t.Fatalf("no tool_finished for %s: %+v", callID, events)
	return core.Event{}
}

// Вывод успешного вызова доходит до фронта тем же, что записан в историю.
func TestToolFinishedCarriesOutputOfSuccessfulCall(t *testing.T) {
	provider := outputProvider{output: json.RawMessage(`{"listings":[{"price":42}]}`)}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-1", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	service := newServiceWithProvider(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-output", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	event := finishedEventFor(t, collectAllEvents(t, session.Events), "call-1")
	if event.Failure != "" || event.Error != "" {
		t.Fatalf("successful tool_finished carries a failure: %+v", event)
	}
	result := toolResultFor(historyOf(t, storage, session.ID), "call-1")
	if result == nil {
		t.Fatal("tool result missing from history")
	}
	if !bytes.Equal(event.Output, result.Output) {
		t.Fatalf("event output = %s, history output = %s", event.Output, result.Output)
	}
	if !json.Valid(event.Output) {
		t.Fatalf("event output is not valid JSON: %s", event.Output)
	}
}

// Вывод в пределах контракта поставщика проходит целиком, без обрезки.
func TestToolFinishedCarriesLargeOutputWhole(t *testing.T) {
	const size = 256 * 1024
	payload := append([]byte(`{"blob":"`), bytes.Repeat([]byte("a"), size-11)...)
	output := append(payload, `"}`...)
	if len(output) != size {
		t.Fatalf("payload size = %d, want %d", len(output), size)
	}
	provider := outputProvider{output: json.RawMessage(output)}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-big", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	service := newServiceWithProvider(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-big", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	event := finishedEventFor(t, collectAllEvents(t, session.Events), "call-big")
	if len(event.Output) != size {
		t.Fatalf("event output size = %d, want %d", len(event.Output), size)
	}
	if !bytes.Equal(event.Output, output) {
		t.Fatal("event output differs from the provider output")
	}
	result := toolResultFor(historyOf(t, storage, session.ID), "call-big")
	if result == nil || !bytes.Equal(result.Output, output) {
		t.Fatalf("history output differs from the provider output: %+v", result)
	}
}
