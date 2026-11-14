// cooldown_scope_test — охват локдауна из конфига провайдера:
// «model» оставляет соседнюю модель в цепочке, «provider» блокирует все модели.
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

func scopeRegistry(scope string) Registry {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.CooldownScope = scope
	spec.Patterns = []ErrorPattern{{Pattern: "429", Wait: "1m"}}
	registry.Providers["p1"] = spec
	registry.Models["m3"] = ModelSpec{ID: "m3", Provider: "p1", Capabilities: Capabilities{Streaming: true}}
	return registry
}

func TestCooldownScopeModelKeepsSiblingModelInChain(t *testing.T) {
	provider := &attemptClient{
		responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}}},
		errors:    []error{errors.New("429 rate limit")},
	}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(scopeRegistry(cooldownScopeModel), map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{
		Model: "m1", ModelFallbacks: []string{"m3"}, Pool: "paid", SessionID: "s1",
	}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got.Usage.Model != "m3" || provider.calls != 2 || provider.requests[1].Model != "m3" {
		t.Fatalf("response model = %q calls=%d requests=%+v, want service by the sibling model", got.Usage.Model, provider.calls, provider.requests)
	}
	if !router.CooldownUntil("p1", "m1").After(time.Now()) {
		t.Fatal("failed model must be in cooldown")
	}
	if !router.CooldownUntil("p1", "m3").IsZero() {
		t.Fatalf("sibling model locked until %v", router.CooldownUntil("p1", "m3"))
	}
}

func TestCooldownScopeProviderBlocksAllModels(t *testing.T) {
	provider := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	router, err := NewRouter(scopeRegistry(cooldownScopeProvider), map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{
		Model: "m1", ModelFallbacks: []string{"m3"}, Pool: "paid",
	}, func(StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("request must fail when the whole provider is locked")
	}
	if provider.calls != 1 {
		t.Fatalf("sibling model was attempted despite provider cooldown; calls=%d", provider.calls)
	}
	if !router.CooldownUntil("p1", "m3").After(time.Now()) {
		t.Fatal("provider scope must lock every model of the provider")
	}
}
