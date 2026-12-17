package agentengine

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
)

type countingPlans struct {
	store.PlanResolver
	calls atomic.Int32
}

func (p *countingPlans) ResolveBudget(ctx context.Context, userID string) (core.Budget, error) {
	p.calls.Add(1)
	return p.PlanResolver.ResolveBudget(ctx, userID)
}

type gatedClient struct {
	once    sync.Once
	started chan struct{}
	calls   atomic.Int32
}

func (c *gatedClient) Stream(ctx context.Context, _ llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
	c.calls.Add(1)
	c.once.Do(func() { close(c.started) })
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func newPlansService(t *testing.T, model llm.Client, storage *store.Memory, plans store.PlanResolver) *Engine {
	t.Helper()
	service := newEngine(t, Deps{
		LLM: model, Tools: staticProvider(testToolProvider{}), Sessions: storage, Plans: plans,
		Conversations: storage, SessionSink: storage, UsageSink: storage, Guard: passGuard{},
		Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	return service
}

func TestStartRequestBudgetSkipsPlanResolver(t *testing.T) {
	storage := testMemoryStore()
	plans := &countingPlans{PlanResolver: storage}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("requested budget done")},
		{Message: answerMessage("resolved budget done")},
	}}
	service := newPlansService(t, model, storage, plans)
	budget := core.Budget{MaxTurns: 3, MaxDurationMillis: 30_000, Model: "requested", Pool: "paid"}

	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-request-budget", Text: "hello", Budget: &budget,
	})
	if err != nil {
		t.Fatalf("start with a request budget: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	if calls := plans.calls.Load(); calls != 0 {
		t.Fatalf("plan resolver calls = %d, want none when the request carries a budget", calls)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Budget.Model != "requested" || state.Budget.Pool != "paid" || state.Budget.MaxTurns != 3 {
		t.Fatalf("session budget = %+v, want the request budget", state.Budget)
	}

	resolved, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-request-budget", Text: "hello again",
	})
	if err != nil {
		t.Fatalf("start without a budget: %v", err)
	}
	readKind(t, resolved.Events, core.EventCompleted)
	if calls := plans.calls.Load(); calls != 1 {
		t.Fatalf("plan resolver calls = %d, want 1 for a request without a budget", calls)
	}
	state, err = storage.LoadState(context.Background(), resolved.ID)
	if err != nil {
		t.Fatalf("load resolved state: %v", err)
	}
	if state.Budget.Model != "fake" || state.Budget.MaxTurns != 5 {
		t.Fatalf("resolved budget = %+v, want the default plan", state.Budget)
	}
}

func TestStartRequestBudgetMustBeComplete(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("unreachable")}}}
	service := newPlansService(t, model, storage, storage)
	incomplete := core.Budget{MaxTurns: 3, Model: "requested"}

	if _, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-request-incomplete", Text: "hello", Budget: &incomplete,
	}); err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("incomplete request budget error = %v, want a preparation error", err)
	}
	if len(model.Requests) != 0 {
		t.Fatalf("model was called %d times for a session that never started", len(model.Requests))
	}
	if conversations, err := storage.ListConversations(context.Background(), "u-request-incomplete"); err != nil || len(conversations) != 0 {
		t.Fatalf("conversations left by a failed start = %+v (%v)", conversations, err)
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("session records left by a failed start = %+v", records)
	}
}

