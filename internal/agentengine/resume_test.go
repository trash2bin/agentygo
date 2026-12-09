// Возобновление паузы: захват состояния одним ответом, продолжение турна
// с полной историей и терминальное состояние при конкуренции Reply и Stop.
package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/control"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
)

// resumeClient: первый турн отвечает опросом, второй висит до отмены
// контекста, отмена должна доходить до идущего loop.
type resumeClient struct {
	mu       sync.Mutex
	first    core.Message
	resumed  chan struct{}
	once     sync.Once
	requests []llm.Request
}

func newResumeClient() *resumeClient {
	return &resumeClient{first: askUserCall("ask-1"), resumed: make(chan struct{})}
}

func (c *resumeClient) Stream(ctx context.Context, request llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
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

// parkedResuming поднимает сессию, ответ на паузу которой уже принят,
// а loop висит на втором запросе к модели: дальше любые решения теста
// принимаются уже над идущим loop, а не над паузой.
func parkedResuming(t *testing.T, client *resumeClient, storage *store.Memory) (*Engine, Session) {
	t.Helper()
	service := newStoreService(t, storage, client)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-resume", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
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
	client := newResumeClient()
	storage := testMemoryStore()
	service, session := parkedResuming(t, client, storage)
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop a resumed session: %v", err)
	}

	kinds := drainKinds(t, session.Events)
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
	if state.Status != core.StatusCancelled {
		t.Errorf("stored status = %q, want %q", state.Status, core.StatusCancelled)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.StatusCancelled {
		t.Errorf("session result records = %+v, want one cancelled record", records)
	}
}

// Отмена, проигравшая захват, не возвращает успех молча: сессия обязана
// дойти до терминального состояния, а не остаться в ожидании или за работой.
func TestStopLosingCaptureReachesTerminalState(t *testing.T) {
	storage := testMemoryStore()
	service, session := parkedResuming(t, newResumeClient(), storage)
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop a resumed session: %v", err)
	}

	terminal := awaitCondition(5*time.Second, func() bool {
		state, err := storage.LoadState(context.Background(), session.ID)
		if err != nil {
			return false
		}
		return state.Status != core.StatusWaiting && state.Status != core.StatusRunning
	})
	if !terminal {
		state, _ := storage.LoadState(context.Background(), session.ID)
		t.Fatalf("cancellation returned success while the session stayed %q", state.Status)
	}
	drainKinds(t, session.Events)
}

// Серия одновременных Reply и Stop: сессия всегда доходит до терминального
// состояния, пауза не остаётся висеть, второй ответ отклоняется.
func TestConcurrentReplyAndStopTerminatesSession(t *testing.T) {
	const iterations = 100
	for i := range iterations {
		client := newResumeClient()
		storage := testMemoryStore()
		service := newStoreService(t, storage, client)
		session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: fmt.Sprintf("u-contract-race-%d", i), Text: "find a laptop"})
		if err != nil {
			t.Fatalf("iteration %d: start: %v", i, err)
		}
		readKind(t, session.Events, core.EventInteraction)
		go func() {
			for range session.Events {
			}
		}()

		replies := make(chan error, 2)
		stop := make(chan error, 1)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				<-start
				replies <- service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}})
			})
		}
		// отмена выдаётся, как только loop возобновлён: захват паузы отменой
		// проигран по событию, а не по таймингу, и обязана дойти до loop
		wg.Go(func() {
			<-client.resumed
			stop <- service.Stop(context.Background(), session.ID)
		})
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

		// финализация пишет статус и результат двумя шагами, поэтому ждать надо оба:
		// ожидание одного статуса читает записи ровно в окне между ними
		terminal := awaitCondition(5*time.Second, func() bool {
			state, err := storage.LoadState(context.Background(), session.ID)
			if err != nil || state.Status == core.StatusWaiting || state.Status == core.StatusRunning {
				return false
			}
			return len(storage.SessionRecords()) == 1
		})
		if !terminal {
			state, _ := storage.LoadState(context.Background(), session.ID)
			t.Fatalf("iteration %d: session stayed %q with %d result records after a concurrent reply and stop",
				i, state.Status, len(storage.SessionRecords()))
		}
		state, err := storage.LoadState(context.Background(), session.ID)
		if err != nil {
			t.Fatalf("iteration %d: load state: %v", i, err)
		}
		if state.Status != core.StatusCancelled {
			t.Errorf("iteration %d: status = %q, want %q", i, state.Status, core.StatusCancelled)
		}
		records := storage.SessionRecords()
		if len(records) != 1 {
			t.Fatalf("iteration %d: session result records = %d, want 1", i, len(records))
		}
	}
}

