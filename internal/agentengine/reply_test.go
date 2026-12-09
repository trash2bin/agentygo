// Ответ на вопрос опросника: проверка идентификаторов вопросов и вариантов.
package agentengine

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
)

func TestValidateReplyChecksQuestionIDsAndOptions(t *testing.T) {
	interaction := &core.Interaction{Questions: []core.Question{
		{ID: "color", Kind: core.QuestionSingleChoice, Required: true, Options: []core.Option{{ID: "red"}, {ID: "blue"}}},
		{ID: "notes", Kind: core.QuestionText},
	}}
	if err := validateReply(interaction, core.Reply{Answers: []core.Answer{{QuestionID: "color", Values: []string{"green"}}}}); err == nil {
		t.Fatal("unknown option was accepted")
	}
	if err := validateReply(interaction, core.Reply{Answers: []core.Answer{{QuestionID: "color", Values: []string{"red"}}, {QuestionID: "notes", Text: "optional"}}}); err != nil {
		t.Fatalf("valid answers rejected: %v", err)
	}
	if err := validateReply(interaction, core.Reply{Text: "fallback text"}); err != nil {
		t.Fatalf("text fallback rejected: %v", err)
	}
	if err := validateReply(interaction, core.Reply{Declined: true}); err != nil {
		t.Fatalf("decline rejected: %v", err)
	}
}

// TestValidateReplyAcceptsOwnWordsOnChoice: фронт может дать свой ответ словами —
// вместо выбора у одиночного вопроса и вместе с ним у множественного.
func TestValidateReplyAcceptsOwnWordsOnChoice(t *testing.T) {
	interaction := &core.Interaction{Questions: []core.Question{
		{ID: "color", Kind: core.QuestionSingleChoice, Required: true, Options: []core.Option{{ID: "red"}, {ID: "blue"}}},
	}}
	cases := []struct {
		name   string
		answer core.Answer
		ok     bool
	}{
		{"own words instead of one", core.Answer{QuestionID: "color", Text: "gold"}, true},
		{"own words with one", core.Answer{QuestionID: "color", Values: []string{"red"}, Text: "and gold"}, true},
		{"two options still rejected", core.Answer{QuestionID: "color", Values: []string{"red", "blue"}, Text: "x"}, false},
		{"empty answer rejected", core.Answer{QuestionID: "color"}, false},
	}
	for _, test := range cases {
		err := validateReply(interaction, core.Reply{Answers: []core.Answer{test.answer}})
		if test.ok && err != nil {
			t.Fatalf("%s: rejected: %v", test.name, err)
		}
		if !test.ok && err == nil {
			t.Fatalf("%s: accepted", test.name)
		}
	}
	multi := &core.Interaction{Questions: []core.Question{
		{ID: "tags", Kind: core.QuestionMultiChoice, Required: true, Options: []core.Option{{ID: "a"}, {ID: "b"}}},
	}}
	for _, answer := range []core.Answer{
		{QuestionID: "tags", Values: []string{"a"}, Text: "and c"},
		{QuestionID: "tags", Text: "c"},
	} {
		if err := validateReply(multi, core.Reply{Answers: []core.Answer{answer}}); err != nil {
			t.Fatalf("multi own words rejected: %v", err)
		}
	}
}

func TestDisabledAskUserRejectsAnswersWithoutPending(t *testing.T) {
	client := &blockingClient{started: make(chan struct{})}
	engine := noAskEngine(t, client, &fakeProvider{}, testMemoryStore())
	if err := engine.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := engine.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-no-ask-reply", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("model call did not start")
	}
	runtime, ok := engine.session(session.ID)
	if !ok {
		t.Fatal("session missing")
	}
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}
	if err := engine.Reply(context.Background(), session.ID, reply); !errors.Is(err, ErrSessionNotWaiting) {
		t.Fatalf("reply error = %v, want %v", err, ErrSessionNotWaiting)
	}
	runtime.mu.Lock()
	phase, status, pending := runtime.phase, runtime.state.Status, runtime.state.PendingInput
	runtime.mu.Unlock()
	if phase != phaseActive || status != core.StatusRunning || pending != nil {
		t.Fatalf("phase=%s status=%q pending=%+v", phase, status, pending)
	}
	if err := engine.Stop(context.Background(), session.ID); err != nil {
		t.Fatal(err)
	}
	readKind(t, session.Events, core.EventCancelled)
}
