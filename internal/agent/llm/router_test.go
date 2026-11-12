package llm

import (
	"context"
	"errors"
	"math"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

type attemptClient struct {
	responses []Response
	errors    []error
	requests  []Request
	calls     int
}

type blockingClient struct {
	calls      atomic.Int32
	active     atomic.Int32
	maximum    atomic.Int32
	entered    chan struct{}
	release    chan struct{}
	firstError error
}

func newBlockingClient(firstError error) *blockingClient {
	return &blockingClient{
		entered:    make(chan struct{}, 2),
		release:    make(chan struct{}, 2),
		firstError: firstError,
	}
}

func (c *blockingClient) Stream(ctx context.Context, _ Request, _ func(StreamEvent) error) (Response, error) {
	call := c.calls.Add(1)
	active := c.active.Add(1)
	for maximum := c.maximum.Load(); active > maximum && !c.maximum.CompareAndSwap(maximum, active); maximum = c.maximum.Load() {
	}
	defer c.active.Add(-1)
	c.entered <- struct{}{}
	select {
	case <-ctx.Done():
		return Response{}, ctx.Err()
	case <-c.release:
	}
	if call == 1 && c.firstError != nil {
		return Response{}, c.firstError
	}
	return Response{Message: core.Message{Role: core.RoleAssistant}}, nil
}

type panicOnceClient struct {
	calls int
}

func (c *panicOnceClient) Stream(context.Context, Request, func(StreamEvent) error) (Response, error) {
	c.calls++
	if c.calls == 1 {
		panic("adapter exploded")
	}
	return Response{Message: core.Message{Role: core.RoleAssistant}}, nil
}

type failingUsageSink struct {
	err error
}

func (s failingUsageSink) AppendUsage(context.Context, store.UsageRecord) error { return s.err }
func (failingUsageSink) AppendToolUsage(context.Context, store.ToolUsageRecord) error {
	return nil
}

func (c *attemptClient) Stream(_ context.Context, request Request, _ func(StreamEvent) error) (Response, error) {
	index := c.calls
	c.calls++
	c.requests = append(c.requests, request)
	if index < len(c.errors) && c.errors[index] != nil {
		return Response{}, c.errors[index]
	}
	return c.responses[index], nil
}

func TestRouterFallsBackToAnotherModelOnSameProvider(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	registry.Providers["p1"] = providerSpec
	registry.Models["m3"] = ModelSpec{
		ID: "m3", Provider: "p1", Pool: "paid",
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
		Model: "m1", ModelFallbacks: []string{"m3"}, ProviderChain: []string{"p1"}, SessionID: "s1", Turn: 1,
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

func TestRouterSerializesConfiguredProviderRequests(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	providerSpec.TimeoutMillis = 5000
	providerSpec.SerializeRequests = true
	providerSpec.Patterns = nil
	registry.Providers["p1"] = providerSpec
	provider := newBlockingClient(errors.New("temporary failure"))
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	call := func() {
		_, err := router.Stream(context.Background(), Request{Model: "m1", ProviderChain: []string{"p1"}}, func(StreamEvent) error { return nil })
		results <- err
	}
	go call()
	<-provider.entered
	go call()
	select {
	case <-provider.entered:
		t.Fatal("second request entered provider before the first stream ended")
	case <-time.After(50 * time.Millisecond):
	}
	provider.release <- struct{}{}
	<-provider.entered
	provider.release <- struct{}{}
	firstResult := <-results
	secondResult := <-results
	if (firstResult == nil) == (secondResult == nil) {
		t.Fatalf("want one failed and one successful stream, got errors %v and %v", firstResult, secondResult)
	}
	if provider.calls.Load() != 2 || provider.maximum.Load() != 1 {
		t.Fatalf("calls=%d maximum concurrency=%d", provider.calls.Load(), provider.maximum.Load())
	}
}

func TestRouterCancelsRequestWaitingForProviderSlot(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	providerSpec.TimeoutMillis = 5000
	providerSpec.SerializeRequests = true
	registry.Providers["p1"] = providerSpec
	provider := newBlockingClient(nil)
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	first := make(chan error, 1)
	go func() {
		_, err := router.Stream(context.Background(), Request{Model: "m1", ProviderChain: []string{"p1"}}, func(StreamEvent) error { return nil })
		first <- err
	}()
	<-provider.entered
	ctx, cancel := context.WithCancel(context.Background())
	secondStarted := make(chan struct{})
	second := make(chan error, 1)
	go func() {
		close(secondStarted)
		_, err := router.Stream(ctx, Request{Model: "m1", ProviderChain: []string{"p1"}}, func(StreamEvent) error { return nil })
		second <- err
	}()
	<-secondStarted
	time.Sleep(25 * time.Millisecond)
	cancel()
	select {
	case err := <-second:
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("queued request error = %v", err)
		}
	case <-time.After(time.Second):
		t.Fatal("queued request did not honor context cancellation")
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("cancelled queued request reached provider; calls=%d", provider.calls.Load())
	}
	provider.release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
}

func TestRouterRechecksCooldownAfterProviderSlotWait(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	providerSpec.TimeoutMillis = 5000
	providerSpec.SerializeRequests = true
	registry.Providers["p1"] = providerSpec
	provider := newBlockingClient(errors.New("429 rate limit"))
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	call := func() {
		_, err := router.Stream(context.Background(), Request{Model: "m1", ProviderChain: []string{"p1"}}, func(StreamEvent) error { return nil })
		results <- err
	}
	go call()
	<-provider.entered
	go call()
	select {
	case <-provider.entered:
		t.Fatal("second request entered provider before the first stream ended")
	case <-time.After(50 * time.Millisecond):
	}
	provider.release <- struct{}{}
	firstErr := <-results
	secondErr := <-results
	if firstErr == nil || secondErr == nil {
		t.Fatalf("first error=%v, second error=%v", firstErr, secondErr)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("queued request reached cooling-down provider; calls=%d", provider.calls.Load())
	}
}

func TestRouterLeavesProviderConcurrentWhenSerializationIsDisabled(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	providerSpec.TimeoutMillis = 5000
	registry.Providers["p1"] = providerSpec
	provider := newBlockingClient(nil)
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	results := make(chan error, 2)
	call := func() {
		_, err := router.Stream(context.Background(), Request{Model: "m1", ProviderChain: []string{"p1"}}, func(StreamEvent) error { return nil })
		results <- err
	}
	go call()
	<-provider.entered
	go call()
	<-provider.entered
	provider.release <- struct{}{}
	provider.release <- struct{}{}
	if err := <-results; err != nil {
		t.Fatal(err)
	}
	if err := <-results; err != nil {
		t.Fatal(err)
	}
	if provider.maximum.Load() != 2 {
		t.Fatalf("maximum concurrency=%d, want 2", provider.maximum.Load())
	}
}

func TestRouterSkipsFallbackModelsWhenProviderEntersCooldown(t *testing.T) {
	registry := testRegistry()
	registry.Models["m3"] = ModelSpec{ID: "m3", Provider: "p1", Pool: "paid", Capabilities: Capabilities{Streaming: true}}
	provider := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{
		Model: "m1", ModelFallbacks: []string{"m3"}, ProviderChain: []string{"p1"},
	}, func(StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("request succeeded while provider was in cooldown")
	}
	if provider.calls != 1 || len(usage.UsageRecords()) != 1 {
		t.Fatalf("calls=%d records=%+v", provider.calls, usage.UsageRecords())
	}
}

func TestRouterReturnsUsageErrorWhenFailedAttemptEntersCooldown(t *testing.T) {
	registry := testRegistry()
	provider := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	storeErr := errors.New("usage store unavailable")
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, failingUsageSink{err: storeErr}, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1"}, func(StreamEvent) error { return nil })
	if !errors.Is(err, storeErr) {
		t.Fatalf("error = %v, want usage store error", err)
	}
	if !router.CooldownUntil("p1").After(time.Now()) {
		t.Fatal("provider cooldown was not set")
	}
}

func TestRouterRetriesAndRecordsEveryAttempt(t *testing.T) {
	registry := testRegistry()
	provider := &attemptClient{
		responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}, Usage: core.Usage{InputTokens: 100, OutputTokens: 20}}},
		errors:    []error{errors.New("temporary failure"), nil},
	}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "m1", SessionID: "s1", Turn: 1}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got.Usage.CostUSD <= 0 || provider.calls != 2 {
		t.Fatalf("response=%+v calls=%d", got, provider.calls)
	}
	records := usage.UsageRecords()
	if len(records) != 2 || records[0].Error == "" || records[1].Error != "" {
		t.Fatalf("attempt records = %+v", records)
	}
}

