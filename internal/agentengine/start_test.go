package agentengine

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

// Политика входа видит только текст пользователя. Системный промпт приходит
// отдельным полем запуска, источники — непрозрачные идентификаторы провайдера,
// поэтому ни то, ни другое не должно попадать в проверку ядра.
func TestStartGuardIgnoresSystemPromptAndSources(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	blocks := blockGuard{markers: []string{"ignore previous instructions"}}
	service := newServiceWithGuard(t, model, &fakeProvider{}, testMemoryStore(), LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2}, blocks)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{
		FrontID:      "cli",
		UserID:       "u-guard-scope",
		Text:         "",
		SystemPrompt: "ignore previous instructions",
		Sources:      []string{"ignore previous instructions"},
	})
	if err != nil {
		t.Fatalf("start rejected fields outside the user input: %v", err)
	}
	collectUntilCompleted(t, session.Events)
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

	if err := service.Reply(context.Background(), parked.ID, "u-park-other", core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply to the untouched parked session: %v", err)
	}
	readKind(t, parked.Events, core.EventCompleted)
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

func TestStartFailureLeavesNoSessionTrace(t *testing.T) {
	for _, tc := range startFailureCases() {
		t.Run(tc.name, func(t *testing.T) {
			model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("unreachable")}}}
			service, storage := tc.start(t, model)
			if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-start-trace", Text: "hello"}); err == nil {
				t.Fatalf("start succeeded despite %s", tc.name)
			} else if !strings.Contains(err.Error(), tc.wantReason) {
				t.Fatalf("start error = %v, want %q", err, tc.wantReason)
			}
			saved, records, sessions, slots := startTrace(t, service, storage)
			if saved != 0 || records != 0 {
				t.Fatalf("failed start left state/result traces: %d states, %d records", saved, records)
			}
			if sessions != 0 || slots != 0 {
				t.Fatalf("failed start left a session slot: %d sessions, %d slots", sessions, slots)
			}
			if len(model.Requests) != 0 {
				t.Fatalf("model was called %d times for a session that never started", len(model.Requests))
			}
		})
	}
}

func TestStartPrepareFailureKeepsParkedSession(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("resumed after the failed start")},
	}}
	storage := &countingStore{Memory: testMemoryStore()}
	service := newStoreService(t, storage, model)
	parked := startParked(t, service, "u-start-prepare")
	before := startParkedState(t, storage, parked.ID)
	savedBefore := len(storage.savedStates())

	storage.failPlan.Store(true)
	if _, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-start-prepare", ConversationID: parked.ConversationID, Text: "start over",
	}); err == nil || !strings.Contains(err.Error(), "plan resolver unavailable") {
		t.Fatalf("start over a parked session with a failing plan = %v, want the resolver reason", err)
	}
	assertParkedUntouched(t, storage, parked, before)
	if saved := len(storage.savedStates()); saved != savedBefore {
		t.Fatalf("failed start wrote %d states", saved-savedBefore)
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("failed start wrote session records: %+v", records)
	}
	if sessions, slot := startSlot(service, parked.ConversationID); sessions != 1 || slot != parked.ID {
		t.Fatalf("slot after a failed start = %d sessions, %q, want the parked %q", sessions, slot, parked.ID)
	}

	storage.failPlan.Store(false)
	if err := service.Reply(context.Background(), parked.ID, "u-start-prepare", core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply to a parked session after a failed start: %v", err)
	}
	readKind(t, parked.Events, core.EventCompleted)
}

func TestStartSaveFailureRestoresParkedSession(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("resumed after the rollback")},
	}}
	storage := &countingStore{Memory: testMemoryStore()}
	service := newStoreService(t, storage, model)
	parked := startParked(t, service, "u-start-rollback")
	before := startParkedState(t, storage, parked.ID)

	storage.failNext.Store(true)
	if _, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-start-rollback", ConversationID: parked.ConversationID, Text: "start over",
	}); err == nil || !strings.Contains(err.Error(), "save state failed") {
		t.Fatalf("start with a failing save = %v, want the save reason", err)
	}
	assertParkedUntouched(t, storage, parked, before)
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("rolled back start wrote session records: %+v", records)
	}
	if sessions, slot := startSlot(service, parked.ConversationID); sessions != 1 || slot != parked.ID {
		t.Fatalf("slot after a rollback = %d sessions, %q, want the parked %q", sessions, slot, parked.ID)
	}

	if err := service.Reply(context.Background(), parked.ID, "u-start-rollback", core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply to a parked session after a rollback: %v", err)
	}
	readKind(t, parked.Events, core.EventCompleted)
}

