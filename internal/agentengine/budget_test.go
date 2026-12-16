package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

// Неположительные стоимость и вызовы означают «без лимита», длительность обязательна.
func TestBudgetSentinelsMeanUnlimited(t *testing.T) {
	for name, limit := range map[string]core.Budget{
		"zero":       {MaxTurns: 1, Model: "m", MaxDurationMillis: 60_000},
		"negative":   {MaxTurns: 1, Model: "m", MaxCostUSD: -1, MaxToolCalls: -1, MaxDurationMillis: 60_000},
		"large work": {MaxTurns: 1, Model: "m", MaxDurationMillis: 60_000},
	} {
		t.Run(name, func(t *testing.T) {
			budget := newSessionBudget(limit)
			budget.addUsage(core.Usage{CostUSD: 1000})
			for range 50 {
				if err := budget.chargeToolCall(); err != nil {
					t.Fatalf("tool call refused under an unlimited limit: %v", err)
				}
			}
			if err := budget.exhausted(); err != nil {
				t.Fatalf("resource reported exhausted under an unlimited limit: %v", err)
			}
		})
	}
}

// Исчерпание возвращает типизированную ошибку с именем ресурса: причину исхода
// различают без разбора текста.
func TestBudgetExhaustionIsTyped(t *testing.T) {
	tests := []struct {
		name     string
		limit    core.Budget
		spend    func(*sessionBudget)
		resource BudgetResource
		wantText string
	}{
		{
			name:     "cost",
			limit:    core.Budget{MaxTurns: 1, Model: "m", MaxCostUSD: 0.5, MaxDurationMillis: 60_000},
			spend:    func(b *sessionBudget) { b.addUsage(core.Usage{CostUSD: 0.5}) },
			resource: ResourceCost,
			wantText: "session cost budget exhausted",
		},
		{
			name:     "duration",
			limit:    core.Budget{MaxTurns: 1, Model: "m", MaxDurationMillis: 1000},
			spend:    func(b *sessionBudget) { b.activeMillis = 1000 },
			resource: ResourceDuration,
			wantText: "session duration budget exhausted",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			budget := newSessionBudget(test.limit)
			test.spend(budget)
			err := budget.exhausted()
			var exhausted *BudgetExhausted
			if !errors.As(err, &exhausted) {
				t.Fatalf("exhaustion error = %v, want a typed budget error", err)
			}
			if exhausted.Resource != test.resource {
				t.Errorf("resource = %q, want %q", exhausted.Resource, test.resource)
			}
			if err.Error() != test.wantText {
				t.Errorf("error = %q, want %q", err.Error(), test.wantText)
			}
		})
	}
}

// Отказ по лимиту вызовов возвращается результатом вызова, а не ошибкой loop.
func TestBudgetToolCallLimitIsTyped(t *testing.T) {
	budget := newSessionBudget(core.Budget{MaxTurns: 1, Model: "m", MaxToolCalls: 2, MaxDurationMillis: 60_000})
	for range 2 {
		if err := budget.chargeToolCall(); err != nil {
			t.Fatalf("call within the limit refused: %v", err)
		}
	}
	err := budget.chargeToolCall()
	var exhausted *BudgetExhausted
	if !errors.As(err, &exhausted) || exhausted.Resource != ResourceToolCalls {
		t.Fatalf("third call = %v, want the typed tool call limit", err)
	}
	if budget.toolCalls != 2 {
		t.Errorf("counted tool calls = %d, want 2: a refused call is not charged", budget.toolCalls)
	}
	if err := budget.exhausted(); !errors.As(err, &exhausted) || exhausted.Resource != ResourceToolCalls {
		t.Errorf("exhausted() = %v, want the denied call to exhaust the resource", err)
	}
}

// Лимит турнов и активного времени обязательны: бюджет без них отклоняет запуск.
func TestBudgetWithoutTurnLimitIsRejected(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{MaxTurns: 0, MaxDurationMillis: 60_000, Model: "fake", Pool: "free"})
	service := newTestService(t, &llm.ScriptedClient{}, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	_, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err == nil || !strings.Contains(err.Error(), "budget is incomplete") {
		t.Fatalf("start with no turn limit = %v, want a refusal", err)
	}
}

