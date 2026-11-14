package llm

import (
	"context"
	"errors"
	"log/slog"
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
	response := Response{}
	if index < len(c.responses) {
		response = c.responses[index]
	}
	if index < len(c.errors) && c.errors[index] != nil {
		return response, c.errors[index]
	}
	return response, nil
}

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

// Спека «Concurrent users share a serialized provider» + «Busy skip is not an
// error»: занятый слот не ставит вызов в очередь — второй вызов мгновенно
// уходит на следующую цель, параллелизм провайдера остаётся одним.
func TestRouterBusySkipIsNotAnError(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	providerSpec.TimeoutMillis = 5000
	providerSpec.SerializeRequests = true
	providerSpec.Patterns = nil
	registry.Providers["p1"] = providerSpec
	fallbackSpec := registry.Providers["p2"]
	fallbackSpec.Retries = 1
	registry.Providers["p2"] = fallbackSpec
	provider := newBlockingClient(nil)
	served := &attemptClient{responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}}}
	usage := store.NewMemory(core.Budget{})
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": provider, "p2": served}, usage, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	first := make(chan error, 1)
	go func() {
		_, err := router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid", SessionID: "s1"}, emit)
		first <- err
	}()
	<-provider.entered
	second := make(chan error, 1)
	go func() {
		_, err := router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid", SessionID: "s2"}, emit)
		second <- err
	}()
	select {
	case err := <-second:
		if err != nil {
			t.Fatalf("second call = %v, want service by the next target", err)
		}
	case <-time.After(2 * time.Second):
		t.Fatal("second call waited for the busy slot")
	}
	if served.calls != 1 || served.requests[0].Model != "m2" {
		t.Fatalf("fallback attempts = %+v, want single m2 attempt", served.requests)
	}
	if provider.calls.Load() != 1 || provider.maximum.Load() != 1 {
		t.Fatalf("calls=%d maximum concurrency=%d, want 1", provider.calls.Load(), provider.maximum.Load())
	}
	if got := metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipBusy)...); got != 1 {
		t.Fatalf("llm_skips skip_busy = %v, want 1", got)
	}
	if got := metrics.Labeled(metricErrors, targetLabels("p1", "m1", eventError)...); got != 0 {
		t.Fatalf("llm_errors after busy skip = %v, want 0", got)
	}
	if !router.CooldownUntil("p1", "").IsZero() {
		t.Fatalf("busy skip set cooldown %v", router.CooldownUntil("p1", ""))
	}
	provider.release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	for _, record := range usage.UsageRecords() {
		if record.Error != "" {
			t.Fatalf("busy skip recorded a provider error: %+v", record)
		}
	}
}

// Спека «Queued request is cancelled»: отмена во время переключения после
// busy skip возвращается без запроса к провайдеру.
func TestRouterCancelsDuringBusySkipWithoutProviderRequest(t *testing.T) {
	registry := testRegistry()
	providerSpec := registry.Providers["p1"]
	providerSpec.Retries = 1
	providerSpec.TimeoutMillis = 5000
	providerSpec.SerializeRequests = true
	registry.Providers["p1"] = providerSpec
	provider := newBlockingClient(nil)
	next := newBlockingClient(nil)
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": provider, "p2": next}, store.NewMemory(core.Budget{}), metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	first := make(chan error, 1)
	go func() {
		_, err := router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}, emit)
		first <- err
	}()
	<-provider.entered
	preCancelled, cancelPre := context.WithCancel(context.Background())
	cancelPre()
	if _, err := router.Stream(preCancelled, Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}, emit); !errors.Is(err, context.Canceled) {
		t.Fatalf("pre-cancelled call error = %v, want context.Canceled", err)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("pre-cancelled call reached the provider; calls=%d", provider.calls.Load())
	}
	ctx, cancel := context.WithCancel(context.Background())
	second := make(chan error, 1)
	go func() {
		_, err := router.Stream(ctx, Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}, emit)
		second <- err
	}()
	<-next.entered
	cancel()
	if err := <-second; !errors.Is(err, context.Canceled) {
		t.Fatalf("switching call error = %v, want context.Canceled", err)
	}
	if provider.calls.Load() != 1 {
		t.Fatalf("cancelled call reached the serialized provider; calls=%d", provider.calls.Load())
	}
	if got := metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipBusy)...); got != 1 {
		t.Fatalf("llm_skips skip_busy = %v, want 1 before the cancellation", got)
	}
	provider.release <- struct{}{}
	if err := <-first; err != nil {
		t.Fatal(err)
	}
	next.release <- struct{}{}
}

