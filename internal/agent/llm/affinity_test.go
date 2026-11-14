// affinity_test — прилипание плана сессии к последней успешной цели:
// пересортировка плана, обновление только на успехе, изоляция по сессии.
package llm

import (
	"context"
	"errors"
	"testing"
	"time"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

func affinityRegistry() Registry {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = nil
	registry.Providers["p1"] = spec
	return registry
}

func affinityRequest(session string) Request {
	return Request{
		SessionID: session, Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid",
	}
}

func TestRouterPlanStartsFromSessionStickyTarget(t *testing.T) {
	registry := affinityRegistry()
	primary := &attemptClient{errors: []error{errors.New("temporary failure")}}
	fallback := &attemptClient{responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}}}}
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), affinityRequest("s1"), emit); err != nil {
		t.Fatal(err)
	}
	if primary.calls != 1 || fallback.calls != 1 {
		t.Fatalf("turn 1: primary=%d fallback=%d", primary.calls, fallback.calls)
	}
	plan, err := router.plan(affinityRequest("s1"))
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].provider != "p2" || plan[0].model.ID != "m2" {
		t.Fatalf("turn 2 plan starts with %s/%s, want p2/m2", plan[0].provider, plan[0].model.ID)
	}
	if _, err := router.Stream(context.Background(), affinityRequest("s1"), emit); err != nil {
		t.Fatal(err)
	}
	if primary.calls != 1 {
		t.Fatalf("turn 2 touched the old target: p1 calls = %d, want 1", primary.calls)
	}
	if fallback.calls != 2 || fallback.requests[1].Model != "m2" {
		t.Fatalf("turn 2 fallback requests = %+v, want second m2 attempt", fallback.requests)
	}
}

func TestRouterAffinityFollowsSuccessAndFailure(t *testing.T) {
	registry := affinityRegistry()
	primary := &attemptClient{errors: []error{nil, errors.New("temporary failure")}}
	fallback := &attemptClient{responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}}}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	// турн 1: успех на p1 — прилипание к p1/m1
	if _, err := router.Stream(context.Background(), affinityRequest("s1"), emit); err != nil {
		t.Fatal(err)
	}
	// турн 2: прилипшая цель отказалась — успех на соседней перезаписывает прилипание
	if _, err := router.Stream(context.Background(), affinityRequest("s1"), emit); err != nil {
		t.Fatal(err)
	}
	plan, err := router.plan(affinityRequest("s1"))
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].provider != "p2" || plan[1].provider != "p1" {
		t.Fatalf("turn 3 plan = %s/%s, %s/%s; want p2 first, p1 back at its place", plan[0].provider, plan[0].model.ID, plan[1].provider, plan[1].model.ID)
	}
	if _, err := router.Stream(context.Background(), affinityRequest("s1"), emit); err != nil {
		t.Fatal(err)
	}
	if primary.calls != 2 {
		t.Fatalf("turn 3 touched p1: calls = %d, want 2", primary.calls)
	}
}

func TestRouterAffinitySurvivesFullyFailedTurn(t *testing.T) {
	registry := affinityRegistry()
	primary := &attemptClient{errors: []error{nil, errors.New("down"), errors.New("down")}}
	fallback := &attemptClient{errors: []error{errors.New("down")}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), affinityRequest("s1"), emit); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), affinityRequest("s1"), emit); !errors.Is(err, ErrNoProvidersAvailable) {
		t.Fatalf("fully failed turn error = %v, want ErrNoProvidersAvailable", err)
	}
	plan, err := router.plan(affinityRequest("s1"))
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].provider != "p1" {
		t.Fatalf("failed turn reset affinity: plan starts with %s, want p1", plan[0].provider)
	}
}

func TestRouterAffinityExpiresAfterTTL(t *testing.T) {
	registry := affinityRegistry()
	primary := &attemptClient{errors: []error{errors.New("temporary failure")}}
	fallback := &attemptClient{responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}}}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	base := time.Now()
	current := base
	router.now = func() time.Time { return current }
	if _, err := router.Stream(context.Background(), affinityRequest("s1"), emit); err != nil {
		t.Fatal(err)
	}
	if plan, _ := router.plan(affinityRequest("s1")); plan[0].provider != "p2" {
		t.Fatalf("plan before TTL starts with %s, want sticky p2", plan[0].provider)
	}
	current = base.Add(affinityTTL + time.Minute)
	if plan, _ := router.plan(affinityRequest("s1")); plan[0].provider != "p1" {
		t.Fatalf("plan after TTL starts with %s, want expired affinity back to p1", plan[0].provider)
	}
	if _, expired := router.affinity["s1"]; expired {
		t.Fatal("expired affinity entry must be evicted")
	}
	// запись на новую сессию выкидывает истёкшие записи других сессий
	router.affinity["stale"] = affinityValue{provider: "p2", model: "m2", updated: base}
	if _, err := router.Stream(context.Background(), affinityRequest("s2"), emit); err != nil {
		t.Fatal(err)
	}
	if _, stale := router.affinity["stale"]; stale {
		t.Fatal("stale entry must be swept on write")
	}
	if _, alive := router.affinity["s2"]; !alive {
		t.Fatal("fresh entry must survive the sweep")
	}
}

func TestRouterAffinityExpiryDoesNotDeleteFreshUpdate(t *testing.T) {
	registry := affinityRegistry()
	primary := &attemptClient{errors: []error{errors.New("temporary failure")}}
	fallback := &attemptClient{responses: []Response{{}}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	// просроченная запись s1
	router.affinity["s1"] = affinityValue{provider: "p2", model: "m2", updated: base}
	fresh := base.Add(affinityTTL + time.Minute)
	// хук now() срабатывает в applyAffinity между чтением записи и её
	// удалением (окно гонки); в этом окне «параллельный» турн обновляет
	// прилипание той же сессии
	hooked := false
	router.now = func() time.Time {
		if !hooked {
			hooked = true
			router.setAffinity("s1", planTarget{provider: "p1", model: ModelSpec{ID: "m1"}})
		}
		return fresh
	}
	if _, err := router.plan(affinityRequest("s1")); err != nil {
		t.Fatal(err)
	}
	entry, ok := router.affinity["s1"]
	if !ok {
		t.Fatal("expiry cleanup must not delete an affinity entry refreshed in the race window")
	}
	if entry.updated != fresh || entry.provider != "p1" {
		t.Fatalf("surviving entry = %+v, want the fresh p1 update", entry)
	}
}

func TestRouterAffinityIsolatedPerSession(t *testing.T) {
	registry := affinityRegistry()
	primary := &attemptClient{errors: []error{errors.New("temporary failure"), nil}}
	fallback := &attemptClient{responses: []Response{{}, {}}}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), affinityRequest("session-a"), emit); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), affinityRequest("session-b"), emit); err != nil {
		t.Fatal(err)
	}
	planA, err := router.plan(affinityRequest("session-a"))
	if err != nil {
		t.Fatal(err)
	}
	planB, err := router.plan(affinityRequest("session-b"))
	if err != nil {
		t.Fatal(err)
	}
	if planA[0].provider != "p2" || planB[0].provider != "p1" {
		t.Fatalf("plans = A starts %s, B starts %s; want independent sticky targets", planA[0].provider, planB[0].provider)
	}
	if len(planA) != 2 || len(planB) != 2 || planA[1].provider != "p1" || planB[1].provider != "p2" {
		t.Fatalf("plans lost original order: A=%+v B=%+v", planA, planB)
	}
}
