// Тесты двери переходов: таблица, нелегальный переход, счётчик, окно публикации
// паузы, ячейка ошибки приложения в результате и единственность точки записи статуса.
package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

func doorService() *Service {
	return &Service{deps: Dependencies{Meter: meter.NewMemory(), Logger: slog.Default()}}
}

func TestTransitionTable(t *testing.T) {
	legal := map[transitionKey]sessionPhase{
		{phaseNone, evStart}:             phaseActive,
		{phaseActive, evPark}:            phasePausing,
		{phasePausing, evPublish}:        phasePaused,
		{phasePausing, evAbortPark}:      phaseActive,
		{phasePaused, evCapture}:         phaseCaptured,
		{phaseCaptured, evUncapture}:     phasePaused,
		{phaseCaptured, evResume}:        phaseActive,
		{phaseActive, evCancelRequest}:   phaseActive,
		{phaseCaptured, evCancelRequest}: phaseCaptured,
		{phaseActive, evSucceed}:         phaseDone,
		{phaseActive, evFail}:            phaseDone,
		{phasePausing, evFail}:           phaseDone,
		{phaseActive, evCancel}:          phaseDone,
		{phasePausing, evCancel}:         phaseDone,
		{phasePaused, evCancel}:          phaseDone,
		{phaseCaptured, evCancel}:        phaseDone,
		{phasePaused, evSupersede}:       phaseDone,
		{phaseCaptured, evSupersede}:     phaseDone,
		{phasePaused, evExpire}:          phaseDone,
		{phaseCaptured, evExpire}:        phaseDone,
	}
	for key, want := range legal {
		next, ok := transitions[key]
		if !ok {
			t.Errorf("%s --%s--> is not declared", key.from, key.event)
			continue
		}
		if next.to != want {
			t.Errorf("%s --%s--> = %s, want %s", key.from, key.event, next.to, want)
		}
	}
	if len(transitions) != len(legal) {
		t.Errorf("table has %d transitions, the contract declares %d", len(transitions), len(legal))
	}
}

func TestDoorRejectsIllegalTransition(t *testing.T) {
	service := doorService()
	session := &runtimeSession{id: "s-illegal", phase: phaseNone}
	if err := service.transition(session, evPublish); !errors.Is(err, errIllegalTransition) {
		t.Fatalf("publish of a session that never started = %v, want an illegal transition", err)
	}
	if phase := session.currentPhase(); phase != phaseNone {
		t.Fatalf("phase after a rejected transition = %s, want none", phase)
	}
	if status := session.state.Status; status != "" {
		t.Fatalf("status after a rejected transition = %q, want untouched", status)
	}
}

func TestDoorCountsTransitionAndSetsStatus(t *testing.T) {
	memory := meter.NewMemory()
	service := &Service{deps: Dependencies{Meter: memory, Logger: slog.Default()}}
	session := &runtimeSession{id: "s-counted"}
	if err := service.transition(session, evStart); err != nil {
		t.Fatalf("start: %v", err)
	}
	if status := session.state.Status; status != string(core.StateRunning) {
		t.Fatalf("status after start = %q, want running", status)
	}
	got := memory.Labeled("session_transition",
		meter.Label{Key: "from", Value: "none"}, meter.Label{Key: "to", Value: "active"})
	if got != 1 {
		t.Fatalf("transition counter = %v, want 1", got)
	}
}

// pauseGate управляет окном между фиксацией паузы и её публикацией: пока запись
// висит, входы успевают прийти в фазу pausing.
type pauseGate struct {
	testStore
	armed   atomic.Bool
	failErr error
	entered chan struct{}
	release chan struct{}
}

func (g *pauseGate) SaveState(ctx context.Context, state core.SessionState) error {
	if state.Status == string(core.StateWaiting) && g.armed.Swap(false) {
		close(g.entered)
		<-g.release
		if g.failErr != nil {
			return g.failErr
		}
	}
	return g.testStore.SaveState(ctx, state)
}

func gatedParking(t *testing.T, model llm.Client, failErr error) (*Service, *pauseGate, Session, *store.Memory) {
	t.Helper()
	storage := parkingMemory()
	gate := &pauseGate{testStore: storage, failErr: failErr, entered: make(chan struct{}), release: make(chan struct{})}
	service := ownershipService(t, model, parkingToolProvider{}, storage, gate)
	gate.armed.Store(true)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-publication", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	return service, gate, session, storage
}

