package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
)

// Каждый следующий запрос провайдера начинается с предыдущего контекста,
// включая турн после возобновления из паузы.
func TestProviderContextIsAppendOnlyAcrossTurnsAndResume(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "t-1", `{"query":"laptop"}`)},
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	service, _ := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-append", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, "u-append", core.Reply{Text: "computers"}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	if len(model.Requests) < 3 {
		t.Fatalf("provider requests = %d, want 3", len(model.Requests))
	}
	for i := 1; i < len(model.Requests); i++ {
		previous, current := model.Requests[i-1].Messages, model.Requests[i].Messages
		if len(current) < len(previous) {
			t.Fatalf("request %d shrank: %d < %d messages", i, len(current), len(previous))
		}
		if !sameMessages(current[:len(previous)], previous) {
			t.Fatalf("request %d rewrote the context sent by request %d", i, i-1)
		}
	}
}

// Системный промпт — отдельный вход запроса, а не сообщение истории: история
// остаётся историей диалога, продолжение несёт промпт запроса.
func TestSystemPromptStaysOutOfHistory(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("first")},
		{Message: answerMessage("second")},
	}}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 1})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-sys", Text: "one", SystemPrompt: "SYS"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	collectUntilCompleted(t, first.Events)
	second, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-sys", Text: "two", ConversationID: first.ConversationID, SystemPrompt: "SYS",
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	collectUntilCompleted(t, second.Events)

	for i, request := range model.Requests {
		if request.SystemPrompt != "SYS" {
			t.Fatalf("request %d system prompt = %q, want %q", i, request.SystemPrompt, "SYS")
		}
		if system := countSystem(request.Messages); system != 0 {
			t.Fatalf("request %d history carries %d system messages, want none: %+v", i, system, request.Messages)
		}
	}
	history := historyOf(t, storage, second.ID)
	if system := countSystem(history); system != 0 {
		t.Fatalf("stored history carries %d system messages, want none: %+v", system, history)
	}
	if !historyHasText(history, "one") || !historyHasText(history, "two") {
		t.Fatalf("stored history misses user messages: %+v", history)
	}
}

// Промпт уходит отдельным входом запроса; пустой промпт не передаётся.
func TestSystemPromptTravelsAsRequestInput(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("without")},
		{Message: answerMessage("with")},
	}}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 1})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	silent, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-plain", Text: "one"})
	if err != nil {
		t.Fatalf("start without prompt: %v", err)
	}
	collectUntilCompleted(t, silent.Events)
	silentRequest := model.Requests[len(model.Requests)-1]
	if silentRequest.SystemPrompt != "" {
		t.Fatalf("request without a prompt carries %q", silentRequest.SystemPrompt)
	}
	if system := countSystem(silentRequest.Messages); system != 0 {
		t.Fatalf("system messages without a prompt = %d, want none", system)
	}

	withPrompt, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-prompt", Text: "two", SystemPrompt: "PERSONA",
	})
	if err != nil {
		t.Fatalf("start with prompt: %v", err)
	}
	collectUntilCompleted(t, withPrompt.Events)
	request := model.Requests[len(model.Requests)-1]
	if request.SystemPrompt != "PERSONA" {
		t.Fatalf("request system prompt = %q, want %q", request.SystemPrompt, "PERSONA")
	}
	if len(request.Messages) == 0 || request.Messages[0].Role != core.RoleUser || request.Messages[0].Parts[0].Text != "two" {
		t.Fatalf("history opens with %+v, want the user text without a system message", request.Messages)
	}
}

