// usage_totals_test — итог сессии равен сумме записей usage, включая попытки,
// упавшие после частичной генерации; бюджет стоимости этот расход видит.
package agent

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync"
	"testing"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
	"market-agent/internal/store"
)

const usageTotalsRegistry = `{
	"models": {"fake": {"id":"fake","provider":"p1","capabilities":{"streaming":true},"pricing":{"input_per_million":1000}}},
	"providers": {"p1": {"name":"p1","pool":"free","retries":2,"timeout_ms":1000}}
}`

// usageScriptClient отдаёт usage вместе с ошибкой — как адаптер, у которого провайдер
// уже начислил токены, но стрим завершился сбоем.
type usageScriptClient struct {
	mu        sync.Mutex
	responses []llm.Response
	errors    []error
	calls     int
}

func (c *usageScriptClient) Stream(_ context.Context, _ llm.Request, emit func(llm.StreamEvent) error) (llm.Response, error) {
	c.mu.Lock()
	index := c.calls
	c.calls++
	c.mu.Unlock()
	if index >= len(c.responses) {
		return llm.Response{}, errors.New("usage script exhausted")
	}
	response := c.responses[index]
	for _, part := range response.Message.Parts {
		if part.Text == "" {
			continue
		}
		if err := emit(llm.StreamEvent{Kind: core.EventText, Text: part.Text}); err != nil {
			return llm.Response{}, err
		}
	}
	if index < len(c.errors) && c.errors[index] != nil {
		return response, c.errors[index]
	}
	return response, nil
}

func newUsageTotalsService(t *testing.T, client llm.Client, storage *store.Memory) *Service {
	t.Helper()
	registry, err := llm.DecodeRegistry(strings.NewReader(usageTotalsRegistry))
	if err != nil {
		t.Fatal(err)
	}
	router, err := llm.NewRouter(registry, map[string]llm.Client{"p1": client}, storage, nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	service := newTestService(t, router, &fakeProvider{}, storage)
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	return service
}

func recordUsageTotal(records []store.UsageRecord) core.Usage {
	var total core.Usage
	for _, record := range records {
		total.InputTokens += record.Usage.InputTokens
		total.OutputTokens += record.Usage.OutputTokens
		total.ReasoningTokens += record.Usage.ReasoningTokens
		total.CacheReadTokens += record.Usage.CacheReadTokens
		total.CacheWriteTokens += record.Usage.CacheWriteTokens
		total.CostUSD += record.Usage.CostUSD
	}
	return total
}

func TestFailedCallUsageReachesSessionTotal(t *testing.T) {
	storage := testMemoryStore()
	const maxCostUSD = 0.05
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxCostUSD: maxCostUSD, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	client := &usageScriptClient{
		responses: []llm.Response{{Usage: core.Usage{InputTokens: 100}}, {Usage: core.Usage{InputTokens: 100}}},
		errors:    []error{errors.New("upstream stalled"), errors.New("upstream stalled")},
	}
	service := newUsageTotalsService(t, client, storage)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find a laptop"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if failed.Result == nil {
		t.Fatal("failed event carries no result")
	}
	records := storage.UsageRecords()
	if len(records) != 2 {
		t.Fatalf("attempt records = %+v, want both spent attempts", records)
	}
	want := recordUsageTotal(records)
	if failed.Result.InputTokens != want.InputTokens || math.Abs(failed.Result.CostUSD-want.CostUSD) > 1e-12 {
		t.Fatalf("session total = %+v, records sum = %+v", failed.Result, want)
	}
	if failed.Result.InputTokens != 200 {
		t.Fatalf("session total input tokens = %d, want the spent 200", failed.Result.InputTokens)
	}
	if failed.Result.CostUSD < maxCostUSD {
		t.Fatalf("session cost = %v, want the max_cost_usd limit %v to see the spent attempt", failed.Result.CostUSD, maxCostUSD)
	}
}

func TestCostBudgetCountsFailedAttemptUsage(t *testing.T) {
	storage := testMemoryStore()
	storage.SetBudget("u1", core.Budget{MaxTurns: 5, MaxCostUSD: 0.05, MaxToolCalls: 10, MaxDurationMillis: 10000, Model: "fake", Pool: "free"})
	client := &usageScriptClient{
		responses: []llm.Response{
			{Usage: core.Usage{InputTokens: 100}},
			{Message: toolMessage("search_market", "search-1", `{"query":"laptop"}`)},
		},
		errors: []error{errors.New("upstream stalled")},
	}
	service := newUsageTotalsService(t, client, storage)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u1", Text: "find a laptop"})
	if err != nil {
		t.Fatal(err)
	}
	failed := readKind(t, session.Events, core.EventFailed)
	if !strings.Contains(failed.Error, "session cost budget exhausted") {
		t.Fatalf("failed event error = %q, want the cost budget to stop the loop", failed.Error)
	}
	records := storage.UsageRecords()
	if len(records) != 2 || records[0].Error == "" {
		t.Fatalf("attempt records = %+v, want the failed and the successful attempt", records)
	}
	want := recordUsageTotal(records)
	if math.Abs(failed.Result.CostUSD-want.CostUSD) > 1e-12 {
		t.Fatalf("session cost = %v, records sum = %v", failed.Result.CostUSD, want.CostUSD)
	}
	if failed.Result.CostUSD < 0.05 {
		t.Fatalf("session cost = %v, want the failed attempt to reach the 0.05 budget", failed.Result.CostUSD)
	}
}
