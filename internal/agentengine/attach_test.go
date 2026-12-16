package agentengine

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
)

// Новый обработчик фронта получает свежий канал: прежний закрывается, чтобы
// старый потребитель увидел конец потока, а не тишину.
func TestAttachRebindsLiveSessionChannel(t *testing.T) {
	storage := testMemoryStore()
	client := &blockingClient{started: make(chan struct{})}
	service := newStoreService(t, storage, client)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-attach-live", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not reach the model")
	}
	if _, err := service.Attach(context.Background(), session.ID, "someone-else"); !errors.Is(err, ErrSessionOwned) {
		t.Fatalf("attach to a foreign running session = %v, want ErrSessionOwned", err)
	}
	attached, err := service.Attach(context.Background(), session.ID, "u-attach-live")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	if attached.ID != session.ID || attached.ConversationID != session.ConversationID {
		t.Fatalf("attached session = %+v, want the same identity", attached)
	}
	for range session.Events {
	}
	if err := service.Stop(context.Background(), attached.ID, "u-attach-live"); err != nil {
		t.Fatalf("stop through the attached channel: %v", err)
	}
	readKind(t, attached.Events, core.EventCancelled)
}

func TestAttachRejectsForeignAndFinishedSessions(t *testing.T) {
	storage := testMemoryStore()
	state := storedParkedState()
	commitState(t, storage, state, storedParkedHistory())
	service := newStoreService(t, storage, &llm.ScriptedClient{})
	if _, err := service.Attach(context.Background(), state.ID, "someone-else"); !errors.Is(err, ErrSessionOwned) {
		t.Fatalf("attach to a foreign session = %v, want ErrSessionOwned", err)
	}
	if _, err := service.Attach(context.Background(), "missing", "u1"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("attach to an unknown session = %v, want ErrSessionNotFound", err)
	}
	state.Status = core.StatusSucceeded
	commitState(t, storage, state, nil)
	if _, err := service.Attach(context.Background(), state.ID, "u1"); !errors.Is(err, ErrSessionFinished) {
		t.Fatalf("attach to a finished session = %v, want ErrSessionFinished", err)
	}
}

// Рестарт процесса: сессия, ждавшая ответа, собирается из store, висящий вопрос
// повторно уходит фронту, ответ продолжает прогон.
func TestAttachRestoresParkedSession(t *testing.T) {
	storage := testMemoryStore()
	state := storedParkedState()
	commitState(t, storage, state, storedParkedHistory())
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("restored answer")}}}
	service := newStoreService(t, storage, model)
	attached, err := service.Attach(context.Background(), state.ID, "u1")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	interaction := readKind(t, attached.Events, core.EventInteraction)
	if interaction.Interaction == nil || interaction.Interaction.ID != "ask-1" {
		t.Fatalf("attached session emitted %+v, want the pending interaction", interaction)
	}
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "q", Text: "any"}}}
	if err := service.Reply(context.Background(), attached.ID, "u1", reply); err != nil {
		t.Fatalf("reply to the restored session: %v", err)
	}
	readKind(t, attached.Events, core.EventCompleted)
	loaded, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Status != core.StatusSucceeded {
		t.Fatalf("restored session status = %q, want %q", loaded.Status, core.StatusSucceeded)
	}
	if text := historyText(historyOf(t, storage, state.ID)); !strings.Contains(text, "restored answer") {
		t.Fatalf("restored history misses the answer: %q", text)
	}
}

// Истёкшая пауза не притворяется несуществующей: причина ошибки — истечение.
func TestAttachAndReplyToExpiredSessionReportExpiry(t *testing.T) {
	storage := testMemoryStore()
	state := storedParkedState()
	state.ExpiresAtUnixMillis = time.Now().Add(-time.Minute).UnixMilli()
	commitState(t, storage, state, storedParkedHistory())
	service := newStoreService(t, storage, &llm.ScriptedClient{})
	if _, err := service.Attach(context.Background(), state.ID, "u1"); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("attach to an expired pause = %v, want ErrSessionExpired", err)
	}
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "q", Text: "any"}}}
	if err := service.Reply(context.Background(), state.ID, "u1", reply); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("reply to an expired pause = %v, want ErrSessionExpired", err)
	}
}

// Прогон, оборванный рестартом: висящий вызов закрывается как прерванный,
// следующий турн продолжает работу.
func TestAttachResumesInterruptedRun(t *testing.T) {
	storage := testMemoryStore()
	state := core.SessionState{
		ID: "s-cut", UserID: "u-cut", ConversationID: "c-cut", Status: core.StatusRunning,
		Budget: core.Budget{MaxTurns: 5, MaxDurationMillis: 5000, Model: "fake", Pool: "free"},
		Turns:  1,
	}
	history := []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
		toolMessage("search", "call-cut", `{"query":"laptop"}`),
	}
	commitState(t, storage, state, history)
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("recovered answer")}}}
	service := newStoreService(t, storage, model)
	attached, err := service.Attach(context.Background(), state.ID, "u-cut")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventCompleted)
	if len(model.Requests) != 1 {
		t.Fatalf("model calls after resuming = %d, want the continuation turn", len(model.Requests))
	}
	stored := historyOf(t, storage, state.ID)
	assertToolCallsHaveResults(t, stored)
	if stored[len(stored)-2].Parts[0].ToolResult.Error == "" {
		t.Fatalf("interrupted call is not closed with an error: %+v", stored)
	}
	loaded, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Status != core.StatusSucceeded {
		t.Fatalf("resumed session status = %q, want %q", loaded.Status, core.StatusSucceeded)
	}
}

