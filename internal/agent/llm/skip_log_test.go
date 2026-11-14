// skip_log_test: регрессия спеки llm-observability — каждый пропуск цели
// даёт структурное событие с сессией, провайдером и моделью, включая
// пропуск последней (или единственной) цели цепочки.
package llm

import (
	"context"
	"errors"
	"log/slog"
	"testing"
	"time"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

// skipEvents возвращает события, несущие атрибуты пропуска: provider+model+class.
func skipEvents(handler *recordHandler, class string) []logEvent {
	var found []logEvent
	for _, event := range handler.events {
		if provider, ok := event.attrs["provider"]; !ok || provider.String() == "" {
			continue
		}
		if _, ok := event.attrs["model"]; !ok {
			continue
		}
		if got := event.attrs["reason"].String(); got != class {
			if got := event.attrs["class"].String(); got != class {
				continue
			}
		}
		found = append(found, event)
	}
	return found
}

func TestLastTargetSkipIsLoggedWithSessionProviderModel(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = nil
	registry.Providers["p1"] = spec
	// единственная цель уже в локдауне: пропуск приходится на последнюю цель
	primary := &attemptClient{errors: []error{errors.New("403 forbidden")}}
	handler := &recordHandler{}
	router, err := NewRouter(registry, map[string]Client{"p1": primary}, store.NewMemory(core.Budget{}), meter.Noop{}, slog.New(handler))
	if err != nil {
		t.Fatal(err)
	}
	router.setCooldown(cooldownID{provider: "p1"}, router.now().Add(time.Minute), "429", time.Minute)

	_, err = router.Stream(context.Background(), Request{
		SessionID: "s1", Model: "m1", Pool: "paid",
	}, func(StreamEvent) error { return nil })
	if !errors.Is(err, ErrNoProvidersAvailable) {
		t.Fatalf("error = %v, want ErrNoProvidersAvailable", err)
	}
	events := skipEvents(handler, eventSkipCooldown)
	if len(events) == 0 {
		t.Fatalf("no structured skip event for the last target; events: %v", handler.events)
	}
	for _, event := range events {
		if event.level < slog.LevelWarn {
			t.Fatalf("skip level = %v, want warn or higher", event.level)
		}
		if got := requireAttr(t, event, "session").String(); got != "s1" {
			t.Fatalf("session = %q, want s1", got)
		}
		if got := requireAttr(t, event, "provider").String(); got != "p1" {
			t.Fatalf("provider = %q, want p1", got)
		}
		if got := requireAttr(t, event, "model").String(); got != "m1" {
			t.Fatalf("model = %q, want m1", got)
		}
	}
}
