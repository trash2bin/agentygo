// Контракт недоставки события фронту: таймаут отбрасывает событие, мёртвый фронт
// не замедляет loop, недоставка видна в метрике и логе, исход работы не меняется.
package agent

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
	"market-agent/internal/meter"
)

func droppedEvents(t *testing.T, service *Service) float64 {
	t.Helper()
	metrics, ok := service.deps.Meter.(*meter.Memory)
	if !ok {
		t.Fatal("service is not wired to an in-memory meter")
	}
	return metrics.Value("events_dropped")
}

// Первый таймаут ждётся, дальше события дропаются без ожидания.
func TestStalledFrontDoesNotSlowEmit(t *testing.T) {
	const timeoutMillis = 40
	timeout := time.Duration(timeoutMillis) * time.Millisecond
	service := newTestService(t, &llm.ScriptedClient{}, &fakeProvider{}, testMemoryStore())
	service.deps.Loop.EventSendTimeoutMillis = timeoutMillis
	session := &runtimeSession{id: "s-stalled", ctx: context.Background(), cancel: func() {}, events: make(chan core.Event, 1)}

	if err := service.emit(session, core.Event{Kind: core.EventText, Text: "buffered"}); err != nil {
		t.Fatalf("emit into a free buffer = %v", err)
	}
	started := time.Now()
	if err := service.emit(session, core.Event{Kind: core.EventText, Text: "dropped"}); err != nil {
		t.Fatalf("emit on a stalled front = %v, want the event dropped instead of an error", err)
	}
	if waited := time.Since(started); waited < timeout {
		t.Fatalf("the first stalled emit returned in %v, want the send timeout %v to pass first", waited, timeout)
	}

	const burst = 200
	started = time.Now()
	for i := 0; i < burst; i++ {
		if err := service.emit(session, core.Event{Kind: core.EventText, Text: "dropped"}); err != nil {
			t.Fatalf("emit %d on a stalled front = %v", i, err)
		}
	}
	elapsed := time.Since(started)
	if limit := time.Duration(burst) * timeout / 10; elapsed > limit {
		t.Fatalf("%d dropped events took %v, want well under %v: a dead front slows the loop", burst, elapsed, limit)
	}
	if dropped := droppedEvents(t, service); dropped != burst+1 {
		t.Errorf("events_dropped = %v, want %d", dropped, burst+1)
	}

	if event := <-session.events; event.Text != "buffered" {
		t.Fatalf("buffered event = %+v, want the first one", event)
	}
	if err := service.emit(session, core.Event{Kind: core.EventText, Text: "after resume"}); err != nil {
		t.Fatalf("emit after the front resumed = %v", err)
	}
	if event := <-session.events; event.Text != "after resume" {
		t.Fatalf("delivered event = %+v, want the event sent after the front resumed", event)
	}
}

func TestDroppedEventsAreLoggedAndKeepOutcome(t *testing.T) {
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: parkingAnswer("finished work")}},
		Events:    [][]llm.StreamEvent{contractChunks(2 * sessionEventBuffer)},
	}
	service, storage := parkingService(t, model)
	service.deps.Loop.EventSendTimeoutMillis = 20
	service.deps.Meter = meter.NewMemory()
	logged := &contractLog{}
	service.deps.Logger = slog.New(slog.NewTextHandler(logged, nil))

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-drops", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	finalized := parkingAwait(5*time.Second, func() bool { return len(storage.SessionRecords()) == 1 })
	if !finalized {
		state, _ := storage.LoadState(context.Background(), session.ID)
		t.Fatalf("session is not finalized while its event stream is unread, status = %q", state.Status)
	}
	if dropped := droppedEvents(t, service); dropped < 1 {
		t.Errorf("events_dropped = %v, want the undelivered events counted", dropped)
	}
	logs := logged.String()
	if !strings.Contains(logs, "session event dropped") {
		t.Errorf("undelivered event is not logged:\n%s", logs)
	}
	if !strings.Contains(logs, "level=WARN") {
		t.Errorf("undelivered event is not logged as a warning:\n%s", logs)
	}
	if !strings.Contains(logs, session.ID) {
		t.Errorf("log entry does not carry the session id:\n%s", logs)
	}

	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != string(core.SessionSucceeded) {
		t.Errorf("status after dropped events = %q, want %q", state.Status, core.SessionSucceeded)
	}
	if records := storage.SessionRecords(); records[0].Result.Status != core.SessionSucceeded {
		t.Errorf("session result = %+v, want the succeeded record kept", records[0].Result)
	}
}