func TestRouterLocksDownMatchedProviderAndFallsBack(t *testing.T) {
	registry := testRegistry()
	registry.ProviderChains["paid"] = []string{"p1", "p2"}
	primary := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	fallback := &attemptClient{responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}}}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1", ProviderChain: []string{"p1", "p2"}}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !router.CooldownUntil("p1").After(time.Now()) || primary.calls != 1 || fallback.calls != 1 {
		t.Fatalf("cooldown=%v primary=%d fallback=%d", router.CooldownUntil("p1"), primary.calls, fallback.calls)
	}
}

func TestRouterSerializeSlotReleasedAfterClientPanic(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 2
	providerSpec.SerializeRequests = true
	registry.Providers["p1"] = providerSpec
	provider := &panicOnceClient{}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if _, err := router.Stream(ctx, Request{Model: "m1", ProviderChain: []string{"p1"}}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatalf("client panic must be recovered as an attempt failure, got: %v", err)
	}
	records := usage.UsageRecords()
	if len(records) != 2 || records[0].Error == "" || records[1].Error != "" {
		t.Fatalf("attempt records = %+v", records)
	}
	if _, err := router.Stream(ctx, Request{Model: "m1", ProviderChain: []string{"p1"}}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatalf("request after client panic must proceed, got: %v", err)
	}
	if provider.calls != 3 {
		t.Fatalf("calls = %d, want 3", provider.calls)
	}
}