func TestRouterRechecksCooldownAfterGates(t *testing.T) {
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
	router.setCooldown(cooldownID{provider: "p1"}, time.Now().Add(time.Hour), "", 0)
	// прямой вызов цепочки минует внешние проверки cooldown в Stream
	_, err = router.clients["p1"].Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
	if !errors.Is(err, errSkipProvider) {
		t.Fatalf("chain error = %v, want errSkipProvider", err)
	}
	if provider.calls.Load() != 0 {
		t.Fatalf("adapter reached despite cooldown recheck; calls=%d", provider.calls.Load())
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
		_, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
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
	registry.Models["m3"] = ModelSpec{ID: "m3", Provider: "p1", Capabilities: Capabilities{Streaming: true}}
	provider := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{
		Model: "m1", ModelFallbacks: []string{"m3"}, Pool: "paid",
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
	_, err = router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
	if !errors.Is(err, storeErr) {
		t.Fatalf("error = %v, want usage store error", err)
	}
	if !router.CooldownUntil("p1", "").After(time.Now()) {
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
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", SessionID: "s1", Turn: 1}, func(StreamEvent) error { return nil })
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
	if got := metrics.Labeled(metricAttempts, targetLabels("p1", "m1", eventError)...); got != 1 {
		t.Fatalf("llm_attempts error-labeled = %v, want 1", got)
	}
	if got := metrics.Labeled(metricAttempts, targetLabels("p1", "m1", eventSuccess)...); got != 1 {
		t.Fatalf("llm_attempts success-labeled = %v, want 1", got)
	}
	if got := metrics.Labeled(metricErrors, targetLabels("p1", "m1", eventError)...); got != 1 {
		t.Fatalf("llm_errors labeled = %v, want 1", got)
	}
	if got := metrics.Labeled(metricCostUSD, targetLabels("p1", "m1", eventSuccess)...); got <= 0 {
		t.Fatalf("llm_cost_usd labeled = %v, want > 0", got)
	}
}

// usageTotal — сумма тех же полей записей попыток: с ней обязан сходиться usage вызова.
func usageTotal(records []store.UsageRecord) core.Usage {
	var total core.Usage
	for _, record := range records {
		total = addAttemptUsage(total, record.Usage)
	}
	return total
}

func TestRouterRetriedAttemptUsageSumsIntoResponse(t *testing.T) {
	registry := testRegistry()
	provider := &attemptClient{
		responses: []Response{
			{Usage: core.Usage{InputTokens: 8000, OutputTokens: 500}},
			{Message: core.Message{Role: core.RoleAssistant}, Usage: core.Usage{InputTokens: 100, OutputTokens: 20}},
		},
		errors: []error{errors.New("upstream stalled"), nil},
	}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", SessionID: "s1", Turn: 1}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got.Usage.InputTokens != 8100 || got.Usage.OutputTokens != 520 {
		t.Fatalf("response usage = %+v, want the sum of both attempts", got.Usage)
	}
	if got.Usage.Provider != "p1" || got.Usage.Model != "m1" {
		t.Fatalf("identity of the summed usage = %+v, want the attempt that answered", got.Usage)
	}
	records := usage.UsageRecords()
	if len(records) != 2 {
		t.Fatalf("attempt records = %+v", records)
	}
	if want := usageTotal(records); want != got.Usage {
		t.Fatalf("response usage = %+v, records sum = %+v", got.Usage, want)
	}
}

func TestRouterFailedCallReturnsUsageOfEveryAttempt(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 2
	spec.Patterns = nil
	registry.Providers["p1"] = spec
	provider := &attemptClient{
		responses: []Response{
			{Usage: core.Usage{InputTokens: 6000, OutputTokens: 300}},
			{Usage: core.Usage{InputTokens: 7000, OutputTokens: 200}},
		},
		errors: []error{errors.New("upstream stalled"), errors.New("upstream stalled")},
	}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", SessionID: "s1", Turn: 1}, func(StreamEvent) error { return nil })
	if err == nil || !errors.Is(err, ErrNoProvidersAvailable) {
		t.Fatalf("error = %v, want ErrNoProvidersAvailable", err)
	}
	if got.Usage.InputTokens != 13000 || got.Usage.OutputTokens != 500 {
		t.Fatalf("usage on a failed call = %+v, want the sum of both attempts", got.Usage)
	}
	records := usage.UsageRecords()
	if len(records) != 2 {
		t.Fatalf("attempt records = %+v", records)
	}
	if want := usageTotal(records); want != got.Usage {
		t.Fatalf("error response usage = %+v, records sum = %+v", got.Usage, want)
	}
}

func TestRouterLocksDownMatchedProviderAndFallsBack(t *testing.T) {
	registry := testRegistry()
	primary := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	fallback := &attemptClient{responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}}}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if !router.CooldownUntil("p1", "").After(time.Now()) || primary.calls != 1 || fallback.calls != 1 {
		t.Fatalf("cooldown=%v primary=%d fallback=%d", router.CooldownUntil("p1", ""), primary.calls, fallback.calls)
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
	if _, err := router.Stream(ctx, Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatalf("client panic must be recovered as an attempt failure, got: %v", err)
	}
	records := usage.UsageRecords()
	if len(records) != 2 || records[0].Error == "" || records[1].Error != "" {
		t.Fatalf("attempt records = %+v", records)
	}
	if _, err := router.Stream(ctx, Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil }); err != nil {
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
	router.setCooldown(cooldownID{provider: "p1"}, tomorrow, "", 0)
	router.setCooldown(cooldownID{provider: "p1"}, time.Now().UTC().Add(5*time.Minute), "", 0)
	if got := router.CooldownUntil("p1", ""); !got.Equal(tomorrow) {
		t.Fatalf("cooldown shortened to %v, want kept until %v", got, tomorrow)
	}
}

func TestRouterSendsEachRequestModelOnlyToItsProvider(t *testing.T) {
	registry := testRegistry()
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
	_, err = router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}, func(StreamEvent) error { return nil })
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
		t.Fatalf("fallback attempts = %+v, want single attempt with m2", fallback.requests)
	}
}

