// Контракт жёсткости session-parking: идентификатор опроса назначает runtime,
// несогласованное состояние отклоняется, недоступный фронт не обрывает турн,
// недоставленный финал не переписывает исход, пауза сообщает причину.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"market-agent/internal/agent/control"
	"market-agent/internal/agent/llm"
	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

type contractSession struct {
	pending []core.Interaction
}

func (s *contractSession) SetPending(interaction core.Interaction) {
	s.pending = append(s.pending, interaction)
}

func contractRegistry(t *testing.T, session control.Session) *tools.Registry {
	t.Helper()
	registry := tools.NewRegistry()
	if err := control.RegisterAll(registry, session); err != nil {
		t.Fatalf("register control tools: %v", err)
	}
	return registry
}

// Идентификатор опроса — не данные модели: поля нет в схеме, а присланное поле
// отклоняется валидацией аргументов.
func TestAskUserRejectsModelChosenID(t *testing.T) {
	registry := contractRegistry(t, &contractSession{})
	definition, ok := registry.Definition(control.AskUserName)
	if !ok {
		t.Fatal("ask_user is not registered")
	}
	var schema struct {
		Properties map[string]json.RawMessage `json:"properties"`
	}
	if err := json.Unmarshal(definition.InputSchema, &schema); err != nil {
		t.Fatalf("decode ask_user schema: %v", err)
	}
	if _, exists := schema.Properties["id"]; exists {
		t.Errorf("ask_user schema exposes a model-controlled id: %s", definition.InputSchema)
	}

	call := core.ToolCall{ID: "ask-1", Name: control.AskUserName, Arguments: json.RawMessage(`{"id":"model-chosen","questions":[{"id":"q","kind":"text","title":"Question?"}]}`)}
	result, err := registry.Execute(context.Background(), call)
	if err == nil {
		t.Fatalf("arguments with a model-chosen id were accepted: %+v", result)
	}
	if !strings.Contains(result.Error, "additional properties 'id' not allowed") {
		t.Errorf("rejection does not point at the model-chosen field: %q", result.Error)
	}

	session := &contractSession{}
	accepted, err := contractRegistry(t, session).Execute(context.Background(), core.ToolCall{ID: "ask-7", Name: control.AskUserName, Arguments: json.RawMessage(`{"title":"Pick","questions":[{"id":"q","kind":"text","title":"Question?"}]}`)})
	if err == nil || !strings.Contains(err.Error(), control.ErrParked.Error()) {
		t.Fatalf("call without id = (%+v, %v), want parking", accepted, err)
	}
	if len(session.pending) != 1 || session.pending[0].ID != "ask-7" {
		t.Fatalf("interaction id is not assigned from the call id: %+v", session.pending)
	}
}

// contractWaitingState — полное состояние паузы: ровно один висящий вызов,
// он же ожидаемый ввод, и один отработанный турн.
func contractWaitingState() core.SessionState {
	return core.SessionState{
		ID: "s1", UserID: "u1", Status: string(core.StateWaiting),
		Budget: core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
		Turns:  1,
		History: []core.Message{
			{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
			{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: control.AskUserName, Arguments: json.RawMessage(parkingQuestion)}}}},
		},
		PendingInput:  &core.Interaction{ID: "ask-1", Questions: []core.Question{{ID: "q", Kind: core.QuestionText, Title: "Question?"}}},
		PendingCallID: "ask-1",
	}
}

// Несогласованное состояние отсекается: продолжать с него нельзя.
func TestSessionStateValidateRejectsInconsistentState(t *testing.T) {
	consistent := contractWaitingState()
	if err := consistent.Validate(); err != nil {
		t.Fatalf("consistent waiting state rejected: %v", err)
	}

	missingInput := consistent
	missingInput.PendingInput = nil
	missingInput.PendingCallID = ""
	if err := missingInput.Validate(); err == nil {
		t.Error("waiting state without a pending interaction was accepted")
	}

	foreignCall := consistent
	foreignCall.PendingCallID = "ask-2"
	if err := foreignCall.Validate(); err == nil {
		t.Error("pending call id diverging from the interaction id was accepted")
	}

	storage := store.NewMemory(consistent.Budget)
	if err := storage.SaveState(context.Background(), foreignCall); err == nil {
		t.Error("store accepted an inconsistent state: resumption would start from it")
	}
}

