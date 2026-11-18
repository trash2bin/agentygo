// Таймаут исполнения внешнего тула: результат-ошибка для модели, сессия продолжает работу.
package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
)

func TestToolTimeoutKeepsSessionRunning(t *testing.T) {
	storage := testMemoryStore()
	provider := &fakeProvider{delay: time.Second, defs: []core.ToolDef{{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 20,
	}}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "c1", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	service := newTestServiceLoop(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result.Status != core.SessionSucceeded {
		t.Fatalf("status = %q, want the session to continue after the tool timeout", completed.Result.Status)
	}
	history := historyOf(t, storage, session.ID)
	var toolError string
	for _, message := range history {
		for _, part := range message.Parts {
			if part.Kind == "tool_result" && part.ToolResult != nil && part.ToolResult.Error != "" {
				toolError = part.ToolResult.Error
			}
		}
	}
	if !strings.Contains(toolError, "did not finish within") {
		t.Fatalf("tool result error = %q, want the timeout reported to the model", toolError)
	}
}

// Ожидание пользователя таймаутом тула не ограничено: пауза живёт дольше него.
func TestControlToolOutlivesToolTimeout(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	time.Sleep(100 * time.Millisecond)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "answer"}); err != nil {
		t.Fatalf("reply after a pause longer than the tool timeout: %v", err)
	}
	if completed := readKind(t, session.Events, core.EventCompleted); completed.Result.Status != core.SessionSucceeded {
		t.Fatalf("status = %q, want success", completed.Result.Status)
	}
}