// Остановка, пришедшая между фиксацией паузы и её публикацией, не теряется:
// она ждёт публикации и отменяет сессию.
func TestStopDuringPublicationIsNotLost(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}}
	service, gate, session, _ := gatedParking(t, model, nil)
	<-gate.entered

	stopped := make(chan error, 1)
	go func() { stopped <- service.Stop(context.Background(), session.ID) }()
	select {
	case err := <-stopped:
		t.Fatalf("stop returned before publication: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(gate.release)
	if err := <-stopped; err != nil {
		t.Fatalf("stop after publication: %v", err)
	}
	if event := readTerminal(t, session.Events); event.Kind != core.EventCancelled {
		t.Fatalf("terminal event = %q, want cancelled", event.Kind)
	}
}

// Ответ, пришедший до публикации паузы, не получает ложной ошибки «не ждёт
// ответа»: он дожидается публикации и возобновляет сессию.
func TestReplyDuringPublicationWaits(t *testing.T) {
	const want = "Answered after the pause was published."
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer(want)},
	}}
	service, gate, session, _ := gatedParking(t, model, nil)
	<-gate.entered

	replied := make(chan error, 1)
	go func() {
		replied <- service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}})
	}()
	select {
	case err := <-replied:
		t.Fatalf("reply returned before publication: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(gate.release)
	if err := <-replied; err != nil {
		t.Fatalf("reply after publication: %v", err)
	}
	if event := readTerminal(t, session.Events); event.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want completed", event.Kind)
	}
}

// Сбой фиксации паузы будит ожидающих входов: остановка отпадает бесшумно, а
// сессия завершается ошибкой, не оставаясь полузапаркованной.
func TestFailedPublicationWakesWaiters(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}}
	service, gate, session, _ := gatedParking(t, model, errors.New("state store is down"))
	<-gate.entered

	stopped := make(chan error, 1)
	go func() { stopped <- service.Stop(context.Background(), session.ID) }()
	select {
	case err := <-stopped:
		t.Fatalf("stop returned before the pause was fixed: %v", err)
	case <-time.After(50 * time.Millisecond):
	}
	close(gate.release)
	if err := <-stopped; err != nil {
		t.Fatalf("stop on a session whose pause failed = %v, want no error", err)
	}
	if event := readTerminal(t, session.Events); event.Kind != core.EventFailed {
		t.Fatalf("terminal event = %q, want failed", event.Kind)
	}
	state, err := gate.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status == string(core.StateWaiting) {
		t.Fatalf("session stayed parked after a failed pause: %+v", state.Status)
	}
}

// Причина сбоя приложения попадает в результат сессии, но не в историю диалога.
func TestResultCarriesAppErrorWithoutHistory(t *testing.T) {
	const failure = "llm stream broke"
	storage := parkingMemory()
	client := &scriptedErrClient{err: errors.New(failure), started: make(chan struct{}), proceed: make(chan struct{})}
	service := parkingServiceOver(t, storage, client)
	close(client.proceed)

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-app-error", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if event := readTerminal(t, session.Events); event.Kind != core.EventFailed {
		t.Fatalf("terminal event = %q, want failed", event.Kind)
	}
	records := storage.SessionRecords()
	if len(records) != 1 {
		t.Fatalf("session records = %d, want 1", len(records))
	}
	if records[0].Result.Error != failure {
		t.Fatalf("result error = %q, want %q", records[0].Result.Error, failure)
	}
	history, err := storage.LoadHistory(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if historyHasText(history, failure) {
		t.Fatalf("application error leaked into the dialogue history: %+v", history)
	}
}

// Статус сессии пишется только дверью: обходных записей в пакете нет.
func TestStatusWrittenOnlyInDoor(t *testing.T) {
	entries, err := os.ReadDir(".")
	if err != nil {
		t.Fatal(err)
	}
	const marker = ".state.Status ="
	for _, entry := range entries {
		name := entry.Name()
		if !strings.HasSuffix(name, ".go") || strings.HasSuffix(name, "_test.go") || name == "fsm.go" {
			continue
		}
		source, err := os.ReadFile(name)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(source, []byte(marker)) {
			t.Errorf("%s writes the session status outside the transition door", name)
		}
	}
}

// Сбой фиксации паузы не превращается в отмену: ожидающий Stop отпадает, а
// сессия завершается ошибкой с причиной.
func TestFailedPublicationStaysFailedUnderStop(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}}
	service, gate, session, storage := gatedParking(t, model, errors.New("state store is down"))
	<-gate.entered

	stopped := make(chan error, 1)
	go func() { stopped <- service.Stop(context.Background(), session.ID) }()
	<-time.After(50 * time.Millisecond)
	close(gate.release)
	if err := <-stopped; err != nil {
		t.Fatalf("stop on a failed pause = %v, want no error", err)
	}
	if event := readTerminal(t, session.Events); event.Kind != core.EventFailed {
		t.Fatalf("terminal event = %q, want failed, not a cancellation", event.Kind)
	}
	records := storage.SessionRecords()
	if len(records) != 1 {
		t.Fatalf("session records = %d, want 1", len(records))
	}
	if records[0].Result.Status != core.SessionFailed {
		t.Fatalf("result status = %q, want failed", records[0].Result.Status)
	}
	if records[0].Result.Error == "" {
		t.Fatal("result carries no cause for a failed pause")
	}
}