// Смена промпта при продолжении диалога истории не касается: новый промпт идёт
// входом запроса, записанные сообщения не меняются и не дублируются.
func TestChangedSystemPromptReplacesRequestInput(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("first")},
		{Message: answerMessage("second")},
	}}
	service := newTestServiceLoop(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 0, MaxToolParallelism: 1})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	first, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-change", Text: "one", SystemPrompt: "FIRST",
	})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	collectUntilCompleted(t, first.Events)
	second, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-change", Text: "two", ConversationID: first.ConversationID, SystemPrompt: "SECOND",
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	collectUntilCompleted(t, second.Events)

	request := model.Requests[len(model.Requests)-1]
	if request.SystemPrompt != "SECOND" {
		t.Fatalf("continued request system prompt = %q, want %q", request.SystemPrompt, "SECOND")
	}
	if system := countSystem(request.Messages); system != 0 {
		t.Fatalf("continued history carries %d system messages, want none: %+v", system, request.Messages)
	}
	history := historyOf(t, storage, second.ID)
	if countSystem(history) != 0 {
		t.Fatalf("stored history carries system messages: %+v", history)
	}
	if len(history) != 4 {
		t.Fatalf("history = %d messages, want the two turns of the dialogue: %+v", len(history), history)
	}
}

func countSystem(messages []core.Message) int {
	count := 0
	for _, message := range messages {
		if message.Role == core.RoleSystem {
			count++
		}
	}
	return count
}

func sameMessages(left, right []core.Message) bool {
	leftJSON, leftErr := json.Marshal(left)
	rightJSON, rightErr := json.Marshal(right)
	return leftErr == nil && rightErr == nil && string(leftJSON) == string(rightJSON)
}

type swapHistoryStore struct {
	*store.Memory
	history []core.Message
}

func (s *swapHistoryStore) LoadHistory(ctx context.Context, conversationID string) ([]core.Message, error) {
	if s.history != nil {
		return append([]core.Message(nil), s.history...), nil
	}
	return s.Memory.LoadHistory(ctx, conversationID)
}

type compressedStore struct {
	*store.Memory
	context []core.Message
}

func (s *compressedStore) LoadContext(ctx context.Context, conversationID string) ([]core.Message, error) {
	if s.context != nil {
		return append([]core.Message(nil), s.context...), nil
	}
	return s.Memory.LoadContext(ctx, conversationID)
}

func newIndexedService(t *testing.T, storage *store.Memory, model llm.Client) *Engine {
	t.Helper()
	service := newEngine(t, Deps{
		LLM: model, Tools: staticProvider(testToolProvider{}), Sessions: storage, Plans: storage,
		Conversations: storage, SessionSink: storage, UsageSink: storage, Index: storage,
		Guard: passGuard{}, Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	return service
}

// Промпт паузы переживает рестарт процесса: возобновление берёт его из состояния.
func TestSystemPromptSurvivesPauseRestart(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}}
	before := newStoreService(t, storage, model)
	session, err := before.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-prompt-pause", Text: "find a laptop", SystemPrompt: "SAVED PERSONA",
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	parked, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}
	if parked.SystemPrompt != "SAVED PERSONA" {
		t.Fatalf("stored system prompt = %q, want %q", parked.SystemPrompt, "SAVED PERSONA")
	}

	resumedModel := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("laptops it is")}}}
	after := newStoreService(t, storage, resumedModel)
	attached, err := after.Attach(context.Background(), session.ID, "u-prompt-pause")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	if err := after.Reply(context.Background(), session.ID, "u-prompt-pause", core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, attached.Events, core.EventCompleted)
	if len(resumedModel.Requests) != 1 {
		t.Fatalf("resumed model requests = %d, want one turn", len(resumedModel.Requests))
	}
	request := resumedModel.Requests[0]
	if request.SystemPrompt != "SAVED PERSONA" {
		t.Fatalf("resumed request system prompt = %q, want the stored one", request.SystemPrompt)
	}
	if countSystem(request.Messages) != 0 {
		t.Fatalf("resumed history carries system messages: %+v", request.Messages)
	}
}

func seedStoredPause(t *testing.T, storage *store.Memory, state core.SessionState, history []core.Message) {
	t.Helper()
	if err := storage.CreateConversation(context.Background(), core.Conversation{
		ID: state.ConversationID, UserID: state.UserID, CreatedAtUnix: 1, UpdatedAtUnixMillis: 1,
	}); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	commitState(t, storage, state, history)
}

