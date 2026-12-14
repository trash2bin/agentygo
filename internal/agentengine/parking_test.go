// Пауза сессии: состояние паузы в store без живой горутины, замещение запаркованной
// сессии, срок действия, отказ от ответа и работа с паузой без прикреплённого фронта.
package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/prompts"
)

type jsonEntry struct {
	Key   string
	Value any
}

// stateEntries разворачивает сохранённое состояние в ключи JSON: контракт
// проверяется по сериализации, то есть по тому, что реально увидит возобновление.
// История и бюджет исключены: их ключи (tool_call, max_turns) не относятся к счётчикам.
func stateEntries(t *testing.T, state core.SessionState) []jsonEntry {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal stored state: %v", err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode stored state: %v", err)
	}
	var entries []jsonEntry
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				entries = append(entries, jsonEntry{Key: key, Value: child})
				walk(child)
			}
		case []any:
			for _, child := range typed {
				walk(child)
			}
		}
	}
	top, ok := decoded.(map[string]any)
	if !ok {
		t.Fatalf("stored state is not a JSON object: %s", raw)
	}
	for key, value := range top {
		if key == "history" || key == "budget" {
			continue
		}
		entries = append(entries, jsonEntry{Key: key, Value: value})
		walk(value)
	}
	return entries
}

func isJSONNumber(value any) bool {
	_, ok := value.(float64)
	return ok
}

func isJSONObject(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

func isJSONArray(value any) bool {
	_, ok := value.([]any)
	return ok
}

func hasJSONEntry(entries []jsonEntry, keyPart string, isType func(any) bool) bool {
	for _, entry := range entries {
		if strings.Contains(entry.Key, keyPart) && isType(entry.Value) {
			return true
		}
	}
	return false
}

func TestParkingStateInStore(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("Computers are the cheapest.")},
	}}
	service, storage := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-state", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	interaction := readKind(t, session.Events, core.EventInteraction)
	if interaction.Interaction == nil {
		t.Fatal("interaction event carries no questionnaire")
	}

	state := waitParked(t, storage, session.ID, 2*time.Second)
	if state.Status != "waiting" {
		t.Errorf("parked status = %q, want %q: pause is a first-class state, not running/completed", state.Status, "waiting")
	}
	if state.PendingInput == nil {
		t.Errorf("parked state has no pending input: %+v", state)
	} else {
		if state.PendingInput.ID != "ask-1" {
			t.Errorf("pending input id = %q, want call id %q", state.PendingInput.ID, "ask-1")
		}
		if len(state.PendingInput.FreeText) != 1 {
			t.Errorf("pending input questions = %d, want 1", len(state.PendingInput.FreeText))
		}
	}
	history, err := storage.LoadHistory(context.Background(), state.ConversationID)
	if err != nil {
		t.Fatalf("load parked history: %v", err)
	}
	if len(history) < 2 {
		t.Errorf("parked history has %d messages, want the user message and the tool call", len(history))
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Errorf("parked session wrote a result record: %+v", records)
	}

	entries := stateEntries(t, state)
	for _, want := range []struct {
		description string
		keyPart     string
		isType      func(any) bool
	}{
		{"turn counter", "turn", isJSONNumber},
		{"tool call counter", "tool_call", isJSONNumber},
		{"accumulated usage", "usage", isJSONObject},
		{"active time", "active", isJSONNumber},
		{"source list", "source", isJSONArray},
	} {
		if !hasJSONEntry(entries, want.keyPart, want.isType) {
			t.Errorf("parked state has no %s (JSON key containing %q): resumption cannot restore budgets", want.description, want.keyPart)
		}
	}

	select {
	case event, ok := <-session.Events:
		if !ok {
			t.Errorf("parked session closed the event channel: resume needs a live channel")
		}
		switch event.Kind {
		case core.EventCompleted, core.EventFailed, core.EventCancelled:
			t.Errorf("parked session sent a terminal event %q: pause must not finalize", event.Kind)
		}
	case <-time.After(300 * time.Millisecond):
	}
}