func TestRouterSkipsProviderThatServesNoRequestedModel(t *testing.T) {
	registry := testRegistry()
	registry.Providers["p3"] = ProviderSpec{Name: "p3", Pool: "paid", Retries: 1, TimeoutMillis: 1000}
	foreign := &attemptClient{}
	serving := &attemptClient{responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}}}
	unused := &attemptClient{}
	router, err := NewRouter(registry, map[string]Client{"p1": foreign, "p2": serving, "p3": unused}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m2", Pool: "paid"}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	if foreign.calls != 0 || unused.calls != 0 {
		t.Fatalf("providers without the requested model got calls: p1=%d p3=%d", foreign.calls, unused.calls)
	}
	if serving.calls != 1 || serving.requests[0].Model != "m2" {
		t.Fatalf("serving provider attempts = %+v, want single attempt with m2", serving.requests)
	}
}

func TestRouterFailsWhenNoProviderServesRequestedModels(t *testing.T) {
	registry := Registry{
		Models: map[string]ModelSpec{
			"m1": {ID: "m1", Provider: "p3", Capabilities: Capabilities{Streaming: true}},
			"m2": {ID: "m2", Provider: "p4", Capabilities: Capabilities{Streaming: true}},
		},
		Providers: map[string]ProviderSpec{
			"p1": {Name: "p1", Pool: "paid", Retries: 1, TimeoutMillis: 1000},
			"p2": {Name: "p2", Pool: "paid", Retries: 1, TimeoutMillis: 1000},
			"p3": {Name: "p3", Pool: "paid", Retries: 1, TimeoutMillis: 1000},
			"p4": {Name: "p4", Pool: "paid", Retries: 1, TimeoutMillis: 1000},
		},
	}
	router, err := NewRouter(registry, map[string]Client{"p1": &attemptClient{}, "p2": &attemptClient{}}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}, func(StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), `no provider in pool "paid" serves models [m1 m2]`) {
		t.Fatalf("error = %v, want pool and requested models listed", err)
	}
}

