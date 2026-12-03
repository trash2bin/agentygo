// Отмена турна: результаты успевших вызовов остаются в истории диалога.
package agentengine

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

// delayedProvider отдаёт быстрый и медленный тулы: медленный держится до отмены
// контекста и сообщает о старте, чтобы отмена пришлась ровно на его выполнение.
type delayedProvider struct {
	started chan struct{}
	// finished сигналит, что быстрый тул уже отработал: отмена после него должна
	// застать результат готовым, иначе тест зависит от планировщика.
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

// await ждёт, пока оба тула турна в работе: медленный стартовал, быстрый отдал
// результат. Только в этой точке отмена воспроизводит сценарий «часть успела».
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

// toolResultsByCall собирает результаты вызовов из истории по идентификатору.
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
	if err := service.Stop(context.Background(), session.ID); err != nil {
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
	if err := service.Stop(context.Background(), session.ID); err != nil {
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