// Неполная пауза отсекается: возобновление не начинается с истории, в которой
// висящий вызов не тот или не один, и с нулём отработанных турнов.
func TestSessionStateValidateRejectsIncompletePause(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*core.SessionState)
		wantText string
	}{
		{
			name: "no open tool call",
			mutate: func(state *core.SessionState) {
				state.History = append(state.History, core.Message{Role: core.RoleTool, Parts: []core.Part{{Kind: "tool_result", ToolResult: &core.ToolResult{CallID: "ask-1"}}}})
			},
			wantText: "0 open tool calls",
		},
		{
			name: "extra open tool call",
			mutate: func(state *core.SessionState) {
				state.History[1].Parts = append(state.History[1].Parts, core.Part{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-2", Name: control.AskUserName}})
			},
			wantText: "2 open tool calls",
		},
		{
			name: "open tool call is not the pending one",
			mutate: func(state *core.SessionState) {
				state.History[1].Parts[0].ToolCall.ID = "ask-9"
			},
			wantText: `open tool call "ask-9"`,
		},
		{
			name:     "pending call differs from the interaction",
			mutate:   func(state *core.SessionState) { state.PendingCallID = "ask-2" },
			wantText: "pending call",
		},
		{
			name:     "no finished turns",
			mutate:   func(state *core.SessionState) { state.Turns = 0 },
			wantText: "0 turns",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := contractWaitingState()
			test.mutate(&state)
			err := state.Validate()
			if err == nil {
				t.Fatalf("incomplete pause state was accepted: %+v", state)
			}
			if !strings.Contains(err.Error(), test.wantText) {
				t.Errorf("error = %q, want it to point at %q", err, test.wantText)
			}
			if err := store.NewMemory(state.Budget).SaveState(context.Background(), state); err == nil {
				t.Error("store accepted an incomplete pause state: resumption would start from it")
			}
		})
	}
}

// Захват паузы атомарен: ровно один претендент получает её в работу.
func TestCaptureGivesPauseToOneCaller(t *testing.T) {
	service := &Service{deps: Dependencies{Meter: meter.Noop{}, Logger: slog.Default()}}
	session := &runtimeSession{events: make(chan core.Event, 1), phase: phasePaused}
	if !service.tryTransition(session, evCapture) {
		t.Fatal("first capture did not take the pause")
	}
	if service.tryTransition(session, evCapture) {
		t.Fatal("second capture took a pause that is already in work")
	}
	if phase := session.currentPhase(); phase != phaseCaptured {
		t.Fatalf("phase after capture = %s, want the pause taken over by work", phase)
	}
}

// contractResumeClient: первый турн отвечает опросом, второй висит до отмены
// контекста — отмена должна доходить до идущего loop.
type contractResumeClient struct {
	mu       sync.Mutex
	first    core.Message
	resumed  chan struct{}
	once     sync.Once
	requests []llm.Request
}

func newContractResumeClient() *contractResumeClient {
	return &contractResumeClient{first: parkingAskUser("ask-1"), resumed: make(chan struct{})}
}

func (c *contractResumeClient) Stream(ctx context.Context, request llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	c.mu.Lock()
	c.requests = append(c.requests, request)
	count := len(c.requests)
	c.mu.Unlock()
	if count == 1 {
		return llm.Response{Message: c.first}, nil
	}
	c.once.Do(func() { close(c.resumed) })
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func (c *contractResumeClient) calls() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return len(c.requests)
}

// contractParkedResuming поднимает сессию, ответ на паузу которой уже принят,
// а loop висит на втором запросе к модели: дальше любые решения теста
// принимаются уже над идущим loop, а не над паузой.
func contractParkedResuming(t *testing.T, client *contractResumeClient, storage *store.Memory) (*Service, Session) {
	t.Helper()
	service := parkingServiceOver(t, storage, client)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-resume", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	select {
	case <-client.resumed:
	case <-time.After(5 * time.Second):
		t.Fatal("resumed loop did not reach the second model call")
	}
	return service, session
}

