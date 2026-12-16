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
	"github.com/trash2bin/agentygo/internal/control"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/prompts"
)

type jsonEntry struct {
	Key   string
	Value any
}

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

	if err := service.Reply(context.Background(), session.ID, "u-park-two-calls", core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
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
	session := &runtimeSession{budget: &sessionBudget{activeMillis: 500}}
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
	if err := service.Stop(context.Background(), session.ID, "u41"); err != nil {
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
	result := toolResultFor(historyOf(t, storage, session.ID), "ask-1")
	if result == nil || result.Error == "" {
		t.Fatalf("call of the disabled tool was not closed with an error: %+v", result)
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
	if err := service.Reply(context.Background(), session.ID, "u-repark-dup", reply); err != nil {
		t.Fatalf("first reply: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, "u-repark-dup", reply); err != nil {
		t.Fatalf("second reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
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

// Группа выключателей принадлежит сессии: пауза, паркованная ask_user, возобновляется
// под сервисом с выключенным умолчанием и сохраняет тул в наборе.
func TestParkedSessionKeepsItsOptionsAcrossServiceRebuild(t *testing.T) {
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
	if err := resumed.Reply(ctx, session.ID, "u-flag-flip", reply); err != nil {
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
	if !offeredToolNames(resumedModel.Requests[0])["ask_user"] {
		t.Fatal("resumed pause lost the ask_user tool its own group allowed")
	}
}

func TestServiceQuestionnaireToolAndCompletion(t *testing.T) {
	provider := &fakeProvider{}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{
		Responses: []llm.Response{
			{Message: toolMessage("ask_user", "ask-1", `{"free_text":[{"id":"category","title":"Which category?","required":true}]}`)},
			{Message: toolMessage("search_market", "search-1", `{"query":"laptop"}`)},
			{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "Found a laptop for $42."}}}, Usage: core.Usage{InputTokens: 10, OutputTokens: 5, CostUSD: 0.01}},
		},
		Events: [][]llm.StreamEvent{{}, {}, {{Kind: core.EventText, Text: "Found a laptop for $42."}}},
	}
	service := newTestService(t, model, provider, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find a laptop", Sources: []string{"demo"}})
	if err != nil {
		t.Fatal(err)
	}
	interaction := readKind(t, session.Events, core.EventInteraction)
	if interaction.Interaction == nil || len(interaction.Interaction.FreeText) != 1 {
		t.Fatalf("interaction = %+v", interaction)
	}
	if err := service.Reply(context.Background(), session.ID, "u1", core.Reply{Text: "computers"}); err != nil {
		t.Fatal(err)
	}
	finalText := readKind(t, session.Events, core.EventFinalText)
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result == nil || completed.Result.Status != core.StatusSucceeded || completed.Result.Turns != 3 || completed.Result.ToolCalls != 1 {
		t.Fatalf("completion = %+v", completed)
	}
	if provider.executes.Load() != 1 || finalText.Text != "Found a laptop for $42." {
		t.Fatalf("provider calls=%d final text=%q", provider.executes.Load(), finalText.Text)
	}
	if _, ok := service.session(session.ID); ok {
		t.Fatal("completed session remains active")
	}
}