// Форма истории после возобновления: каждый вызов закрыт ровно один раз, результаты
// идут непрерывно за assistant-сообщением.
func TestHistoryShapeAfterResume(t *testing.T) {
	first := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"laptop"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: control.AskUserName, Arguments: json.RawMessage(questionArgs)}},
	}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: first},
		{Message: answerMessage("Listed the cheapest options.")},
	}}
	service, storage := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-shape", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	history := historyOf(t, storage, session.ID)
	assertHistoryShape(t, history)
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

// parkedStore запоминает записанные состояния паузы: контракт проверяется
// по тому, что реально увидит возобновление.
type parkedStore struct {
	*store.Memory
	mu     sync.Mutex
	parked []core.SessionState
}

func (s *parkedStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if state.Status == core.StatusWaiting {
		s.mu.Lock()
		s.parked = append(s.parked, state)
		s.mu.Unlock()
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

// firstParked состояние, с которого начнётся возобновление.
func (s *parkedStore) firstParked(t *testing.T) core.SessionState {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.parked) == 0 {
		t.Fatal("no waiting state was written to the store")
	}
	return s.parked[0]
}

// Быстрый ответ на смешанном турне: пауза фиксируется после результатов турна
// и до выдачи опросника, поэтому возобновление видит весь турн.
func TestFastReplyOnMixedTurnKeepsWholeTurn(t *testing.T) {
	first := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"laptop"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: control.AskUserName, Arguments: json.RawMessage(questionArgs)}},
	}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: first},
		{Message: answerMessage("Listed the cheapest options.")},
	}}
	storage := &parkedStore{Memory: testMemoryStore()}
	service := newStoreService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-fast-reply", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	interaction := readKind(t, session.Events, core.EventInteraction)
	if interaction.Interaction == nil || interaction.Interaction.ID != "ask-1" {
		t.Fatalf("interaction = %+v, want the parked call id", interaction.Interaction)
	}
	// пауза записана раньше опросника: иначе быстрый ответ обгонит результаты турна
	parked := storage.firstParked(t)
	parkedHistory := historyOf(t, storage, parked.ID)
	if count := resultCount(parkedHistory, "t-1"); count != 1 {
		t.Fatalf("parked state closes t-1 %d times, want exactly once: %+v", count, parkedHistory)
	}
	// запись паузы обязана быть готовой к возобновлению: открыт только ожидаемый вызов
	if open := OpenToolCalls(parkedHistory); len(open) != 1 || open[0] != parked.PendingCallID {
		t.Fatalf("parked history leaves open %v, want exactly the pending call %q: %+v", open, parked.PendingCallID, parkedHistory)
	}

	if err := service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	history := historyOf(t, storage, session.ID)
	assertHistoryShape(t, history)
	for _, callID := range []string{"t-1", "ask-1"} {
		if count := resultCount(history, callID); count != 1 {
			t.Errorf("history closes %s %d times, want exactly once: %+v", callID, count, history)
		}
	}
	if !strings.Contains(historyText(history), "Listed the cheapest options.") {
		t.Errorf("resumed loop did not continue: %+v", history)
	}
	if len(model.Requests) != 2 {
		t.Fatalf("model calls = %d, want 2: the session must resume once", len(model.Requests))
	}
	resumed := model.Requests[1].Messages
	if count := resultCount(resumed, "t-1"); count != 1 {
		t.Errorf("resumed request carries t-1 result %d times, want exactly once: %+v", count, resumed)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != core.StatusSucceeded {
		t.Errorf("final status = %q, want %q", state.Status, core.StatusSucceeded)
	}
}