// Ответ успел быть получен, а финализация нет: продолжение не зовёт модель заново.
func TestAttachFinalizesAnswerThatMissedFinalize(t *testing.T) {
	storage := testMemoryStore()
	state := core.SessionState{
		ID: "s-answer", UserID: "u-answer", ConversationID: "c-answer", Status: core.StatusRunning,
		Budget: core.Budget{MaxTurns: 5, MaxDurationMillis: 5000, Model: "fake", Pool: "free"},
		Turns:  1,
	}
	history := []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
		answerMessage("already answered"),
	}
	commitState(t, storage, state, history)
	model := &llm.ScriptedClient{}
	service := newStoreService(t, storage, model)
	attached, err := service.Attach(context.Background(), state.ID, "u-answer")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	final := readKind(t, attached.Events, core.EventFinalText)
	if final.Text != "already answered" {
		t.Fatalf("final text = %q, want the stored answer", final.Text)
	}
	readKind(t, attached.Events, core.EventCompleted)
	if len(model.Requests) != 0 {
		t.Fatalf("model calls = %d, want none: the answer is already in history", len(model.Requests))
	}
}

func discardedOnRebind(t *testing.T, service *Engine) float64 {
	t.Helper()
	metrics, ok := service.deps.Meter.(*meter.Memory)
	if !ok {
		t.Fatal("service is not wired to an in-memory meter")
	}
	return metrics.Value("events_discarded_on_rebind")
}

func TestRebindDropsBufferedEventsWithMetricAndLog(t *testing.T) {
	service := newTestService(t, &llm.ScriptedClient{}, &fakeProvider{}, testMemoryStore())
	logged := &logSink{}
	service.deps.Logger = slog.New(slog.NewTextHandler(logged, nil))
	session := &runtimeSession{
		id: "s-rebind", ctx: context.Background(), cancel: func(error) {},
		events: make(chan core.Event, sessionEventBuffer),
	}
	for _, text := range []string{"first", "second"} {
		if err := service.emit(session, core.Event{Kind: core.EventText, Text: text}); err != nil {
			t.Fatalf("emit %q: %v", text, err)
		}
	}

	old := session.events
	rebound := service.rebindEvents(session)
	if discarded := discardedOnRebind(t, service); discarded != 2 {
		t.Errorf("events_discarded_on_rebind = %v, want the two buffered events", discarded)
	}
	if len(rebound) != 0 {
		t.Errorf("new channel carries %d stale events, want none", len(rebound))
	}
	logs := logged.String()
	if !strings.Contains(logs, "level=WARN") || !strings.Contains(logs, "s-rebind") {
		t.Errorf("buffer loss is not logged with the session id:\n%s", logs)
	}
	if _, ok := <-old; !ok {
		t.Fatal("old channel was not closed by the rebind")
	}
	drainOld := 0
	for range old {
		drainOld++
	}
	if drainOld != 1 {
		t.Errorf("old channel held %d further events after the first read, want the second buffered one then end of stream", drainOld)
	}
}

func TestAttachToLivePauseRedeliversInteraction(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("Computers are the cheapest.")},
	}}
	service, storage := newParkedService(t, model)
	const userID = "u-stream-attach-pause"
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: userID, Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	first := readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	attached, err := service.Attach(context.Background(), session.ID, userID)
	if err != nil {
		t.Fatalf("attach to a live pause: %v", err)
	}
	redelivered := readKind(t, attached.Events, core.EventInteraction)
	if redelivered.Interaction == nil || redelivered.Interaction.ID != first.Interaction.ID {
		t.Fatalf("redelivered interaction = %+v, want the pending questionnaire %q", redelivered.Interaction, first.Interaction.ID)
	}
	if _, ok := <-session.Events; ok {
		t.Fatal("old channel still delivers events after the rebind")
	}
	if err := service.Reply(context.Background(), session.ID, userID, core.Reply{Text: "computers"}); err != nil {
		t.Fatalf("reply after attach: %v", err)
	}
	if terminal := readTerminal(t, attached.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want completion on the rebound channel", terminal.Kind)
	}
}

// Привязанная из store пауза не держит историю в памяти: её перечитает возобновление.
func TestAttachedParkedSessionHoldsNoHistory(t *testing.T) {
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-attach-shell", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if _, err := restarted.Attach(context.Background(), session.ID, "u-attach-shell"); err != nil {
		t.Fatalf("attach: %v", err)
	}
	shell, ok := restarted.session(session.ID)
	if !ok {
		t.Fatal("attached parked session is missing from memory")
	}
	shell.mu.Lock()
	history, contextMessages := len(shell.history), len(shell.context)
	shell.mu.Unlock()
	if history != 0 || contextMessages != 0 {
		t.Errorf("attached parked shell holds history %d and context %d, want both empty", history, contextMessages)
	}
}