// Отмена уже возобновлённой сессии завершает её как cancelled, а не failed:
// захват паузы отменой проигран, но loop продолжает работу, и отмена идёт в него.
func TestStopAfterResumeStartCancelsLoop(t *testing.T) {
	client := newContractResumeClient()
	storage := parkingMemory()
	service, session := contractParkedResuming(t, client, storage)
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop a resumed session: %v", err)
	}

	kinds := contractDrain(t, session.Events)
	for _, kind := range kinds {
		if kind == core.EventFailed {
			t.Fatalf("cancel of a resumed session closed the stream as failed: %v", kinds)
		}
	}
	if len(kinds) == 0 || kinds[len(kinds)-1] != core.EventCancelled {
		t.Fatalf("stream kinds = %v, want the cancelled kind as the last event before the close", kinds)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != string(core.SessionCancelled) {
		t.Errorf("stored status = %q, want %q", state.Status, core.SessionCancelled)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.SessionCancelled {
		t.Errorf("session result records = %+v, want one cancelled record", records)
	}
}

// Отмена, проигравшая захват, не возвращает успех молча: сессия обязана
// дойти до терминального состояния, а не остаться в ожидании или за работой.
func TestStopLosingCaptureReachesTerminalState(t *testing.T) {
	storage := parkingMemory()
	service, session := contractParkedResuming(t, newContractResumeClient(), storage)
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop a resumed session: %v", err)
	}

	terminal := parkingAwait(5*time.Second, func() bool {
		state, err := storage.LoadState(context.Background(), session.ID)
		if err != nil {
			return false
		}
		return state.Status != string(core.StateWaiting) && state.Status != string(core.StateRunning)
	})
	if !terminal {
		state, _ := storage.LoadState(context.Background(), session.ID)
		t.Fatalf("cancellation returned success while the session stayed %q", state.Status)
	}
	contractDrain(t, session.Events)
}

// Серия одновременных Reply и Stop: сессия всегда доходит до терминального
// состояния, пауза не остаётся висеть, второй ответ отклоняется.
func TestConcurrentReplyAndStopTerminatesSession(t *testing.T) {
	const iterations = 100
	for i := 0; i < iterations; i++ {
		client := newContractResumeClient()
		storage := parkingMemory()
		service := parkingServiceOver(t, storage, client)
		session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: fmt.Sprintf("u-contract-race-%d", i), Text: "find a laptop"})
		if err != nil {
			t.Fatalf("iteration %d: start: %v", i, err)
		}
		parkingEventOfKind(t, session.Events, core.EventInteraction)
		go func() {
			for range session.Events {
			}
		}()

		replies := make(chan error, 2)
		stop := make(chan error, 1)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for j := 0; j < 2; j++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				<-start
				replies <- service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}})
			}()
		}
		wg.Add(1)
		// отмена выдаётся, как только loop возобновлён: захват паузы отменой
		// проигран по событию, а не по таймингу, и обязана дойти до loop
		go func() {
			defer wg.Done()
			<-client.resumed
			stop <- service.Stop(context.Background(), session.ID)
		}()
		close(start)
		wg.Wait()
		close(replies)
		close(stop)

		if err := <-stop; err != nil {
			t.Fatalf("iteration %d: stop: %v", i, err)
		}
		accepted := 0
		for err := range replies {
			switch {
			case err == nil:
				accepted++
			case errors.Is(err, ErrReplyAlreadySubmitted):
			case errors.Is(err, ErrSessionNotFound):
				// отмена успела финализировать и снять сессию до захвата второго ответа
			default:
				t.Fatalf("iteration %d: reply error = %v, want a rejection", i, err)
			}
		}
		if accepted != 1 {
			t.Fatalf("iteration %d: %d replies were accepted, want exactly one", i, accepted)
		}

		terminal := parkingAwait(5*time.Second, func() bool {
			state, err := storage.LoadState(context.Background(), session.ID)
			if err != nil {
				return false
			}
			return state.Status != string(core.StateWaiting) && state.Status != string(core.StateRunning)
		})
		if !terminal {
			state, _ := storage.LoadState(context.Background(), session.ID)
			t.Fatalf("iteration %d: session stayed %q after a concurrent reply and stop", i, state.Status)
		}
		state, err := storage.LoadState(context.Background(), session.ID)
		if err != nil {
			t.Fatalf("iteration %d: load state: %v", i, err)
		}
		if state.Status != string(core.SessionCancelled) {
			t.Errorf("iteration %d: status = %q, want %q", i, state.Status, core.SessionCancelled)
		}
		records := storage.SessionRecords()
		if len(records) != 1 {
			t.Fatalf("iteration %d: session result records = %d, want 1", i, len(records))
		}
	}
}