func TestParkedSessionReleasesGoroutine(t *testing.T) {
	const sessions = 8
	model := &llm.ScriptedClient{}
	for range sessions {
		model.Responses = append(model.Responses, llm.Response{Message: askUserCall("ask-1")})
	}
	service, _ := newParkedService(t, model)

	time.Sleep(100 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := range sessions {
		request := StartRequest{FrontID: "cli", UserID: fmt.Sprintf("u-park-goroutine-%d", i), Text: "find a laptop"}
		session, err := service.Start(context.Background(), request)
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		readKind(t, session.Events, core.EventInteraction)
	}

	if !awaitCondition(5*time.Second, func() bool { return runtime.NumGoroutine() <= baseline+2 }) {
		t.Fatalf("%d parked sessions hold %d goroutines, baseline was %d: waiting must not keep the loop running",
			sessions, runtime.NumGoroutine(), baseline)
	}
}

func TestStartAtParkedSessionSupersedes(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("fresh start done")},
	}}
	service, storage := newParkedService(t, model)
	parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-supersede", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, parked.Events, core.EventInteraction)

	replacement, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-park-supersede", ConversationID: parked.ConversationID, Text: "start over",
	})
	if err != nil {
		t.Fatalf("start over a parked session = %v, want success: a parked session is not active", err)
	}
	readKind(t, replacement.Events, core.EventCompleted)

	state, err := storage.LoadState(context.Background(), parked.ID)
	if err != nil {
		t.Fatalf("load superseded state: %v", err)
	}
	if state.Status != "superseded" {
		t.Errorf("parked session status = %q, want %q after a new start", state.Status, "superseded")
	}
	if state.PendingInput != nil {
		t.Errorf("superseded session keeps pending input: %+v", state.PendingInput)
	}
	kinds := drainKinds(t, parked.Events)
	if len(kinds) == 0 || kinds[len(kinds)-1] != core.EventSuperseded {
		t.Fatalf("parked stream = %v, want the superseded kind as the last event before the close", kinds)
	}
}

// Замещение паузы действует только в своём диалоге: пауза в другом диалоге
// того же пользователя переживает запуск со сроком и ожидаемым вводом.
func TestParkedSessionSurvivesStartInOtherConversation(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("fresh dialogue done")},
		{Message: answerMessage("resumed parked dialogue")},
	}}
	service, storage := newParkedService(t, model)
	parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-other", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, parked.Events, core.EventInteraction)
	before := startParkedState(t, storage, parked.ID)

	other, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-other", Text: "another dialogue"})
	if err != nil {
		t.Fatalf("start in another conversation of the same user = %v, want success", err)
	}
	readKind(t, other.Events, core.EventCompleted)
	if other.ConversationID == parked.ConversationID {
		t.Fatalf("new dialogue reused the parked conversation %q", parked.ConversationID)
	}
	assertParkedUntouched(t, storage, parked, before)

	if err := service.Reply(context.Background(), parked.ID, core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply to the untouched parked session: %v", err)
	}
	readKind(t, parked.Events, core.EventCompleted)
}

func TestReplyDeclinedClosesToolCall(t *testing.T) {
	const userText = "show me the cheapest options instead"
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("Listed the cheapest options.")},
	}}
	service, storage := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-decline", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)

	var reply core.Reply
	if err := json.Unmarshal([]byte(`{"declined":true,"text":"`+userText+`"}`), &reply); err != nil {
		t.Fatalf("decode declined reply: %v", err)
	}
	if err := service.Reply(context.Background(), session.ID, reply); err != nil {
		t.Fatalf("declined reply rejected: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	if len(model.Requests) != 2 || model.Requests[1].Turn != 2 {
		t.Errorf("model requests = %d, resumed turn = %d, want turn 2 continued from the saved counter",
			len(model.Requests), model.Requests[len(model.Requests)-1].Turn)
	}

	history := historyOf(t, storage, session.ID)
	closed := make(map[string]bool)
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil {
				closed[part.ToolResult.CallID] = true
			}
		}
	}
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolCall != nil && !closed[part.ToolCall.ID] {
				t.Errorf("tool call %q stays open: history is invalid for the provider", part.ToolCall.ID)
			}
		}
	}

	resultIndex := -1
	resultText := ""
	for i, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.Name == "ask_user" {
				resultIndex = i
				resultText = strings.TrimSpace(part.ToolResult.Error + " " + string(part.ToolResult.Output))
			}
		}
	}
	if resultIndex < 0 {
		t.Fatalf("history has no ask_user result: %+v", history)
	}
	declined := prompts.AskUserDeclined()
	if !strings.Contains(resultText, declined) {
		t.Errorf("ask_user result carries no decline text from prompts/:\nresult=%q\ntext=%q", resultText, declined)
	}

	found := false
	for _, message := range history[resultIndex+1:] {
		if message.Role != core.RoleUser {
			continue
		}
		for _, part := range message.Parts {
			if strings.Contains(part.Text, userText) {
				found = true
			}
		}
	}
	if !found {
		t.Errorf("user text %q is not a separate user message after the decline result: %+v", userText, history[resultIndex+1:])
	}
}