// Сокращённый контекст не ломает проверки: ремонт идёт по сырому логу, а модель
// получает свой контекст с результатами ремонта и новыми сообщениями.
func TestShortenedContextDoesNotBreakPauseChecks(t *testing.T) {
	storage := testMemoryStore()
	compressed := &compressedStore{Memory: storage}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("laptops it is")},
	}}
	service := newEngine(t, Deps{
		LLM: model, Tools: staticProvider(testToolProvider{}), Sessions: compressed, Plans: storage,
		Conversations: storage, SessionSink: storage, UsageSink: storage,
		Guard: passGuard{}, Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-compressed", Text: "find a laptop",
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}
	commitState(t, storage, state, []core.Message{toolMessage("search_market", "old-call", `{"query":"laptop"}`)})
	compressed.context = []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "summary of the dialogue"}}},
	}
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}}}
	if err := service.Reply(context.Background(), session.ID, "u-compressed", reply); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	history, err := storage.LoadHistory(context.Background(), session.ConversationID)
	if err != nil {
		t.Fatalf("load raw history: %v", err)
	}
	if got := countToolResults(history, "old-call"); got != 1 {
		t.Fatalf("raw history closing results of the old call = %d, want exactly one", got)
	}
	request := model.Requests[len(model.Requests)-1]
	if len(request.Messages) == 0 || !historyHasText(request.Messages, "summary of the dialogue") {
		t.Fatalf("model did not receive the compressed context: %+v", request.Messages)
	}
	if historyHasText(request.Messages, "find a laptop") {
		t.Fatalf("model received the raw history instead of the context: %+v", request.Messages)
	}
	if got := countToolResults(request.Messages, "old-call"); got != 1 {
		t.Fatalf("context closing results of the old call = %d, want exactly one", got)
	}
	result := toolResultFor(request.Messages, "ask-1")
	if result == nil || result.Error != "" || !strings.Contains(string(result.Output), "laptops") {
		t.Fatalf("context ask_user result = %+v, want the user reply", result)
	}
}

// Старый висящий вызов закрывается до проверки паузы и попадает в оба чтения.
func TestResumeClosesOldDanglingCall(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	service := newStoreService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-old-dangling", Text: "find a laptop",
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}
	commitState(t, storage, state, []core.Message{toolMessage("search_market", "old-call", `{"query":"laptop"}`)})
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}}}
	if err := service.Reply(context.Background(), session.ID, "u-old-dangling", reply); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	history, err := storage.LoadHistory(context.Background(), session.ConversationID)
	if err != nil {
		t.Fatalf("load raw history: %v", err)
	}
	if got := countToolResults(history, "old-call"); got != 1 {
		t.Fatalf("raw history closing results of the old call = %d, want exactly one", got)
	}
	contextMessages, err := storage.LoadContext(context.Background(), session.ConversationID)
	if err != nil {
		t.Fatalf("load context: %v", err)
	}
	if got := countToolResults(contextMessages, "old-call"); got != 1 {
		t.Fatalf("context closing results of the old call = %d, want exactly one", got)
	}
	request := model.Requests[len(model.Requests)-1]
	if got := countToolResults(request.Messages, "old-call"); got != 1 {
		t.Fatalf("model request closing results of the old call = %d, want exactly one", got)
	}
	result := toolResultFor(request.Messages, "ask-1")
	if result == nil || result.Error != "" || !strings.Contains(string(result.Output), "laptops") {
		t.Fatalf("expected call was closed instead of answered: %+v", result)
	}
}