// Исчерпание финализируется штатно: причина в результате сессии, а не только в логе.
func TestBudgetExhaustionFinalizesWithReason(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxCostUSD: 0.01, MaxDurationMillis: 60_000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "t-1", `{"query":"laptop"}`), Usage: core.Usage{CostUSD: 0.5}},
		{Message: answerMessage("never requested")},
	}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil || !strings.Contains(failed.Result.Error, "session cost budget exhausted") {
		t.Fatalf("result = %+v, want the budget reason recorded", failed.Result)
	}
	if !strings.Contains(failed.Result.Error, "cost") {
		t.Errorf("reason = %q, want it to name the exhausted resource", failed.Result.Error)
	}
	if len(model.Requests) != 1 {
		t.Errorf("model calls = %d, want 1: the budget check stops the next turn", len(model.Requests))
	}
}

// Сторож обрывает длинный турн, причина исчерпания доходит до результата сессии.
func TestDurationGuardInterruptsLongTurn(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxDurationMillis: 50, Model: "fake", Pool: "free"})
	service := newTestService(t, &blockingClient{started: make(chan struct{})}, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil || !strings.Contains(failed.Result.Error, "session duration budget exhausted") {
		t.Fatalf("result = %+v, want the duration budget as the cause", failed.Result)
	}
	if failed.Result.Status != core.StatusFailed {
		t.Errorf("status = %q, want %q: budget exhaustion is not a user cancel", failed.Result.Status, core.StatusFailed)
	}
}

// Пауза не расходует бюджет длительности, возобновление продолжает с накопленного.
func TestDurationGuardSleepsWhileParked(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxDurationMillis: 100, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	time.Sleep(200 * time.Millisecond)
	if err := service.Reply(context.Background(), session.ID, "u1", core.Reply{Text: "answer"}); err != nil {
		t.Fatalf("reply after a long pause: %v", err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result.Status != core.StatusSucceeded {
		t.Fatalf("status = %q, want success: the pause must not spend the duration budget", completed.Result.Status)
	}
	if len(model.Requests) != 2 {
		t.Fatalf("model requests = %d, want 2: the resumed session continued from the pause", len(model.Requests))
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if limit := int64(100); state.ActiveMillis >= limit {
		t.Errorf("active millis = %d, want the 200ms pause excluded from the %dms budget", state.ActiveMillis, limit)
	}
}

// Отказ по лимиту вызовов завершает прогон причиной бюджета, история остаётся парной.
func TestToolCallLimitEndsSessionWithBudgetCause(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxToolCalls: 1, MaxDurationMillis: 60_000, Model: "fake", Pool: "free"})
	twoCalls := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "c1", Name: "search_market", Arguments: json.RawMessage(`{"query":"a"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "c2", Name: "search_market", Arguments: json.RawMessage(`{"query":"b"}`)}},
	}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: twoCalls},
		{Message: answerMessage("never requested")},
	}}
	service := newTestService(t, model, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil || !strings.Contains(failed.Result.Error, "session tool calls budget exhausted") {
		t.Fatalf("result = %+v, want the tool call budget as the cause", failed.Result)
	}
	if len(model.Requests) != 1 {
		t.Errorf("model calls = %d, want 1: the refused call ends the run", len(model.Requests))
	}
	if open := OpenToolCalls(historyOf(t, storage, session.ID)); len(open) != 0 {
		t.Errorf("open tool calls after the budget stop: %v", open)
	}
}

// Вызов, отклонённый по лимиту тула, не расходует общий лимит вызовов.
func TestPerToolLimitDoesNotSpendGlobalToolBudget(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{
		MaxTurns: 5, MaxToolCalls: 1, MaxDurationMillis: 60_000, Model: "fake", Pool: "free",
	})
	provider := &fakeProvider{defs: []core.ToolDef{{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 30_000,
		CallLimit:     1,
	}}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "t-1", `{"query":"first"}`)},
		{Message: toolMessage("search_market", "t-2", `{"query":"second"}`)},
		{Message: answerMessage("done")},
	}}
	service := newTestService(t, model, provider, storage)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result.Status != core.StatusSucceeded {
		t.Fatalf("status = %q error = %q, want success: the refused call must not spend the global budget",
			completed.Result.Status, completed.Result.Error)
	}
	if provider.executes.Load() != 1 {
		t.Errorf("executed = %d, want only the eligible call", provider.executes.Load())
	}
}

func TestDurationBudgetUsesAccumulatedActiveTime(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("never requested")}}}
	service, _ := newParkedService(t, model)
	session := &runtimeSession{
		id: "s-budget", userID: "u-budget", ctx: context.Background(), cancel: func(error) {},
		events: make(chan core.Event, 8),
		state:  core.SessionState{ID: "s-budget"},
		budget: &sessionBudget{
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