// Дубликат call id после возобновления (демо-провайдеры делят скрипт):
// повторный опросник паркуется снова, а не роняет сессию проверкой висящих вызовов.
func TestReparkOnDuplicateCallIDDoesNotFailSession(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("Found a sample listing for 42 USD.")},
	}}
	service, _ := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-repark-dup", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}
	if err := service.Reply(context.Background(), session.ID, reply); err != nil {
		t.Fatalf("first reply: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, reply); err != nil {
		t.Fatalf("second reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
}

func TestAskUserReplyStoredOnceAsToolResult(t *testing.T) {
	provider := &fakeProvider{}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("ask_user", "ask-1", `{"questions":[{"id":"category","kind":"text","title":"Which category?","required":true}]}`)},
		{Message: toolMessage("search_market", "search-1", `{"query":"laptop"}`)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "Found a laptop for $42."}}}},
	}}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find a laptop"})
	if err != nil {
		t.Fatal(err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); err != nil {
		t.Fatal(err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	history := historyOf(t, storage, completed.SessionID)
	// свободный текст закрывает опросник отказом и уходит отдельным сообщением пользователя:
	// в результатах вызова он не дублируется.
	var replyResults, userTexts int
	for i, message := range history {
		for _, part := range message.Parts {
			if len(part.Data) > 0 {
				t.Fatalf("message %d duplicates the reply as data part: %+v", i, message)
			}
			if part.ToolResult != nil && part.ToolResult.Name == "ask_user" {
				replyResults++
			}
			if message.Role == core.RoleUser && part.Text == "computers" {
				userTexts++
			}
		}
		if message.Role == core.RoleAssistant && len(toolCalls(message)) > 0 {
			if i+1 == len(history) || history[i+1].Role != core.RoleTool {
				t.Fatalf("tool calls at %d are not immediately followed by results: %+v", i, history)
			}
		}
	}
	if replyResults != 1 {
		t.Fatalf("ask_user results = %d, want exactly one closing result", replyResults)
	}
	if userTexts != 1 {
		t.Fatalf("reply text recorded %d times as a user message, want exactly once", userTexts)
	}
}

func TestAskUserReplyWriteFailureDoesNotLeaveSessionWaiting(t *testing.T) {
	provider := &fakeProvider{}
	storage := &failReplyResultAppendStore{Memory: testMemoryStore()}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("ask_user", "ask-1", `{"questions":[{"id":"q","kind":"text","title":"Question?"}]}`)},
	}}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u30", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	runtime, ok := service.session(session.ID)
	if !ok {
		t.Fatal("session missing")
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result.Turns != 1 {
		t.Fatalf("turns = %d, want turn to end on write failure", failed.Result.Turns)
	}
	assertTerminalNotWaiting(t, runtime, storage, core.StatusFailed)
}

func TestAskUserCommitSaveFailureEndsTurn(t *testing.T) {
	provider := &fakeProvider{}
	storage := &failNextSaveStore{Memory: testMemoryStore()}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("ask_user", "ask-1", `{"questions":[{"id":"q","kind":"text","title":"Question?"}]}`)},
	}}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u31", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	runtime, ok := service.session(session.ID)
	if !ok {
		t.Fatal("session missing")
	}
	readKind(t, session.Events, core.EventInteraction)
	storage.failNext.Store(true)
	if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "hello"}); err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result.Turns != 1 {
		t.Fatalf("turns = %d, want turn to end on save failure", failed.Result.Turns)
	}
	assertTerminalNotWaiting(t, runtime, storage, core.StatusFailed)
}