// Поток закрывает горутина финала, поэтому отправка после закрытия ошибка, а не паника процесса.
func TestEventSendAfterStreamClosedFails(t *testing.T) {
	service, _ := newParkedService(t, &llm.ScriptedClient{})
	events := make(chan core.Event, 4)
	session := &runtimeSession{id: "s-closed", ctx: context.Background(), cancel: func(error) {}, events: events}

	if err := service.emit(session, core.Event{Kind: core.EventText, Text: "delivered"}); err != nil {
		t.Fatalf("emit before the close = %v, want delivery", err)
	}
	if event := <-events; event.SessionID != session.id || event.Text != "delivered" {
		t.Fatalf("delivered event = %+v, want the session text event", event)
	}
	if !service.sendTerminal(session, core.Event{Kind: core.EventCompleted}) {
		t.Fatal("terminal event before the close is not delivered")
	}
	if event := <-events; event.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %+v, want the completed kind", event)
	}

	service.closeEvents(session)
	service.closeEvents(session)

	if err := service.emit(session, core.Event{Kind: core.EventText, Text: "late"}); !errors.Is(err, errEventStreamClosed) {
		t.Fatalf("emit after the close = %v, want %v", err, errEventStreamClosed)
	}
	if service.sendTerminal(session, core.Event{Kind: core.EventFailed}) {
		t.Fatal("terminal event after the close reported delivery")
	}
	service.rejectReply(session)

	if _, ok := <-events; ok {
		t.Fatal("event stream stays open after closeEvents")
	}
}

func TestParkingConcurrentReplyRejected(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("answered once")},
	}}
	service, storage := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-concurrent", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)

	results := make(chan error, 2)
	start := make(chan struct{})
	for range 2 {
		go func() {
			<-start
			results <- service.Reply(context.Background(), session.ID, core.Reply{Text: "computers"})
		}()
	}
	close(start)

	var accepted, rejected int
	var rejectErr error
	for range 2 {
		if err := <-results; err == nil {
			accepted++
		} else {
			rejected++
			rejectErr = err
		}
	}
	if accepted != 1 || rejected != 1 {
		t.Fatalf("concurrent replies: %d accepted, %d rejected, want exactly one capture", accepted, rejected)
	}
	if !errors.Is(rejectErr, ErrReplyAlreadySubmitted) {
		t.Errorf("losing reply error = %v, want ErrReplyAlreadySubmitted", rejectErr)
	}
	readKind(t, session.Events, core.EventCompleted)
	if len(model.Requests) != 2 {
		t.Errorf("model calls = %d, want 2: only one loop may resume", len(model.Requests))
	}
	if records := storage.SessionRecords(); len(records) != 1 {
		t.Errorf("session result records = %d, want 1", len(records))
	}
}

func TestParkingReplyAfterExpiryRejected(t *testing.T) {
	const ttl = 40 * time.Millisecond
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("never resumed")},
	}}
	service, storage := newParkedService(t, model)
	service.deps.Loop.ParkingTTLMillis = ttl.Milliseconds()
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-expiry", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)
	time.Sleep(3 * ttl)

	if err := service.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); !errors.Is(err, ErrSessionExpired) {
		t.Fatalf("reply after parking ttl = %v, want ErrSessionExpired", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load expired state: %v", err)
	}
	if state.Status != "expired" {
		t.Errorf("expired status = %q, want %q", state.Status, "expired")
	}
	if state.PendingInput != nil {
		t.Errorf("expired session keeps pending input: %+v", state.PendingInput)
	}
	if len(model.Requests) != 1 {
		t.Errorf("model calls = %d, want 1: an expired session is not resumed", len(model.Requests))
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Errorf("expired session wrote a result record: %+v", records)
	}
	kinds := drainKinds(t, session.Events)
	if len(kinds) == 0 || kinds[len(kinds)-1] != core.EventExpired {
		t.Fatalf("parked stream = %v, want the expired kind as the last event before the close", kinds)
	}
}

