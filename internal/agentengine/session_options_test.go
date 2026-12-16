package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

const searchSchema = `{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`

func optionsEngine(t *testing.T, model llm.Client, provider tools.ToolProvider, storage testStore, options Options) *Engine {
	t.Helper()
	engine := newServiceWithOptions(t, model, provider, storage, options)
	if err := engine.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	return engine
}

func offersAskUser(request llm.Request) bool {
	for _, definition := range request.Tools {
		if definition.Name == "ask_user" {
			return true
		}
	}
	return false
}

// Группа запроса сильнее группы сборки, а запуск без неё наследует сборку.
func TestSessionOptionsChooseAskUserPerSession(t *testing.T) {
	ctx := context.Background()
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("no questions")},
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("asked")},
	}}
	service := optionsEngine(t, model, &fakeProvider{}, storage, Options{})

	quiet, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-quiet", Text: "verify", Options: &Options{DisableAskUser: true},
	})
	if err != nil {
		t.Fatalf("start without ask_user: %v", err)
	}
	collectUntilCompleted(t, quiet.Events)
	if len(model.Requests) == 0 || offersAskUser(model.Requests[0]) {
		t.Fatalf("session with its own disabled ask_user still offers it: %+v", model.Requests)
	}
	snapshot, err := storage.LoadState(ctx, quiet.ID)
	if err != nil {
		t.Fatalf("load stored state: %v", err)
	}
	if snapshot.Options == nil || !snapshot.Options.DisableAskUser {
		t.Fatalf("stored snapshot of the first commit = %+v, want the session group", snapshot.Options)
	}

	asking, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-asking", Text: "ops"})
	if err != nil {
		t.Fatalf("start inheriting the build: %v", err)
	}
	readKind(t, asking.Events, core.EventInteraction)
	if len(model.Requests) < 2 || !offersAskUser(model.Requests[1]) {
		t.Fatalf("neighbour session lost ask_user of the build group: %+v", model.Requests)
	}
	if err := service.Reply(ctx, asking.ID, "u-asking", core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "ops"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readTerminal(t, asking.Events)
}

func TestSessionOptionsEnableAskUserUnderDisabledBuild(t *testing.T) {
	ctx := context.Background()
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("no questions")},
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("asked")},
	}}
	service := optionsEngine(t, model, &fakeProvider{}, storage, Options{DisableAskUser: true})

	inherited, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-inherit", Text: "verify"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	collectUntilCompleted(t, inherited.Events)
	if len(model.Requests) == 0 || offersAskUser(model.Requests[0]) {
		t.Fatalf("start without its own group ignored the build: %+v", model.Requests)
	}

	asking, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-asking", Text: "ops", Options: &Options{},
	})
	if err != nil {
		t.Fatalf("start with its own empty group: %v", err)
	}
	readKind(t, asking.Events, core.EventInteraction)
	if len(model.Requests) < 2 || !offersAskUser(model.Requests[1]) {
		t.Fatalf("explicit empty group did not override the disabled build: %+v", model.Requests)
	}
	if err := service.Reply(ctx, asking.ID, "u-asking", core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "ops"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readTerminal(t, asking.Events)
}

// Пропуск невалидного тула — тоже группа сессии: одна сессия пропускает, соседняя отказывает.
func TestSessionOptionsSkipInvalidProviderToolPerSession(t *testing.T) {
	ctx := context.Background()
	provider := &fakeProvider{defs: []core.ToolDef{
		{Name: "search_market", Description: "Search", InputSchema: json.RawMessage(searchSchema), TimeoutMillis: 30_000},
		{Name: "broken_tool", Description: "Broken", InputSchema: json.RawMessage(`{"type":"object"`), TimeoutMillis: 30_000},
	}}
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: answerMessage("used the good tool")},
		{Message: answerMessage("never requested")},
	}}
	service := optionsEngine(t, model, provider, storage, Options{})

	lenient, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-lenient", Text: "find", Options: &Options{SkipInvalidProviderTools: true},
	})
	if err != nil {
		t.Fatalf("start with the skip switch: %v", err)
	}
	collectUntilCompleted(t, lenient.Events)
	offered := offeredToolNames(model.Requests[0])
	if offered["broken_tool"] || !offered["search_market"] {
		t.Fatalf("offered tools of the lenient session = %v", offered)
	}
	if _, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-strict", Text: "find"}); err == nil {
		t.Fatal("neighbour session accepted the broken provider tool")
	}
	if len(model.Requests) != 1 {
		t.Fatalf("refused start reached the model: %+v", model.Requests)
	}

	strictBuild := optionsEngine(t, &llm.ScriptedClient{}, provider, storage, Options{SkipInvalidProviderTools: true})
	if _, err := strictBuild.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-strict-own", Text: "find", Options: &Options{},
	}); err == nil {
		t.Fatal("session with its own strict group accepted the broken provider tool")
	}
}

