// Одна попытка вызова: повтор на том же провайдере, параметры thinking,
// таймаут и паника вызывающего emit.
package llm

import (
	"context"
	"errors"
	"math"
	"strings"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

func TestRouterFallsBackToAnotherModelOnSameProvider(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	registry.Providers["p1"] = providerSpec
	registry.Models["m3"] = ModelSpec{
		ID: "m3", Provider: "p1",
		Capabilities: Capabilities{Streaming: true},
		Pricing:      Pricing{InputPerMillion: 4, OutputPerMillion: 6},
	}
	provider := &attemptClient{
		responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}, Usage: core.Usage{InputTokens: 100, OutputTokens: 20}}},
		errors:    []error{errors.New("403 model is not allowed")},
	}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{
		Model: "m1", ModelFallbacks: []string{"m3"}, Pool: "paid", SessionID: "s1", Turn: 1,
	}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if provider.calls != 2 || provider.requests[0].Model != "m1" || provider.requests[1].Model != "m3" {
		t.Fatalf("requests = %+v", provider.requests)
	}
	if got.Usage.Model != "m3" || math.Abs(got.Usage.CostUSD-0.00052) > 1e-12 {
		t.Fatalf("fallback response usage = %+v", got.Usage)
	}
	records := usage.UsageRecords()
	if len(records) != 2 || records[0].Model != "m1" || records[0].Error == "" || records[1].Model != "m3" || records[1].Error != "" || math.Abs(records[1].Usage.CostUSD-0.00052) > 1e-12 {
		t.Fatalf("attempt records = %+v", records)
	}
}

func TestRouterThinkingPassThroughByCapability(t *testing.T) {
	provider := &attemptClient{responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}}}}
	metrics := meter.NewMemory()
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", Thinking: core.ThinkingHigh}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", Thinking: core.ThinkingMedium}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(provider.requests) != 2 {
		t.Fatalf("provider requests = %d, want 2", len(provider.requests))
	}
	if provider.requests[0].Thinking != "" {
		t.Fatalf("unsupported thinking level passed through: %q", provider.requests[0].Thinking)
	}
	if provider.requests[0].ThinkingBudget != 0 || provider.requests[0].ThinkingEffort != "" {
		t.Fatalf("unsupported thinking level resolved to a parameter: %+v", provider.requests[0])
	}
	if provider.requests[1].Thinking != core.ThinkingMedium {
		t.Fatalf("supported thinking level = %q, want %q", provider.requests[1].Thinking, core.ThinkingMedium)
	}
	if provider.requests[1].ThinkingBudget != 4096 || provider.requests[1].ThinkingEffort != "" {
		t.Fatalf("resolved thinking parameter = %+v, want budget 4096", provider.requests[1])
	}
	if got := metrics.Value(metricThinkingIncompatible); got != 1 {
		t.Fatalf("llm_thinking_incompatible = %v, want 1", got)
	}
}

func TestRouterProviderTimeoutRecordedAsAttemptFailure(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.TimeoutMillis = 20
	spec.Patterns = nil
	registry.Providers["p1"] = spec
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": newBlockingClient(nil)}, usage, meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
	if !errors.Is(err, ErrNoProvidersAvailable) || !strings.Contains(err.Error(), context.DeadlineExceeded.Error()) {
		t.Fatalf("error = %v, want joined deadline failure", err)
	}
	records := usage.UsageRecords()
	if len(records) != 1 || records[0].Error == "" || !strings.Contains(records[0].Error, context.DeadlineExceeded.Error()) {
		t.Fatalf("timeout usage records = %+v, want single record with deadline error", records)
	}
}

func TestRouterCallerEmitPanicPropagates(t *testing.T) {
	registry := testRegistry()
	usage := store.NewMemory(core.Budget{})
	client := &ScriptedClient{
		Responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}},
		Events:    [][]StreamEvent{{{Kind: core.EventText, Text: "chunk"}}},
	}
	router, err := NewRouter(registry, map[string]Client{"p1": client}, usage, meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	var recovered any
	func() {
		defer func() { recovered = recover() }()
		_, _ = router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { panic("boom") })
	}()
	if recovered != "boom" {
		t.Fatalf("recovered = %v, want boom", recovered)
	}
	if len(client.Requests) != 1 {
		t.Fatalf("adapter calls = %d, want 1", len(client.Requests))
	}
	if records := usage.UsageRecords(); len(records) != 0 {
		t.Fatalf("usage records = %+v, want none", records)
	}
}

func TestRouterThinkingMetricOnlyCountsRequestedLevel(t *testing.T) {
	provider := &attemptClient{responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}}}}
	metrics := meter.NewMemory()
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Value("llm_thinking_incompatible"); got != 0 {
		t.Fatalf("empty thinking incremented llm_thinking_incompatible by %v", got)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", Thinking: core.ThinkingHigh}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Value("llm_thinking_incompatible"); got != 1 {
		t.Fatalf("unsupported thinking level metric = %v, want 1", got)
	}
	if got := metrics.Labeled(metricThinkingIncompatible,
		meter.Label{Key: "provider", Value: "p1"}, meter.Label{Key: "model", Value: "m1"}); got != 1 {
		t.Fatalf("labeled thinking metric = %v, want 1", got)
	}
}
