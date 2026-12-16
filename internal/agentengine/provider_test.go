package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/tools"
)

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
	runtime, ok := engine.session(session.ID)
	if !ok {
		t.Fatal("session missing")
	}
	if !runtime.toolSet.IsControl("ask_user") {
		t.Fatalf("name ask_user no longer belongs to the control tool: %+v", runtime.toolSet.Discover())
	}
	if err := engine.Reply(context.Background(), session.ID, "u-shadow", core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
}

type scopeRecord struct {
	ref  core.SessionRef
	tool string
}

type scopeFactory struct {
	mu        sync.Mutex
	calls     int
	discovers int
	log       []scopeRecord
}

func (f *scopeFactory) factory(ref core.SessionRef) tools.ToolProvider {
	f.mu.Lock()
	f.calls++
	f.mu.Unlock()
	return &scopedProvider{ref: ref, factory: f}
}

func (f *scopeFactory) callCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func (f *scopeFactory) discoverCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.discovers
}

func (f *scopeFactory) records() []scopeRecord {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]scopeRecord(nil), f.log...)
}

type scopedProvider struct {
	ref     core.SessionRef
	factory *scopeFactory
}

func (p *scopedProvider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	p.factory.mu.Lock()
	p.factory.discovers++
	p.factory.mu.Unlock()
	return []core.ToolDef{searchMarketDef()}, nil
}

func (p *scopedProvider) Execute(_ context.Context, name string, _ json.RawMessage) (json.RawMessage, error) {
	p.factory.mu.Lock()
	p.factory.log = append(p.factory.log, scopeRecord{ref: p.ref, tool: name})
	p.factory.mu.Unlock()
	return json.RawMessage(`{"listings":[]}`), nil
}

func searchMarketDef() core.ToolDef {
	return core.ToolDef{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 30_000,
	}
}

func newScopeEngine(t *testing.T, model llm.Client, factory func(core.SessionRef) tools.ToolProvider) (*Engine, testStore) {
	t.Helper()
	storage := testMemoryStore()
	return newScopeEngineOn(t, storage, model, factory), storage
}

func newScopeEngineOn(t *testing.T, storage testStore, model llm.Client, factory func(core.SessionRef) tools.ToolProvider) *Engine {
	t.Helper()
	service := newEngine(t, Deps{
		LLM: model, Tools: factory, Sessions: storage, Plans: storage, Conversations: storage,
		SessionSink: storage, UsageSink: storage, Guard: passGuard{}, Meter: meter.NewMemory(),
		Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	return service
}

// Фабрика, вернувшая nil, валит старт, а не подставляет провайдера по умолчанию:
// тихий откат в чужой скоуп — ровно тот дефект, который закрывается адресацией.
func TestNilProviderFailsStart(t *testing.T) {
	factory := &scopeFactory{}
	var served atomic.Int32
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("first")},
		{Message: answerMessage("second")},
	}}
	service, _ := newScopeEngine(t, model, func(ref core.SessionRef) tools.ToolProvider {
		if served.Add(1) == 1 {
			return nil
		}
		return factory.factory(ref)
	})
	if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-nil-provider", Text: "find a laptop"}); err == nil ||
		!strings.Contains(err.Error(), "tool provider factory returned nil") {
		t.Fatalf("start with a nil provider = %v, want the factory error", err)
	}
	if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-nil-provider", Text: "find a laptop"}); err != nil {
		t.Fatalf("start after the refused one: %v", err)
	}
}

// Фабрика зовётся один раз за жизнь сессии: возобновление из паузы переиспользует
// экземпляр, а адрес вызова остаётся тем же, что и до паузы.
func TestProviderRefSurvivesParkAndResume(t *testing.T) {
	factory := &scopeFactory{}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-1", `{"query":"laptop"}`)},
		{Message: askUserCall("ask-1")},
		{Message: toolMessage("search_market", "call-2", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	service, _ := newScopeEngine(t, model, factory.factory)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-scope", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, "u-scope", core.Reply{
		Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}},
	}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if terminal := readTerminal(t, session.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the resumed turn completed", terminal.Kind)
	}
	if got := factory.callCount(); got != 1 {
		t.Fatalf("factory calls = %d, want one provider per session", got)
	}
	records := factory.records()
	if len(records) != 2 {
		t.Fatalf("tool executions = %d, want one before the pause and one after", len(records))
	}
	want := core.SessionRef{SessionID: session.ID, UserID: "u-scope", ConversationID: session.ConversationID}
	for _, record := range records {
		if record.ref != want {
			t.Fatalf("tool ran in %+v, want the session address %+v", record.ref, want)
		}
	}
}