func ephemeralRouterService(t *testing.T, client llm.Client, storage *store.Memory) *Engine {
	t.Helper()
	registry, err := llm.DecodeRegistry(strings.NewReader(usageTotalsRegistry))
	if err != nil {
		t.Fatal(err)
	}
	router, err := llm.NewRouter(registry, map[string]llm.Client{"p1": client}, storage, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	return newTestService(t, router, &fakeProvider{}, storage)
}

func TestEphemeralSessionLeavesNoDialogueHistoryOrState(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{
		Message: answerMessage("background done"),
		Usage:   core.Usage{InputTokens: 12, OutputTokens: 8},
	}}}
	service := ephemeralRouterService(t, model, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-ephemeral", Text: "background", Ephemeral: true,
	})
	if err != nil {
		t.Fatalf("ephemeral start: %v", err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result == nil || completed.Result.Status != core.StatusSucceeded {
		t.Fatalf("ephemeral result = %+v, want success", completed.Result)
	}
	if conversations, err := storage.ListConversations(context.Background(), "u-ephemeral"); err != nil || len(conversations) != 0 {
		t.Fatalf("ephemeral session left conversations: %+v (%v)", conversations, err)
	}
	if _, err := storage.LoadConversation(context.Background(), session.ConversationID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ephemeral conversation lookup = %v, want not found", err)
	}
	if history, err := storage.LoadHistory(context.Background(), session.ConversationID); err != nil || len(history) != 0 {
		t.Fatalf("ephemeral history = %+v (%v), want empty", history, err)
	}
	if _, err := storage.LoadState(context.Background(), session.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ephemeral state lookup = %v, want not found", err)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].ID != session.ID || records[0].Result.Status != core.StatusSucceeded {
		t.Fatalf("ephemeral result records = %+v, want the single succeeded record", records)
	}
	if usage := storage.UsageRecords(); len(usage) != 1 || usage[0].SessionID != session.ID {
		t.Fatalf("ephemeral usage records = %+v, want the attempt record", usage)
	}
}

// Эфемерная сессия не видит историю диалогов пользователя: в запрос идёт только текст запуска.
func TestEphemeralSessionDoesNotReadUserHistory(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("dialogue answer")},
		{Message: answerMessage("background answer")},
	}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	conversation, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-ephemeral-history", Text: "remember this"})
	if err != nil {
		t.Fatalf("dialogue start: %v", err)
	}
	readKind(t, conversation.Events, core.EventCompleted)

	background, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-ephemeral-history", Text: "fresh background", Ephemeral: true,
	})
	if err != nil {
		t.Fatalf("ephemeral start: %v", err)
	}
	readKind(t, background.Events, core.EventCompleted)
	if len(model.Requests) != 2 {
		t.Fatalf("model requests = %d, want two turns", len(model.Requests))
	}
	for _, message := range model.Requests[1].Messages {
		for _, part := range message.Parts {
			if strings.Contains(part.Text, "remember this") {
				t.Fatalf("ephemeral request carries the dialogue history: %+v", model.Requests[1].Messages)
			}
		}
	}
}

func TestEphemeralSessionHasNoControlTool(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-ephemeral-tool", Text: "hello", Ephemeral: true,
	})
	if err != nil {
		t.Fatalf("ephemeral start: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	if len(model.Requests) != 1 {
		t.Fatalf("model requests = %d, want one turn", len(model.Requests))
	}
	if offeredToolNames(model.Requests[0])["ask_user"] {
		t.Fatalf("ephemeral session offers ask_user: %+v", model.Requests[0].Tools)
	}
}

func TestEphemeralWithConversationIDIsRejected(t *testing.T) {
	storage := &countingStore{Memory: testMemoryStore()}
	service := newStoreService(t, storage, &llm.ScriptedClient{})
	_, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-ephemeral-id", ConversationID: "c-existing", Text: "hello", Ephemeral: true,
	})
	if err == nil {
		t.Fatal("ephemeral start with a conversation id was accepted")
	}
	if saved := len(storage.savedStates()); saved != 0 {
		t.Fatalf("rejected ephemeral start wrote %d states", saved)
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Fatalf("rejected ephemeral start wrote session records: %+v", records)
	}
	if conversations, err := storage.ListConversations(context.Background(), "u-ephemeral-id"); err != nil || len(conversations) != 0 {
		t.Fatalf("rejected ephemeral start left conversations: %+v (%v)", conversations, err)
	}
}