func contractChunks(count int) []llm.StreamEvent {
	chunks := make([]llm.StreamEvent, 0, count)
	for i := 0; i < count; i++ {
		chunks = append(chunks, llm.StreamEvent{Kind: core.EventText, Text: "chunk"})
	}
	return chunks
}

func TestTurnSurvivesWhenFrontStopsReadingDuringTools(t *testing.T) {
	provider := &fakeProvider{}
	storage := testMemoryStore()
	firstTurn := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"one"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-2", Name: "search_market", Arguments: json.RawMessage(`{"query":"two"}`)}},
	}}
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: firstTurn}, {Message: parkingAnswer("listed both queries")}},
		// поток модели заполняет канал событий: к tool-фазе фронт уже не читает
		Events: [][]llm.StreamEvent{contractChunks(sessionEventBuffer)},
	}
	// вызовы исполняются последовательно: счётчик провайдера не под мьютексом
	service := newTestServiceLoop(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 1})
	service.deps.Loop.EventSendTimeoutMillis = 25
	_ = service.RegisterFront("cli", FrontCapabilities{})

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-tools", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	// финал пишет результат после статуса: ждём запись, а не промежуточный статус
	finalized := parkingAwait(5*time.Second, func() bool {
		records := storage.SessionRecords()
		return len(records) == 1
	})
	if !finalized {
		state, _ := storage.LoadState(context.Background(), session.ID)
		t.Fatalf("the session did not reach a terminal result, status = %q, records = %+v", state.Status, storage.SessionRecords())
	}
	if records := storage.SessionRecords(); records[0].Result.Status != core.SessionSucceeded {
		t.Fatalf("session result = %+v, want %q: an unread stream must not abort the turn", records[0].Result, core.SessionSucceeded)
	}
	if provider.executes != 2 {
		t.Errorf("tool executions = %d, want 2: every call of the turn must run", provider.executes)
	}

	state, err := service.GetState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	if state.Status != string(core.SessionSucceeded) || state.PendingInput != nil {
		t.Fatalf("stored state = %q pending %v, want %q", state.Status, state.PendingInput, core.SessionSucceeded)
	}
	history, err := service.GetHistory(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("get history: %v", err)
	}
	contractHistoryShape(t, history)
	for _, callID := range []string{"t-1", "t-2"} {
		if count := contractResultCount(history, callID); count != 1 {
			t.Errorf("history closes %s %d times, want exactly once: %+v", callID, count, history)
		}
	}
	if !strings.Contains(contractHistoryText(history), "listed both queries") {
		t.Errorf("history misses the final answer: %+v", history)
	}
}

// Недоставленный финал — запись в лог, а не переписанный исход работы.
func TestFinalEventNotDeliveredKeepsOutcome(t *testing.T) {
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: parkingAnswer("finished work")}},
		Events:    [][]llm.StreamEvent{contractChunks(sessionEventBuffer)},
	}
	service, storage := parkingService(t, model)
	service.deps.Loop.EventSendTimeoutMillis = 25
	logged := &contractLog{}
	service.deps.Logger = slog.New(slog.NewTextHandler(logged, nil))

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-final", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	// финал пишется в лог после сохранения результата: ждём именно запись, а не статус
	notDelivered := parkingAwait(5*time.Second, func() bool {
		logs := logged.String()
		return strings.Contains(logs, "terminal event not delivered") && strings.Contains(logs, "kind="+string(core.EventCompleted))
	})
	if !notDelivered {
		t.Fatalf("undelivered terminal event is not logged as an error:\n%s", logged.String())
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != string(core.SessionSucceeded) {
		t.Errorf("status after an undelivered final = %q, want %q: delivery must not rewrite the outcome", state.Status, core.SessionSucceeded)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.SessionSucceeded {
		t.Errorf("session result records = %+v, want the succeeded record kept", records)
	}
	logs := logged.String()
	if !strings.Contains(logs, "level=ERROR") {
		t.Errorf("undelivered terminal event is not logged at error level:\n%s", logs)
	}
	if !strings.Contains(logs, "kind="+string(core.EventCompleted)) {
		t.Errorf("log entry does not carry the event kind:\n%s", logs)
	}
}

// contractLog — потокобезопасный приёмник логов: finalize пишет из горутины loop.
type contractLog struct {
	mu  sync.Mutex
	out strings.Builder
}

func (l *contractLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.Write(p)
}

func (l *contractLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.String()
}

func contractDrain(t *testing.T, events <-chan core.Event) []core.EventKind {
	t.Helper()
	kinds := make([]core.EventKind, 0, 4)
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return kinds
			}
			kinds = append(kinds, event.Kind)
		case <-deadline:
			t.Fatalf("event stream is not closed after %v: %v", 5*time.Second, kinds)
		}
	}
}

