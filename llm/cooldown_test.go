// Локдаун провайдера и модели: охват из конфига, длительность, удержание
// более длинного лока и структурные события установки и снятия.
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
	if !router.cooldownUntil("p1", "m1").After(time.Now()) {
		t.Fatal("failed model must be in cooldown")
	}
	if !router.cooldownUntil("p1", "m3").IsZero() {
		t.Fatalf("sibling model locked until %v", router.cooldownUntil("p1", "m3"))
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
	if !router.cooldownUntil("p1", "m3").After(time.Now()) {
		t.Fatal("provider scope must lock every model of the provider")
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
	if delta := want.Sub(router.cooldownUntil("p1", "").UTC()); delta < -time.Second || delta > time.Second {
		t.Fatalf("cooldown until = %v, want next UTC midnight %v (delta %v)", router.cooldownUntil("p1", ""), want, delta)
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
	if delta := want.Sub(router.cooldownUntil("p1", "")); delta < -time.Second || delta > time.Second {
		t.Fatalf("cooldown until = %v, want now+2m (delta %v)", router.cooldownUntil("p1", ""), delta)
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
	if !router.cooldownUntil("p1", "").After(time.Now()) || primary.calls != 1 || fallback.calls != 1 {
		t.Fatalf("cooldown=%v primary=%d fallback=%d", router.cooldownUntil("p1", ""), primary.calls, fallback.calls)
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
	if got := router.cooldownUntil("p1", ""); !got.Equal(tomorrow) {
		t.Fatalf("cooldown shortened to %v, want kept until %v", got, tomorrow)
	}
}

func TestRouterLogsCooldownSetAndWaitOnPatternMatch(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = []ErrorPattern{{Pattern: "429", Wait: "2m"}}
	registry.Providers["p1"] = spec
	provider := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	handler := &recordHandler{}
	base := time.Now()
	current := base
	router, err := newRouter(registry, map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}),
		meter.Noop{}, slog.New(handler), func() time.Time { return current })
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{
		SessionID: "s1", Model: "m1", Pool: "paid",
	}, func(StreamEvent) error { return nil }); err == nil {
		t.Fatal("call against the 429 must fail")
	}
	set := handler.find("LLM cooldown set")
	if len(set) != 1 {
		t.Fatalf("cooldown set events = %d, want 1", len(set))
	}
	if set[0].level < slog.LevelWarn {
		t.Fatalf("cooldown set level = %v, want warn or higher", set[0].level)
	}
	if got := requireAttr(t, set[0], "pattern").String(); got != "429" {
		t.Fatalf("pattern = %q, want 429", got)
	}
	if got := requireAttr(t, set[0], "wait").Duration(); got != 2*time.Minute {
		t.Fatalf("wait = %v, want 2m", got)
	}
	if got := requireAttr(t, set[0], "session").String(); got != "s1" {
		t.Fatalf("session = %q, want s1", got)
	}
	current = base.Add(3 * time.Minute)
	if cooling := router.isCoolingDown(spec, "m1"); cooling {
		t.Fatal("cooldown must be over after its wait")
	}
	released := handler.find("LLM cooldown released")
	if len(released) != 1 {
		t.Fatalf("cooldown released events = %d, want 1", len(released))
	}
	if got := requireAttr(t, released[0], "pattern").String(); got != "429" {
		t.Fatalf("released pattern = %q, want 429", got)
	}
	if got := requireAttr(t, released[0], "wait").Duration(); got != 2*time.Minute {
		t.Fatalf("released wait = %v, want 2m", got)
	}
}