// Ожидаемый вызов паузы ремонт не трогает: при привязке закрывается только старый.
func TestAttachKeepsExpectedPendingCallOpen(t *testing.T) {
	storage := testMemoryStore()
	state := storedParkedState()
	raw := append([]core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
		toolMessage("search_market", "old-call", `{"query":"laptop"}`),
	}, askUserCall("ask-1"))
	seedStoredPause(t, storage, state, raw)
	service := newStoreService(t, storage, &llm.ScriptedClient{})
	attached, err := service.Attach(context.Background(), state.ID, state.UserID)
	if err != nil {
		t.Fatalf("attach to a parked session with an old dangling call: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	history, err := storage.LoadHistory(context.Background(), state.ConversationID)
	if err != nil {
		t.Fatalf("load raw history: %v", err)
	}
	if got := countToolResults(history, "old-call"); got != 1 {
		t.Fatalf("old call closing results = %d, want exactly one", got)
	}
	if got := countToolResults(history, "ask-1"); got != 0 {
		t.Fatalf("expected call was closed by the repair: %d results", got)
	}
}

// Несогласованная пауза после захвата финализируется ошибкой: терминальный
// статус, без ожидаемого ввода, одна запись результата, повторный ответ отклонён.
func TestFailedResumeAfterCaptureFinalizesSession(t *testing.T) {
	storage := testMemoryStore()
	state := storedParkedState()
	seedStoredPause(t, storage, state, storedParkedHistory())
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("unreachable")}}}
	swap := &swapHistoryStore{Memory: storage}
	service := newEngine(t, Deps{
		LLM: model, Tools: staticProvider(testToolProvider{}), Sessions: swap, Plans: storage,
		Conversations: storage, SessionSink: storage, UsageSink: storage,
		Guard: passGuard{}, Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	attached, err := service.Attach(context.Background(), state.ID, state.UserID)
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	swap.history = []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}}}
	if err := service.Reply(context.Background(), state.ID, state.UserID, core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply was rejected at admission instead of failing the session: %v", err)
	}
	readKind(t, attached.Events, core.EventFailed)
	stored, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load finalized state: %v", err)
	}
	if stored.Status != core.StatusFailed {
		t.Fatalf("status after a failed resume = %q, want %q", stored.Status, core.StatusFailed)
	}
	if stored.PendingInput != nil || stored.PendingCallID != "" {
		t.Fatalf("failed session keeps pending input: %+v / %q", stored.PendingInput, stored.PendingCallID)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.StatusFailed {
		t.Fatalf("session results = %+v, want the single failed record", records)
	}
	if len(model.Requests) != 0 {
		t.Fatalf("model was called %d times for a session that failed before the loop", len(model.Requests))
	}
	if err := service.Reply(context.Background(), state.ID, state.UserID, core.Reply{Text: "again"}); err == nil {
		t.Fatal("repeated reply was accepted after the failure")
	} else if !errors.Is(err, ErrSessionNotFound) && !errors.Is(err, ErrSessionNotWaiting) {
		t.Fatalf("repeated reply error = %v, want an inapplicable reply", err)
	}
	if records := storage.SessionRecords(); len(records) != 1 {
		t.Fatalf("repeated reply wrote another result record: %+v", records)
	}
}

// Запуск в диалоге замещает сохранённую паузу через индекс: пауза вне памяти
// процесса помечается замещённой, её ожидаемый вызов закрывается как прерванный.
func TestStartSupersedesStoredPause(t *testing.T) {
	storage := testMemoryStore()
	state := storedParkedState()
	state.ID, state.ConversationID, state.UserID = "s-stored-pause", "c-stored-pause", "u-stored-pause"
	seedStoredPause(t, storage, state, storedParkedHistory())
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("fresh start done")}}}
	service := newIndexedService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: state.UserID, ConversationID: state.ConversationID, Text: "start over",
	})
	if err != nil {
		t.Fatalf("start over a stored pause: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	stored, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load stored pause: %v", err)
	}
	if stored.Status != core.StatusSuperseded {
		t.Fatalf("stored pause status = %q, want %q", stored.Status, core.StatusSuperseded)
	}
	if stored.PendingInput != nil || stored.PendingCallID != "" {
		t.Fatalf("superseded pause keeps pending input: %+v / %q", stored.PendingInput, stored.PendingCallID)
	}
	history, err := storage.LoadHistory(context.Background(), state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if got := countToolResults(history, "ask-1"); got != 1 {
		t.Fatalf("expected call closing results = %d, want exactly one", got)
	}
	if result := toolResultFor(history, "ask-1"); result == nil || result.Error == "" {
		t.Fatalf("expected call of the superseded pause = %+v, want an interrupted result", result)
	}
	firstRequest := model.Requests[0]
	if got := countToolResults(firstRequest.Messages, "ask-1"); got != 1 {
		t.Fatalf("model context closing results of the stored pause call = %d, want it visible", got)
	}
}

