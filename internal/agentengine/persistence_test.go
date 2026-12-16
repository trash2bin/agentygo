package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/store/filestore"
)

func commitNumbers(states []core.SessionState) []int64 {
	numbers := make([]int64, 0, len(states))
	for _, state := range states {
		numbers = append(numbers, state.CommitSeq)
	}
	return numbers
}

func assertContiguousFrom(t *testing.T, states []core.SessionState, first int64) {
	t.Helper()
	for i, state := range states {
		if want := first + int64(i); state.CommitSeq != want {
			t.Fatalf("commit %d carried seq %d, want %d: %v", i, state.CommitSeq, want, commitNumbers(states))
		}
	}
}

func TestCommitSequenceGrowsByOnePerWrite(t *testing.T) {
	storage := &countingStore{Memory: testMemoryStore()}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := newStoreService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-seq", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	saved := storage.savedStates()
	if len(saved) < 3 {
		t.Fatalf("commits = %d, want at least the start, the user message and the answer", len(saved))
	}
	assertContiguousFrom(t, saved, 1)
	loaded, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if last := saved[len(saved)-1].CommitSeq; loaded.CommitSeq != last {
		t.Fatalf("stored seq = %d, want the last committed %d: commits were rejected", loaded.CommitSeq, last)
	}
}

func TestCommitSequenceContinuesFromStoredState(t *testing.T) {
	storage := &countingStore{Memory: testMemoryStore()}
	state := storedParkedState()
	state.CommitSeq = 41
	commitState(t, storage, state, storedParkedHistory())

	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("restored")}}}
	service := newStoreService(t, storage, model)
	attached, err := service.Attach(context.Background(), state.ID, "u1")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), attached.ID, "u1", core.Reply{Answers: []core.Answer{{QuestionID: "q", Text: "any"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, attached.Events, core.EventCompleted)

	after := storage.savedStates()[1:]
	if len(after) == 0 {
		t.Fatal("attached session committed nothing")
	}
	assertContiguousFrom(t, after, 42)
}

func TestCommitSequenceMovesOnMessageLessCommits(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	storage := &countingStore{Memory: testMemoryStore()}
	service := newStoreService(t, storage, model)
	parked := startParked(t, service, "u-seq-park")

	saved := storage.savedStates()
	pause := saved[len(saved)-1]
	if pause.Status != core.StatusWaiting || pause.PendingInput == nil {
		t.Fatalf("last commit before the reply = %+v, want the pause", pause)
	}
	if previous := saved[len(saved)-2]; pause.CommitSeq <= previous.CommitSeq {
		t.Fatalf("pause commit seq %d is not after %d: %v", pause.CommitSeq, previous.CommitSeq, commitNumbers(saved))
	}

	if err := service.Reply(context.Background(), parked.ID, "u-seq-park", core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "any"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, parked.Events, core.EventCompleted)
	final := storage.savedStates()
	last := final[len(final)-1]
	if last.Status != core.StatusSucceeded || last.CommitSeq <= pause.CommitSeq {
		t.Fatalf("final commit = %+v, want a seq after the pause %d", last, pause.CommitSeq)
	}
}

func openStandStore(t *testing.T, root string) *filestore.Store {
	t.Helper()
	budget := core.Budget{
		MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 60_000,
		Thinking: core.ThinkingMedium, Model: "fake", Pool: "free",
	}
	storage, err := filestore.Open(filestore.Config{Root: root, DefaultBudget: budget})
	if err != nil {
		t.Fatalf("open file store: %v", err)
	}
	return storage
}

func standLoop() LoopConfig {
	return LoopConfig{
		ExtraTurns: 2, MaxToolParallelism: 2,
		ParkingTTLMillis: 3_600_000, StateWriteTimeoutMillis: 1_000, EventSendTimeoutMillis: 1_000,
	}
}

func TestParkedSessionSurvivesServiceRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	storage := openStandStore(t, root)
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: toolMessage("ask_user", "q-1", questionArgs)}}}
	service := newServiceWithProvider(t, model, testToolProvider{}, storage, standLoop())
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-restart", Text: "pick a category"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	parked, err := storage.LoadState(ctx, session.ID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}

	restarted := openStandStore(t, root)
	resumedModel := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("laptops it is")}}}
	second := newServiceWithProvider(t, resumedModel, testToolProvider{}, restarted, standLoop())
	attached, err := second.Attach(ctx, session.ID, "u-restart")
	if err != nil {
		t.Fatalf("attach after restart: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}}}
	if err := second.Reply(ctx, session.ID, "u-restart", reply); err != nil {
		t.Fatalf("reply after restart: %v", err)
	}
	if terminal := readTerminal(t, attached.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the resumed turn completed", terminal.Kind)
	}

	history := historyOf(t, restarted, session.ID)
	assertToolCallsHaveResults(t, history)
	loaded, err := restarted.LoadState(ctx, session.ID)
	if err != nil {
		t.Fatalf("load state after resume: %v", err)
	}
	if loaded.Status != core.StatusSucceeded {
		t.Fatalf("status after resume = %q, want %q", loaded.Status, core.StatusSucceeded)
	}
	if loaded.Turns <= parked.Turns {
		t.Fatalf("turns after resume = %d, want them continued past %d", loaded.Turns, parked.Turns)
	}
	last := history[len(history)-1]
	if last.Role != core.RoleAssistant || last.Parts[0].Text != "laptops it is" {
		t.Fatalf("last message = %+v, want the resumed turn's answer", last)
	}
}

// Дубликат идентификатора вызова в истории: результат закрывает ровно один
// вызов, и новый вызов с тем же id остаётся открытым.
func TestDanglingCallsClosesOneCallPerResult(t *testing.T) {
	history := []core.Message{
		{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user"}}}},
		{Role: core.RoleTool, Parts: []core.Part{{Kind: "tool_result", ToolResult: &core.ToolResult{CallID: "ask-1"}}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{}`)}}}},
	}
	open := OpenToolCalls(history)
	if len(open) != 1 || open[0] != "ask-1" {
		t.Fatalf("open calls = %v, want the second call with the reused id", open)
	}
}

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

// История переживает финализацию: чтение по идентификатору сессии отдаёт диалог.
func TestHistorySurvivesSessionCompletion(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("the answer")}}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-hist", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	collectUntilCompleted(t, session.Events)
	text := historyText(historyOf(t, storage, session.ID))
	if !strings.Contains(text, "find a laptop") || !strings.Contains(text, "the answer") {
		t.Fatalf("history after completion = %q, want both the request and the answer", text)
	}
}

// Продолжение диалога: новый запуск с тем же идентификатором получает историю
// диалога, но свежие бюджет и счётчики.
func TestStartContinuesConversationHistory(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("first answer")},
		{Message: answerMessage("second answer")},
	}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-cont", Text: "first question"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	collectUntilCompleted(t, first.Events)

	second, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-cont", Text: "second question", ConversationID: first.ConversationID,
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	completed := readKind(t, second.Events, core.EventCompleted)
	if second.ConversationID != first.ConversationID {
		t.Errorf("conversation changed: %q -> %q", first.ConversationID, second.ConversationID)
	}
	if completed.Result.Turns != 1 {
		t.Errorf("second session turns = %d, want 1: counters belong to the session", completed.Result.Turns)
	}
	if len(model.Requests) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(model.Requests))
	}
	text := historyText(model.Requests[1].Messages)
	for _, want := range []string{"first question", "first answer", "second question"} {
		if !strings.Contains(text, want) {
			t.Errorf("continued context misses %q: %q", want, text)
		}
	}
}
