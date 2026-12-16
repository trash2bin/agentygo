package agentengine

import (
	"context"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

// Провайдер из запроса запуска обслуживает сессию с первого набора тулов:
// фабрика не вызывается вовсе.
func TestRequestProviderServesStartWithoutFactory(t *testing.T) {
	factory := &scopeFactory{}
	provider := &fakeProvider{}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-1", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	service, storage := newScopeEngine(t, model, factory.factory)
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-request", Text: "find a laptop", Tools: provider,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	if got := factory.callCount(); got != 0 {
		t.Fatalf("factory calls = %d, want none for a request-provided provider", got)
	}
	if provider.executes.Load() != 1 {
		t.Fatalf("request provider executions = %d, want the tool call", provider.executes.Load())
	}
	if result := toolResultFor(historyOf(t, storage, session.ID), "call-1"); result == nil || result.Error != "" {
		t.Fatalf("tool result of the request provider = %+v", result)
	}
}

// Пустое поле запроса сохраняет прежнее правило: провайдера выдаёт фабрика.
func TestStartWithoutRequestProviderUsesFactory(t *testing.T) {
	factory := &scopeFactory{}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service, _ := newScopeEngine(t, model, factory.factory)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-nofield", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	if got := factory.callCount(); got != 1 {
		t.Fatalf("factory calls = %d, want the factory when the request has no provider", got)
	}
}

// Возобновление паузы в этом процессе переиспользует экземпляр из запроса.
func TestRequestProviderSurvivesParkAndResume(t *testing.T) {
	factory := &scopeFactory{}
	provider := &fakeProvider{}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-1", `{"query":"laptop"}`)},
		{Message: askUserCall("ask-1")},
		{Message: toolMessage("search_market", "call-2", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	service, _ := newScopeEngine(t, model, factory.factory)
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-pause-request", Text: "find a laptop", Tools: provider,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, "u-pause-request", core.Reply{
		Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}},
	}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if terminal := readTerminal(t, session.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the resumed turn completed", terminal.Kind)
	}
	if got := factory.callCount(); got != 0 {
		t.Fatalf("factory calls = %d, want none for the request-provided provider", got)
	}
	if provider.executes.Load() != 2 {
		t.Fatalf("request provider executions = %d, want both calls on one instance", provider.executes.Load())
	}
}

// После перезапуска процесса запроса с провайдером уже нет: паузу поднимает фабрика.
func TestAttachAfterRestartUsesFactoryForRequestProviderSession(t *testing.T) {
	ctx := context.Background()
	first := &scopeFactory{}
	provider := &fakeProvider{}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}}
	service, storage := newScopeEngine(t, model, first.factory)
	session, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-restart-request", Text: "pick a category", Tools: provider,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)

	second := &scopeFactory{}
	resumedModel := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-2", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	restarted := newScopeEngineOn(t, storage, resumedModel, second.factory)
	attached, err := restarted.Attach(ctx, session.ID, "u-restart-request")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	if err := restarted.Reply(ctx, session.ID, "u-restart-request", core.Reply{
		Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}},
	}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if terminal := readTerminal(t, attached.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the resumed turn completed", terminal.Kind)
	}
	if got := second.callCount(); got != 1 {
		t.Fatalf("factory calls after restart = %d, want one provider for the stored session", got)
	}
	if provider.executes.Load() != 0 {
		t.Fatalf("request provider of the dead process executed %d calls", provider.executes.Load())
	}
}
