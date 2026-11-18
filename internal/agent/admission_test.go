// Приём сессий: ёмкость прогонов, ожидание слота по контексту запроса, типы отказов и метрики.
package agent

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
	"market-agent/internal/meter"
)

// занятость это число занятых слотов приёма
func occupied(service *Service) int { return len(service.admission) }

func testMetrics(t *testing.T, service *Service) *meter.Memory {
	t.Helper()
	metrics, ok := service.deps.Meter.(*meter.Memory)
	if !ok {
		t.Fatalf("meter = %T, want memory meter", service.deps.Meter)
	}
	return metrics
}

// parkOrBlockClient: турн с «occupying» блокируется до отмены, остальные турны просят ответ пользователя.
type parkOrBlockClient struct {
	once    sync.Once
	started chan struct{}
}

func (c *parkOrBlockClient) Stream(ctx context.Context, request llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
	answered := false
	for _, message := range request.Messages {
		if message.Role == core.RoleTool {
			answered = true
		}
		for _, part := range message.Parts {
			if part.Kind == "text" && strings.Contains(part.Text, "occupying") {
				c.once.Do(func() { close(c.started) })
				<-ctx.Done()
				return llm.Response{}, ctx.Err()
			}
		}
	}
	if answered {
		return llm.Response{Message: answerMessage("done")}, nil
	}
	return llm.Response{Message: askUserCall("ask-1")}, nil
}

func oneSlotService(t *testing.T, model llm.Client, storage testStore) *Service {
	t.Helper()
	return newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{
		ExtraTurns: 2, MaxToolParallelism: 2, MaxConcurrentSessions: 1,
	})
}

// Запуск сверх ёмкости ждёт слот в пределах контекста запроса, а не падает сразу.
func TestAdmissionWaitsForFreeSlot(t *testing.T) {
	storage := testMemoryStore()
	blocking := &blockingClient{started: make(chan struct{})}
	service := oneSlotService(t, blocking, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "first"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	if occupied(service) != 1 {
		t.Fatalf("occupied = %d, want 1 after the first start", occupied(service))
	}

	waited := make(chan error, 1)
	go func() {
		_, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u2", Text: "second"})
		waited <- err
	}()
	select {
	case err := <-waited:
		t.Fatalf("second start returned early with %v, want it to wait", err)
	case <-time.After(50 * time.Millisecond):
	}

	if err := service.Stop(context.Background(), first.ID); err != nil {
		t.Fatalf("stop first: %v", err)
	}
	select {
	case err := <-waited:
		if err != nil {
			t.Fatalf("second start after the slot was freed: %v", err)
		}
	case <-time.After(3 * time.Second):
		t.Fatal("second start never got the freed slot")
	}
}

// Пауза освобождает слот: припаркованный прогон больше не исполняется.
func TestParkedSessionFreesAdmissionSlot(t *testing.T) {
	storage := testMemoryStore()
	service := oneSlotService(t, &parkOrBlockClient{started: make(chan struct{})}, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, parked.Events, core.EventInteraction)
	if occupied(service) != 0 {
		t.Fatalf("occupied = %d, want 0 while the session waits for the user", occupied(service))
	}
	if err := service.Reply(context.Background(), parked.ID, core.Reply{Text: "answer"}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if completed := readKind(t, parked.Events, core.EventCompleted); completed.Result.Status != core.SessionSucceeded {
		t.Fatalf("status = %q, want success", completed.Result.Status)
	}
	if occupied(service) != 0 {
		t.Fatalf("occupied = %d, want 0 after completion", occupied(service))
	}
}

// Отказ приёма типизирован и отличим от занятости пользователя.
func TestAdmissionRejectionIsTyped(t *testing.T) {
	storage := testMemoryStore()
	service := oneSlotService(t, &blockingClient{started: make(chan struct{})}, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "first"}); err != nil {
		t.Fatalf("first start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	_, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u2", Text: "second"})
	if !errors.Is(err, ErrAdmissionFull) {
		t.Fatalf("start over capacity = %v, want the admission error", err)
	}
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Errorf("error = %v, want it to wrap the request context cause", err)
	}
	if errors.Is(err, ErrActiveSession) {
		t.Errorf("error = %v, want it distinguishable from user busy", err)
	}

	busy := oneSlotService(t, &blockingClient{started: make(chan struct{})}, testMemoryStore())
	if err := busy.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	if _, err := busy.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "first"}); err != nil {
		t.Fatalf("busy first start: %v", err)
	}
	_, err = busy.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "again"})
	if !errors.Is(err, ErrActiveSession) {
		t.Fatalf("second start for the same user = %v, want user busy", err)
	}
}