func TestRouterSetCooldownKeepsLongerLock(t *testing.T) {
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": &attemptClient{}}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	tomorrow := time.Now().UTC().Add(24 * time.Hour)
	router.setCooldown("p1", tomorrow)
	router.setCooldown("p1", time.Now().UTC().Add(5*time.Minute))
	if got := router.CooldownUntil("p1"); !got.Equal(tomorrow) {
		t.Fatalf("cooldown shortened to %v, want kept until %v", got, tomorrow)
	}
}

func TestRouterChainFallbackUsesRequestModelsWithoutDuplicatePairs(t *testing.T) {
	registry := testRegistry()
	registry.Models["aaa"] = ModelSpec{ID: "aaa", Provider: "p2", Pool: "paid", Capabilities: Capabilities{Streaming: true}}
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	registry.Providers["p1"] = providerSpec
	fallbackSpec := registry.Providers["p2"]
	fallbackSpec.Retries = 1
	registry.Providers["p2"] = fallbackSpec
	primary := &attemptClient{errors: []error{errors.New("403 forbidden"), errors.New("403 forbidden")}}
	fallback := &attemptClient{errors: []error{errors.New("403 forbidden"), errors.New("403 forbidden")}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"m2"}, ProviderChain: []string{"p1", "p2"}}, func(StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("expected all attempts to fail")
	}
	assertUniquePairs := func(provider string, client *attemptClient) {
		t.Helper()
		seen := map[string]bool{}
		for _, req := range client.requests {
			pair := provider + "|" + req.Model
			if seen[pair] {
				t.Errorf("duplicate (provider, model) pair %q", pair)
			}
			seen[pair] = true
		}
	}
	assertUniquePairs("p1", primary)
	assertUniquePairs("p2", fallback)
	if len(primary.requests) != 1 || primary.requests[0].Model != "m1" {
		t.Fatalf("primary attempts = %+v, want single attempt with m1", primary.requests)
	}
	if len(fallback.requests) != 1 || fallback.requests[0].Model != "m2" {
		t.Fatalf("fallback attempts = %+v, want single attempt with m2 (request-carried)", fallback.requests)
	}
}