// Пауза, которую нельзя возобновить, сообщает причину до конца потока.
func TestParkedSessionOutcomeKindBeforeStreamClose(t *testing.T) {
	t.Run("superseded", func(t *testing.T) {
		model := &llm.ScriptedClient{Responses: []llm.Response{
			{Message: parkingAskUser("ask-1")},
			{Message: parkingAnswer("fresh start done")},
		}}
		service, _ := parkingService(t, model)
		parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-supersede", Text: "find"})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		parkingEventOfKind(t, parked.Events, core.EventInteraction)
		if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-supersede", Text: "start over"}); err != nil {
			t.Fatalf("start over a parked session: %v", err)
		}
		kinds := contractDrain(t, parked.Events)
		if len(kinds) == 0 || kinds[len(kinds)-1] != core.EventSuperseded {
			t.Fatalf("parked stream = %v, want the superseded kind as the last event before the close", kinds)
		}
	})

	t.Run("expired", func(t *testing.T) {
		const ttl = 40 * time.Millisecond
		model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}}
		service, storage := parkingService(t, model)
		service.deps.Loop.ParkingTTLMillis = ttl.Milliseconds()
		session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-expired", Text: "find"})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		parkingEventOfKind(t, session.Events, core.EventInteraction)
		parkingWaitParked(t, storage, session.ID, 2*time.Second)
		time.Sleep(3 * ttl)
		if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); !errors.Is(err, ErrSessionExpired) {
			t.Fatalf("reply on an expired pause = %v, want ErrSessionExpired", err)
		}
		kinds := contractDrain(t, session.Events)
		if len(kinds) == 0 || kinds[len(kinds)-1] != core.EventExpired {
			t.Fatalf("parked stream = %v, want the expired kind as the last event before the close", kinds)
		}
	})
}

func contractHistoryShape(t *testing.T, history []core.Message) {
	t.Helper()
	closed := make(map[string]int)
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil {
				closed[part.ToolResult.CallID]++
			}
		}
	}
	for i, message := range history {
		if message.Role == core.RoleTool && (i == 0 || history[i-1].Role != core.RoleAssistant && history[i-1].Role != core.RoleTool) {
			t.Errorf("tool message at %d does not follow an assistant message: %+v", i, history)
		}
		if message.Role != core.RoleAssistant {
			continue
		}
		pending := make(map[string]bool)
		for _, call := range toolCalls(message) {
			pending[call.ID] = false
			if count := closed[call.ID]; count != 1 {
				t.Errorf("tool call %q is closed %d times, want exactly once", call.ID, count)
			}
		}
		if len(pending) == 0 {
			continue
		}
		for j := i + 1; j < len(history) && history[j].Role == core.RoleTool; j++ {
			for _, part := range history[j].Parts {
				if part.ToolResult != nil && !pending[part.ToolResult.CallID] {
					pending[part.ToolResult.CallID] = true
				}
			}
		}
		for callID, seen := range pending {
			if !seen {
				t.Errorf("tool call %q is not closed by the tool messages right after its assistant message: %+v", callID, history)
			}
		}
	}
	for callID := range closed {
		found := false
		for _, message := range history {
			for _, part := range message.Parts {
				if part.ToolCall != nil && part.ToolCall.ID == callID {
					found = true
				}
			}
		}
		if !found {
			t.Errorf("tool result %q closes no call: history is invalid for the provider", callID)
		}
	}
}

