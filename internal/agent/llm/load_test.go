// load_test — интеграционный сценарий спеки: 100 конкурентных вызовов на
// провайдер с serialize_requests. Никто не ждёт: вызовы обслуживаются или
// уходят по цепочке, метрики пропусков и логи фиксируют каждый факт.
package llm

import (
	"context"
	"log/slog"
	"sync"
	"testing"
	"time"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

type countingClient struct {
	mu       sync.Mutex
	calls    int
	requests []Request
}

func (c *countingClient) Stream(_ context.Context, request Request, _ func(StreamEvent) error) (Response, error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.calls++
	c.requests = append(c.requests, request)
	return Response{Message: core.Message{Role: core.RoleAssistant}}, nil
}

func (c *countingClient) callCount() int {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.calls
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
	for i := 0; i < concurrent; i++ {
		go func() {
			_, err := router.Stream(context.Background(), Request{
				Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid",
			}, emit)
			results <- err
		}()
	}
	deadline := time.After(5 * time.Second)
	for i := 0; i < concurrent; i++ {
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
