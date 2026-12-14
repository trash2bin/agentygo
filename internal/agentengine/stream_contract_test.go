// Контракт потока событий: потеря буфера при перевязке канала наблюдаема,
// живая пауза повторяет Interaction, а сессию без исполнителя закрывает Stop.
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
	if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); err != nil {
		t.Fatalf("reply after attach: %v", err)
	}
	if terminal := readTerminal(t, attached.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want completion on the rebound channel", terminal.Kind)
	}
}

func TestStopClosesOrphanedRunningSession(t *testing.T) {
	storage := testMemoryStore()
	state := core.SessionState{
		ID: "s-orphan", UserID: "u-orphan-run", ConversationID: "c-orphan-run",
		Status: core.StatusRunning, Turns: 3, ToolCalls: 2, ToolCounts: map[string]int{"search_market": 2},
		Usage: core.Usage{
			InputTokens: 100, OutputTokens: 40, ReasoningTokens: 7,
			CacheReadTokens: 5, CacheWriteTokens: 3, CostUSD: 0.25,
		},
		Budget:    core.Budget{Model: "m", MaxTurns: 5, MaxDurationMillis: 60_000},
		CommitSeq: 4,
	}
	seedStoredPause(t, storage, state, nil)
	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Stop(context.Background(), state.ID); err != nil {
		t.Fatalf("stop an orphaned running session: %v", err)
	}

	loaded, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Status != core.StatusCancelled {
		t.Errorf("stopped orphan status = %q, want %q", loaded.Status, core.StatusCancelled)
	}
	if loaded.PendingInput != nil || loaded.PendingCallID != "" {
		t.Errorf("stopped orphan keeps pending input: %+v", loaded.PendingInput)
	}
	if loaded.Turns != state.Turns || loaded.ToolCalls != state.ToolCalls || loaded.Usage != state.Usage {
		t.Errorf("stopped orphan counters = turns %d calls %d usage %+v, want the stored ones", loaded.Turns, loaded.ToolCalls, loaded.Usage)
	}
	records := storage.SessionRecords()
	if len(records) != 1 {
		t.Fatalf("session records = %d, want one cancelled record", len(records))
	}
	result := records[0].Result
	if result.Status != core.StatusCancelled || result.Turns != state.Turns || result.ToolCalls != state.ToolCalls {
		t.Errorf("result = %+v, want a cancelled outcome with the stored counters", result)
	}
	if result.CostUSD != state.Usage.CostUSD || result.InputTokens != state.Usage.InputTokens || result.OutputTokens != state.Usage.OutputTokens {
		t.Errorf("result usage = %+v, want the stored usage", result)
	}

	if err := restarted.Stop(context.Background(), state.ID); !errors.Is(err, ErrSessionFinished) {
		t.Errorf("repeated stop = %v, want ErrSessionFinished", err)
	}
	if records := storage.SessionRecords(); len(records) != 1 {
		t.Errorf("repeated stop wrote %d records, want the single one", len(records))
	}
}

func TestStopRejectsTerminalSession(t *testing.T) {
	storage := testMemoryStore()
	state := core.SessionState{
		ID: "s-finished", UserID: "u-finished", ConversationID: "c-finished",
		Status: core.StatusSucceeded, Turns: 1,
		Budget: core.Budget{Model: "m", MaxTurns: 2, MaxDurationMillis: 60_000},
	}
	seedStoredPause(t, storage, state, nil)
	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Stop(context.Background(), state.ID); !errors.Is(err, ErrSessionFinished) {
		t.Fatalf("stop a finished session = %v, want ErrSessionFinished", err)
	}
	loaded, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Status != core.StatusSucceeded {
		t.Errorf("finished session status = %q, want it untouched", loaded.Status)
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Errorf("stop of a finished session wrote records: %+v", records)
	}
	if err := restarted.Stop(context.Background(), "s-missing"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("stop of a missing session = %v, want ErrSessionNotFound", err)
	}
}
