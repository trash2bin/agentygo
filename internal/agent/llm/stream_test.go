// stream_test — контрактные тесты Stream по сценариям спек llm-abstraction и llm-model-fallback.
package llm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

func TestRouterRejectsNilEmitAndUnknownModels(t *testing.T) {
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": &attemptClient{responses: []Response{{}}}}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, nil); err == nil || !strings.Contains(err.Error(), "stream callback is required") {
		t.Fatalf("nil emit error = %v", err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "ghost"}, func(StreamEvent) error { return nil }); err == nil || !strings.Contains(err.Error(), `unknown model "ghost"`) {
		t.Fatalf("unknown model error = %v", err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"ghost"}}, func(StreamEvent) error { return nil }); err == nil || !strings.Contains(err.Error(), `unknown fallback model "ghost"`) {
		t.Fatalf("unknown fallback error = %v", err)
	}
}

func TestRouterReportsPoolWhenNoProviderHasClientForRequestedModel(t *testing.T) {
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": &attemptClient{responses: []Response{{}}}}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m2", Pool: "paid"}, func(StreamEvent) error { return nil })
	if !strings.Contains(err.Error(), `no provider in pool "paid" serves models [m2]`) {
		t.Fatalf("error = %v, want pool and requested models listed", err)
	}
}

func TestRouterExhaustedChainReturnsJoinedFailures(t *testing.T) {
	registry := testRegistry()
	for _, name := range []string{"p1", "p2"} {
		spec := registry.Providers[name]
		spec.Retries = 1
		registry.Providers[name] = spec
	}
	usage := store.NewMemory(core.Budget{})
	primary := &attemptClient{errors: []error{errors.New("403 forbidden")}}
	fallback := &attemptClient{errors: []error{errors.New("403 forbidden")}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, usage, meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}, func(StreamEvent) error { return nil })
	if !errors.Is(err, ErrNoProvidersAvailable) {
		t.Fatalf("error = %v, want ErrNoProvidersAvailable", err)
	}
	if !strings.Contains(err.Error(), "p1 attempt 1") || !strings.Contains(err.Error(), "p2 attempt 1") {
		t.Fatalf("joined failures missing per-provider causes: %v", err)
	}
	records := usage.UsageRecords()
	if len(records) != 2 || records[0].Attempt != 1 || records[1].Attempt != 2 {
		t.Fatalf("attempt numbering in records = %+v", records)
	}
}

func TestRouterCooldownUntilTomorrowMatchesNextUTCMidnight(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = []ErrorPattern{{Pattern: "429", Wait: waitUntilTomorrow}}
	registry.Providers["p1"] = spec
	router, err := NewRouter(registry, map[string]Client{"p1": &attemptClient{errors: []error{errors.New("429 rate limit")}}}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil }); err == nil {
		t.Fatal("request against cooling provider must fail")
	}
	now := time.Now().UTC()
	want := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
	// cooldown считается от времени классификации, а ставится на момент конца
	// вызова — граница достижима с микросекундным уклоном в обе стороны
	if delta := want.Sub(router.CooldownUntil("p1", "").UTC()); delta < -time.Second || delta > time.Second {
		t.Fatalf("cooldown until = %v, want next UTC midnight %v (delta %v)", router.CooldownUntil("p1", ""), want, delta)
	}
}

func TestRouterCooldownDurationFromPatternWait(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = []ErrorPattern{{Pattern: "429", Wait: "2m"}}
	registry.Providers["p1"] = spec
	router, err := NewRouter(registry, map[string]Client{"p1": &attemptClient{errors: []error{errors.New("429 rate limit")}}}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil }); err == nil {
		t.Fatal("request against cooling provider must fail")
	}
	want := time.Now().Add(2 * time.Minute)
	if delta := want.Sub(router.CooldownUntil("p1", "")); delta < -time.Second || delta > time.Second {
		t.Fatalf("cooldown until = %v, want now+2m (delta %v)", router.CooldownUntil("p1", ""), delta)
	}
}

func TestRouterCooldownSkipRecordedAsClassNotError(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = []ErrorPattern{{Pattern: "429", Wait: "1h"}}
	registry.Providers["p1"] = spec
	provider := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	usage := store.NewMemory(core.Budget{})
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, emit); err == nil {
		t.Fatal("first call must fail on the 429")
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, emit); err == nil {
		t.Fatal("call against a cooling provider must fail")
	}
	if got := metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipCooldown)...); got != 1 {
		t.Fatalf("llm_skips skip_cooldown = %v, want 1", got)
	}
	if got := metrics.Labeled(metricErrors, targetLabels("p1", "m1", eventError)...); got != 1 {
		t.Fatalf("llm_errors = %v after skip, want only the real 429 attempt", got)
	}
	if records := usage.UsageRecords(); len(records) != 1 {
		t.Fatalf("usage records after skip = %+v, want only the failed attempt", records)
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

func TestRouterRateLimitSkipsWithoutWaiting(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.RatePerSecond = 4
	spec.Burst = 1
	spec.Retries = 1
	registry.Providers["p1"] = spec
	provider := &attemptClient{responses: []Response{{}, {}}}
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := Request{Model: "m1", Pool: "paid"}
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), request, emit); err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	_, err = router.Stream(context.Background(), request, emit)
	elapsed := time.Since(start)
	if err == nil {
		t.Fatal("call against an exhausted rate limit must not be served")
	}
	// burst=1 при 4 rps: исчерпанный лимит — мгновенный пропуск, не ожидание окна
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("rate-limit skip took %v, want an immediate switch", elapsed)
	}
	if got := metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipRateLimit)...); got != 1 {
		t.Fatalf("llm_skips skip_rate_limit = %v, want 1", got)
	}
	if got := metrics.Value(metricErrors); got != 0 {
		t.Fatalf("llm_errors after rate-limit skip = %v, want 0", got)
	}
	if !router.CooldownUntil("p1", "").IsZero() {
		t.Fatalf("rate-limit skip set cooldown %v", router.CooldownUntil("p1", ""))
	}
}

type spyClient struct {
	calls int
}

func (c *spyClient) Stream(context.Context, Request, func(StreamEvent) error) (Response, error) {
	c.calls++
	return Response{Message: core.Message{Role: core.RoleAssistant}}, nil
}

func TestRouterRechecksCooldownAfterRateLimitWithoutSerialization(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.RatePerSecond = 4
	spec.Burst = 1
	spec.SerializeRequests = false
	registry.Providers["p1"] = spec
	provider := &spyClient{}
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	router.setCooldown(cooldownID{provider: "p1"}, time.Now().Add(time.Hour), "", 0)
	// прямой вызов цепочки минует внешние проверки cooldown в Stream
	_, err = router.clients["p1"].Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
	if !errors.Is(err, errSkipProvider) {
		t.Fatalf("chain error = %v, want errSkipProvider", err)
	}
	if provider.calls != 0 {
		t.Fatalf("adapter reached despite cooldown recheck; calls=%d", provider.calls)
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