func TestRouterForeignProviderModelPicksFirstDeclaredModel(t *testing.T) {
	input := `{
		"models": {
			"m1": {"id":"m1","provider":"p1","pool":"paid","capabilities":{"streaming":true},"pricing":{}},
			"zz-first": {"id":"zz-first","provider":"p2","pool":"paid","capabilities":{"streaming":true},"pricing":{}},
			"aaa-second": {"id":"aaa-second","provider":"p2","pool":"paid","capabilities":{"streaming":true},"pricing":{}}
		},
		"providers": {
			"p1": {"name":"p1","pool":"paid","retries":1,"timeout_ms":1000},
			"p2": {"name":"p2","pool":"paid","retries":1,"timeout_ms":1000}
		},
		"provider_chains": {"paid": ["p1", "p2"]}
	}`
	registry, err := DecodeRegistry(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	primary := &attemptClient{errors: []error{errors.New("403 forbidden")}}
	fallback := &attemptClient{responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", ProviderChain: []string{"p1", "p2"}}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if len(fallback.requests) != 1 || fallback.requests[0].Model != "zz-first" {
		t.Fatalf("foreign provider attempts = %+v, want first declared model zz-first", fallback.requests)
	}
}

func TestRouterThinkingMetricOnlyCountsRequestedLevel(t *testing.T) {
	provider := &attemptClient{responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}}}}
	metrics := meter.NewMemory()
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1"}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Value("llm_thinking_incompatible"); got != 0 {
		t.Fatalf("empty thinking incremented llm_thinking_incompatible by %v", got)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Thinking: core.ThinkingHigh}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if got := metrics.Value("llm_thinking_incompatible"); got != 1 {
		t.Fatalf("unsupported thinking level metric = %v, want 1", got)
	}
}

func TestRouterCanceledEmitNotRecordedAsProviderError(t *testing.T) {
	client := &ScriptedClient{
		Responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}},
		Events:    [][]StreamEvent{{{Kind: core.EventText, Text: "chunk"}}},
	}
	usage := store.NewMemory(core.Budget{})
	metrics := meter.NewMemory()
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": client}, usage, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = router.Stream(ctx, Request{Model: "m1"}, func(StreamEvent) error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error = %v, want context.Canceled", err)
	}
	for _, record := range usage.UsageRecords() {
		if record.Error != "" {
			t.Fatalf("canceled emit recorded a provider error usage record: %+v", record)
		}
	}
	if got := metrics.Value("llm_errors"); got != 0 {
		t.Fatalf("llm_errors = %v after canceled emit, want 0", got)
	}
}

func testRegistry() Registry {
	return Registry{
		Models: map[string]ModelSpec{
			"m1": {ID: "m1", Provider: "p1", Pool: "paid", Capabilities: Capabilities{Streaming: true, ThinkingLevels: []core.ThinkingLevel{core.ThinkingMedium}}, Pricing: Pricing{InputPerMillion: 2, OutputPerMillion: 3, ReasoningPerMillion: 3}},
			"m2": {ID: "m2", Provider: "p2", Pool: "paid", Capabilities: Capabilities{Streaming: true}},
		},
		Providers: map[string]ProviderSpec{
			"p1": {Name: "p1", Pool: "paid", Retries: 2, TimeoutMillis: 1000, Patterns: []ErrorPattern{{Pattern: "429", Wait: "1h"}}},
			"p2": {Name: "p2", Pool: "paid", Retries: 1, TimeoutMillis: 1000},
		},
		ProviderChains: map[string][]string{"paid": {"p1", "p2"}},
	}
}
