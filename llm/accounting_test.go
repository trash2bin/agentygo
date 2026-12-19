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

func TestRouterReturnsUsageErrorWhenFailedAttemptEntersCooldown(t *testing.T) {
	registry := testRegistry()
	provider := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	storeErr := errors.New("usage store unavailable")
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, failingUsageSink{err: storeErr}, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	_, err = router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
	if !errors.Is(err, storeErr) {
		t.Fatalf("error = %v, want usage store error", err)
	}
	if !router.cooldownUntil("p1", "").After(time.Now()) {
		t.Fatal("provider cooldown was not set")
	}
}

func TestRouterRetriesAndRecordsEveryAttempt(t *testing.T) {
	registry := testRegistry()
	provider := &attemptClient{
		responses: []Response{{}, {Message: core.Message{Role: core.RoleAssistant}, Usage: core.Usage{InputTokens: 100, OutputTokens: 20}}},
		errors:    []error{errors.New("temporary failure"), nil},
	}
	usage := store.NewMemory(core.Budget{})
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", SessionID: "s1", Turn: 1}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got.Usage.CostUSD <= 0 || provider.calls != 2 {
		t.Fatalf("response=%+v calls=%d", got, provider.calls)
	}
	records := usage.UsageRecords()
	if len(records) != 2 || records[0].Error == "" || records[1].Error != "" {
		t.Fatalf("attempt records = %+v", records)
	}
	if got := metrics.Labeled(metricAttempts, targetLabels("p1", "m1", eventError)...); got != 1 {
		t.Fatalf("llm_attempts error-labeled = %v, want 1", got)
	}
	if got := metrics.Labeled(metricAttempts, targetLabels("p1", "m1", eventSuccess)...); got != 1 {
		t.Fatalf("llm_attempts success-labeled = %v, want 1", got)
	}
	if got := metrics.Labeled(metricErrors, targetLabels("p1", "m1", eventError)...); got != 1 {
		t.Fatalf("llm_errors labeled = %v, want 1", got)
	}
	if got := metrics.Labeled(metricCostUSD, targetLabels("p1", "m1", eventSuccess)...); got <= 0 {
		t.Fatalf("llm_cost_usd labeled = %v, want > 0", got)
	}
}

func TestRouterRetriedAttemptUsageSumsIntoResponse(t *testing.T) {
	registry := testRegistry()
	provider := &attemptClient{
		responses: []Response{
			{Usage: core.Usage{InputTokens: 8000, OutputTokens: 500}},
			{Message: core.Message{Role: core.RoleAssistant}, Usage: core.Usage{InputTokens: 100, OutputTokens: 20}},
		},
		errors: []error{errors.New("upstream stalled"), nil},
	}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", SessionID: "s1", Turn: 1}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got.Usage.InputTokens != 8100 || got.Usage.OutputTokens != 520 {
		t.Fatalf("response usage = %+v, want the sum of both attempts", got.Usage)
	}
	if got.Usage.Provider != "p1" || got.Usage.Model != "m1" {
		t.Fatalf("identity of the summed usage = %+v, want the attempt that answered", got.Usage)
	}
	records := usage.UsageRecords()
	if len(records) != 2 {
		t.Fatalf("attempt records = %+v", records)
	}
	if want := usageTotal(records); want != got.Usage {
		t.Fatalf("response usage = %+v, records sum = %+v", got.Usage, want)
	}
}

func TestRouterFailedCallReturnsUsageOfEveryAttempt(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 2
	spec.Patterns = nil
	registry.Providers["p1"] = spec
	provider := &attemptClient{
		responses: []Response{
			{Usage: core.Usage{InputTokens: 6000, OutputTokens: 300}},
			{Usage: core.Usage{InputTokens: 7000, OutputTokens: 200}},
		},
		errors: []error{errors.New("upstream stalled"), errors.New("upstream stalled")},
	}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", SessionID: "s1", Turn: 1}, func(StreamEvent) error { return nil })
	if err == nil || !errors.Is(err, ErrNoProvidersAvailable) {
		t.Fatalf("error = %v, want ErrNoProvidersAvailable", err)
	}
	if got.Usage.InputTokens != 13000 || got.Usage.OutputTokens != 500 {
		t.Fatalf("usage on a failed call = %+v, want the sum of both attempts", got.Usage)
	}
	records := usage.UsageRecords()
	if len(records) != 2 {
		t.Fatalf("attempt records = %+v", records)
	}
	if want := usageTotal(records); want != got.Usage {
		t.Fatalf("error response usage = %+v, records sum = %+v", got.Usage, want)
	}
}

