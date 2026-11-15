// Порядок старта сессии: подготовка до замещения паузы, откат неудачной
// регистрации и отсутствие следов у запуска, который не состоялся.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
	"market-agent/internal/store"
)

// countingStore считает сохранённые состояния и умеет падать в резолве плана
// или в одной записи.
type countingStore struct {
	*store.Memory
	mu       sync.Mutex
	saved    []core.SessionState
	failPlan atomic.Bool
	failNext atomic.Bool
}

func (s *countingStore) SaveState(ctx context.Context, state core.SessionState) error {
	if s.failNext.Swap(false) {
		return errors.New("save state failed")
	}
	s.mu.Lock()
	s.saved = append(s.saved, state)
	s.mu.Unlock()
	return s.Memory.SaveState(ctx, state)
}

func (s *countingStore) ResolveBudget(ctx context.Context, userID string) (core.Budget, error) {
	if s.failPlan.Load() {
		return core.Budget{}, errors.New("plan resolver unavailable")
	}
	return s.Memory.ResolveBudget(ctx, userID)
}

// gatedResultSink держит запись результата выбранной сессии: пока она висит,
// сессия остаётся в слоте и гонка за паузу решается без гонки с финализацией.
type gatedResultSink struct {
	testStore
	sessionID string
	armed     atomic.Bool
	entered   chan struct{}
	release   chan struct{}
}

func (sink *gatedResultSink) AppendSession(ctx context.Context, record store.SessionRecord) error {
	if record.ID == sink.sessionID && sink.armed.Swap(false) {
		close(sink.entered)
		<-sink.release
	}
	return sink.testStore.AppendSession(ctx, record)
}

func (s *countingStore) savedStates() []core.SessionState {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]core.SessionState(nil), s.saved...)
}

// blockingDiscoverProvider висит в обнаружении тулов до отмены контекста.
type blockingDiscoverProvider struct {
	started chan struct{}
	once    sync.Once
}

func (p *blockingDiscoverProvider) Discover(ctx context.Context, _ []string) ([]core.ToolDef, error) {
	p.once.Do(func() { close(p.started) })
	<-ctx.Done()
	return nil, ctx.Err()
}

