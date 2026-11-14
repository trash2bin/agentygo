// logs_test — структурные события деградаций роутера на фейковом slog-хендлере:
// переключение цели, установка/снятие локдауна, исчерпание попыток и цепочки.
package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

type logEvent struct {
	message string
	level   slog.Level
	attrs   map[string]slog.Value
}

type recordHandler struct {
	mu     sync.Mutex
	events []logEvent
}

func (h *recordHandler) Enabled(context.Context, slog.Level) bool { return true }

func (h *recordHandler) Handle(_ context.Context, record slog.Record) error {
	attrs := make(map[string]slog.Value)
	record.Attrs(func(attr slog.Attr) bool {
		attrs[attr.Key] = attr.Value
		return true
	})
	h.mu.Lock()
	h.events = append(h.events, logEvent{message: record.Message, level: record.Level, attrs: attrs})
	h.mu.Unlock()
	return nil
}

func (h *recordHandler) WithAttrs([]slog.Attr) slog.Handler { return h }
func (h *recordHandler) WithGroup(string) slog.Handler      { return h }

func (h *recordHandler) find(message string) []logEvent {
	h.mu.Lock()
	defer h.mu.Unlock()
	var found []logEvent
	for _, event := range h.events {
		if event.message == message {
			found = append(found, event)
		}
	}
	return found
}

func requireAttr(t *testing.T, event logEvent, key string) slog.Value {
	t.Helper()
	value, ok := event.attrs[key]
	if !ok {
		t.Fatalf("event %q misses attribute %q (attrs: %v)", event.message, key, event.attrs)
	}
	return value
}

func TestRouterLogsTargetSwitchWithAttributes(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = nil
	registry.Providers["p1"] = spec
	primary := &attemptClient{errors: []error{errors.New("403 forbidden")}}
	fallback := &attemptClient{responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}}}
	handler := &recordHandler{}
	logger := slog.New(handler)
	router, err := NewRouter(registry, map[string]Client{"p1": primary, "p2": fallback}, store.NewMemory(core.Budget{}), meter.Noop{}, logger)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := router.Stream(context.Background(), Request{
		SessionID: "s1", Model: "m1", ModelFallbacks: []string{"m2"}, Pool: "paid",
	}, func(StreamEvent) error { return nil }); err != nil {
		t.Fatal(err)
	}
	switches := handler.find("LLM target switch")
	if len(switches) != 1 {
		t.Fatalf("switch events = %d, want 1: %v", len(switches), handler.events)
	}
	event := switches[0]
	if event.level < slog.LevelWarn {
		t.Fatalf("switch level = %v, want warn or higher", event.level)
	}
	for key, want := range map[string]string{
		"session":  "s1",
		"reason":   "attempts_exhausted",
		"provider": "p1",
		"model":    "m1",
		"target":   "p2/m2",
	} {
		if got := requireAttr(t, event, key).String(); got != want {
			t.Fatalf("switch %s = %q, want %q", key, got, want)
		}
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
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, store.NewMemory(core.Budget{}), meter.Noop{}, slog.New(handler))
	if err != nil {
		t.Fatal(err)
	}
	base := time.Now()
	current := base
	router.now = func() time.Time { return current }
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
