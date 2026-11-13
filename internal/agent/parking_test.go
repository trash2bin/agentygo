// Красный тест изменения session-parking: пауза без живой горутины, возобновление
// из store, отказ от ответа, замещение запаркованной сессии и ограниченная отправка событий.
// Проверки идут только через публичный API сервиса и store: поля и статусы, которых
// в коде ещё нет, читаются из сериализованного состояния.
package agent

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

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
	"market-agent/internal/store"
	"market-agent/prompts"
)

const parkingQuestion = `{"questions":[{"id":"category","kind":"text","title":"Which category?","required":true}]}`

type parkingToolProvider struct{}

func (parkingToolProvider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return []core.ToolDef{{
		Name:        "search_market",
		Description: "Search",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
	}}, nil
}

func (parkingToolProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"listings":[]}`), nil
}

func parkingService(t *testing.T, model llm.Client) (*Service, *store.Memory) {
	t.Helper()
	storage := parkingMemory()
	return parkingServiceOver(t, storage, model), storage
}

func parkingMemory() *store.Memory {
	return store.NewMemory(core.Budget{
		MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 60000,
		Thinking: core.ThinkingMedium, Model: "fake", Pool: "free",
	})
}

// parkingServiceOver поднимает ещё один процесс над тем же store: канала событий
// и памяти о сессии у него нет.
func parkingServiceOver(t *testing.T, storage testStore, model llm.Client) *Service {
	t.Helper()
	guard, err := NewPatternGuard(GuardConfig{MaxRunes: 10000, InjectionPatterns: []string{"ignore previous instructions"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(Dependencies{
		LLM: model, ToolProvider: parkingToolProvider{}, Sessions: storage, Plans: storage,
		SessionSink: storage, UsageSink: storage, Guard: guard,
		Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	return service
}

func parkingAskUser(callID string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
		Kind:     "tool_call",
		ToolCall: &core.ToolCall{ID: callID, Name: "ask_user", Arguments: json.RawMessage(parkingQuestion)},
	}}}
}

func parkingAnswer(text string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: text}}}
}

func parkingEventOfKind(t *testing.T, events <-chan core.Event, kind core.EventKind) core.Event {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("event channel closed before %q", kind)
			}
			if event.Kind == kind {
				return event
			}
			if event.Kind == core.EventFailed && kind != core.EventFailed {
				t.Fatalf("session failed before %q: %s", kind, event.Error)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q", kind)
		}
	}
}

func parkingAwait(timeout time.Duration, condition func() bool) bool {
	deadline := time.Now().Add(timeout)
	for {
		if condition() {
			return true
		}
		if time.Now().After(deadline) {
			return false
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func parkingWaitParked(t *testing.T, storage *store.Memory, sessionID string, timeout time.Duration) core.SessionState {
	t.Helper()
	var state core.SessionState
	loaded := parkingAwait(timeout, func() bool {
		current, err := storage.LoadState(context.Background(), sessionID)
		if err != nil {
			return false
		}
		state = current
		return current.Status != "running"
	})
	if !loaded {
		state, _ = storage.LoadState(context.Background(), sessionID)
	}
	return state
}

type parkingJSONEntry struct {
	Key   string
	Value any
}

// parkingStateEntries разворачивает сохранённое состояние в ключи JSON: контракт
// проверяется по сериализации, то есть по тому, что реально увидит возобновление.
// История и бюджет исключены — их ключи (tool_call, max_turns) не относятся к счётчикам.
func parkingStateEntries(t *testing.T, state core.SessionState) []parkingJSONEntry {
	t.Helper()
	raw, err := json.Marshal(state)
	if err != nil {
		t.Fatalf("marshal stored state: %v", err)
	}
	var decoded any
	if err := json.Unmarshal(raw, &decoded); err != nil {
		t.Fatalf("decode stored state: %v", err)
	}
	var entries []parkingJSONEntry
	var walk func(any)
	walk = func(value any) {
		switch typed := value.(type) {
		case map[string]any:
			for key, child := range typed {
				entries = append(entries, parkingJSONEntry{Key: key, Value: child})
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
		entries = append(entries, parkingJSONEntry{Key: key, Value: value})
		walk(value)
	}
	return entries
}

func parkingIsNumber(value any) bool {
	_, ok := value.(float64)
	return ok
}

func parkingIsObject(value any) bool {
	_, ok := value.(map[string]any)
	return ok
}

func parkingIsArray(value any) bool {
	_, ok := value.([]any)
	return ok
}

func parkingHasEntry(entries []parkingJSONEntry, keyPart string, isType func(any) bool) bool {
	for _, entry := range entries {
		if strings.Contains(entry.Key, keyPart) && isType(entry.Value) {
			return true
		}
	}
	return false
}

func TestParkingStateInStore(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("Computers are the cheapest.")},
	}}
	service, storage := parkingService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-state", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	interaction := parkingEventOfKind(t, session.Events, core.EventInteraction)
	if interaction.Interaction == nil {
		t.Fatal("interaction event carries no questionnaire")
	}

	state := parkingWaitParked(t, storage, session.ID, 2*time.Second)
	if state.Status != "waiting" {
		t.Errorf("parked status = %q, want %q: pause is a first-class state, not running/completed", state.Status, "waiting")
	}
	if state.PendingInput == nil {
		t.Errorf("parked state has no pending input: %+v", state)
	} else {
		if state.PendingInput.ID != "ask-1" {
			t.Errorf("pending input id = %q, want call id %q", state.PendingInput.ID, "ask-1")
		}
		if len(state.PendingInput.Questions) != 1 {
			t.Errorf("pending input questions = %d, want 1", len(state.PendingInput.Questions))
		}
	}
	if len(state.History) < 2 {
		t.Errorf("parked history has %d messages, want the user message and the tool call", len(state.History))
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Errorf("parked session wrote a result record: %+v", records)
	}

	entries := parkingStateEntries(t, state)
	for _, want := range []struct {
		description string
		keyPart     string
		isType      func(any) bool
	}{
		{"turn counter", "turn", parkingIsNumber},
		{"tool call counter", "tool_call", parkingIsNumber},
		{"accumulated usage", "usage", parkingIsObject},
		{"active time", "active", parkingIsNumber},
		{"marketplace list", "marketplace", parkingIsArray},
	} {
		if !parkingHasEntry(entries, want.keyPart, want.isType) {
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
	for i := 0; i < sessions; i++ {
		model.Responses = append(model.Responses, llm.Response{Message: parkingAskUser("ask-1")})
	}
	service, _ := parkingService(t, model)

	time.Sleep(100 * time.Millisecond)
	baseline := runtime.NumGoroutine()

	for i := 0; i < sessions; i++ {
		request := StartRequest{FrontID: "cli", UserID: fmt.Sprintf("u-park-goroutine-%d", i), Text: "find a laptop"}
		session, err := service.Start(context.Background(), request)
		if err != nil {
			t.Fatalf("start %d: %v", i, err)
		}
		parkingEventOfKind(t, session.Events, core.EventInteraction)
	}

	if !parkingAwait(5*time.Second, func() bool { return runtime.NumGoroutine() <= baseline+2 }) {
		t.Fatalf("%d parked sessions hold %d goroutines, baseline was %d: waiting must not keep the loop running",
			sessions, runtime.NumGoroutine(), baseline)
	}
}

func TestStartAtParkedSessionSupersedes(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("fresh start done")},
	}}
	service, storage := parkingService(t, model)
	parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-supersede", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, parked.Events, core.EventInteraction)

	replacement, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-supersede", Text: "start over"})
	if err != nil {
		t.Fatalf("start over a parked session = %v, want success: a parked session is not active", err)
	}
	parkingEventOfKind(t, replacement.Events, core.EventCompleted)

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
}

func TestReplyDeclinedClosesToolCall(t *testing.T) {
	const userText = "show me the cheapest options instead"
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("Listed the cheapest options.")},
	}}
	service, storage := parkingService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-decline", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)

	var reply core.Reply
	if err := json.Unmarshal([]byte(`{"declined":true,"text":"`+userText+`"}`), &reply); err != nil {
		t.Fatalf("decode declined reply: %v", err)
	}
	if err := service.Reply(context.Background(), session.ID, reply); err != nil {
		t.Fatalf("declined reply rejected: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventCompleted)
	if len(model.Requests) != 2 || model.Requests[1].Turn != 2 {
		t.Errorf("model requests = %d, resumed turn = %d, want turn 2 continued from the saved counter",
			len(model.Requests), model.Requests[len(model.Requests)-1].Turn)
	}

	history, err := storage.LoadHistory(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load resumed history: %v", err)
	}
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
	declined := prompts.MustText(prompts.AskUserDeclined(prompts.AskUserDeclinedInput{}))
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

func TestStalledFrontKeepsSessionOutcome(t *testing.T) {
	chunks := make([]llm.StreamEvent, 0, 512)
	for i := 0; i < 512; i++ {
		chunks = append(chunks, llm.StreamEvent{Kind: core.EventText, Text: "chunk"})
	}
	model := &llm.ScriptedClient{
		Responses: []llm.Response{{Message: parkingAnswer("never delivered")}},
		Events:    [][]llm.StreamEvent{chunks},
	}
	service, storage := parkingService(t, model)
	service.deps.Loop.EventSendTimeoutMillis = 25
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-stalled", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	// финал пишет результат после статуса: ждём запись, а не промежуточный статус
	finalized := parkingAwait(10*time.Second, func() bool {
		return len(storage.SessionRecords()) == 1
	})
	if !finalized {
		state, _ := storage.LoadState(context.Background(), session.ID)
		t.Fatalf("front stopped reading: session is not finalized after 10s, status = %q", state.Status)
	}
	if records := storage.SessionRecords(); records[0].Result.Status != core.SessionSucceeded {
		t.Errorf("session result = %+v, want %q: an unread stream must not decide the outcome", records[0].Result, core.SessionSucceeded)
	}
	if state, err := storage.LoadState(context.Background(), session.ID); err != nil || state.Status != string(core.SessionSucceeded) {
		t.Errorf("stored status after a stalled front = %q (err=%v), want %q", state.Status, err, core.SessionSucceeded)
	}
	// слот пользователя освобождается после записи результата — ждём его отдельно
	released := parkingAwait(10*time.Second, func() bool {
		_, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-stalled", Text: "again"})
		return err == nil
	})
	if !released {
		t.Errorf("user slot is not released after a stalled front")
	}
}

// Поток закрывает горутина финала, поэтому отправка после закрытия — ошибка, а не паника процесса.
func TestEventSendAfterStreamClosedFails(t *testing.T) {
	service, _ := parkingService(t, &llm.ScriptedClient{})
	events := make(chan core.Event, 4)
	session := &runtimeSession{id: "s-closed", ctx: context.Background(), cancel: func() {}, events: events}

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
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("answered once")},
	}}
	service, storage := parkingService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-concurrent", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)

	results := make(chan error, 2)
	start := make(chan struct{})
	for i := 0; i < 2; i++ {
		go func() {
			<-start
			results <- service.Reply(context.Background(), session.ID, core.Reply{Text: "computers"})
		}()
	}
	close(start)

	var accepted, rejected int
	var rejectErr error
	for i := 0; i < 2; i++ {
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
	parkingEventOfKind(t, session.Events, core.EventCompleted)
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
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("never resumed")},
	}}
	service, storage := parkingService(t, model)
	service.deps.Loop.ParkingTTLMillis = ttl.Milliseconds()
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-expiry", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)
	parkingWaitParked(t, storage, session.ID, 2*time.Second)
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
}

func parkingAskUserPair(first, second string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: first, Name: "ask_user", Arguments: json.RawMessage(parkingQuestion)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: second, Name: "ask_user", Arguments: json.RawMessage(parkingQuestion)}},
	}}
}

func TestParkingKeepsSinglePendingInput(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUserPair("ask-1", "ask-2")},
		{Message: parkingAnswer("Answered the only questionnaire.")},
	}}
	service, storage := parkingService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-two-calls", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)
	state := parkingWaitParked(t, storage, session.ID, 2*time.Second)
	if state.PendingInput == nil || state.PendingInput.ID != "ask-1" {
		t.Fatalf("pending input = %+v, want the first call to keep the session parked", state.PendingInput)
	}

	if err := service.Reply(context.Background(), session.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventCompleted)

	history, err := storage.LoadHistory(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load resumed history: %v", err)
	}
	closed := make(map[string]bool)
	rejectedText := prompts.MustText(prompts.AskUserSinglePending(prompts.AskUserSinglePendingInput{}))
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
	session := &runtimeSession{activeMillis: 500}
	session.mu.Lock()
	session.startActive()
	session.mu.Unlock()
	time.Sleep(20 * time.Millisecond)
	session.mu.Lock()
	session.stopActive()
	session.mu.Unlock()
	before := session.activeDuration()
	if before < 500*time.Millisecond || before > 700*time.Millisecond {
		t.Fatalf("active time after work = %v, want ~500ms", before)
	}
	time.Sleep(80 * time.Millisecond)
	if after := session.activeDuration(); after != before {
		t.Fatalf("active time grew by %v while parked: the pause spends the duration budget", after-before)
	}
}

func TestDurationBudgetUsesAccumulatedActiveTime(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAnswer("never requested")}}}
	service, _ := parkingService(t, model)
	session := &runtimeSession{
		id: "s-budget", userID: "u-budget", ctx: context.Background(), cancel: func() {},
		events:       make(chan core.Event, 8),
		state:        core.SessionState{ID: "s-budget"},
		budget:       core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
		activeMillis: 1001,
		toolCounts:   make(map[string]int),
	}
	if _, err := service.runLoop(session); err == nil || !strings.Contains(err.Error(), "duration budget exhausted") {
		t.Fatalf("resumed session error = %v, want the accumulated active time to exhaust the budget", err)
	}
	if len(model.Requests) != 0 {
		t.Errorf("model calls = %d, want 0: the budget check runs before the turn", len(model.Requests))
	}
}

// Парковка — пауза, а не сбой: в логе она видна отдельной записью и без уровня ошибки.
func TestParkingIsLoggedAsPause(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}}
	service, _ := parkingService(t, model)
	var logged strings.Builder
	service.deps.Logger = slog.New(slog.NewTextHandler(&logged, nil))
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-log", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)
	if !strings.Contains(logged.String(), "session parked") {
		t.Errorf("parking is not logged as a pause:\n%s", logged.String())
	}
	if strings.Contains(logged.String(), "level=ERROR") {
		t.Errorf("parking is logged as a failure:\n%s", logged.String())
	}
}

func TestParkedSessionWithoutProcessIsDetached(t *testing.T) {
	service, storage := parkingService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-detached", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)
	parkingWaitParked(t, storage, session.ID, 2*time.Second)

	restarted := parkingServiceOver(t, storage, &llm.ScriptedClient{})
	if err := restarted.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); !errors.Is(err, ErrSessionDetached) {
		t.Fatalf("reply without attached front = %v, want ErrSessionDetached", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != string(core.StateWaiting) || state.PendingInput == nil {
		t.Errorf("detached pause = status %q pending %v, want untouched waiting with pending input", state.Status, state.PendingInput)
	}
}

func TestParkedSessionExpiresWithoutProcess(t *testing.T) {
	const ttl = 40 * time.Millisecond
	service, storage := parkingService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}})
	service.deps.Loop.ParkingTTLMillis = ttl.Milliseconds()
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-expiry-restart", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)
	parkingWaitParked(t, storage, session.ID, 2*time.Second)

	restarted := parkingServiceOver(t, storage, &llm.ScriptedClient{})
	time.Sleep(3 * ttl)
	if err := restarted.Reply(context.Background(), session.ID, core.Reply{Text: "computers"}); !errors.Is(err, ErrSessionExpired) {
		t.Errorf("reply after expiry without attached front = %v, want ErrSessionExpired", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != string(core.StateExpired) {
		t.Errorf("expired status = %q, want %q", state.Status, core.StateExpired)
	}
	if state.PendingInput != nil || state.ExpiresAtUnixMillis != 0 {
		t.Errorf("expired detached pause keeps state: pending=%v expires=%d", state.PendingInput, state.ExpiresAtUnixMillis)
	}
}

func TestParkedSessionStopWithoutProcessCancels(t *testing.T) {
	service, storage := parkingService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-stop-restart", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingEventOfKind(t, session.Events, core.EventInteraction)
	parkingWaitParked(t, storage, session.ID, 2*time.Second)

	restarted := parkingServiceOver(t, storage, &llm.ScriptedClient{})
	if err := restarted.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop without attached front: %v", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != string(core.StateCancelled) {
		t.Errorf("stopped detached pause = status %q, want %q", state.Status, core.StateCancelled)
	}
	if state.PendingInput != nil {
		t.Errorf("cancelled detached pause keeps pending input: %+v", state.PendingInput)
	}
}