// Отмена по команде не оставляет причины в результате: это не сбой приложения.
func TestCancelledSessionHasNoErrorCause(t *testing.T) {
	storage := parkingMemory()
	client := &blockingClient{started: make(chan struct{})}
	service := parkingServiceOver(t, storage, client)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-stop-cause", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	<-client.started
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	if event := readTerminal(t, session.Events); event.Kind != core.EventCancelled {
		t.Fatalf("terminal event = %q, want cancelled", event.Kind)
	}
	records := storage.SessionRecords()
	if len(records) != 1 {
		t.Fatalf("session records = %d, want 1", len(records))
	}
	if records[0].Result.Error != "" {
		t.Fatalf("cancelled session carries cause %q, want none", records[0].Result.Error)
	}
}

// Нечитаемое состояние паузы не затирает сохранённую историю: при снятии паузы
// запись не выполняется, если прочитать состояние не удалось.
func TestUnreadablePauseDoesNotWipeHistory(t *testing.T) {
	storage := &failLoadStore{testStore: parkingMemory()}
	service := parkingServiceOver(t, storage, &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("the pause was superseded")},
	}})
	parked := startParked(t, service, "u-load-fail")
	storage.failNext.Store(true)

	if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-load-fail", Text: "start over"}); err != nil {
		t.Fatalf("start over a parked session: %v", err)
	}
	stored, err := storage.testStore.LoadState(context.Background(), parked.ID)
	if err != nil {
		t.Fatalf("load stored pause: %v", err)
	}
	if !historyHasText(stored.History, "find a laptop") {
		t.Fatalf("stored history was wiped by a settle of an unreadable pause: %+v", stored.History)
	}
}

// failLoadStore отказывает в чтении состояния по запросу теста.
type failLoadStore struct {
	testStore
	failNext atomic.Bool
}

func (s *failLoadStore) LoadState(ctx context.Context, sessionID string) (core.SessionState, error) {
	if s.failNext.Swap(false) {
		return core.SessionState{}, errors.New("state store is down")
	}
	return s.testStore.LoadState(ctx, sessionID)
}

// Отмена применяется, только пока сессию исполняет владелец: в терминальной фазе
// команда отпадает без следа, а не превращается в отмену чужого исхода.
func TestCancelRequestOnlyWhileOwnerRuns(t *testing.T) {
	service := doorService()
	running := &runtimeSession{id: "s-running", phase: phaseActive}
	if !service.tryTransition(running, evCancelRequest) {
		t.Fatal("cancel request rejected while the loop owns the session")
	}
	if phase := running.currentPhase(); phase != phaseActive {
		t.Fatalf("phase after a cancel request = %s, want active", phase)
	}
	done := &runtimeSession{id: "s-done", phase: phaseDone}
	if service.tryTransition(done, evCancelRequest) {
		t.Fatal("cancel request applied to a session that already finished")
	}
}

// Отмена засчитывается только по причине собственного контекста сессии: чужой
// таймаут остаётся сбоем, иначе причина теряется.
func TestCancellationCauseIsDistinguished(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	session := &runtimeSession{ctx: ctx}
	if sessionCancelled(session, context.Canceled) {
		t.Fatal("cancellation counted while the session context is live")
	}
	cancel()
	if !sessionCancelled(session, context.Canceled) {
		t.Fatal("cancellation by the session context was not counted")
	}
	if !sessionCancelled(session, fmt.Errorf("llm stream: %w", context.Canceled)) {
		t.Fatal("wrapped cancellation by the session context was not counted")
	}
	if sessionCancelled(session, context.DeadlineExceeded) {
		t.Fatal("inner deadline taken for a session cancellation")
	}
}

// Таймаут записи паузы при ожидающем Stop остаётся сбоем с причиной, а не
// превращается в отмену сессии.
func TestPauseWriteDeadlineStaysFailedUnderStop(t *testing.T) {
	for i := 0; i < 5; i++ {
		model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}}
		service, gate, session, storage := gatedParking(t, model, context.DeadlineExceeded)
		<-gate.entered

		stopped := make(chan error, 1)
		go func() { stopped <- service.Stop(context.Background(), session.ID) }()
		time.Sleep(20 * time.Millisecond)
		close(gate.release)
		if err := <-stopped; err != nil {
			t.Fatalf("iteration %d: stop = %v, want no error", i, err)
		}
		if event := readTerminal(t, session.Events); event.Kind != core.EventFailed {
			t.Fatalf("iteration %d: terminal event = %q, want failed", i, event.Kind)
		}
		records := storage.SessionRecords()
		if len(records) != 1 {
			t.Fatalf("iteration %d: session records = %d, want 1", i, len(records))
		}
		if records[0].Result.Status != core.SessionFailed {
			t.Fatalf("iteration %d: result status = %q, want failed", i, records[0].Result.Status)
		}
		if records[0].Result.Error == "" {
			t.Fatalf("iteration %d: result lost the cause of a write timeout", i)
		}
	}
}