// Отказ по ёмкости не трогает сохранённую паузу: следующий ответ после освобождения слота проходит.
func TestReplyAdmissionRejectionKeepsPause(t *testing.T) {
	storage := testMemoryStore()
	service := oneSlotService(t, &parkOrBlockClient{started: make(chan struct{})}, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, parked.Events, core.EventInteraction)

	busy, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u2", Text: "occupying turn"})
	if err != nil {
		t.Fatalf("occupying start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if err := service.Reply(ctx, parked.ID, core.Reply{Text: "answer"}); !errors.Is(err, ErrAdmissionFull) {
		t.Fatalf("reply over capacity = %v, want the admission error", err)
	}
	stored, err := storage.LoadState(context.Background(), parked.ID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}
	if stored.Status != string(core.StateWaiting) || stored.PendingInput == nil {
		t.Fatalf("parked state = %+v, want the pause untouched by the refusal", stored)
	}

	if err := service.Stop(context.Background(), busy.ID); err != nil {
		t.Fatalf("stop occupying session: %v", err)
	}
	if err := service.Reply(context.Background(), parked.ID, core.Reply{Text: "answer"}); err != nil {
		t.Fatalf("reply after the slot was freed: %v", err)
	}
	readKind(t, parked.Events, core.EventCompleted)
}

// Метрики приёма: занятость растёт и возвращается к нулю, отказы считаются.
func TestAdmissionMetrics(t *testing.T) {
	storage := testMemoryStore()
	service := oneSlotService(t, &blockingClient{started: make(chan struct{})}, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	metrics := testMetrics(t, service)
	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "first"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u2", Text: "second"}); !errors.Is(err, ErrAdmissionFull) {
		t.Fatalf("start over capacity = %v, want the admission error", err)
	}
	if got := metrics.Value(metricAdmissionRejected); got != 1 {
		t.Errorf("%s = %v, want 1", metricAdmissionRejected, got)
	}
	if got := metrics.Value(metricSessionsActive); got != 1 {
		t.Errorf("%s = %v, want 1 while one session runs", metricSessionsActive, got)
	}
	if got := metrics.Value(metricSessionsAdmitted); got != 1 {
		t.Errorf("%s = %v, want 1 granted slot", metricSessionsAdmitted, got)
	}
	if err := service.Stop(context.Background(), first.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	readKind(t, first.Events, core.EventCancelled)
	if got := metrics.Value(metricSessionsActive); got != 0 {
		t.Errorf("%s = %v, want 0 after the session ended", metricSessionsActive, got)
	}
}

// Отклонённый запуск слот не удерживает: серия отказов оставляет занятость нулевой.
func TestRefusedStartsLeakNoSlot(t *testing.T) {
	storage := testMemoryStore()
	service := oneSlotService(t, &llm.ScriptedClient{}, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	for range 5 {
		if _, err := service.Start(context.Background(), StartRequest{FrontID: "unknown", UserID: "u1", Text: "hi"}); err == nil {
			t.Fatal("start from an unregistered front succeeded")
		}
		if got := occupied(service); got != 0 {
			t.Fatalf("occupied = %d after a refused start, want 0", got)
		}
	}
	if got := testMetrics(t, service).Value(metricSessionsActive); got != 0 {
		t.Errorf("%s = %v, want 0", metricSessionsActive, got)
	}
}

// Ответ исполняющейся сессии отклоняется сразу и не трогает ёмкость: слот принадлежит прогону.
func TestReplyOnRunningSessionKeepsAdmissionSlot(t *testing.T) {
	storage := testMemoryStore()
	service := oneSlotService(t, &blockingClient{started: make(chan struct{})}, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	metrics := testMetrics(t, service)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "late"}); !errors.Is(err, ErrSessionNotWaiting) {
		t.Fatalf("reply to a running session = %v, want %v", err, ErrSessionNotWaiting)
	}
	if got := occupied(service); got != 1 {
		t.Fatalf("occupied = %d, want 1: the running session keeps its slot", got)
	}
	if got := metrics.Value(metricSessionsActive); got != 1 {
		t.Errorf("%s = %v, want 1", metricSessionsActive, got)
	}
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	readKind(t, session.Events, core.EventCancelled)
	if got := occupied(service); got != 0 {
		t.Fatalf("occupied = %d after the session ended, want 0", got)
	}
}

// Из двойного ответа выигрывает ровно один, после завершения ёмкость возвращается к нулю.
func TestDoubleReplyKeepsSlotAccounting(t *testing.T) {
	storage := testMemoryStore()
	model := &parkOrBlockClient{started: make(chan struct{})}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{
		ExtraTurns: 2, MaxToolParallelism: 2, MaxConcurrentSessions: 2,
	})
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)

	accepted := make(chan error, 2)
	for range 2 {
		go func() { accepted <- service.Reply(context.Background(), session.ID, core.Reply{Text: "answer"}) }()
	}
	first, second := <-accepted, <-accepted
	if (first == nil) == (second == nil) {
		t.Fatalf("replies = (%v, %v), want exactly one accepted", first, second)
	}
	readKind(t, session.Events, core.EventCompleted)
	if got := occupied(service); got != 0 {
		t.Fatalf("occupied = %d after completion, want 0: a losing reply released a foreign slot", got)
	}
	if got := testMetrics(t, service).Value(metricSessionsActive); got != 0 {
		t.Errorf("%s = %v, want 0", metricSessionsActive, got)
	}
}

