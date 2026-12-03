// План вызова: прилипание диалога к последней успешной цели, порядок целей,
// выбор провайдера под запрошенные модели.
package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

func affinityRegistry(cacheTTL string) Registry {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = nil
	registry.Providers["p1"] = spec
	for _, id := range []string{"m1", "m2"} {
		model := registry.Models[id]
		model.CacheTTL = cacheTTL
		registry.Models[id] = model
	}
	return registry
}

// affinityRequest: диалог и прогон в нём; один диалог живёт много прогонов.
func affinityRequest(conversation, session string) Request {
	return Request{
		SessionID: session, ConversationID: conversation,
		Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid",
	}
}

// affinityRouter: прилипание проверяется на реестре с объявленным сроком prefix cache.
// Клиенты возвращаются отдельно: цепочка middleware оборачивает их до Router.
func affinityRouter(t *testing.T, registry Registry, primary, fallback *attemptClient) (*Router, *attemptClient, *attemptClient) {
	t.Helper()
	return affinityRouterWith(t, registry, primary, fallback, time.Now)
}

// affinityRouterWith собирает Router с подменяемым временем.
func affinityRouterWith(
	t *testing.T, registry Registry, primary, fallback *attemptClient, now func() time.Time,
) (*Router, *attemptClient, *attemptClient) {
	t.Helper()
	if primary == nil {
		primary = &attemptClient{errors: []error{errors.New("temporary failure")}}
	}
	if fallback == nil {
		fallback = &attemptClient{responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}}}}
	}
	router, err := newRouter(registry, map[string]Client{"p1": primary, "p2": fallback},
		store.NewMemory(core.Budget{}), meter.Noop{}, nil, now)
	if err != nil {
		t.Fatal(err)
	}
	return router, primary, fallback
}

func TestRouterStickyTargetAcrossTurnsOfOneRun(t *testing.T) {
	router, primary, fallback := affinityRouter(t, affinityRegistry(""), nil, nil)
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	if primary.calls != 1 || fallback.calls != 1 {
		t.Fatalf("turn 1: primary=%d fallback=%d", primary.calls, fallback.calls)
	}
	plan, err := router.plan(affinityRequest("c1", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].provider != "p2" || plan[0].model.ID != "m2" {
		t.Fatalf("turn 2 plan starts with %s/%s, want p2/m2", plan[0].provider, plan[0].model.ID)
	}
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	if primary.calls != 1 {
		t.Fatalf("turn 2 touched the old target: p1 calls = %d, want 1", primary.calls)
	}
	if fallback.calls != 2 || fallback.requests[1].Model != "m2" {
		t.Fatalf("turn 2 fallback requests = %+v, want second m2 attempt", fallback.requests)
	}
}

func TestRouterAffinityCrossesReplyWhileCacheIsWarm(t *testing.T) {
	router, _, _ := affinityRouter(t, affinityRegistry("5m"), nil, nil)
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	// следующая реплика того же диалога — другой прогон, заметка та же
	plan, err := router.plan(affinityRequest("c1", "s2"))
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].provider != "p2" || plan[0].model.ID != "m2" {
		t.Fatalf("next reply plan starts with %s/%s, want sticky p2/m2", plan[0].provider, plan[0].model.ID)
	}
}

func TestRouterAffinityExpiresWithDeclaredCacheWindow(t *testing.T) {
	base := time.Now()
	current := base
	router, _, _ := affinityRouterWith(t, affinityRegistry("5m"), nil, nil, func() time.Time { return current })
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	current = base.Add(4 * time.Minute)
	if plan, _ := router.plan(affinityRequest("c1", "s2")); plan[0].provider != "p2" {
		t.Fatalf("plan inside the cache window starts with %s, want sticky p2", plan[0].provider)
	}
	current = base.Add(6 * time.Minute)
	if plan, _ := router.plan(affinityRequest("c1", "s2")); plan[0].provider != "p1" {
		t.Fatalf("plan after the cache window starts with %s, want the chain order back", plan[0].provider)
	}
	// протухшая заметка не выселяется на чтении: чистка не должна стоить обхода карты
	if router.affinity.len() != 1 {
		t.Fatalf("affinity entries = %d, want the expired note kept until evicted by capacity", router.affinity.len())
	}
}