// Отказ подготовки не трогает сохранённую паузу: она остаётся в ожидании.
func TestFailedStartLeavesStoredPauseUntouched(t *testing.T) {
	storage := &countingStore{Memory: testMemoryStore()}
	state := storedParkedState()
	state.ID, state.ConversationID, state.UserID = "s-stored-keep", "c-stored-keep", "u-stored-keep"
	seedStoredPause(t, storage.Memory, state, storedParkedHistory())
	storage.failPlan.Store(true)
	service := newEngine(t, Deps{
		LLM: &llm.ScriptedClient{}, Tools: staticProvider(testToolProvider{}), Sessions: storage, Plans: storage,
		Conversations: storage, SessionSink: storage, UsageSink: storage, Index: storage,
		Guard: passGuard{}, Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	if _, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: state.UserID, ConversationID: state.ConversationID, Text: "start over",
	}); err == nil || !strings.Contains(err.Error(), "plan resolver unavailable") {
		t.Fatalf("failed start error = %v, want the resolver reason", err)
	}
	stored, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load stored pause: %v", err)
	}
	if stored.Status != core.StatusWaiting || stored.PendingInput == nil || stored.PendingCallID != "ask-1" {
		t.Fatalf("stored pause changed after a failed start: %+v", stored)
	}
	history, err := storage.LoadHistory(context.Background(), state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if got := countToolResults(history, "ask-1"); got != 0 {
		t.Fatalf("failed start wrote %d results for the stored pause call", got)
	}
}

// Без необязательного индекса сохранённая пауза не замещается запуском.
func TestStartWithoutIndexLeavesStoredPauseWaiting(t *testing.T) {
	storage := testMemoryStore()
	state := storedParkedState()
	state.ID, state.ConversationID, state.UserID = "s-stored-nil", "c-stored-nil", "u-stored-nil"
	seedStoredPause(t, storage, state, storedParkedHistory())
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("fresh start done")}}}
	service := newStoreService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: state.UserID, ConversationID: state.ConversationID, Text: "start over",
	})
	if err != nil {
		t.Fatalf("start without an index: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	stored, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load stored pause: %v", err)
	}
	if stored.Status != core.StatusWaiting || stored.PendingInput == nil {
		t.Fatalf("stored pause changed without an index: %+v", stored)
	}
}

// Новые сообщения прогона видны в обоих чтениях диалога.
func TestNewMessagesReachHistoryAndContext(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	service := newStoreService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-both-reads", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, "u-both-reads", core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	history, err := storage.LoadHistory(context.Background(), session.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	contextMessages, err := storage.LoadContext(context.Background(), session.ConversationID)
	if err != nil {
		t.Fatalf("load context: %v", err)
	}
	if len(history) < 4 || len(contextMessages) != len(history) {
		t.Fatalf("history = %d messages, context = %d, want both with the full turn", len(history), len(contextMessages))
	}
	if !historyHasText(contextMessages, "done") {
		t.Fatalf("context misses the new answer: %+v", contextMessages)
	}
	foundAnswer := false
	for _, message := range contextMessages {
		for _, part := range message.Parts {
			if part.ToolResult != nil && strings.Contains(string(part.ToolResult.Output), "laptops") {
				foundAnswer = true
			}
		}
	}
	if !foundAnswer {
		t.Fatalf("context misses the reply answer in the tool result: %+v", contextMessages)
	}
}