func TestStateReadsLiveSessionFromMemoryWithoutSideEffects(t *testing.T) {
	storage := testMemoryStore()
	client := &gatedClient{started: make(chan struct{})}
	service := newStoreService(t, storage, client)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-state-live", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not reach the model")
	}
	runtime, ok := service.session(session.ID)
	if !ok {
		t.Fatal("live session is missing from memory")
	}
	events := runtime.events
	active := service.Active(session.ConversationID, "u-state-live")
	live, err := service.State(context.Background(), session.ID, "u-state-live")
	if err != nil {
		t.Fatalf("state of a live session: %v", err)
	}
	if live.Status != core.StatusRunning || live.ConversationID != session.ConversationID {
		t.Fatalf("live state = %+v, want running in %q", live, session.ConversationID)
	}
	stored, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load stored state: %v", err)
	}
	if live.Turns <= stored.Turns {
		t.Fatalf("live turns = %d, stored snapshot turns = %d: state came from the store, not memory", live.Turns, stored.Turns)
	}
	if _, err := service.State(context.Background(), session.ID, "someone-else"); !errors.Is(err, ErrSessionOwned) {
		t.Fatalf("state of a foreign live session = %v, want ErrSessionOwned", err)
	}
	again, err := service.State(context.Background(), session.ID, "u-state-live")
	if err != nil {
		t.Fatalf("second state read: %v", err)
	}
	if again.CommitSeq != live.CommitSeq {
		t.Fatalf("state read moved CommitSeq from %d to %d", live.CommitSeq, again.CommitSeq)
	}
	if runtime.events != events {
		t.Fatal("reading the state rebound the session event channel")
	}
	if client.calls.Load() != 1 {
		t.Fatalf("model calls after state reads = %d, want the single running call", client.calls.Load())
	}
	if !active {
		t.Fatal("Active is false while the loop is running")
	}
	if err := service.Stop(context.Background(), session.ID, "u-state-live"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	readKind(t, session.Events, core.EventCancelled)
	if service.Active(session.ConversationID, "u-state-live") {
		t.Fatal("Active is true after the session finished")
	}
}

func TestStateReadsFinishedSessionFromStore(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := newStoreService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-state-finished", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	state, err := service.State(context.Background(), session.ID, "u-state-finished")
	if err != nil {
		t.Fatalf("state of a finished session: %v", err)
	}
	if state.Status != core.StatusSucceeded || state.ConversationID != session.ConversationID || state.Turns < 1 {
		t.Fatalf("finished state = %+v, want the stored succeeded snapshot", state)
	}
	if _, err := service.State(context.Background(), session.ID, "someone-else"); !errors.Is(err, ErrSessionOwned) {
		t.Fatalf("state of a foreign finished session = %v, want ErrSessionOwned", err)
	}
	if _, err := service.State(context.Background(), "missing-session", "u-state-finished"); !errors.Is(err, ErrSessionNotFound) {
		t.Fatalf("state of a missing session = %v, want ErrSessionNotFound", err)
	}
}

func TestActiveIsFalseAtPauseAndDoesNotKnowForeignConversations(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}}
	service, _ := newParkedService(t, model)
	parked, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-active-park", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, parked.Events, core.EventInteraction)
	if service.Active(parked.ConversationID, "u-active-park") {
		t.Fatal("parked session is reported as active")
	}
	if service.Active("conversation-of-another-process", "u-active-park") {
		t.Fatal("unknown conversation is reported as active")
	}
	if err := service.Stop(context.Background(), parked.ID, "u-active-park"); err != nil {
		t.Fatalf("stop parked: %v", err)
	}
	readKind(t, parked.Events, core.EventCancelled)
	if service.Active(parked.ConversationID, "u-active-park") {
		t.Fatal("finished session is reported as active")
	}
}

// Отказ по владению диалогом и занятость диалога не путаются с ёмкостью приёма.
func TestConversationOwnershipAndBusyOutrankAdmission(t *testing.T) {
	storage := testMemoryStore()
	client := &gatedClient{started: make(chan struct{})}
	service := oneSlotService(t, client, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	owner, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-owner", Text: "first"})
	if err != nil {
		t.Fatalf("owner start: %v", err)
	}
	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not reach the model")
	}
	_, err = service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-foreign", ConversationID: owner.ConversationID, Text: "hijack",
	})
	if !errors.Is(err, ErrConversationOwned) {
		t.Fatalf("start into a foreign conversation over capacity = %v, want ErrConversationOwned", err)
	}
	_, err = service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-owner", ConversationID: owner.ConversationID, Text: "again",
	})
	if !errors.Is(err, ErrActiveSession) {
		t.Fatalf("start into a busy conversation over capacity = %v, want ErrActiveSession", err)
	}
	if err := service.Stop(context.Background(), owner.ID, "u-owner"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	readKind(t, owner.Events, core.EventCancelled)
}

