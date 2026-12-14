// Stream: входная валидация, исчерпание цепочки, отмена при переключении цели
// и событие исчерпания в логе.
package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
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

func TestRouterLogsChainExhaustionWhenNoTargetServes(t *testing.T) {
	registry := testRegistry()
	for _, name := range []string{"p1", "p2"} {
		spec := registry.Providers[name]
		spec.Retries = 1
		spec.Patterns = nil
		registry.Providers[name] = spec
	}
	primary := &attemptClient{errors: []error{errors.New("403 forbidden")}}
	fallback := &attemptClient{errors: []error{errors.New("403 forbidden")}}
	handler := &recordHandler{}
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, slog.New(handler))
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{
		SessionID: "s1", Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid",
	}, func(StreamEvent) error { return nil })
	if !errors.Is(err, ErrNoProvidersAvailable) {
		t.Fatalf("error = %v, want ErrNoProvidersAvailable", err)
	}
	exhausted := handler.find("LLM target attempts exhausted")
	if len(exhausted) != 2 {
		t.Fatalf("attempts exhausted events = %d, want 2: %v", len(exhausted), handler.events)
	}
	for _, event := range exhausted {
		if event.level < slog.LevelWarn {
			t.Fatalf("attempts exhausted level = %v, want warn or higher", event.level)
		}
		if got := requireAttr(t, event, "session").String(); got != "s1" {
			t.Fatalf("session = %q, want s1", got)
		}
		if got := fmt.Sprint(event.attrs["error"]); !strings.Contains(got, "403") {
			t.Fatalf("error attr = %q, want the 403 cause", got)
		}
	}
	chain := handler.find("LLM chain exhausted")
	if len(chain) != 1 {
		t.Fatalf("chain exhausted events = %d, want 1", len(chain))
	}
	if chain[0].level < slog.LevelWarn {
		t.Fatalf("chain exhausted level = %v, want warn or higher", chain[0].level)
	}
	if got := requireAttr(t, chain[0], "attempts").Int64(); got != 2 {
		t.Fatalf("attempts = %d, want 2", got)
	}
	if got := fmt.Sprint(chain[0].attrs["failures"]); !strings.Contains(got, "403") {
		t.Fatalf("failures = %q, want the per-target causes", got)
	}
}

// Системный промпт переживает переключение цели: его получает и основная, и
// запасная цель, а история сообщений остаётся без промпта.
func TestRouterKeepsSystemPromptAcrossTargets(t *testing.T) {
	failure := errors.New("503 unavailable")
	primary := &attemptClient{errors: []error{failure, failure, failure}}
	fallback := &attemptClient{responses: []Response{{}}}
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	request := Request{
		Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid", SystemPrompt: "PERSONA",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
	}
	if _, err := router.Stream(context.Background(), request, func(StreamEvent) error { return nil }); err != nil {
		t.Fatalf("stream with a fallback: %v", err)
	}
	if len(primary.requests) == 0 || len(fallback.requests) != 1 {
		t.Fatalf("requests = %d primary, %d fallback, want both targets reached", len(primary.requests), len(fallback.requests))
	}
	for name, client := range map[string]*attemptClient{"primary": primary, "fallback": fallback} {
		got := client.requests[0]
		if got.SystemPrompt != "PERSONA" {
			t.Fatalf("%s request system prompt = %q, want %q", name, got.SystemPrompt, "PERSONA")
		}
		for _, message := range got.Messages {
			if message.Role == core.RoleSystem {
				t.Fatalf("%s request history carries a system message: %+v", name, got.Messages)
			}
		}
	}
}
