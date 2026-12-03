// Цепочка клиента провайдера: слот сериализации, гейт rate-limit, таймаут
// и повторная проверка локдауна внутри цепочки.
package llm

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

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
	if !router.cooldownUntil("p1", "").IsZero() {
		t.Fatalf("busy skip set cooldown %v", router.cooldownUntil("p1", ""))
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
	if !router.cooldownUntil("p1", "").IsZero() {
		t.Fatalf("rate-limit skip set cooldown %v", router.cooldownUntil("p1", ""))
	}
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

func TestBusySkipDoesNotBurnRateLimitToken(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.SerializeRequests = true
	spec.TimeoutMillis = 30000
	spec.RatePerSecond = 0.5 // один токен раз в 2 c
	spec.Burst = 1
	spec.Patterns = nil
	registry.Providers["p1"] = spec
	other := registry.Providers["p2"]
	other.Retries = 1
	registry.Providers["p2"] = other

	serialized := newBlockingClient(nil)
	served := &countingClient{}
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": serialized, "p2": served},
		store.NewMemory(core.Budget{}), metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }

	// A: занимает слот и сжигает первый токен.
	hold := make(chan error, 1)
	go func() {
		_, err := router.Stream(context.Background(), Request{SessionID: "a", Model: "m1", Pool: "paid"}, emit)
		hold <- err
	}()
	<-serialized.entered

	// ждём пополнения бакета (один токен раз в 2 c)
	time.Sleep(2100 * time.Millisecond)

	// B: слот занят -> пропуск; токен должен был остаться нетронутым.
	_, errB := router.Stream(context.Background(), Request{SessionID: "b", Model: "m1", Pool: "paid"}, emit)
	if errB == nil {
		t.Fatal("B must be skipped while the slot is busy")
	}
	if got := metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipBusy)...); got != 1 {
		t.Fatalf("skip_busy = %v, want 1", got)
	}
	if got := metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipRateLimit)...); got != 0 {
		t.Fatalf("skip_rate_limit = %v after busy skip, want 0: the token must stay untouched", got)
	}

	// слот свободен, бакет полон (токен не сожжён пропуском B) -> C обязан пройти на p1
	serialized.release <- struct{}{}
	if err := <-hold; err != nil {
		t.Fatalf("A failed: %v", err)
	}
	serialized.release <- struct{}{} // релиз для C в блокирующем клиенте
	if _, err := router.Stream(context.Background(), Request{SessionID: "c", Model: "m1", Pool: "paid"}, emit); err != nil {
		t.Fatalf("C with free slot and refilled bucket must be served by p1, got err=%v skip_rate_limit=%v",
			err, metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipRateLimit)...))
	}
}

func TestRouterHundredConcurrentCallsNobodyWaits(t *testing.T) {
	registry := testRegistry()
	serializedSpec := registry.Providers["p1"]
	serializedSpec.Retries = 1
	serializedSpec.TimeoutMillis = 5000
	serializedSpec.SerializeRequests = true
	serializedSpec.Patterns = nil
	registry.Providers["p1"] = serializedSpec
	fallbackSpec := registry.Providers["p2"]
	fallbackSpec.Retries = 1
	registry.Providers["p2"] = fallbackSpec
	serialized := newBlockingClient(nil)
	served := &countingClient{}
	handler := &recordHandler{}
	metrics := meter.NewMemory()
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": serialized, "p2": served}, usage, metrics, slog.New(handler))
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	hold := make(chan error, 1)
	go func() {
		_, err := router.Stream(context.Background(), Request{SessionID: "holder", Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}, emit)
		hold <- err
	}()
	<-serialized.entered

	const concurrent = 99
	results := make(chan error, concurrent)
	start := time.Now()
	for range concurrent {
		go func() {
			_, err := router.Stream(context.Background(), Request{
				Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid",
			}, emit)
			results <- err
		}()
	}
	deadline := time.After(5 * time.Second)
	for i := range concurrent {
		select {
		case err := <-results:
			if err != nil {
				t.Fatalf("concurrent call %d = %v, want service by the fallback", i, err)
			}
		case <-deadline:
			t.Fatalf("only %d of %d calls finished while the slot was busy: someone waited", i, concurrent)
		}
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("batch of %d calls took %v, want an immediate switch", concurrent, elapsed)
	}
	// слот всё ещё занят: если бы вызовы ждали очередь, партия не завершилась бы
	if got := serialized.calls.Load(); got != 1 {
		t.Fatalf("serialized provider calls = %d, want only the holder", got)
	}
	serialized.release <- struct{}{}
	if err := <-hold; err != nil {
		t.Fatal(err)
	}
	if got := serialized.maximum.Load(); got != 1 {
		t.Fatalf("provider parallelism = %d, want 1", got)
	}
	if got := served.callCount(); got != concurrent {
		t.Fatalf("fallback served = %d, want %d", got, concurrent)
	}
	if got := metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipBusy)...); got != concurrent {
		t.Fatalf("llm_skips skip_busy = %v, want %d", got, concurrent)
	}
	if got := metrics.Labeled(metricErrors, targetLabels("p1", "m1", eventError)...); got != 0 {
		t.Fatalf("llm_errors = %v, want 0: skips are not provider errors", got)
	}
	switches := handler.find("LLM target switch")
	busySwitches := 0
	for _, event := range switches {
		if event.attrs["reason"].String() == eventSkipBusy {
			busySwitches++
		}
	}
	if busySwitches != concurrent {
		t.Fatalf("busy switch log events = %d, want %d", busySwitches, concurrent)
	}
}
