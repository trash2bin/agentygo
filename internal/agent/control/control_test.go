package control

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
)

type fakeSession struct {
	pending []core.Interaction
}

func (s *fakeSession) SetPending(interaction core.Interaction) {
	s.pending = append(s.pending, interaction)
}

func newControlRegistry(t *testing.T, session Session) *tools.Registry {
	t.Helper()
	registry := tools.NewRegistry()
	if err := RegisterAll(registry, session); err != nil {
		t.Fatal(err)
	}
	return registry
}

func rejected(t *testing.T, registry *tools.Registry, call string) string {
	t.Helper()
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(call)})
	if err == nil {
		t.Fatalf("call accepted: %+v", result)
	}
	if result.Error == "" {
		t.Fatalf("error result is empty for err %v", err)
	}
	return result.Error
}

func TestAskUserRejectsEmptyQuestionID(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"","kind":"text","title":"Title"}]}`)
	if !strings.Contains(message, "/questions/0/id") || !strings.Contains(message, "minLength") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyQuestionTitle(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"q","kind":"text","title":""}]}`)
	if !strings.Contains(message, "/questions/0/title") || !strings.Contains(message, "minLength") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyOptionID(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"q","kind":"single_choice","title":"Pick","options":[{"id":"","label":"Red"}]}]}`)
	if !strings.Contains(message, "/questions/0/options/0/id") || !strings.Contains(message, "minLength") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyOptionLabel(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"q","kind":"single_choice","title":"Pick","options":[{"id":"red","label":""}]}]}`)
	if !strings.Contains(message, "/questions/0/options/0/label") || !strings.Contains(message, "minLength") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsChoiceWithoutOptions(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"color","kind":"single_choice","title":"Pick a color"}]}`)
	if !strings.Contains(message, "missing property 'options'") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsUnknownQuestionKind(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"q","kind":"survey","title":"Title"}]}`)
	if !strings.Contains(message, "value must be one of") || !strings.Contains(message, "/questions/0/kind") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectedCallNeverReachesHandler(t *testing.T) {
	session := &fakeSession{}
	registry := newControlRegistry(t, session)
	rejected(t, registry, `{}`)
	if len(session.pending) != 0 {
		t.Fatalf("handler ran on rejected call: %+v", session)
	}
}

// Валидный вызов не ждёт ответа в горутине: он объявляет ожидаемый ввод
// и возвращает сентинел парковки.
func TestAskUserValidCallParksSession(t *testing.T) {
	session := &fakeSession{}
	registry := newControlRegistry(t, session)
	_, err := registry.Execute(context.Background(), core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{"questions":[{"id":"q","kind":"text","title":"Question?"}]}`)})
	if !errors.Is(err, ErrParked) {
		t.Fatalf("valid call error = %v, want ErrParked", err)
	}
	if len(session.pending) != 1 || session.pending[0].ID != "ask-1" {
		t.Fatalf("interaction id not filled from call id: %+v", session.pending)
	}
}

func TestFinishIsNotRegistered(t *testing.T) {
	registry := newControlRegistry(t, &fakeSession{})
	if registry.IsControl("finish") {
		t.Fatal("finish must not be a control tool")
	}
	if _, err := registry.Execute(context.Background(), core.ToolCall{ID: "f1", Name: "finish", Arguments: json.RawMessage(`{"answer":"All set."}`)}); err == nil {
		t.Fatal("finish call must be rejected as unknown")
	}
}
