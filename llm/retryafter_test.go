// Машиночитаемое ожидание провайдера: разбор ответа и его приоритет над
// объявленным в конфиге сроком — в локдауне и в паузе перед повтором.
package llm

import (
	"context"
	"errors"
	"net/http"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

func TestParseRetryAfterHeader(t *testing.T) {
	now := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	tests := map[string]struct {
		value  string
		want   time.Duration
		wantOK bool
	}{
		"seconds":      {value: "120", want: 2 * time.Minute, wantOK: true},
		"fractional":   {value: "0.5", want: 500 * time.Millisecond, wantOK: true},
		"http date":    {value: now.Add(90 * time.Second).Format(http.TimeFormat), want: 90 * time.Second, wantOK: true},
		"zero":         {value: "0"},
		"negative":     {value: "-5"},
		"past date":    {value: now.Add(-time.Hour).Format(http.TimeFormat)},
		"garbage":      {value: "soon"},
		"empty":        {value: ""},
		"spaced value": {value: "  60  ", want: time.Minute, wantOK: true},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := parseRetryAfter(test.value, now)
			if ok != test.wantOK {
				t.Fatalf("ok = %v, want %v (value %q)", ok, test.wantOK, test.value)
			}
			if ok && got != test.want {
				t.Fatalf("wait = %v, want %v", got, test.want)
			}
		})
	}
}

func TestParseRetryAfterBody(t *testing.T) {
	tests := map[string]struct {
		body   string
		want   time.Duration
		wantOK bool
	}{
		"top level seconds": {body: `{"retry_after": 45}`, want: 45 * time.Second, wantOK: true},
		"nested seconds":    {body: `{"error": {"retry_after": 30}}`, want: 30 * time.Second, wantOK: true},
		"string duration":   {body: `{"error": {"retry_after": "90s"}}`, want: 90 * time.Second, wantOK: true},
		"string seconds":    {body: `{"retry_after": "15"}`, want: 15 * time.Second, wantOK: true},
		"zero":              {body: `{"retry_after": 0}`},
		"negative":          {body: `{"retry_after": -1}`},
		"garbage":           {body: `{"retry_after": "soon"}`},
		"no field":          {body: `{"error": {"message": "boom"}}`},
		"not json":          {body: `not json at all`},
		"empty":             {body: ``},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			got, ok := parseRetryAfterBody([]byte(test.body))
			if ok != test.wantOK {
				t.Fatalf("ok = %v, want %v (body %q)", ok, test.wantOK, test.body)
			}
			if ok && got != test.want {
				t.Fatalf("wait = %v, want %v", got, test.want)
			}
		})
	}
}

// TestWithProviderWaitKeepsTheError: обёртка не меняет текст ошибки и цепочку
// разворачивания — вызывающий продолжает видеть исходный сентинел.
func TestWithProviderWaitKeepsTheError(t *testing.T) {
	base := errors.New("provider said no")
	wrapped := WithProviderWait(base, "30", nil)
	if wrapped.Error() != base.Error() {
		t.Fatalf("message = %q, want %q", wrapped.Error(), base.Error())
	}
	if !errors.Is(wrapped, base) {
		t.Fatal("wrapped error lost the original")
	}
	if wait, ok := providerWait(wrapped); !ok || wait != 30*time.Second {
		t.Fatalf("wait = %v ok = %v, want 30s", wait, ok)
	}
	canceled := WithProviderWait(context.Canceled, "30", nil)
	if !errors.Is(canceled, context.Canceled) {
		t.Fatal("wrapped cancellation lost context.Canceled")
	}
}

func TestWithProviderWaitIgnoresUnreadableValues(t *testing.T) {
	base := errors.New("boom")
	for name, err := range map[string]error{
		"garbage header": WithProviderWait(base, "soon", nil),
		"zero header":    WithProviderWait(base, "0", nil),
		"empty":          WithProviderWait(base, "", nil),
	} {
		if _, ok := providerWait(err); ok {
			t.Fatalf("%s: wait attached", name)
		}
		if !errors.Is(err, base) {
			t.Fatalf("%s: original error lost", name)
		}
	}
}