// syncBuffer лог-буфер: пишут горутины сервиса, читает тест.
type syncBuffer struct {
	mu sync.Mutex
	b  strings.Builder
}

func (w *syncBuffer) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.Write(p)
}

func (w *syncBuffer) String() string {
	w.mu.Lock()
	defer w.mu.Unlock()
	return w.b.String()
}

func waitForLog(t *testing.T, logs *syncBuffer, want string) {
	t.Helper()
	deadline := time.Now().Add(3 * time.Second)
	for !strings.Contains(logs.String(), want) {
		if time.Now().After(deadline) {
			t.Fatalf("log has no %q:\n%s", want, logs.String())
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Парные записи «занят/освобождён» с id сессии и отказ с длительностью показывают
// перегрузку или утечку слота в собственном коде.
func TestAdmissionLogsWaitAcquireAndRelease(t *testing.T) {
	storage := testMemoryStore()
	service := oneSlotService(t, &blockingClient{started: make(chan struct{})}, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	logs := &syncBuffer{}
	service.deps.Logger = slog.New(slog.NewTextHandler(logs, nil))

	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "first"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}

	type started struct {
		session Session
		err     error
	}
	second := make(chan started, 1)
	go func() {
		session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u2", Text: "second"})
		second <- started{session: session, err: err}
	}()
	waitForLog(t, logs, `msg="waiting for admission slot"`)

	if err := service.Stop(context.Background(), first.ID); err != nil {
		t.Fatalf("stop first: %v", err)
	}
	got := <-second
	if got.err != nil {
		t.Fatalf("second start after the slot was freed: %v", got.err)
	}
	waitForLog(t, logs, `msg="admission slot acquired" session_id=`+got.session.ID)
	if err := service.Stop(context.Background(), got.session.ID); err != nil {
		t.Fatalf("stop second: %v", err)
	}
	waitForLog(t, logs, `msg="admission slot released" session_id=`+first.ID)

	blocked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u3", Text: "third"})
	if err != nil {
		t.Fatalf("third start: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u4", Text: "fourth"}); !errors.Is(err, ErrAdmissionFull) {
		t.Fatalf("start over capacity = %v, want the admission error", err)
	}
	waitForLog(t, logs, `msg="admission rejected"`)
	if err := service.Stop(context.Background(), blocked.ID); err != nil {
		t.Fatalf("stop blocked: %v", err)
	}

	waitForLog(t, logs, `msg="admission slot released" session_id=`+blocked.ID)
	if text := logs.String(); !strings.Contains(text, "waited=") {
		t.Errorf("log has no wait duration:\n%s", text)
	}
}

type panicPlans struct{ testStore }

func (panicPlans) ResolveBudget(context.Context, string) (core.Budget, error) {
	panic("plan resolver exploded")
}

// Паника в подготовке после выделения слота обязана отпустить его так же, как отказ.
func TestPanicDuringStartReleasesAdmissionSlot(t *testing.T) {
	storage := testMemoryStore()
	guard, err := NewPatternGuard(GuardConfig{MaxRunes: 10000}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(Dependencies{
		LLM: &blockingClient{started: make(chan struct{})}, ToolProvider: &fakeProvider{},
		Sessions: storage, Plans: panicPlans{storage}, Conversations: storage,
		SessionSink: storage, UsageSink: storage,
		Guard: guard, Meter: meter.NewMemory(),
		Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2, MaxConcurrentSessions: 1},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	defer func() {
		if recovered := recover(); recovered == nil {
			t.Error("start panic was swallowed, want it propagated to the caller")
		}
		if occupied(service) != 0 {
			t.Errorf("occupied = %d after recovered start panic, want 0", occupied(service))
		}
	}()
	_, _ = service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find"})
	t.Error("start did not panic")
}