// Форма истории после возобновления: каждый вызов закрыт ровно один раз, результаты
// идут непрерывно за assistant-сообщением.
func TestHistoryShapeAfterResume(t *testing.T) {
	first := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"laptop"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: control.AskUserName, Arguments: json.RawMessage(parkingQuestion)}},
	}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: first},
		{Message: parkingAnswer("Listed the cheapest options.")},
	}}
	service, storage := parkingService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-shape", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventCompleted)

	history, err := storage.LoadHistory(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load resumed history: %v", err)
	}
	contractHistoryShape(t, history)
	var parkedResult, searchResult bool
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult == nil {
				continue
			}
			switch part.ToolResult.CallID {
			case "ask-1":
				parkedResult = true
			case "t-1":
				searchResult = true
			}
		}
	}
	if !parkedResult || !searchResult {
		t.Errorf("resumed history closes parked=%v search=%v, want both calls", parkedResult, searchResult)
	}
}

// contractStore запоминает записанные состояния паузы: контракт проверяется
// по тому, что реально увидит возобновление.
type contractStore struct {
	*store.Memory
	mu     sync.Mutex
	parked []core.SessionState
}

func (s *contractStore) SaveState(ctx context.Context, state core.SessionState) error {
	if state.Status == string(core.StateWaiting) {
		s.mu.Lock()
		s.parked = append(s.parked, state)
		s.mu.Unlock()
	}
	return s.Memory.SaveState(ctx, state)
}

// firstParked — состояние, с которого начнётся возобновление.
func (s *contractStore) firstParked(t *testing.T) core.SessionState {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.parked) == 0 {
		t.Fatal("no waiting state was written to the store")
	}
	return s.parked[0]
}

func contractResultCount(history []core.Message, callID string) int {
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

func contractHistoryText(history []core.Message) string {
	var text strings.Builder
	for _, message := range history {
		for _, part := range message.Parts {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}

// Быстрый ответ на смешанном турне: пауза фиксируется после результатов турна
// и до выдачи опросника, поэтому возобновление видит весь турн.
func TestFastReplyOnMixedTurnKeepsWholeTurn(t *testing.T) {
	first := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"laptop"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: control.AskUserName, Arguments: json.RawMessage(parkingQuestion)}},
	}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: first},
		{Message: parkingAnswer("Listed the cheapest options.")},
	}}
	storage := &contractStore{Memory: parkingMemory()}
	service := parkingServiceOver(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-fast-reply", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	interaction := parkingEventOfKind(t, session.Events, core.EventInteraction)
	if interaction.Interaction == nil || interaction.Interaction.ID != "ask-1" {
		t.Fatalf("interaction = %+v, want the parked call id", interaction.Interaction)
	}
	// пауза записана раньше опросника: иначе быстрый ответ обгонит результаты турна
	parked := storage.firstParked(t)
	if count := contractResultCount(parked.History, "t-1"); count != 1 {
		t.Fatalf("parked state closes t-1 %d times, want exactly once: %+v", count, parked.History)
	}
	// запись паузы обязана быть готовой к возобновлению: открыт только ожидаемый вызов
	if open := core.OpenToolCalls(parked.History); len(open) != 1 || open[0] != parked.PendingCallID {
		t.Fatalf("parked history leaves open %v, want exactly the pending call %q: %+v", open, parked.PendingCallID, parked.History)
	}

	if err := service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventCompleted)

	history, err := storage.LoadHistory(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load resumed history: %v", err)
	}
	contractHistoryShape(t, history)
	for _, callID := range []string{"t-1", "ask-1"} {
		if count := contractResultCount(history, callID); count != 1 {
			t.Errorf("history closes %s %d times, want exactly once: %+v", callID, count, history)
		}
	}
	if !strings.Contains(contractHistoryText(history), "Listed the cheapest options.") {
		t.Errorf("resumed loop did not continue: %+v", history)
	}
	if len(model.Requests) != 2 {
		t.Fatalf("model calls = %d, want 2: the session must resume once", len(model.Requests))
	}
	resumed := model.Requests[1].Messages
	if count := contractResultCount(resumed, "t-1"); count != 1 {
		t.Errorf("resumed request carries t-1 result %d times, want exactly once: %+v", count, resumed)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != string(core.SessionSucceeded) {
		t.Errorf("final status = %q, want %q", state.Status, core.SessionSucceeded)
	}
}
