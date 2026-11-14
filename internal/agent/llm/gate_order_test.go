// gate_order_test: регрессия порядка гейтов — пропуск по занятому слоту
// не сжигает токен rate-limit: следующий реальный вызов при свободном
// слоте и полном бакете обслуживается, а не пропускается гейтом лимита.
package llm

import (
	"context"
	"testing"
	"time"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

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
