package agentengine

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
)

type failMessageStore struct{ *store.Memory }

func (s *failMessageStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if len(messages) > 0 {
		return errors.New("store unavailable")
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

type panickingClient struct{}

func (panickingClient) Stream(context.Context, llm.Request, func(llm.StreamEvent) error) (llm.Response, error) {
	panic("model client exploded")
}

type recordSource interface {
	SessionRecords() []store.SessionRecord
}

func readResult(t *testing.T, storage recordSource) core.SessionResult {
	t.Helper()
	records := storage.SessionRecords()
	if len(records) != 1 {
		t.Fatalf("session records = %d, want one", len(records))
	}
	return records[0].Result
}

// Штатное завершение несёт причину completed и в событии, и в записи результата.
func TestStopReasonCompleted(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := newServiceWithProvider(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-reason-done", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	completed := readKind(t, session.Events, core.EventCompleted)
	if completed.Result == nil || completed.Result.Reason != core.StopReasonCompleted {
		t.Fatalf("terminal result = %+v, want reason completed", completed.Result)
	}
	recorded := readResult(t, storage)
	if recorded.Reason != core.StopReasonCompleted || recorded.Status != core.StatusSucceeded {
		t.Fatalf("recorded result = %+v, want completed success", recorded)
	}
}

// Исчерпанный ресурс бюджета называется структурным полем, без чтения текста.
func TestStopReasonBudgetCarriesResource(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u-reason-budget", core.Budget{MaxTurns: 5, MaxCostUSD: 0.01, MaxDurationMillis: 60_000, Model: "fake", Pool: "free"})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("search_market", "t-1", `{"query":"laptop"}`), Usage: core.Usage{CostUSD: 0.5}},
		{Message: answerMessage("never requested")},
	}}
	service := newServiceWithProvider(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-reason-budget", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil || failed.Result.Reason != core.StopReasonBudget {
		t.Fatalf("terminal result = %+v, want reason budget", failed.Result)
	}
	if failed.Result.BudgetResource != core.ResourceCost {
		t.Fatalf("budget resource = %q, want %q", failed.Result.BudgetResource, core.ResourceCost)
	}
	recorded := readResult(t, storage)
	if recorded.Reason != core.StopReasonBudget || recorded.BudgetResource != core.ResourceCost {
		t.Fatalf("recorded result = %+v, want budget on cost", recorded)
	}
}

// Отмена остановкой живой паузы даёт причину cancelled в терминальном событии.
func TestStopReasonCancelledOnLiveStop(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}}
	service := newServiceWithProvider(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	parked := startParked(t, service, "u-reason-cancel")
	if err := service.Stop(context.Background(), parked.ID, "u-reason-cancel"); err != nil {
		t.Fatalf("stop: %v", err)
	}
	cancelled := readKind(t, parked.Events, core.EventCancelled)
	if cancelled.Result == nil || cancelled.Result.Reason != core.StopReasonCancelled {
		t.Fatalf("terminal result = %+v, want reason cancelled", cancelled.Result)
	}
}

// Сбой фиксации сообщения в store останавливает прогон с причиной storage_error: модель не вызывается.
func TestStopReasonStorageError(t *testing.T) {
	storage := &failMessageStore{testMemoryStore()}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := newServiceWithProvider(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-reason-store", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil || failed.Result.Reason != core.StopReasonStorageError {
		t.Fatalf("terminal result = %+v, want reason storage_error", failed.Result)
	}
	if !strings.Contains(failed.Result.Error, "store unavailable") {
		t.Fatalf("result error = %q, want the store failure text", failed.Result.Error)
	}
	recorded := readResult(t, storage)
	if recorded.Reason != core.StopReasonStorageError {
		t.Fatalf("recorded result = %+v, want storage_error", recorded)
	}
	if len(model.Requests) != 0 {
		t.Fatalf("model calls = %d, want none: the failed commit ends the run", len(model.Requests))
	}
}

// Ошибка вызова LLM даёт причину llm_error.
func TestStopReasonLLMError(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{}
	service := newServiceWithProvider(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-reason-llm", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil || failed.Result.Reason != core.StopReasonLLMError {
		t.Fatalf("terminal result = %+v, want reason llm_error", failed.Result)
	}
	recorded := readResult(t, storage)
	if recorded.Reason != core.StopReasonLLMError {
		t.Fatalf("recorded result = %+v, want llm_error", recorded)
	}
}

// Паника в обработке турна финализируется с причиной internal_error.
func TestStopReasonInternalErrorOnPanic(t *testing.T) {
	storage := testMemoryStore()
	service := newServiceWithProvider(t, panickingClient{}, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-reason-panic", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil || failed.Result.Reason != core.StopReasonInternalError {
		t.Fatalf("terminal result = %+v, want reason internal_error", failed.Result)
	}
	recorded := readResult(t, storage)
	if recorded.Reason != core.StopReasonInternalError {
		t.Fatalf("recorded result = %+v, want internal_error", recorded)
	}
}