func TestRouterAffinityWithoutDeclaredCacheWindowStaysInRun(t *testing.T) {
	base := time.Now()
	current := base
	router, _, _ := affinityRouterWith(t, affinityRegistry(""), nil, nil, func() time.Time { return current })
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	// внутри прогона срок не действует: соседний турн не пробует цель, от которой ушли
	current = base.Add(24 * time.Hour)
	if plan, _ := router.plan(affinityRequest("c1", "s1")); plan[0].provider != "p2" {
		t.Fatalf("turn plan starts with %s, want sticky p2 regardless of age", plan[0].provider)
	}
	// между репликами прилипания нет: модель не объявила срок prefix cache
	if plan, _ := router.plan(affinityRequest("c1", "s2")); plan[0].provider != "p1" {
		t.Fatalf("next reply plan starts with %s, want the chain order without cache_ttl", plan[0].provider)
	}
}

func TestRouterAffinityFollowsSuccessAndFailure(t *testing.T) {
	router, primary, _ := affinityRouter(t, affinityRegistry(""), &attemptClient{errors: []error{nil, errors.New("temporary failure")}}, nil)
	emit := func(StreamEvent) error { return nil }
	// турн 1: успех на p1 — прилипание к p1/m1
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	// турн 2: прилипшая цель отказалась — успех на соседней перезаписывает прилипание
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	plan, err := router.plan(affinityRequest("c1", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].provider != "p2" || plan[1].provider != "p1" {
		t.Fatalf("turn 3 plan = %s/%s, %s/%s; want p2 first, p1 back at its place", plan[0].provider, plan[0].model.ID, plan[1].provider, plan[1].model.ID)
	}
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	if primary.calls != 2 {
		t.Fatalf("turn 3 touched p1: calls = %d, want 2", primary.calls)
	}
}

func TestRouterAffinitySurvivesFullyFailedTurn(t *testing.T) {
	router, _, _ := affinityRouter(t, affinityRegistry(""),
		&attemptClient{errors: []error{nil, errors.New("down"), errors.New("down")}},
		&attemptClient{errors: []error{errors.New("down")}})
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), affinityRequest("c1", "s1"), emit); !errors.Is(err, ErrNoProvidersAvailable) {
		t.Fatalf("fully failed turn error = %v, want ErrNoProvidersAvailable", err)
	}
	plan, err := router.plan(affinityRequest("c1", "s1"))
	if err != nil {
		t.Fatal(err)
	}
	if plan[0].provider != "p1" {
		t.Fatalf("failed turn reset affinity: plan starts with %s, want p1", plan[0].provider)
	}
}

func TestRouterAffinityIsolatedPerConversation(t *testing.T) {
	router, _, _ := affinityRouter(t, affinityRegistry("5m"),
		&attemptClient{errors: []error{errors.New("temporary failure"), nil}}, &attemptClient{responses: []Response{{}, {}}})
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), affinityRequest("conversation-a", "s1"), emit); err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), affinityRequest("conversation-b", "s2"), emit); err != nil {
		t.Fatal(err)
	}
	planA, err := router.plan(affinityRequest("conversation-a", "s3"))
	if err != nil {
		t.Fatal(err)
	}
	planB, err := router.plan(affinityRequest("conversation-b", "s4"))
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

func TestRouterAffinityEvictsOldestConversationByCapacity(t *testing.T) {
	base := time.Now()
	current := base
	router, _, _ := affinityRouterWith(t, affinityRegistry("5m"), nil, nil, func() time.Time { return current })
	target := planTarget{provider: "p2", model: ModelSpec{ID: "m2"}}
	for i := range affinityCapacity + 8 {
		current = base.Add(time.Duration(i) * time.Second)
		router.setAffinity(fmt.Sprintf("conversation-%d", i), "s", target)
	}
	if router.affinity.len() != affinityCapacity {
		t.Fatalf("affinity entries = %d, want the capacity bound %d", router.affinity.len(), affinityCapacity)
	}
	if _, alive := router.affinity.get("conversation-0"); alive {
		t.Fatal("oldest conversation survived capacity eviction")
	}
	if _, alive := router.affinity.get(fmt.Sprintf("conversation-%d", affinityCapacity+7)); !alive {
		t.Fatal("fresh conversation was evicted")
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
	for line := range strings.SplitSeq(logs.String(), "\n") {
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