func (p *blockingDiscoverProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"listings":[]}`), nil
}

func startSlot(service *Service, userID string) (int, string) {
	service.mu.Lock()
	defer service.mu.Unlock()
	return len(service.sessions), service.byUser[userID]
}

// startTrace — следы запуска: записи состояния, записи результата и слот пользователя.
func startTrace(t *testing.T, service *Service, storage *countingStore, userID string) (int, int, int, string) {
	t.Helper()
	sessions, slot := startSlot(service, userID)
	return len(storage.savedStates()), len(storage.SessionRecords()), sessions, slot
}

func startParked(t *testing.T, service *Service, userID string) Session {
	t.Helper()
	parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: userID, Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, parked.Events, core.EventInteraction)
	return parked
}

func startParkedState(t *testing.T, storage testStore, sessionID string) core.SessionState {
	t.Helper()
	state, err := storage.LoadState(context.Background(), sessionID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}
	if state.Status != string(core.StateWaiting) || state.PendingInput == nil {
		t.Fatalf("session is not parked: status=%q pending=%+v", state.Status, state.PendingInput)
	}
	return state
}

func assertParkedUntouched(t *testing.T, storage testStore, parked Session, before core.SessionState) {
	t.Helper()
	after := startParkedState(t, storage, parked.ID)
	if after.UpdatedAtUnix != before.UpdatedAtUnix || after.ExpiresAtUnixMillis != before.ExpiresAtUnixMillis {
		t.Fatalf("parked session was rewritten: before=%d/%d after=%d/%d", before.UpdatedAtUnix, before.ExpiresAtUnixMillis, after.UpdatedAtUnix, after.ExpiresAtUnixMillis)
	}
	if after.PendingInput.ID != before.PendingInput.ID {
		t.Fatalf("parked pending input = %q, want %q", after.PendingInput.ID, before.PendingInput.ID)
	}
	select {
	case event, ok := <-parked.Events:
		t.Fatalf("parked stream got event %+v (open=%v) while the new session was not started", event, ok)
	default:
	}
}

type startFailureCase struct {
	name       string
	start      func(t *testing.T, model llm.Client) (*Service, *countingStore)
	wantReason string
}

func startFailureCases() []startFailureCase {
	return []startFailureCase{
		{
			name: "plan resolver fails",
			start: func(t *testing.T, model llm.Client) (*Service, *countingStore) {
				storage := &countingStore{Memory: testMemoryStore()}
				storage.failPlan.Store(true)
				service := newTestService(t, model, &fakeProvider{}, storage)
				_ = service.RegisterFront("cli", FrontCapabilities{})
				return service, storage
			},
			wantReason: "plan resolver unavailable",
		},
		{
			name: "budget is incomplete",
			start: func(t *testing.T, model llm.Client) (*Service, *countingStore) {
				storage := &countingStore{Memory: store.NewMemory(core.Budget{})}
				service := newTestService(t, model, &fakeProvider{}, storage)
				_ = service.RegisterFront("cli", FrontCapabilities{})
				return service, storage
			},
			wantReason: "resolved budget is incomplete",
		},
		{
			name: "tool discovery fails",
			start: func(t *testing.T, model llm.Client) (*Service, *countingStore) {
				storage := &countingStore{Memory: testMemoryStore()}
				service := newTestService(t, model, &fakeProvider{failDiscover: 1}, storage)
				_ = service.RegisterFront("cli", FrontCapabilities{})
				return service, storage
			},
			wantReason: "parser unavailable",
		},
	}
}

func TestStartFailureLeavesNoSessionTrace(t *testing.T) {
	for _, tc := range startFailureCases() {
		t.Run(tc.name, func(t *testing.T) {
			model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAnswer("unreachable")}}}
			service, storage := tc.start(t, model)
			if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-start-trace", Text: "hello"}); err == nil {
				t.Fatalf("start succeeded despite %s", tc.name)
			} else if !strings.Contains(err.Error(), tc.wantReason) {
				t.Fatalf("start error = %v, want %q", err, tc.wantReason)
			}
			saved, records, sessions, slot := startTrace(t, service, storage, "u-start-trace")
			if saved != 0 || records != 0 {
				t.Fatalf("failed start left state/result traces: %d states, %d records", saved, records)
			}
			if sessions != 0 || slot != "" {
				t.Fatalf("failed start left a session slot: %d sessions, slot %q", sessions, slot)
			}
			if _, err := service.GetState(context.Background(), ""); !errors.Is(err, ErrSessionNotFound) {
				t.Fatalf("get state of an unstarted session = %v, want ErrSessionNotFound", err)
			}
			if len(model.Requests) != 0 {
				t.Fatalf("model was called %d times for a session that never started", len(model.Requests))
			}
		})
	}
}

func TestStartPrepareFailureKeepsParkedSession(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("resumed after the failed start")},
	}}
	storage := &countingStore{Memory: parkingMemory()}
	service := parkingServiceOver(t, storage, model)
	parked := startParked(t, service, "u-start-prepare")
	before := startParkedState(t, storage, parked.ID)
	savedBefore := len(storage.savedStates())

	storage.failPlan.Store(true)
	if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-start-prepare", Text: "start over"}); err == nil || !strings.Contains(err.Error(), "plan resolver unavailable") {
		t.Fatalf("start over a parked session with a failing plan = %v, want the resolver reason", err)
	}
	assertParkedUntouched(t, storage, parked, before)
	if saved := len(storage.savedStates()); saved != savedBefore {
		t.Fatalf("failed start wrote %d states", saved-savedBefore)
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("failed start wrote session records: %+v", records)
	}
	if sessions, slot := startSlot(service, "u-start-prepare"); sessions != 1 || slot != parked.ID {
		t.Fatalf("slot after a failed start = %d sessions, %q, want the parked %q", sessions, slot, parked.ID)
	}

	storage.failPlan.Store(false)
	if err := service.Reply(context.Background(), parked.ID, core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply to a parked session after a failed start: %v", err)
	}
	parkingEventOfKind(t, parked.Events, core.EventCompleted)
}

func TestStartSaveFailureRestoresParkedSession(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("resumed after the rollback")},
	}}
	storage := &countingStore{Memory: parkingMemory()}
	service := parkingServiceOver(t, storage, model)
	parked := startParked(t, service, "u-start-rollback")
	before := startParkedState(t, storage, parked.ID)

	storage.failNext.Store(true)
	if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-start-rollback", Text: "start over"}); err == nil || !strings.Contains(err.Error(), "save state failed") {
		t.Fatalf("start with a failing save = %v, want the save reason", err)
	}
	assertParkedUntouched(t, storage, parked, before)
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("rolled back start wrote session records: %+v", records)
	}
	if sessions, slot := startSlot(service, "u-start-rollback"); sessions != 1 || slot != parked.ID {
		t.Fatalf("slot after a rollback = %d sessions, %q, want the parked %q", sessions, slot, parked.ID)
	}

	if err := service.Reply(context.Background(), parked.ID, core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply to a parked session after a rollback: %v", err)
	}
	parkingEventOfKind(t, parked.Events, core.EventCompleted)
}

func TestStartAndReplyRaceOnParkedSession(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("the pause was taken")},
	}}
	storage := &countingStore{Memory: parkingMemory()}
	// запись результата паузы висит до решения гонки: завершённая сессия не может
	// покинуть слот раньше, чем запуск на него посмотрит
	sink := &gatedResultSink{testStore: storage, entered: make(chan struct{}), release: make(chan struct{})}
	service := ownershipService(t, model, parkingToolProvider{}, sink, storage)
	parked := startParked(t, service, "u-start-race")
	sink.sessionID = parked.ID
	sink.armed.Store(true)

	var started Session
	startErr := make(chan error, 1)
	replyErr := make(chan error, 1)
	release := make(chan struct{})
	go func() {
		<-release
		session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-start-race", Text: "start over"})
		started = session
		startErr <- err
	}()
	go func() {
		<-release
		replyErr <- service.Reply(context.Background(), parked.ID, core.Reply{Text: "laptops"})
	}()
	close(release)

	errStart, errReply := <-startErr, <-replyErr
	// проигравший получил отказ, поэтому отпускать можно только выигравшее возобновление
	close(sink.release)
	switch {
	case errStart == nil && errReply == nil:
		t.Fatalf("both the start and the reply captured the park")
	case errStart != nil && errReply != nil:
		t.Fatalf("neither the start nor the reply captured the park: start=%v reply=%v", errStart, errReply)
	case errStart != nil:
		if !errors.Is(errStart, ErrActiveSession) {
			t.Fatalf("losing start error = %v, want ErrActiveSession", errStart)
		}
		parkingEventOfKind(t, parked.Events, core.EventCompleted)
		state, err := storage.LoadState(context.Background(), parked.ID)
		if err != nil {
			t.Fatalf("load resumed state: %v", err)
		}
		if state.Status != string(core.SessionSucceeded) || state.PendingInput != nil {
			t.Fatalf("resumed state = %q pending %v, want %q", state.Status, state.PendingInput, core.SessionSucceeded)
		}
	default:
		if !errors.Is(errReply, ErrReplyAlreadySubmitted) && !errors.Is(errReply, ErrSessionNotWaiting) {
			t.Fatalf("losing reply error = %v, want a rejected reply", errReply)
		}
		parkingEventOfKind(t, parked.Events, core.EventSuperseded)
		state, err := storage.LoadState(context.Background(), parked.ID)
		if err != nil {
			t.Fatalf("load superseded state: %v", err)
		}
		if state.Status != string(core.StateSuperseded) || state.PendingInput != nil {
			t.Fatalf("superseded state = %q pending %v", state.Status, state.PendingInput)
		}
		parkingEventOfKind(t, started.Events, core.EventCompleted)
	}
	if records := storage.SessionRecords(); len(records) != 1 || records[0].Result.Turns < 1 {
		t.Fatalf("session records = %+v, want exactly one record of a session that ran", records)
	}
}

func TestStartPreparationStopsOnRequestCancel(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("resumed after the cancelled start")},
	}}
	storage := &countingStore{Memory: parkingMemory()}
	service := parkingServiceOver(t, storage, model)
	parked := startParked(t, service, "u-start-cancel")
	before := startParkedState(t, storage, parked.ID)
	savedBefore := len(storage.savedStates())

	blocker := &blockingDiscoverProvider{started: make(chan struct{})}
	service.deps.ToolProvider = blocker
	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() {
		_, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-start-cancel", Text: "start over"})
		startDone <- err
	}()
	select {
	case <-blocker.started:
	case <-time.After(3 * time.Second):
		t.Fatal("tool discovery did not start")
	}
	cancel()
	if err := <-startDone; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled start error = %v, want context.Canceled", err)
	}

	assertParkedUntouched(t, storage, parked, before)
	if saved := len(storage.savedStates()); saved != savedBefore {
		t.Fatalf("cancelled start wrote %d states", saved-savedBefore)
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("cancelled start wrote session records: %+v", records)
	}
	if sessions, slot := startSlot(service, "u-start-cancel"); sessions != 1 || slot != parked.ID {
		t.Fatalf("slot after a cancelled start = %d sessions, %q, want the parked %q", sessions, slot, parked.ID)
	}

	service.deps.ToolProvider = parkingToolProvider{}
	if err := service.Reply(context.Background(), parked.ID, core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply to a parked session after a cancelled start: %v", err)
	}
	parkingEventOfKind(t, parked.Events, core.EventCompleted)
}

func TestReplyResumeIgnoresReplyRequestContext(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("resumed without the reply request")},
	}}
	storage := &countingStore{Memory: parkingMemory()}
	service := parkingServiceOver(t, storage, model)
	parked := startParked(t, service, "u-start-reply-ctx")

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := service.Reply(ctx, parked.ID, core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply with a finished request context: %v", err)
	}
	completed := parkingEventOfKind(t, parked.Events, core.EventCompleted)
	if completed.Result.Status != core.SessionSucceeded || completed.Result.Turns != 2 {
		t.Fatalf("completion = %+v, want the resumed turn to continue", completed.Result)
	}
}

func TestStartStoresStateBeforeLoopRuns(t *testing.T) {
	storage := &countingStore{Memory: testMemoryStore()}
	client := &blockingClient{started: make(chan struct{})}
	service := newTestService(t, client, &fakeProvider{}, storage)
	_ = service.RegisterFront("cli", FrontCapabilities{})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-start-order", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-client.started:
	case <-time.After(3 * time.Second):
		t.Fatal("model call did not start")
	}
	saved := storage.savedStates()
	if len(saved) == 0 || saved[0].ID != session.ID || saved[0].Status != string(core.StateRunning) {
		t.Fatalf("first saved state = %+v, want the running state of the session before any work", saved)
	}
	for _, state := range saved {
		if state.Status != string(core.StateRunning) {
			t.Fatalf("state %q was saved while the loop was still running", state.Status)
		}
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("result record appeared before the session finished: %+v", records)
	}
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	readKind(t, session.Events, core.EventCancelled)
}