// После рестарта процесса адрес собирается из store: возобновление запаркованной
// сессии получает те же идентификаторы, что и до падения.
func TestAttachAfterRestartKeepsStoredAddress(t *testing.T) {
	ctx := context.Background()
	first := &scopeFactory{}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}}
	service, storage := newScopeEngine(t, model, first.factory)
	session, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-restart", Text: "pick a category"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)

	second := &scopeFactory{}
	resumedModel := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-2", `{"query":"laptop"}`)},
		{Message: answerMessage("done")},
	}}
	restarted := newScopeEngineOn(t, storage, resumedModel, second.factory)
	attached, err := restarted.Attach(ctx, session.ID, "u-restart")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	if err := restarted.Reply(ctx, session.ID, "u-restart", core.Reply{
		Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}},
	}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if terminal := readTerminal(t, attached.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the resumed turn completed", terminal.Kind)
	}
	records := second.records()
	if len(records) != 1 {
		t.Fatalf("tool executions = %d, want the call after the restart", len(records))
	}
	want := core.SessionRef{SessionID: session.ID, UserID: "u-restart", ConversationID: session.ConversationID}
	if records[0].ref != want {
		t.Fatalf("tool ran in %+v, want the stored address %+v", records[0].ref, want)
	}
}

// Модель не может выбрать адрес: подставленные в аргументы идентификаторы не проходят
// схему тула и до провайдера не доходят.
func TestModelCannotForgeToolAddress(t *testing.T) {
	factory := &scopeFactory{}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "call-forged",
			`{"query":"laptop","user_id":"u-other","conversation_id":"c-other"}`)},
		{Message: answerMessage("done")},
	}}
	service, storage := newScopeEngine(t, model, factory.factory)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-owner", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)
	if records := factory.records(); len(records) != 0 {
		t.Fatalf("forged arguments reached the provider: %+v", records)
	}
	result := toolResultFor(historyOf(t, storage, session.ID), "call-forged")
	if result == nil || !strings.Contains(result.Error, "additionalProperties") {
		t.Fatalf("forged arguments were not rejected by the tool schema: %+v", result)
	}
}

// Ядро не кеширует выдачу тулов: две сессии с одинаковыми источниками — два обращения
// к провайдеру, иначе ключ без адреса сессии смешал бы наборы разных пользователей.
func TestKernelDoesNotCacheToolDiscovery(t *testing.T) {
	factory := &scopeFactory{}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("first")},
		{Message: answerMessage("second")},
	}}
	service, _ := newScopeEngine(t, model, factory.factory)
	for range 2 {
		session, err := service.Start(context.Background(), StartRequest{
			FrontID: "cli", UserID: "u-discovery", Text: "find a laptop", Sources: []string{"market"},
		})
		if err != nil {
			t.Fatalf("start: %v", err)
		}
		readKind(t, session.Events, core.EventCompleted)
	}
	if got := factory.discoverCount(); got != 2 {
		t.Fatalf("discovery calls = %d, want one per session", got)
	}
}

// Две сессии двух пользователей идут одновременно: клиент держит первую реплику каждой
// до прихода второй, поэтому вызовы тулов действительно совпадают по времени.
func TestTwoUsersGetTheirOwnProviderRef(t *testing.T) {
	factory := &scopeFactory{}
	client := &routedClient{seen: make(map[string]int), both: make(chan struct{})}
	service, _ := newScopeEngine(t, client, factory.factory)
	users := []string{"u-first", "u-second"}
	sessions := make([]core.Session, 0, len(users))
	for _, user := range users {
		session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: user, Text: "find a laptop"})
		if err != nil {
			t.Fatalf("start for %s: %v", user, err)
		}
		sessions = append(sessions, session)
	}
	for _, session := range sessions {
		readKind(t, session.Events, core.EventCompleted)
	}
	if got := factory.callCount(); got != len(sessions) {
		t.Fatalf("factory calls = %d, want one per session", got)
	}
	records := factory.records()
	if len(records) != len(sessions) {
		t.Fatalf("tool executions = %d, want one per session", len(records))
	}
	for i, session := range sessions {
		want := core.SessionRef{SessionID: session.ID, UserID: users[i], ConversationID: session.ConversationID}
		matched := 0
		for _, record := range records {
			if record.ref == want {
				matched++
			}
		}
		if matched != 1 {
			t.Fatalf("calls in address %+v = %d, want exactly one; records %+v", want, matched, records)
		}
	}
}