// Эфемерный запуск применяет свою группу к набору, но состояния не пишет.
func TestEphemeralSessionUsesRequestOptions(t *testing.T) {
	ctx := context.Background()
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := optionsEngine(t, model, parkApproval(t), storage, Options{})
	if _, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-ephemeral", Text: "hi", Ephemeral: true,
	}); err == nil {
		t.Fatal("ephemeral start accepted a control provider tool")
	}
	session, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-ephemeral", Text: "hi", Ephemeral: true,
		Options: &Options{SkipInvalidProviderTools: true},
	})
	if err != nil {
		t.Fatalf("ephemeral start with the skip switch in the request group: %v", err)
	}
	collectUntilCompleted(t, session.Events)
	if len(model.Requests) == 0 || offeredToolNames(model.Requests[0])["request_approval"] {
		t.Fatalf("ephemeral session kept the control provider tool: %+v", model.Requests)
	}
	if _, err := storage.LoadState(ctx, session.ID); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("ephemeral session wrote a state: %v", err)
	}
}

// Пауза возобновляется по своей группе, а не по группе сборки нового сервиса.
func TestResumedPauseKeepsStoredOptions(t *testing.T) {
	ctx := context.Background()
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("request_approval", "call-1", `{"summary":"Restart nginx"}`)},
	}}
	service := optionsEngine(t, model, parkApproval(t), storage, Options{})
	session, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-paused", Text: "restart nginx", Options: &Options{DisableAskUser: true},
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)

	resumedModel := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("approved")}}}
	restarted := optionsEngine(t, resumedModel, parkApproval(t), storage, Options{})
	attached, err := restarted.Attach(ctx, session.ID, "u-paused")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	if err := restarted.Reply(ctx, session.ID, "u-paused", core.Reply{Payload: json.RawMessage(`{"approved":true}`)}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readTerminal(t, attached.Events)
	if len(resumedModel.Requests) == 0 || offersAskUser(resumedModel.Requests[0]) {
		t.Fatalf("resumed pause got ask_user from the new build group: %+v", resumedModel.Requests)
	}
	if !offeredToolNames(resumedModel.Requests[0])["request_approval"] {
		t.Fatalf("resumed pause lost its own provider tool: %+v", resumedModel.Requests)
	}
}

// Привязка к оборванной сессии собирает набор по сохранённой группе, а не по сборке.
func TestAttachInterruptedUsesStoredOptions(t *testing.T) {
	storage := testMemoryStore()
	state := core.SessionState{
		ID: "s-cut-options", UserID: "u-cut-options", ConversationID: "c-cut-options", Status: core.StatusRunning,
		Budget:  core.Budget{MaxTurns: 5, MaxDurationMillis: 5000, Model: "fake", Pool: "free"},
		Options: &Options{DisableAskUser: true},
		Turns:   1,
	}
	history := []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
		toolMessage("search", "call-cut", `{"query":"laptop"}`),
	}
	commitState(t, storage, state, history)
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("recovered answer")}}}
	service := optionsEngine(t, model, &fakeProvider{}, storage, Options{})
	attached, err := service.Attach(context.Background(), state.ID, "u-cut-options")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventCompleted)
	if len(model.Requests) != 1 || offersAskUser(model.Requests[0]) {
		t.Fatalf("interrupted session got ask_user from the new build group: %+v", model.Requests)
	}
}

