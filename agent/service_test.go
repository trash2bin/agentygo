package agent

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

// Публичная фабрика: политика входа обязательна, а «ничего не проверять»
// выражается явным NilGuard, а не пропущенной зависимостью.
func TestNewServiceRequiresInputGuard(t *testing.T) {
	deps := fullDeps(t)
	deps.Guard = nil
	if _, err := NewService(deps); err == nil {
		t.Fatal("service was assembled without an input policy")
	}
	deps.Guard = NilGuard{}
	if _, err := NewService(deps); err != nil {
		t.Fatalf("explicit NilGuard rejected: %v", err)
	}
}

func TestNewServiceReturnsAgent(t *testing.T) {
	deps := fullDeps(t)
	deps.Guard = NilGuard{}
	var assembled any
	service, err := NewService(deps)
	if err != nil {
		t.Fatalf("assemble service: %v", err)
	}
	assembled = service
	if _, ok := assembled.(Agent); !ok {
		t.Fatalf("service does not implement Agent: %T", assembled)
	}
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatalf("register front: %v", err)
	}
}

// Адрес сессии выдаёт фабрика провайдера: без неё сервис не собирается.
func TestNewServiceRequiresToolFactory(t *testing.T) {
	deps := fullDeps(t)
	deps.Tools = nil
	if _, err := NewService(deps); err == nil {
		t.Fatal("service was assembled without a tool provider factory")
	}
}

func fullDeps(t *testing.T) Dependencies {
	t.Helper()
	storage := store.NewMemory(core.Budget{
		MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 60000,
		Thinking: core.ThinkingMedium, Model: "fake", Pool: "free",
	})
	return Dependencies{
		LLM:      &llm.ScriptedClient{},
		Tools:    singleProvider(noTools{}),
		Sessions: storage, Plans: storage, SessionSink: storage,
		UsageSink: storage, Conversations: storage,
		Guard: NilGuard{},
	}
}

type noTools struct{}

func (noTools) Discover(context.Context, []string) ([]core.ToolDef, error) { return nil, nil }

func (noTools) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

func singleProvider(provider tools.ToolProvider) func(core.SessionRef) tools.ToolProvider {
	return func(core.SessionRef) tools.ToolProvider { return provider }
}

// Публичный выключатель доходит до движка: собранный через фабрику сервис не
// предлагает модели control-тул и не паркует сессию, даже если модель его зовёт.
func TestServiceWithAskUserDisabledDoesNotPark(t *testing.T) {
	deps := fullDeps(t)
	deps.Options.DisableAskUser = true
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
			Kind:     "tool_call",
			ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{"questions":[{"id":"q","kind":"text","title":"Question?"}]}`)},
		}}}},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "Answered without asking."}}}},
	}}
	deps.LLM = model
	service, err := NewService(deps)
	if err != nil {
		t.Fatalf("assemble service: %v", err)
	}
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-no-ask", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	completed := false
	for event := range session.Events {
		switch event.Kind {
		case core.EventInteraction:
			t.Fatalf("session asked the user with the tool disabled: %+v", event.Interaction)
		case core.EventFailed:
			t.Fatalf("session failed: %s", event.Error)
		case core.EventCompleted:
			completed = true
		}
		if completed {
			break
		}
	}
	if !completed {
		t.Fatal("event channel closed before the session completed")
	}
	for i, request := range model.Requests {
		if len(request.Tools) != 0 {
			t.Fatalf("request %d offers tools with an empty set: %+v", i, request.Tools)
		}
	}
}

// Двери фасада сверяют владельца и на сессии, которой в этом процессе нет:
// чужая дверь отклоняется до любых переходов состояния.
func TestServiceDoorsRejectForeignOwner(t *testing.T) {
	deps := fullDeps(t)
	service, err := NewService(deps)
	if err != nil {
		t.Fatalf("assemble service: %v", err)
	}
	state := core.SessionState{
		ID: "s-owned", UserID: "u-owner", ConversationID: "c-owned", Status: core.StatusWaiting,
		Turns:         1,
		Budget:        core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
		PendingInput:  &core.Interaction{ID: "ask-1", FreeText: []core.FreeTextQuestion{{ID: "q", Title: "Question?"}}},
		PendingCallID: "ask-1",
	}
	if err := deps.Sessions.CommitTurn(context.Background(), state, nil); err != nil {
		t.Fatalf("seed pause: %v", err)
	}
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "q", Text: "any"}}}
	if err := service.Reply(context.Background(), state.ID, "stranger", reply); !errors.Is(err, ErrSessionOwned) {
		t.Fatalf("foreign reply = %v, want ErrSessionOwned", err)
	}
	if err := service.Stop(context.Background(), state.ID, "stranger"); !errors.Is(err, ErrSessionOwned) {
		t.Fatalf("foreign stop = %v, want ErrSessionOwned", err)
	}
	if service.Active(state.ConversationID, "stranger") {
		t.Fatal("foreign conversation is reported as active")
	}
	if err := service.Reply(context.Background(), state.ID, "u-owner", reply); !errors.Is(err, ErrSessionDetached) {
		t.Fatalf("owner reply to a detached pause = %v, want ErrSessionDetached", err)
	}
}
