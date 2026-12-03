// Ремонт истории: закрывающие результаты не пишутся отдельной операцией, поэтому
// повторный старт после сбоя не даёт дублей.
package agentengine

import (
	"context"
	"errors"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
)

func countToolResults(history []core.Message, callID string) int {
	count := 0
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.CallID == callID {
				count++
			}
		}
	}
	return count
}

func seedInterruptedRun(t *testing.T, storage *store.Memory, conversationID, callID string) {
	t.Helper()
	previous := core.SessionState{
		ID: "s-interrupted", UserID: "u-repair", ConversationID: conversationID, Status: core.StatusRunning,
		Budget: core.Budget{MaxTurns: 5, MaxDurationMillis: 5000, Model: "fake", Pool: "free"},
		Turns:  1,
	}
	if err := storage.CreateConversation(context.Background(), core.Conversation{
		ID: conversationID, UserID: "u-repair", CreatedAtUnix: 1, UpdatedAtUnixMillis: 1,
	}); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	history := []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
		toolMessage("search_market", callID, `{"query":"laptop"}`),
	}
	commitState(t, storage, previous, history)
}

// failingRepairStore отклоняет фиксацию, несущую закрывающие результаты: так
// проверяется, что ремонт не уезжает в историю отдельной записью до состояния.
type failingRepairStore struct {
	*store.Memory
}

func (s *failingRepairStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.ToolResult != nil {
				return errors.New("commit failed")
			}
		}
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

// Неудачный старт не оставляет половины фиксации: закрывающие результаты не
// появляются в истории, пока не пройдёт фиксация турна.
func TestRepairIsNotWrittenWithoutCommit(t *testing.T) {
	storage := &failingRepairStore{Memory: testMemoryStore()}
	seedInterruptedRun(t, storage.Memory, "c-repair", "call-repair")
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("unreachable")}}}
	service := newServiceWithProvider(t, model, testToolProvider{}, storage,
		LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-repair", Text: "go on", ConversationID: "c-repair",
	}); err == nil {
		t.Fatal("start succeeded despite the failing commit")
	}
	history, err := storage.LoadHistory(context.Background(), "c-repair")
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if got := countToolResults(history, "call-repair"); got != 0 {
		t.Fatalf("closing results in history = %d, want nothing written before the commit", got)
	}
	if len(history) != 2 {
		t.Fatalf("history = %+v, want the two messages of the interrupted run", history)
	}
}

func TestRepairOfInterruptedRunIsCommittedOnce(t *testing.T) {
	storage := testMemoryStore()
	seedInterruptedRun(t, storage, "c-repair", "call-repair")
	client := &scriptedErrClient{err: context.DeadlineExceeded, started: make(chan struct{}), proceed: make(chan struct{})}
	close(client.proceed)
	failing := newServiceWithProvider(t, client, testToolProvider{}, storage,
		LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := failing.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := failing.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-repair", Text: "go on", ConversationID: "c-repair",
	})
	if err != nil {
		t.Fatalf("start on an interrupted conversation: %v", err)
	}
	if terminal := readTerminal(t, session.Events); terminal.Kind != core.EventFailed {
		t.Fatalf("terminal event = %q, want the failed turn", terminal.Kind)
	}
	afterFailure := historyOf(t, storage, session.ID)
	if got := countToolResults(afterFailure, "call-repair"); got != 1 {
		t.Fatalf("closing results after the failed start = %d, want exactly one", got)
	}

	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	second := newServiceWithProvider(t, model, testToolProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := second.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	resumed, err := second.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-repair", Text: "again", ConversationID: "c-repair",
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if terminal := readTerminal(t, resumed.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the completed turn", terminal.Kind)
	}
	final := historyOf(t, storage, resumed.ID)
	if got := countToolResults(final, "call-repair"); got != 1 {
		t.Fatalf("closing results after a second start = %d, want no duplicate", got)
	}
	if len(final) != len(afterFailure)+2 {
		t.Fatalf("history grew by %d messages, want only the new pair", len(final)-len(afterFailure))
	}
}
