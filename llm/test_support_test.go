// Фейки и общие хелперы тестов пакета llm: клиенты провайдеров, приёмник логов,
// сумма usage и тестовый реестр моделей.
package llm

import (
	"context"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/store"
)

type attemptClient struct {
	responses []Response
	errors    []error
	requests  []Request
	calls     int
}

type blockingClient struct {
	calls      atomic.Int32
	active     atomic.Int32
	maximum    atomic.Int32
	entered    chan struct{}
	release    chan struct{}
	firstError error
}

func newBlockingClient(firstError error) *blockingClient {
	return &blockingClient{
		entered:    make(chan struct{}, 2),
		release:    make(chan struct{}, 2),
		firstError: firstError,
	}
}

func (c *blockingClient) Stream(ctx context.Context, _ Request, _ func(StreamEvent) error) (Response, error) {
	call := c.calls.Add(1)
	active := c.active.Add(1)
	for maximum := c.maximum.Load(); active > maximum && !c.maximum.CompareAndSwap(maximum, active); maximum = c.maximum.Load() {
	}
	defer c.active.Add(-1)
	c.entered <- struct{}{}
	select {
	case <-ctx.Done():
		return Response{}, ctx.Err()
	case <-c.release:
	}
	if call == 1 && c.firstError != nil {
		return Response{}, c.firstError
	}
	return Response{Message: core.Message{Role: core.RoleAssistant}}, nil
}

type panicOnceClient struct {
	calls int
}

func (c *panicOnceClient) Stream(context.Context, Request, func(StreamEvent) error) (Response, error) {
	c.calls++
	if c.calls == 1 {
		panic("adapter exploded")
	}
	return Response{Message: core.Message{Role: core.RoleAssistant}}, nil
}

type failingUsageSink struct {
	err error
}

func (s failingUsageSink) AppendUsage(context.Context, store.UsageRecord) error { return s.err }
func (failingUsageSink) AppendToolUsage(context.Context, store.ToolUsageRecord) error {
	return nil
}

func (c *attemptClient) Stream(_ context.Context, request Request, _ func(StreamEvent) error) (Response, error) {
	index := c.calls
	c.calls++
	c.requests = append(c.requests, request)
	response := Response{}
	if index < len(c.responses) {
		response = c.responses[index]
	}
	if index < len(c.errors) && c.errors[index] != nil {
		return response, c.errors[index]
	}
	return response, nil
}

type spyClient struct {
	calls int
}

func (c *spyClient) Stream(context.Context, Request, func(StreamEvent) error) (Response, error) {
	c.calls++
	return Response{Message: core.Message{Role: core.RoleAssistant}}, nil
}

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

// usageTotal — сумма тех же полей записей попыток: с ней обязан сходиться usage вызова.
func usageTotal(records []store.UsageRecord) core.Usage {
	var total core.Usage
	for _, record := range records {
		total = addAttemptUsage(total, record.Usage)
	}
	return total
}

func testRegistry() Registry {
	return Registry{
		Models: map[string]ModelSpec{
			"m1": {ID: "m1", Provider: "p1", Capabilities: Capabilities{Streaming: true, ThinkingLevels: []core.ThinkingLevel{core.ThinkingMedium}, Thinking: ThinkingSpec{Budget: map[core.ThinkingLevel]int{core.ThinkingMedium: 4096}}}, Pricing: Pricing{InputPerMillion: 2, OutputPerMillion: 3, ReasoningPerMillion: 3}},
			"m2": {ID: "m2", Provider: "p2", Capabilities: Capabilities{Streaming: true}},
		},
		Providers: map[string]ProviderSpec{
			// пауза повтора в миллисекунду: тесты проверяют её наличие, а не длительность
			"p1": {
				Name: "p1", Pool: "paid", Retries: 2, TimeoutMillis: 1000,
				RetryBackoffMillis: 1, RetryBackoffLimitMillis: 1,
				Patterns: []ErrorPattern{{Pattern: "429", Wait: "1h"}},
			},
			"p2": {
				Name: "p2", Pool: "paid", Retries: 1, TimeoutMillis: 1000,
				RetryBackoffMillis: 1, RetryBackoffLimitMillis: 1,
			},
		},
	}
}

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
