// Паузы между повторами: объявляются в реестре провайдера, по умолчанию —
// секунды с удвоением до потолка.
package llm

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

// TestRetryDelayFollowsTheRegistry: объявленные базой и потолком секунды дают
// удвоение до потолка, а не миллисекунды.
func TestRetryDelayFollowsTheRegistry(t *testing.T) {
	spec := ProviderSpec{RetryBackoffMillis: 1000, RetryBackoffLimitMillis: 3000}
	cases := map[int]time.Duration{
		1: time.Second, 2: 2 * time.Second, 3: 3 * time.Second, 9: 3 * time.Second,
	}
	for attempt, want := range cases {
		if got := retryDelay(spec, attempt); got != want {
			t.Fatalf("retryDelay(attempt %d) = %v, want %v", attempt, got, want)
		}
	}
}

// TestRetryDelayDefaultsAreSeconds: без объявления пауза не нулевая и не
// миллисекундная — повтор мгновенным не бывает.
func TestRetryDelayDefaultsAreSeconds(t *testing.T) {
	spec := ProviderSpec{}
	if got := retryDelay(spec, 1); got < time.Second {
		t.Fatalf("default pause = %v, want seconds", got)
	}
	if got := retryDelay(spec, 100); got > defaultRetryBackoffLimit {
		t.Fatalf("default pause %v exceeds the cap %v", got, defaultRetryBackoffLimit)
	}
}

// TestRouterWaitsBetweenRetries: пауза реально стоит между попытками, а не
// только возвращается функцией.
func TestRouterWaitsBetweenRetries(t *testing.T) {
	registry := testRegistry()
	spec := rateSpec("p1", 0, 0)
	spec.Retries = 2
	// пауза объявлена в спеке так же, как её объявил бы конфиг
	spec.RetryBackoffMillis = 100
	spec.RetryBackoffLimitMillis = 100
	registry.Providers["p1"] = spec
	failing := &failingOnceClient{}
	router, err := NewRouter(registry, map[string]Client{"p1": failing},
		store.NewMemory(core.Budget{}), meter.Noop{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	start := time.Now()
	if err := streamOnce(router); err != nil {
		t.Fatalf("call: %v", err)
	}
	if elapsed := time.Since(start); elapsed < 100*time.Millisecond {
		t.Fatalf("call took %v, want a pause before the retry", elapsed)
	}
	if calls := failing.calls.Load(); calls != 2 {
		t.Fatalf("attempts = %d, want the retry after the pause", calls)
	}
}

type failingOnceClient struct {
	calls atomic.Int32
}

func (c *failingOnceClient) Stream(context.Context, Request, func(StreamEvent) error) (Response, error) {
	if c.calls.Add(1) == 1 {
		return Response{}, errors.New("connection reset")
	}
	return Response{}, nil
}

func TestRegistryRejectsInvertedRetryBackoff(t *testing.T) {
	registry := testRegistry()
	spec := registry.Providers["p1"]
	spec.RetryBackoffMillis = 5000
	spec.RetryBackoffLimitMillis = 1000
	registry.Providers["p1"] = spec
	if err := registry.Validate(); err == nil || !strings.Contains(err.Error(), "backoff") {
		t.Fatalf("validate error = %v, want the inverted pair rejected", err)
	}
	spec.RetryBackoffMillis = -1
	registry.Providers["p1"] = spec
	if err := registry.Validate(); err == nil {
		t.Fatal("negative base accepted")
	}
}