func TestParkingKeepsSinglePendingInput(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserPair("ask-1", "ask-2")},
		{Message: answerMessage("Answered the only questionnaire.")},
	}}
	service, storage := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-two-calls", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	state := waitParked(t, storage, session.ID, 2*time.Second)
	if state.PendingInput == nil || state.PendingInput.ID != "ask-1" {
		t.Fatalf("pending input = %+v, want the first call to keep the session parked", state.PendingInput)
	}

	if err := service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	history := historyOf(t, storage, session.ID)
	closed := make(map[string]bool)
	rejectedText := prompts.AskUserSinglePending()
	var rejected bool
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult == nil {
				continue
			}
			closed[part.ToolResult.CallID] = true
			if part.ToolResult.CallID == "ask-2" && part.ToolResult.Error == rejectedText {
				rejected = true
			}
		}
	}
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolCall != nil && !closed[part.ToolCall.ID] {
				t.Errorf("tool call %q stays open: history is invalid for the provider", part.ToolCall.ID)
			}
		}
	}
	if !rejected {
		t.Errorf("second interactive call carries no rejection text from prompts/ (%q): %+v", rejectedText, history)
	}
}

// Пауза не тратит активное время: бюджет длительности продолжается с накопленного.
func TestParkingDoesNotSpendActiveTime(t *testing.T) {
	session := &runtimeSession{budget: sessionBudget{activeMillis: 500}}
	session.mu.Lock()
	session.budget.startActive()
	session.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	session.mu.Lock()
	session.budget.stopActive()
	session.mu.Unlock()
	before := session.budget.activeTime()
	if before < 500*time.Millisecond || before > 700*time.Millisecond {
		t.Fatalf("active time after work = %v, want ~500ms", before)
	}
	time.Sleep(80 * time.Millisecond)
	if after := session.budget.activeTime(); after != before {
		t.Fatalf("active time grew by %v while parked: the pause spends the duration budget", after-before)
	}
}

func TestDurationBudgetUsesAccumulatedActiveTime(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("never requested")}}}
	service, _ := newParkedService(t, model)
	session := &runtimeSession{
		id: "s-budget", userID: "u-budget", ctx: context.Background(), cancel: func(error) {},
		events: make(chan core.Event, 8),
		state:  core.SessionState{ID: "s-budget"},
		budget: sessionBudget{
			limit:        core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
			activeMillis: 1001,
		},
		toolCounts: make(map[string]int),
	}
	var exhausted *BudgetExhausted
	_, err := service.runLoop(session)
	if !errors.As(err, &exhausted) || exhausted.Resource != ResourceDuration {
		t.Fatalf("resumed session error = %v, want the accumulated active time to exhaust the budget", err)
	}
	if len(model.Requests) != 0 {
		t.Errorf("model calls = %d, want 0: the budget check runs before the turn", len(model.Requests))
	}
}

// Парковка это пауза, а не сбой: в логе она видна отдельной записью и без уровня ошибки.
func TestParkingIsLoggedAsPause(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}}
	service, _ := newParkedService(t, model)
	var logged strings.Builder
	service.deps.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-log", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if !strings.Contains(logged.String(), "session parked") {
		t.Errorf("parking is not logged as a pause:\n%s", logged.String())
	}
	if strings.Contains(logged.String(), "level=ERROR") {
		t.Errorf("parking is logged as a failure:\n%s", logged.String())
	}
}