// Состояние прежней версии без снимка группы возобновляется по группе сборки.
func TestLegacyStateWithoutOptionsUsesBuildGroup(t *testing.T) {
	ctx := context.Background()
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("request_approval", "call-1", `{"summary":"Restart nginx"}`)},
	}}
	service := optionsEngine(t, model, parkApproval(t), storage, Options{})
	session, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-legacy", Text: "restart nginx"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)

	legacy, err := storage.LoadState(ctx, session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	legacy.Options = nil
	legacy.CommitSeq++
	if err := storage.CommitTurn(ctx, legacy, nil); err != nil {
		t.Fatalf("write legacy state: %v", err)
	}

	resumedModel := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("approved")}}}
	noAsk := optionsEngine(t, resumedModel, parkApproval(t), storage, Options{DisableAskUser: true})
	attached, err := noAsk.Attach(ctx, session.ID, "u-legacy")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	if err := noAsk.Reply(ctx, session.ID, "u-legacy", core.Reply{Payload: json.RawMessage(`{"approved":true}`)}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readTerminal(t, attached.Events)
	if len(resumedModel.Requests) == 0 || offersAskUser(resumedModel.Requests[0]) {
		t.Fatalf("state without a snapshot ignored the build group: %+v", resumedModel.Requests)
	}
}

// Новый запуск в диалоге берёт свою группу и не наследует группу замещённой паузы.
func TestSupersedeDoesNotInheritOptions(t *testing.T) {
	ctx := context.Background()
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("request_approval", "call-1", `{"summary":"Restart nginx"}`)},
		{Message: answerMessage("fresh start")},
	}}
	service := optionsEngine(t, model, parkApproval(t), storage, Options{})
	parked, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-supersede", Text: "restart nginx", Options: &Options{DisableAskUser: true},
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, parked.Events, core.EventInteraction)

	next, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-supersede", Text: "ops question",
		ConversationID: parked.ConversationID, Options: &Options{},
	})
	if err != nil {
		t.Fatalf("start in the same conversation: %v", err)
	}
	collectUntilCompleted(t, next.Events)
	supersededState, err := storage.LoadState(ctx, parked.ID)
	if err != nil {
		t.Fatalf("load superseded state: %v", err)
	}
	if supersededState.Options == nil || !supersededState.Options.DisableAskUser {
		t.Fatalf("superseded pause lost its own group: %+v", supersededState.Options)
	}
	nextState, err := storage.LoadState(ctx, next.ID)
	if err != nil {
		t.Fatalf("load new session state: %v", err)
	}
	if nextState.Options == nil || nextState.Options.DisableAskUser {
		t.Fatalf("new session inherited the superseded group: %+v", nextState.Options)
	}
	if len(model.Requests) < 2 || !offersAskUser(model.Requests[1]) {
		t.Fatalf("new session did not use its own group: %+v", model.Requests)
	}
}

// Agent.State отдаёт копию группы: правка снимка не меняет настройки живой сессии.
func TestStateReturnsOptionsCopy(t *testing.T) {
	ctx := context.Background()
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("request_approval", "call-1", `{"summary":"Restart nginx"}`)},
	}}
	service := optionsEngine(t, model, parkApproval(t), storage, Options{})
	session, err := service.Start(ctx, StartRequest{
		FrontID: "cli", UserID: "u-copy", Text: "restart nginx", Options: &Options{DisableAskUser: true},
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	live, err := service.State(ctx, session.ID, "u-copy")
	if err != nil {
		t.Fatalf("state: %v", err)
	}
	if live.Options == nil || !live.Options.DisableAskUser {
		t.Fatalf("live state options = %+v", live.Options)
	}
	live.Options.DisableAskUser = false
	runtime, ok := service.session(session.ID)
	if !ok {
		t.Fatal("live session is missing from memory")
	}
	if !service.optionsOf(runtime).DisableAskUser {
		t.Fatal("editing the returned snapshot changed the session group")
	}
}