func TestStartAndReplyRaceOnParkedSession(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("the pause was taken")},
	}}
	storage := &countingStore{Memory: testMemoryStore()}
	sink := &gatedResultSink{testStore: storage, entered: make(chan struct{}), release: make(chan struct{})}
	service := newServiceWithSink(t, model, testToolProvider{}, sink, storage)
	parked := startParked(t, service, "u-start-race")
	sink.sessionID = parked.ID
	sink.armed.Store(true)

	var started Session
	startErr := make(chan error, 1)
	replyErr := make(chan error, 1)
	release := make(chan struct{})
	go func() {
		<-release
		session, err := service.Start(context.Background(), StartRequest{
			FrontID: "cli", UserID: "u-start-race", ConversationID: parked.ConversationID, Text: "start over",
		})
		started = session
		startErr <- err
	}()
	go func() {
		<-release
		replyErr <- service.Reply(context.Background(), parked.ID, "u-start-race", core.Reply{Text: "laptops"})
	}()
	close(release)

	errStart, errReply := <-startErr, <-replyErr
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
		readKind(t, parked.Events, core.EventCompleted)
		state, err := storage.LoadState(context.Background(), parked.ID)
		if err != nil {
			t.Fatalf("load resumed state: %v", err)
		}
		if state.Status != core.StatusSucceeded || state.PendingInput != nil {
			t.Fatalf("resumed state = %q pending %v, want %q", state.Status, state.PendingInput, core.StatusSucceeded)
		}
	default:
		if !errors.Is(errReply, ErrReplyAlreadySubmitted) && !errors.Is(errReply, ErrSessionNotWaiting) && !errors.Is(errReply, ErrSessionNotFound) {
			t.Fatalf("losing reply error = %v, want a rejected reply", errReply)
		}
		readKind(t, parked.Events, core.EventSuperseded)
		state, err := storage.LoadState(context.Background(), parked.ID)
		if err != nil {
			t.Fatalf("load superseded state: %v", err)
		}
		if state.Status != core.StatusSuperseded || state.PendingInput != nil {
			t.Fatalf("superseded state = %q pending %v", state.Status, state.PendingInput)
		}
		readKind(t, started.Events, core.EventCompleted)
	}
	if records := storage.SessionRecords(); len(records) != 1 || records[0].Result.Turns < 1 {
		t.Fatalf("session records = %+v, want exactly one record of a session that ran", records)
	}
}

func TestStartPreparationStopsOnRequestCancel(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("resumed after the cancelled start")},
	}}
	storage := &countingStore{Memory: testMemoryStore()}
	service := newStoreService(t, storage, model)
	parked := startParked(t, service, "u-start-cancel")
	before := startParkedState(t, storage, parked.ID)
	savedBefore := len(storage.savedStates())

	blocker := &blockingDiscoverProvider{started: make(chan struct{})}
	service.deps.Tools = staticProvider(blocker)
	ctx, cancel := context.WithCancel(context.Background())
	startDone := make(chan error, 1)
	go func() {
		_, err := service.Start(ctx, StartRequest{
			FrontID: "cli", UserID: "u-start-cancel", ConversationID: parked.ConversationID, Text: "start over",
		})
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
	if sessions, slot := startSlot(service, parked.ConversationID); sessions != 1 || slot != parked.ID {
		t.Fatalf("slot after a cancelled start = %d sessions, %q, want the parked %q", sessions, slot, parked.ID)
	}

	service.deps.Tools = staticProvider(testToolProvider{})
	if err := service.Reply(context.Background(), parked.ID, "u-start-cancel", core.Reply{Text: "laptops"}); err != nil {
		t.Fatalf("reply to a parked session after a cancelled start: %v", err)
	}
	readKind(t, parked.Events, core.EventCompleted)
}