func TestParkedSessionWithoutProcessIsDetached(t *testing.T) {
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-detached", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); !errors.Is(err, ErrSessionDetached) {
		t.Fatalf("reply without attached front = %v, want ErrSessionDetached", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusWaiting || state.PendingInput == nil {
		t.Errorf("detached pause = status %q pending %v, want untouched waiting with pending input", state.Status, state.PendingInput)
	}
}

func TestParkedSessionExpiresWithoutProcess(t *testing.T) {
	const ttl = 40 * time.Millisecond
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	service.deps.Loop.ParkingTTLMillis = ttl.Milliseconds()
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-expiry-restart", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	time.Sleep(3 * ttl)
	if err := restarted.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); !errors.Is(err, ErrSessionExpired) {
		t.Errorf("reply after expiry without attached front = %v, want ErrSessionExpired", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusExpired {
		t.Errorf("expired status = %q, want %q", state.Status, core.StatusExpired)
	}
	if state.PendingInput != nil || state.ExpiresAtUnixMillis != 0 {
		t.Errorf("expired detached pause keeps state: pending=%v expires=%d", state.PendingInput, state.ExpiresAtUnixMillis)
	}
}

func TestParkedSessionStopWithoutProcessCancels(t *testing.T) {
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-stop-restart", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop without attached front: %v", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusCancelled {
		t.Errorf("stopped detached pause = status %q, want %q", state.Status, core.StatusCancelled)
	}
	if state.PendingInput != nil {
		t.Errorf("cancelled detached pause keeps pending input: %+v", state.PendingInput)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.StatusCancelled {
		t.Fatalf("session records = %+v, want one cancelled record", records)
	}
	if err := restarted.Stop(context.Background(), session.ID); !errors.Is(err, ErrSessionFinished) {
		t.Errorf("repeated stop without process = %v, want ErrSessionFinished", err)
	}
	if records := storage.SessionRecords(); len(records) != 1 {
		t.Errorf("repeated stop wrote %d records, want the single one", len(records))
	}
}

func TestAskUserSaveFailureDoesNotLeaveSessionWaiting(t *testing.T) {
	provider := &fakeProvider{}
	storage := &failWaitingStore{Memory: testMemoryStore()}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("ask_user", "ask-1", `{"free_text":[{"id":"q","title":"Question?"}]}`)},
	}}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u11", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	runtime, ok := service.session(session.ID)
	if !ok {
		t.Fatal("session missing")
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if !strings.Contains(failed.Error, "save waiting state failed") {
		t.Fatalf("failed event error = %q, want the park write reason", failed.Error)
	}
	if failed.Result.Turns != 1 {
		t.Fatalf("turns = %d, want the turn to end on the park write failure", failed.Result.Turns)
	}
	assertTerminalNotWaiting(t, runtime, storage, core.StatusFailed)
	if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u11", Text: "retry"}); err != nil {
		t.Fatalf("user slot is not released after a failed park: %v", err)
	}
}

func TestCancelledSessionStoresNoPendingInput(t *testing.T) {
	provider := &fakeProvider{}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("ask_user", "ask-1", `{"free_text":[{"id":"q","title":"Question?"}]}`)},
	}}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u41", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	readKind(t, session.Events, core.EventInteraction)
	runtime, ok := service.session(session.ID)
	if !ok {
		t.Fatal("session missing")
	}
	runtime.mu.Lock()
	phase, pending := runtime.phase, runtime.state.PendingInput
	runtime.mu.Unlock()
	if phase != phasePaused || pending == nil {
		t.Fatalf("session is not waiting for a reply: phase=%s pending=%+v", phase, pending)
	}
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatal(err)
	}
	readKind(t, session.Events, core.EventCancelled)
	assertTerminalNotWaiting(t, runtime, storage, core.StatusCancelled)
}

func TestDisabledAskUserKeepsToolOutOfSession(t *testing.T) {
	provider := &fakeProvider{}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("Answered from the request alone.")},
	}}
	engine := noAskEngine(t, model, provider, storage)
	if err := engine.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := engine.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-no-ask", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	events := collectUntilCompleted(t, session.Events)
	for _, event := range events {
		if event.Kind == core.EventInteraction {
			t.Fatalf("session asked the user with the tool disabled: %+v", event.Interaction)
		}
	}
	assertToolNotOffered(t, model.Requests, "ask_user")
	// модель всё равно позвала тул: вызов закрыт результатом-ошибкой, а не парковкой
	result := toolResultFor(historyOf(t, storage, session.ID), "ask-1")
	if result == nil || result.Error == "" {
		t.Fatalf("call of the disabled tool was not closed with an error: %+v", result)
	}
}