// TestClassifyPrefersTheStatedWait: срок из ответа перекрывает конфиг, но класс
// по-прежнему определяет конфиг.
func TestClassifyPrefersTheStatedWait(t *testing.T) {
	now := time.Date(2026, 3, 4, 12, 0, 0, 0, time.UTC)
	rules := []patternRule{{source: "429", re: mustCompile(t, "429"), wait: time.Minute}}
	stated := WithProviderWait(errors.New("429 too many requests"), "5", nil)
	got := classify(attemptOutcome{callErr: stated}, rules, now)
	if got.class != classPatterned {
		t.Fatalf("class = %d, want patterned", got.class)
	}
	if got.wait != 5*time.Second {
		t.Fatalf("wait = %v, want the stated 5s", got.wait)
	}
	unmatched := classify(attemptOutcome{callErr: WithProviderWait(errors.New("503 down"), "7", nil)}, nil, now)
	if unmatched.class != classFailed || unmatched.wait != 7*time.Second {
		t.Fatalf("class=%d wait=%v, want failed with the stated 7s", unmatched.class, unmatched.wait)
	}
}

func TestRetryPauseIsNotShorterThanTheStatedWait(t *testing.T) {
	spec := ProviderSpec{RetryBackoffMillis: 1000, RetryBackoffLimitMillis: 1000}
	if got := retryPause(spec, 1, 30*time.Second); got != 30*time.Second {
		t.Fatalf("pause = %v, want the stated 30s", got)
	}
	if got := retryPause(spec, 1, 0); got != time.Second {
		t.Fatalf("pause without a stated wait = %v, want the config base", got)
	}
	if got := retryPause(spec, 1, 10*time.Millisecond); got != time.Second {
		t.Fatalf("pause = %v, want the longer config base", got)
	}
}

// TestRouterCooldownFollowsTheStatedWait: срок из ответа попадает в локдаун
// вместо объявленного в конфиге.
func TestRouterCooldownFollowsTheStatedWait(t *testing.T) {
	registry := testRegistry()
	spec := rateSpec("p1", 0, 0)
	spec.Patterns = []ErrorPattern{{Pattern: "429", Wait: "1h"}}
	registry.Providers["p1"] = spec
	provider := &attemptClient{errors: []error{WithProviderWait(errors.New("429 rate limit"), "90", nil)}}
	router, err := NewRouter(registry, map[string]Client{"p1": provider},
		store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	before := time.Now()
	if err := streamOnce(router); err == nil {
		t.Fatal("call against the 429 must fail")
	}
	until := router.cooldownUntil("p1", "m1")
	if delta := until.Sub(before) - 90*time.Second; delta < -time.Second || delta > time.Second {
		t.Fatalf("cooldown = %v, want now+90s from the response", until.Sub(before))
	}
}

// TestRouterWaitsTheStatedWaitBeforeRetry: повтор не выполняется раньше срока,
// названного провайдером, даже когда конфиг объявляет короткую паузу.
func TestRouterWaitsTheStatedWaitBeforeRetry(t *testing.T) {
	registry := testRegistry()
	spec := rateSpec("p1", 0, 0)
	spec.Retries = 2
	spec.RetryBackoffMillis = 1
	spec.RetryBackoffLimitMillis = 1
	registry.Providers["p1"] = spec
	const statedWait = 120 * time.Millisecond
	provider := &attemptClient{errors: []error{
		WithProviderWait(errors.New("503 temporarily down"), "0.12", nil),
		errors.New("still down"),
	}}
	router, err := NewRouter(registry, map[string]Client{"p1": provider},
		store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := streamOnce(router); err == nil {
		t.Fatal("call must fail")
	}
	if elapsed := time.Since(start); elapsed < statedWait {
		t.Fatalf("retry happened after %v, want at least the stated %v", elapsed, statedWait)
	}
}

// TestRouterStopsWaitingWhenTheCallIsCanceled: ожидание сверх остатка времени
// вызова прерывается контекстом, второй попытки нет.
func TestRouterStopsWaitingWhenTheCallIsCanceled(t *testing.T) {
	registry := testRegistry()
	spec := rateSpec("p1", 0, 0)
	spec.Retries = 2
	registry.Providers["p1"] = spec
	provider := &attemptClient{errors: []error{
		WithProviderWait(errors.New("503 temporarily down"), "3600", nil),
	}}
	router, err := NewRouter(registry, map[string]Client{"p1": provider},
		store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	start := time.Now()
	_, callErr := router.Stream(ctx, Request{Model: "m1", Pool: "paid"}, func(StreamEvent) error { return nil })
	if !errors.Is(callErr, context.DeadlineExceeded) {
		t.Fatalf("error = %v, want the deadline", callErr)
	}
	if elapsed := time.Since(start); elapsed > 2*time.Second {
		t.Fatalf("call took %v, the stated wait was not interrupted", elapsed)
	}
	if provider.calls > 1 {
		t.Fatalf("attempts = %d, want the retry skipped", provider.calls)
	}
}
