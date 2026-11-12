package control

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
)

type fakeSession struct {
	begun      []core.Interaction
	delivered  []core.Interaction
	resets     int
	commits    int
	reply      core.Reply
	beginErr   error
	deliverErr error
	commitErr  error
	waitErr    error
}

func (s *fakeSession) BeginWait(interaction core.Interaction) error {
	if s.beginErr != nil {
		return s.beginErr
	}
	s.begun = append(s.begun, interaction)
	return nil
}

func (s *fakeSession) Deliver(interaction core.Interaction) error {
	if s.deliverErr != nil {
		return s.deliverErr
	}
	s.delivered = append(s.delivered, interaction)
	return nil
}

func (s *fakeSession) WaitReply(context.Context) (core.Reply, error) {
	if s.waitErr != nil {
		return core.Reply{}, s.waitErr
	}
	return s.reply, nil
}

func (s *fakeSession) ResetWait() { s.resets++ }

func (s *fakeSession) CommitWait() error {
	if s.commitErr != nil {
		return s.commitErr
	}
	s.commits++
	return nil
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
	if !strings.Contains(message, "идентификаторы") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyQuestionTitle(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"q","kind":"text","title":""}]}`)
	if !strings.Contains(message, "заголовки") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyOptionID(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"q","kind":"single_choice","title":"Pick","options":[{"id":"","label":"Red"}]}]}`)
	if !strings.Contains(message, "идентификаторы") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyOptionLabel(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"q","kind":"single_choice","title":"Pick","options":[{"id":"red","label":""}]}]}`)
	if !strings.Contains(message, "заголовки") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsChoiceWithoutOptions(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"color","kind":"single_choice","title":"Pick a color"}]}`)
	if !strings.Contains(message, "варианты") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsUnknownQuestionKind(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"questions":[{"id":"q","kind":"survey","title":"Title"}]}`)
	if !strings.Contains(message, "неизвестный тип вопроса") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectedCallNeverReachesHandler(t *testing.T) {
	session := &fakeSession{}
	registry := newControlRegistry(t, session)
	rejected(t, registry, `{}`)
	if len(session.begun) != 0 || len(session.delivered) != 0 || session.commits != 0 {
		t.Fatalf("handler ran on rejected call: %+v", session)
	}
}

func TestAskUserValidCallRunsStateMachine(t *testing.T) {
	session := &fakeSession{reply: core.Reply{Text: "computers"}}
	registry := newControlRegistry(t, session)
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{"questions":[{"id":"q","kind":"text","title":"Question?"}]}`)})
	if err != nil {
		t.Fatalf("valid call: %v", err)
	}
	var reply core.Reply
	if err := json.Unmarshal(result.Output, &reply); err != nil || reply.Text != "computers" {
		t.Fatalf("output=%s err=%v", result.Output, err)
	}
	if len(session.begun) != 1 || session.begun[0].ID != "ask-1" {
		t.Fatalf("interaction id not filled from call id: %+v", session.begun)
	}
	if len(session.delivered) != 1 || session.commits != 1 || session.resets != 0 {
		t.Fatalf("state machine steps: %+v", session)
	}
}

func TestFinishRejectsMissingAnswer(t *testing.T) {
	registry := newControlRegistry(t, &fakeSession{})
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "f1", Name: "finish", Arguments: json.RawMessage(`{}`)})
	if err == nil || !strings.Contains(result.Error, "answer") {
		t.Fatalf("result=%+v err=%v", result, err)
	}
}

func TestFinishReturnsAnswer(t *testing.T) {
	registry := newControlRegistry(t, &fakeSession{})
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "f1", Name: "finish", Arguments: json.RawMessage(`{"answer":"All set."}`)})
	if err != nil {
		t.Fatalf("finish: %v", err)
	}
	if string(result.Output) != `"All set."` {
		t.Fatalf("output=%s", result.Output)
	}
}