// Согласованность паузы с историей проверяет агент: store хранит статус и
// историю раздельно, поэтому единственное место, где видны оба, — возобновление.
func TestValidatePauseNeedsExactlyThePendingOpenCall(t *testing.T) {
	state := storedParkedState()
	if err := validatePause(state, storedParkedHistory()); err != nil {
		t.Fatalf("consistent pause rejected: %v", err)
	}

	tests := []struct {
		name     string
		history  []core.Message
		wantText string
	}{
		{
			name: "no open tool call",
			history: append(storedParkedHistory(),
				core.Message{Role: core.RoleTool, Parts: []core.Part{{Kind: "tool_result", ToolResult: &core.ToolResult{CallID: "ask-1"}}}}),
			wantText: "0 open tool calls",
		},
		{
			name: "extra open tool call",
			history: append(storedParkedHistory(),
				core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-2", Name: control.AskUserName}}}}),
			wantText: "2 open tool calls",
		},
		{
			name: "open tool call is not the pending one",
			history: append(storedParkedHistory(),
				core.Message{Role: core.RoleTool, Parts: []core.Part{{Kind: "tool_result", ToolResult: &core.ToolResult{CallID: "ask-1"}}}},
				core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-9", Name: control.AskUserName}}}}),
			wantText: `open tool call "ask-9"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			err := validatePause(state, test.history)
			if err == nil {
				t.Fatal("pause inconsistent with the history was accepted")
			}
			if !strings.Contains(err.Error(), test.wantText) {
				t.Errorf("error = %q, want it to point at %q", err, test.wantText)
			}
		})
	}
}

// Дубликат идентификатора вызова не закрывает вызовы пачкой: результат
// закрывает ровно один вызов, пауза остаётся валидной.
func TestValidatePauseAcceptsReusedCallID(t *testing.T) {
	history := append(storedParkedHistory(),
		core.Message{Role: core.RoleTool, Parts: []core.Part{{Kind: "tool_result", ToolResult: &core.ToolResult{CallID: "ask-1"}}}},
		core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: control.AskUserName}}}},
	)
	if err := validatePause(storedParkedState(), history); err != nil {
		t.Fatalf("history with a repeated call id rejected: %v", err)
	}
}

// Паузу мог снять другой инстанс: терминальный статус в store означает, что
// возобновлять нечего. Рантайм закрывается, исход второй раз не пишется, слот
// освобождается — иначе сессия осталась бы захваченной навсегда.
func TestReplyOnExternallySettledParkAbandonsRuntime(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	_ = service.RegisterFront("cli")
	parked := startParked(t, service, "u-stale-park")

	state, err := storage.LoadState(context.Background(), parked.ID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}
	state.Status = core.StatusCancelled
	state.PendingInput = nil
	state.PendingCallID = ""
	commitState(t, storage, state, nil)

	if err := service.Reply(context.Background(), parked.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply on a settled park: %v", err)
	}
	settled := awaitCondition(5*time.Second, func() bool {
		_, exists := service.session(parked.ID)
		return !exists
	})
	if !settled {
		t.Fatal("runtime session of a settled park stayed captured")
	}
	stored, err := storage.LoadState(context.Background(), parked.ID)
	if err != nil {
		t.Fatalf("load settled state: %v", err)
	}
	if stored.Status != core.StatusCancelled {
		t.Fatalf("status = %q, want the external outcome %q", stored.Status, core.StatusCancelled)
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("session results = %d, want the external outcome not to be written twice", len(records))
	}
	// слот и запись пользователя отпущены: следующая реплика начинается свободно
	next, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-stale-park", Text: "again"})
	if err != nil {
		t.Fatalf("start after a settled park: %v", err)
	}
	readKind(t, next.Events, core.EventCompleted)
}

// Пауза, зафиксированная до смены флага, доотвечается: возобновление читает
// состояние из store и не зависит от того, что тула больше нет в наборе.
func TestParkedSessionAnsweredAfterAskUserDisabled(t *testing.T) {
	ctx := context.Background()
	storage := testMemoryStore()
	loop := LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}}
	before := newServiceWithProvider(t, model, testToolProvider{}, storage, loop)
	if err := before.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := before.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-flag-flip", Text: "pick a category"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	parked, err := storage.LoadState(ctx, session.ID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}

	resumedModel := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("laptops it is")}}}
	resumed := noAskEngine(t, resumedModel, testToolProvider{}, storage)
	if err := resumed.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	attached, err := resumed.Attach(ctx, session.ID, "u-flag-flip")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}}}
	if err := resumed.Reply(ctx, session.ID, reply); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if terminal := readTerminal(t, attached.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the resumed turn completed", terminal.Kind)
	}

	history := historyOf(t, storage, session.ID)
	assertToolCallsHaveResults(t, history)
	var closingResults int
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.CallID == "ask-1" {
				closingResults++
			}
		}
	}
	if closingResults != 1 {
		t.Fatalf("pending call closed %d times, want exactly one result", closingResults)
	}
	closing := toolResultFor(history, "ask-1")
	if closing.Name != control.AskUserName || closing.Error != "" {
		t.Fatalf("pending call closed with %+v, want the reply as output", closing)
	}
	var stored core.Reply
	if err := json.Unmarshal(closing.Output, &stored); err != nil {
		t.Fatalf("decode reply stored in the tool result: %v", err)
	}
	if len(stored.Answers) != 1 || stored.Answers[0].QuestionID != "category" || stored.Answers[0].Text != "laptops" {
		t.Fatalf("stored reply = %+v, want the user's answers", stored)
	}
	loaded, err := storage.LoadState(ctx, session.ID)
	if err != nil {
		t.Fatalf("load state after resume: %v", err)
	}
	if loaded.Status != core.StatusSucceeded {
		t.Fatalf("status after resume = %q, want %q", loaded.Status, core.StatusSucceeded)
	}
	if loaded.Turns <= parked.Turns {
		t.Fatalf("turns after resume = %d, want them continued past %d", loaded.Turns, parked.Turns)
	}
	assertToolNotOffered(t, resumedModel.Requests, "ask_user")
}