func TestRouterCanceledEmitNotRecordedAsProviderError(t *testing.T) {
	client := &ScriptedClient{
		Responses: []Response{{Message: core.Message{Role: core.RoleAssistant}}},
		Events:    [][]StreamEvent{{{Kind: core.EventText, Text: "chunk"}}},
	}
	usage := store.NewMemory(core.Budget{})
	metrics := meter.NewMemory()
	router, err := NewRouter(testRegistry(), map[string]Client{"p1": client}, usage, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	_, err = router.Stream(ctx, Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error {
		cancel()
		return ctx.Err()
	})
	if !errors.Is(err, context.Canceled) {
		t.Fatalf("stream error = %v, want context.Canceled", err)
	}
	for _, record := range usage.UsageRecords() {
		if record.Error != "" {
			t.Fatalf("canceled emit recorded a provider error usage record: %+v", record)
		}
	}
	if got := metrics.Value("llm_errors"); got != 0 {
		t.Fatalf("llm_errors = %v after canceled emit, want 0", got)
	}
	if got := metrics.Labeled(metricErrors, targetLabels("p1", "m1", eventError)...); got != 0 {
		t.Fatalf("labeled llm_errors = %v after canceled emit, want 0", got)
	}
}

func TestRouterCooldownSkipRecordedAsClassNotError(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = []ErrorPattern{{Pattern: "429", Wait: "1h"}}
	registry.Providers["p1"] = spec
	provider := &attemptClient{errors: []error{errors.New("429 rate limit")}}
	usage := store.NewMemory(core.Budget{})
	metrics := meter.NewMemory()
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	emit := func(StreamEvent) error { return nil }
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, emit); err == nil {
		t.Fatal("first call must fail on the 429")
	}
	if _, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid"}, emit); err == nil {
		t.Fatal("call against a cooling provider must fail")
	}
	if got := metrics.Labeled(metricSkips, targetLabels("p1", "m1", eventSkipCooldown)...); got != 1 {
		t.Fatalf("llm_skips skip_cooldown = %v, want 1", got)
	}
	if got := metrics.Labeled(metricErrors, targetLabels("p1", "m1", eventError)...); got != 1 {
		t.Fatalf("llm_errors = %v after skip, want only the real 429 attempt", got)
	}
	if records := usage.UsageRecords(); len(records) != 1 {
		t.Fatalf("usage records after skip = %+v, want only the failed attempt", records)
	}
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

func TestLastTargetSkipIsLoggedWithSessionProviderModel(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.Retries = 1
	spec.Patterns = nil
	registry.Providers["p1"] = spec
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

func TestRouterLabelsUsageWithRegistryCurrency(t *testing.T) {
	registry := testRegistry()
	registry.Currency = "RUB"
	provider := &attemptClient{responses: []Response{{
		Message: core.Message{Role: core.RoleAssistant},
		Usage:   core.Usage{InputTokens: 1000, OutputTokens: 100},
	}}}
	usage := store.NewMemory(core.Budget{})
	router, err := NewRouter(registry, map[string]Client{"p1": provider}, usage, meter.NewMemory(), nil)
	if err != nil {
		t.Fatal(err)
	}
	got, err := router.Stream(context.Background(), Request{Model: "m1", Pool: "paid", SessionID: "s1", Turn: 1}, func(StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if got.Usage.Currency != "RUB" {
		t.Fatalf("response usage currency = %q, want RUB", got.Usage.Currency)
	}
	records := usage.UsageRecords()
	if len(records) != 1 || records[0].Usage.Currency != "RUB" {
		t.Fatalf("attempt records = %+v, want currency RUB", records)
	}
}