// Без control-тула имя ask_user достаётся тулу провайдера: вызов идёт в провайдер,
// а не паркует сессию.
func TestProviderToolTakesFreeAskUserName(t *testing.T) {
	provider := &fakeProvider{defs: []core.ToolDef{{
		Name:          "ask_user",
		Description:   "Provider questionnaire",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"additionalProperties":false}`),
		TimeoutMillis: 30_000,
	}}}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("ask_user", "ask-1", `{"query":"hi"}`)},
		{Message: answerMessage("Used the provider tool.")},
	}}
	engine := noAskEngine(t, model, provider, storage)
	if err := engine.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := engine.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-free-name", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	events := collectUntilCompleted(t, session.Events)
	for _, event := range events {
		if event.Kind == core.EventInteraction {
			t.Fatalf("provider tool parked the session: %+v", event.Interaction)
		}
	}
	if len(model.Requests) == 0 || !offeredToolNames(model.Requests[0])["ask_user"] {
		t.Fatalf("provider tool is not offered to the model: %+v", model.Requests)
	}
	if provider.executes.Load() != 1 {
		t.Fatalf("provider calls = %d, want the call to reach the provider", provider.executes.Load())
	}
	if result := toolResultFor(historyOf(t, storage, session.ID), "ask-1"); result == nil || result.Error != "" {
		t.Fatalf("provider tool result = %+v", result)
	}
}

// Включённый control-тул держит имя: с выключателем пропуска тул провайдера
// отклоняется на границе и логируется, сессия продолжает работу с control-тулом.
func TestProviderToolShadowIsSkippedWithSwitch(t *testing.T) {
	provider := &fakeProvider{defs: []core.ToolDef{{
		Name:          "ask_user",
		Description:   "Provider questionnaire",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"additionalProperties":false}`),
		TimeoutMillis: 30_000,
	}}}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("laptops it is")},
	}}
	engine := newServiceWithOptions(t, model, provider, storage, Options{SkipInvalidProviderTools: true})
	if err := engine.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := engine.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-shadow", Text: "pick a category"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if provider.executes.Load() != 0 {
		t.Fatalf("provider tool ran instead of the control tool: %d calls", provider.executes.Load())
	}
	// имя осталось за control-тулом: провайдерский тул не попал в набор
	runtime, ok := engine.session(session.ID)
	if !ok {
		t.Fatal("session missing")
	}
	if !runtime.toolSet.IsControl("ask_user") {
		t.Fatalf("name ask_user no longer belongs to the control tool: %+v", runtime.toolSet.Discover())
	}
	if err := engine.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
}

// Замещение в окне после публикации паузы: поток событий закрыт замещением, и это
// не сбой прогона — исходом сессии остаётся замещение, записи о падении нет.
func TestSupersedeInPublishWindowKeepsSupersededOutcome(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("the superseding session")},
	}}
	service := newServiceWithSink(t, model, testToolProvider{}, storage, storage)
	var parkedID string
	setParkHook(t, func(session *runtimeSession) {
		parkedID = session.id
		if _, err := service.Start(context.Background(), StartRequest{
			FrontID: "cli", UserID: "u-publish-window", ConversationID: session.conversationID, Text: "another",
		}); err != nil {
			t.Errorf("superseding start: %v", err)
		}
	})
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-publish-window", Text: "first",
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if !awaitCondition(5*time.Second, func() bool {
		_, exists := service.session(session.ID)
		return !exists
	}) {
		t.Fatal("superseded session stayed captured")
	}
	state, err := storage.LoadState(context.Background(), parkedID)
	if err != nil {
		t.Fatalf("load superseded state: %v", err)
	}
	if state.Status != core.StatusSuperseded {
		t.Fatalf("superseded session status = %q, want %q", state.Status, core.StatusSuperseded)
	}
	for _, record := range storage.SessionRecords() {
		if record.ID == parkedID {
			t.Fatalf("superseded session got a result record: %+v", record)
		}
	}
}