type routedClient struct {
	mu      sync.Mutex
	seen    map[string]int
	arrived int
	both    chan struct{}
}

func (c *routedClient) Stream(ctx context.Context, request llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
	c.mu.Lock()
	index := c.seen[request.SessionID]
	c.seen[request.SessionID] = index + 1
	var barrier chan struct{}
	if index == 0 {
		c.arrived++
		if c.arrived < 2 {
			barrier = c.both
		} else if c.arrived == 2 {
			close(c.both)
		}
	}
	c.mu.Unlock()
	if barrier != nil {
		select {
		case <-barrier:
		case <-ctx.Done():
			return llm.Response{}, ctx.Err()
		case <-time.After(3 * time.Second):
			return llm.Response{}, errors.New("the second session never reached its first turn")
		}
	}
	if index == 0 {
		return llm.Response{Message: toolMessage("search_market", "call-"+request.SessionID, `{"query":"laptop"}`)}, nil
	}
	return llm.Response{Message: answerMessage("done")}, nil
}

// Невалидный тул провайдера роняет запуск: модель не должна получить набор, молча
// потерявший объявленный тул, и следов сессии в store не остаётся.
func TestProviderToolRefusesStartByDefault(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)
	cases := []struct {
		name string
		defs []core.ToolDef
	}{
		{name: "broken schema", defs: []core.ToolDef{{Name: "broken_tool", Description: "Broken", InputSchema: json.RawMessage(`{"type":"object"`), TimeoutMillis: 30_000}}},
		{name: "missing timeout_millis", defs: []core.ToolDef{{Name: "search_market", Description: "Search", InputSchema: schema}}},
		{name: "control tool name taken", defs: []core.ToolDef{{Name: "ask_user", Description: "Provider questionnaire", InputSchema: schema, TimeoutMillis: 30_000}}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			storage := testMemoryStore()
			provider := &fakeProvider{defs: c.defs}
			model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("never requested")}}}
			service := newTestService(t, model, provider, storage)
			if err := service.RegisterFront("cli"); err != nil {
				t.Fatal(err)
			}
			if _, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-refuse", Text: "find"}); err == nil {
				t.Fatal("start accepted an invalid provider tool")
			}
			if len(model.Requests) != 0 {
				t.Fatalf("model was called with a set that lost a tool: %+v", model.Requests)
			}
			if records := storage.SessionRecords(); len(records) != 0 {
				t.Fatalf("a refused start wrote a result record: %+v", records)
			}
			conversations, err := storage.ListConversations(context.Background(), "u-refuse")
			if err != nil {
				t.Fatal(err)
			}
			if len(conversations) != 0 {
				t.Fatalf("a refused start created a conversation: %+v", conversations)
			}
		})
	}
}

func TestInvalidParserToolIsSkippedWithSwitch(t *testing.T) {
	schema := json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`)
	provider := &fakeProvider{defs: []core.ToolDef{
		{Name: "search_market", Description: "Search", InputSchema: schema, TimeoutMillis: 30_000},
		{Name: "broken_tool", Description: "Broken", InputSchema: json.RawMessage(`{"type":"object"`), TimeoutMillis: 30_000},
		{Name: "list_market", Description: "List", InputSchema: schema, TimeoutMillis: 30_000},
	}}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "search-1", `{"query":"laptop"}`)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "done"}}}},
	}}
	service := newServiceWithOptions(t, model, provider, storage, Options{SkipInvalidProviderTools: true})
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find"})
	if err != nil {
		t.Fatalf("start with one invalid parser tool: %v", err)
	}
	runtime, ok := service.session(session.ID)
	if !ok {
		t.Fatal("session missing")
	}
	registered := make(map[string]bool)
	for _, definition := range runtime.toolSet.Discover() {
		registered[definition.Name] = true
	}
	if registered["broken_tool"] {
		t.Fatalf("invalid parser tool registered: %v", registered)
	}
	for _, name := range []string{"ask_user", "list_market", "search_market"} {
		if !registered[name] {
			t.Fatalf("tool %q missing from registry: %v", name, registered)
		}
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result.Status != core.StatusSucceeded || completed.Result.ToolCalls != 1 || provider.executes.Load() != 1 {
		t.Fatalf("completion = %+v executes=%d", completed.Result, provider.executes.Load())
	}
}
