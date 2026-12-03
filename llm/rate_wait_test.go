// Ожидание короткого rate limit: когда все цели пропущены и роутить некуда,
// вызов один раз ждёт токен в пределах объявленного у провайдера предела.
package llm

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

type counterClient struct {
	calls atomic.Int32
}

func (c *counterClient) Stream(context.Context, Request, func(StreamEvent) error) (Response, error) {
	c.calls.Add(1)
	return Response{}, nil
}

func newWaitRouter(t *testing.T, spec ProviderSpec, client Client) *Router {
	t.Helper()
	registry := testRegistry()
	registry.Providers["p1"] = spec
	router, err := NewRouter(registry, map[string]Client{"p1": client}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	return router
}

func rateSpec(name string, ratePerSecond float64, waitMillis int64) ProviderSpec {
	return ProviderSpec{
		Name: name, Pool: "paid", Retries: 1, TimeoutMillis: 5000,
		RatePerSecond: ratePerSecond, Burst: 1, RateWaitMillis: waitMillis,
		RetryBackoffMillis: 1, RetryBackoffLimitMillis: 1,
	}
}

func streamOnce(router *Router) error {
	_, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
	return err
}

func TestRouterWaitsForTokenWhenNothingElseToTry(t *testing.T) {
	client := &counterClient{}
	// один токен раз в 250 мс, предел ожидания покрывает окно
	router := newWaitRouter(t, rateSpec("p1", 4, 1000), client)
	if err := streamOnce(router); err != nil {
		t.Fatalf("first call: %v", err)
	}
	start := time.Now()
	if err := streamOnce(router); err != nil {
		t.Fatalf("second call: %v", err)
	}
	elapsed := time.Since(start)
	if elapsed < 200*time.Millisecond {
		t.Fatalf("second call served in %v, want a wait for the token window", elapsed)
	}
	if calls := client.calls.Load(); calls != 2 {
		t.Fatalf("provider calls = %d, want both calls served", calls)
	}
}

func TestRouterDoesNotWaitBeyondProviderBound(t *testing.T) {
	client := &counterClient{}
	// токен раз в 5 с, а предел ожидания — 100 мс
	router := newWaitRouter(t, rateSpec("p1", 0.2, 100), client)
	if err := streamOnce(router); err != nil {
		t.Fatalf("first call: %v", err)
	}
	start := time.Now()
	err := streamOnce(router)
	elapsed := time.Since(start)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("second call error = %v, want ErrRateLimited", err)
	}
	if elapsed >= 100*time.Millisecond {
		t.Fatalf("second call took %v, want no wait beyond the bound", elapsed)
	}
	if calls := client.calls.Load(); calls != 1 {
		t.Fatalf("provider calls = %d, want only the first", calls)
	}
}

func TestRouterKeepsImmediateSkipWithoutWaitBound(t *testing.T) {
	client := &counterClient{}
	router := newWaitRouter(t, rateSpec("p1", 4, 0), client)
	if err := streamOnce(router); err != nil {
		t.Fatalf("first call: %v", err)
	}
	start := time.Now()
	err := streamOnce(router)
	if !errors.Is(err, ErrRateLimited) {
		t.Fatalf("error = %v, want ErrRateLimited naming the reason", err)
	}
	if elapsed := time.Since(start); elapsed >= 100*time.Millisecond {
		t.Fatalf("call took %v, want an immediate skip without a declared bound", elapsed)
	}
}

// TestRateTokenWaitIsBounded под нагрузкой: на один токен претендуют трое, один
// обслуживается, остальные получают ошибку, а не ждут следующего окна.
func TestRateTokenWaitIsBounded(t *testing.T) {
	client := &counterClient{}
	router := newWaitRouter(t, rateSpec("p1", 2, 1000), client)
	if err := streamOnce(router); err != nil {
		t.Fatalf("warm-up call: %v", err)
	}
	start := time.Now()
	var (
		successes atomic.Int32
		limited   atomic.Int32
		wait      sync.WaitGroup
	)
	for range 3 {
		wait.Add(1)
		go func() {
			defer wait.Done()
			switch err := streamOnce(router); {
			case err == nil:
				successes.Add(1)
			case errors.Is(err, ErrRateLimited):
				limited.Add(1)
			default:
				t.Errorf("unexpected error: %v", err)
			}
		}()
	}
	wait.Wait()
	elapsed := time.Since(start)
	if got := successes.Load(); got != 1 {
		t.Fatalf("successes = %d, want exactly one token served", got)
	}
	if got := limited.Load(); got != 2 {
		t.Fatalf("rate limited = %d, want the two losers to fail fast", got)
	}
	if elapsed >= 2*time.Second {
		t.Fatalf("contention took %v, want a bounded single wait", elapsed)
	}
}

func TestChainWithoutTargetsReportsNoProviders(t *testing.T) {
	registry := testRegistry()
	registry.Providers["p1"] = rateSpec("p1", 4, 1000)
	// модель без провайдера в клиентах не даёт ни одной цели плана
	registry.Models["m9"] = ModelSpec{ID: "m9", Provider: "p9", Capabilities: Capabilities{Streaming: true}}
	providerSpec := rateSpec("p9", 4, 0)
	registry.Providers["p9"] = providerSpec
	router, err := NewRouter(registry, map[string]Client{"p1": &counterClient{}},
		store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m9", Pool: "paid"}, func(StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "serves models") {
		t.Fatalf("error = %v, want the empty plan to name the pool and models", err)
	}
	if errors.Is(err, ErrRateLimited) {
		t.Fatalf("error = %v, want no rate-limit class for an empty plan", err)
	}
}

// TestRouterWaitsForTheSoonestToken: обе цели цепочки под лимитом, ожидание
// берётся по ближайшему токену, а не по первому пропущенному провайдеру.
func TestRouterWaitsForTheSoonestToken(t *testing.T) {
	fast, slow := &counterClient{}, &counterClient{}
	registry := testRegistry()
	registry.Providers["p1"] = rateSpec("p1", 4, 1000)
	slowSpec := rateSpec("p2", 0.5, 5000)
	registry.Providers["p2"] = slowSpec
	router, err := NewRouter(registry, map[string]Client{"p1": fast, "p2": slow},
		store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	for _, model := range []string{"m1", "m2"} {
		if _, err := router.Stream(context.Background(), Request{Model: model, Pool: "paid"}, emit); err != nil {
			t.Fatalf("drain %s: %v", model, err)
		}
	}
	start := time.Now()
	request := Request{Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid"}
	if _, err := router.Stream(context.Background(), request, emit); err != nil {
		t.Fatalf("chain call: %v", err)
	}
	if elapsed := time.Since(start); elapsed >= time.Second {
		t.Fatalf("call took %v, want the sooner token of the two providers", elapsed)
	}
	if calls := fast.calls.Load(); calls != 2 {
		t.Fatalf("fast provider calls = %d, want the retry to land on it", calls)
	}
}