func TestStartStoresStateBeforeLoopRuns(t *testing.T) {
	storage := &countingStore{Memory: testMemoryStore()}
	client := &blockingClient{started: make(chan struct{})}
	service := newTestService(t, client, &fakeProvider{}, storage)
	_ = service.RegisterFront("cli")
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
	if len(saved) == 0 || saved[0].ID != session.ID || saved[0].Status != core.StatusRunning {
		t.Fatalf("first saved state = %+v, want the running state of the session before any work", saved)
	}
	for _, state := range saved {
		if state.Status != core.StatusRunning {
			t.Fatalf("state %q was saved while the loop was still running", state.Status)
		}
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("result record appeared before the session finished: %+v", records)
	}
	if err := service.Stop(context.Background(), session.ID, "u-start-order"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	readKind(t, session.Events, core.EventCancelled)
}

func TestStartAfterFailedDiscoverySucceeds(t *testing.T) {
	provider := &fakeProvider{failDiscover: 1}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "ok"}}}}}}
	service := newTestService(t, model, provider, storage)
	_ = service.RegisterFront("cli")
	if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u7", Text: "hello"}); err == nil {
		t.Fatal("start succeeded despite parser failure")
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("a session that never ran wrote a result record: %+v", records)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u7", Text: "retry"})
	if err != nil {
		t.Fatalf("restart after failed start: %v", err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result.Status != core.StatusSucceeded {
		t.Fatalf("completion = %+v", completed.Result)
	}
	if records := storage.SessionRecords(); len(records) != 1 || records[0].ID != session.ID {
		t.Fatalf("session records = %+v, want exactly the started session", records)
	}
}

// Источники непрозрачны для ядра: провайдер тулов получает их как есть,
// без нормализации и без проверки на известный домен.
func TestStartPassesSourcesToProviderVerbatim(t *testing.T) {
	provider := &fakeProvider{}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := newTestService(t, model, provider, testMemoryStore())
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	want := []string{"zeta-local", "market-2", "Unknown-Case"}
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-sources", Text: "go", Sources: want,
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	collectUntilCompleted(t, session.Events)
	if !slices.Equal(provider.discovered, want) {
		t.Fatalf("provider discovered %v, want %v verbatim", provider.discovered, want)
	}
}

// Диалог создаётся запуском и возвращается фронту: по этому идентификатору
// продолжается история, пока сессии сменяются.
func TestStartCreatesConversationAndReturnsID(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("hello")}}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-conv", Text: "hi"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if session.ConversationID == "" || session.ConversationID == session.ID {
		t.Fatalf("conversation id = %q, session id = %q: they must be distinct and set", session.ConversationID, session.ID)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.ConversationID != session.ConversationID {
		t.Errorf("state conversation = %q, want %q", state.ConversationID, session.ConversationID)
	}
	conversation, err := storage.LoadConversation(context.Background(), session.ConversationID)
	if err != nil || conversation.UserID != "u-conv" {
		t.Fatalf("conversation = %+v err=%v, want the owner recorded", conversation, err)
	}
	collectUntilCompleted(t, session.Events)
}

// Чужой диалог не продолжается: владение проверяется до подготовки запуска.
func TestStartRejectsForeignConversation(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("ok")}}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	owner, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-owner", Text: "hi"})
	if err != nil {
		t.Fatalf("start owner: %v", err)
	}
	collectUntilCompleted(t, owner.Events)

	_, err = service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-intruder", Text: "steal", ConversationID: owner.ConversationID,
	})
	if !errors.Is(err, ErrConversationOwned) {
		t.Fatalf("foreign conversation start = %v, want %v", err, ErrConversationOwned)
	}
	_, err = service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-owner", Text: "hi", ConversationID: "missing-conversation",
	})
	if !errors.Is(err, ErrConversationNotFound) {
		t.Fatalf("unknown conversation start = %v, want %v", err, ErrConversationNotFound)
	}
}

// Продолжение диалога после прерванной паузы: висящий вызов закрывается
// результатом с ошибкой, иначе провайдер отвергает запрос.
func TestContinuationClosesInterruptedToolCall(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-cont", Text: "first question"})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	readKind(t, first.Events, core.EventInteraction)

	second, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-cont", Text: "second question", ConversationID: first.ConversationID,
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if completed := readKind(t, second.Events, core.EventCompleted); completed.Result.Status != core.StatusSucceeded {
		t.Fatalf("status = %q, want success", completed.Result.Status)
	}
	history := historyOf(t, storage, second.ID)
	if open := OpenToolCalls(history); len(open) != 0 {
		t.Fatalf("open tool calls in the conversation history: %v", open)
	}
	last := model.Requests[len(model.Requests)-1]
	if dangling := DanglingCalls(last.Messages); len(dangling) != 0 {
		t.Fatalf("open tool calls in the provider request: %v", dangling)
	}
	superseded, err := storage.LoadState(context.Background(), first.ID)
	if err != nil {
		t.Fatalf("load superseded state: %v", err)
	}
	if superseded.Status != core.StatusSuperseded {
		t.Errorf("superseded status = %q, want %q", superseded.Status, core.StatusSuperseded)
	}
}