func TestRouterDoesNotSubstituteModelOnAnotherProvider(t *testing.T) {
	registry := Registry{
		Models: map[string]ModelSpec{
			"m1":         {ID: "m1", Provider: "p1", Capabilities: Capabilities{Streaming: true}},
			"zz-first":   {ID: "zz-first", Provider: "p2", Capabilities: Capabilities{Streaming: true}},
			"aaa-second": {ID: "aaa-second", Provider: "p2", Capabilities: Capabilities{Streaming: true}},
		},
		Providers: map[string]ProviderSpec{
			"p1": {Name: "p1", Pool: "paid", Retries: 1, TimeoutMillis: 1000},
			"p2": {Name: "p2", Pool: "paid", Retries: 2, TimeoutMillis: 1000},
		},
	}
	primary := &attemptClient{errors: []error{errors.New("403 forbidden")}}
	foreign := &attemptClient{responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": foreign}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("request was served by a model that was never requested")
	}
	if !errors.Is(err, ErrNoProvidersAvailable) || !strings.Contains(err.Error(), "p1 attempt 1") {
		t.Fatalf("error = %v, want the requested model failure only", err)
	}
	if len(foreign.requests) != 0 {
		t.Fatalf("provider p2 received foreign-model requests: %+v", foreign.requests)
	}
}

func TestRouterCrossProviderFallbackUsesDeclaredModelAndLogsIt(t *testing.T) {
	registry := Registry{
		Models: map[string]ModelSpec{
			"free-model": {ID: "free-model", Provider: "a-free", Capabilities: Capabilities{Streaming: true}},
			"paid-model": {ID: "paid-model", Provider: "z-paid", Capabilities: Capabilities{Streaming: true}},
		},
		Providers: map[string]ProviderSpec{
			"a-free": {Name: "a-free", Pool: "free", Retries: 1, TimeoutMillis: 1000},
			"z-paid": {Name: "z-paid", Pool: "paid", Retries: 1, TimeoutMillis: 1000},
		},
	}
	free := &attemptClient{errors: []error{errors.New("403 model is not allowed")}}
	paid := &attemptClient{responses: []Response{{Message: core.Message{Role: core.RoleAssistant}, Usage: core.Usage{InputTokens: 10, OutputTokens: 4}}}}
	var logs strings.Builder
	router, err := NewRouter(registry, map[string]Client{"a-free": free, "z-paid": paid}, store.NewMemory(core.Budget{}), meter.Noop{}, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "free-model", ModelFallbacks: []string{"paid-model"}, Pool: "free"}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if free.calls != 1 || paid.calls != 1 || paid.requests[0].Model != "paid-model" {
		t.Fatalf("free=%d paid=%+v", free.calls, paid.requests)
	}
	if got.Usage.Model != "paid-model" {
		t.Fatalf("response model = %q, want the served fallback model", got.Usage.Model)
	}
	var fallbackLines []string
	for _, line := range strings.Split(logs.String(), "\n") {
		if strings.Contains(line, "served by fallback model") {
			fallbackLines = append(fallbackLines, line)
		}
	}
	if len(fallbackLines) != 1 {
		t.Fatalf("fallback logs = %v, want one per attempt", fallbackLines)
	}
	for _, attr := range []string{"requested_model=free-model", "model=paid-model", "provider=z-paid"} {
		if !strings.Contains(fallbackLines[0], attr) {
			t.Fatalf("fallback log %q misses %q", fallbackLines[0], attr)
		}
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
	_, err = router.Stream(ctx, Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error {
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
	if got := metrics.Labeled(metricErrors, targetLabels("p1", "m1", eventError)...); got != 0 {
		t.Fatalf("labeled llm_errors = %v after canceled emit, want 0", got)
	}
}

func testRegistry() Registry {
	return Registry{
		Models: map[string]ModelSpec{
			"m1": {ID: "m1", Provider: "p1", Capabilities: Capabilities{Streaming: true, ThinkingLevels: []core.ThinkingLevel{core.ThinkingMedium}, Thinking: ThinkingSpec{Budget: map[core.ThinkingLevel]int{core.ThinkingMedium: 4096}}}, Pricing: Pricing{InputPerMillion: 2, OutputPerMillion: 3, ReasoningPerMillion: 3}},
			"m2": {ID: "m2", Provider: "p2", Capabilities: Capabilities{Streaming: true}},
		},
		Providers: map[string]ProviderSpec{
			"p1": {Name: "p1", Pool: "paid", Retries: 2, TimeoutMillis: 1000, Patterns: []ErrorPattern{{Pattern: "429", Wait: "1h"}}},
			"p2": {Name: "p2", Pool: "paid", Retries: 1, TimeoutMillis: 1000},
		},
	}
}