// Запаркованная сессия активной не считается (её замещает новый Start в том же диалоге),
// поэтому слот держит только идущая работа, и только в своём диалоге.
func TestServiceRejectsConcurrentSessionInSameConversation(t *testing.T) {
	provider := &fakeProvider{}
	client := &blockingClient{started: make(chan struct{})}
	service := newTestService(t, client, provider, testMemoryStore())
	_ = service.RegisterFront("cli")
	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u3", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("model call did not start")
	}
	if _, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u3", ConversationID: first.ConversationID, Text: "again",
	}); !errors.Is(err, ErrActiveSession) {
		t.Fatalf("active session error = %v", err)
	}
	_ = service.Stop(context.Background(), first.ID, "u3")
	readKind(t, first.Events, core.EventCancelled)
}

// Диалоги одного пользователя независимы: второй диалог стартует при исполняющемся первом.
func TestServiceRunsTwoConversationsOfSameUserInParallel(t *testing.T) {
	provider := &fakeProvider{}
	client := &blockingClient{started: make(chan struct{})}
	service := newTestService(t, client, provider, testMemoryStore())
	_ = service.RegisterFront("cli")
	first, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-parallel", Text: "first dialogue"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("model call did not start")
	}
	second, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-parallel", Text: "second dialogue"})
	if err != nil {
		t.Fatalf("second conversation of the same user = %v, want success", err)
	}
	if first.ConversationID == second.ConversationID {
		t.Fatalf("two starts without a conversation id shared %q", first.ConversationID)
	}
	if !service.Active(first.ConversationID, "u-parallel") || !service.Active(second.ConversationID, "u-parallel") {
		t.Fatalf("active by conversation = %v/%v, want both running",
			service.Active(first.ConversationID, "u-parallel"), service.Active(second.ConversationID, "u-parallel"))
	}
	_ = service.Stop(context.Background(), first.ID, "u-parallel")
	_ = service.Stop(context.Background(), second.ID, "u-parallel")
	readKind(t, first.Events, core.EventCancelled)
	readKind(t, second.Events, core.EventCancelled)
}

func TestStateReadsLiveCountersDuringToolCalls(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-1", `{"query":"laptop"}`)},
		{Message: toolMessage("search_market", "call-2", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	provider := &fakeProvider{delay: 20 * time.Millisecond}
	service := newServiceWithProvider(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-state-tools", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	done := make(chan struct{})
	var wg sync.WaitGroup
	liveReads := 0
	wg.Add(1)
	go func() {
		defer wg.Done()
		for {
			select {
			case <-done:
				return
			default:
			}
			state, err := service.State(context.Background(), session.ID, "u-state-tools")
			if err != nil {
				t.Errorf("state of a live session: %v", err)
				return
			}
			if state.Status != core.StatusRunning {
				return
			}
			liveReads++
			_ = state.ToolCounts
		}
	}()
	collectUntilCompleted(t, session.Events)
	close(done)
	wg.Wait()
	if liveReads == 0 {
		t.Fatal("the reader never observed the running session")
	}
	state, err := service.State(context.Background(), session.ID, "u-state-tools")
	if err != nil {
		t.Fatalf("state after completion: %v", err)
	}
	if state.ToolCalls != 2 || state.ToolCounts["search_market"] != 2 {
		t.Errorf("stored counters = calls %d counts %+v, want 2 search_market calls", state.ToolCalls, state.ToolCounts)
	}
}

func TestStartRejectsBudgetWithoutPool(t *testing.T) {
	storage := testMemoryStore()
	missing := core.Budget{MaxTurns: 3, MaxDurationMillis: 60_000, Model: "requested"}
	service := newTestService(t, &llm.ScriptedClient{}, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	_, err := service.Start(context.Background(), StartRequest{
		FrontID: "cli", UserID: "u-request-no-pool", Text: "hello", Budget: &missing,
	})
	if err == nil || !strings.Contains(err.Error(), "incomplete") {
		t.Fatalf("budget without pool error = %v, want a preparation error", err)
	}
	if conversations, err := storage.ListConversations(context.Background(), "u-request-no-pool"); err != nil || len(conversations) != 0 {
		t.Fatalf("rejected start left conversations: %+v err=%v", conversations, err)
	}
}
