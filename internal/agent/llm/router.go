// Router — реализация Client: план (модель × провайдер), попытки с лимитами и cooldown, учёт usage.
package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

var ErrNoProvidersAvailable = errors.New("no providers available")

type Router struct {
	registry Registry
	clients  map[string]Client
	usage    store.UsageSink
	meter    meter.Meter
	logger   *slog.Logger
	// waits: лимитеры скорости провайдеров — общие экземпляры, захваченные
	// замыканием withRateLimit.
	waits map[string]*rate.Limiter

	mu        sync.RWMutex
	cooldowns map[string]time.Time
	now       func() time.Time
}

func NewRouter(registry Registry, clients map[string]Client, usage store.UsageSink, metrics meter.Meter, logger *slog.Logger) (*Router, error) {
	if err := registry.Validate(); err != nil {
		return nil, err
	}
	if len(clients) == 0 || usage == nil {
		return nil, errors.New("provider clients and usage sink are required")
	}
	if metrics == nil {
		metrics = meter.Noop{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	for name := range clients {
		if _, ok := registry.Providers[name]; !ok {
			return nil, fmt.Errorf("client registered for unknown provider %q", name)
		}
	}
	r := &Router{
		registry:  registry,
		clients:   clients,
		usage:     usage,
		meter:     metrics,
		logger:    logger,
		waits:     newRateLimiters(registry.Providers),
		cooldowns: make(map[string]time.Time),
		now:       time.Now,
	}
	r.chainClients()
	return r, nil
}

// chainClients заменяет записи clients на цепочки middleware; вызывается после
// создания Router, чтобы замыкания захватили его состояние (recheck, лимитеры).
func (r *Router) chainClients() {
	chained := make(map[string]Client, len(r.clients))
	for name, raw := range r.clients {
		chained[name] = buildChain(r.registry.Providers[name], raw, r)
	}
	r.clients = chained
}

func (r *Router) Stream(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
	if emit == nil {
		return Response{}, errors.New("stream callback is required")
	}
	targets, err := r.plan(request)
	if err != nil {
		return Response{}, err
	}
	var failures []error
	var total core.Usage
	attemptNumber := 0
	for _, target := range targets {
		if r.isCoolingDown(target.provider) {
			failures = append(failures, fmt.Errorf("provider %q is in cooldown", target.provider))
			continue
		}
		for attempt := 1; attempt <= target.spec.Retries; attempt++ {
			attemptNumber++
			out := r.callProvider(ctx, target, request, emit)
			if out.canceledErr != nil {
				return Response{Usage: total}, out.canceledErr
			}
			if errors.Is(out.callErr, errSkipProvider) {
				failures = append(failures, fmt.Errorf("provider %q entered cooldown while request was queued", target.provider))
				break
			}
			usage, appendErr := r.recordAttempt(ctx, request, target, attempt, attemptNumber, out)
			if appendErr != nil {
				return Response{Usage: total}, fmt.Errorf("record LLM usage: %w", appendErr)
			}
			total = addAttemptUsage(total, usage)
			if out.callErr == nil {
				out.response.Usage = total
				return out.response, nil
			}
			failures = append(failures, fmt.Errorf("%s attempt %d: %w", target.provider, attempt, out.callErr))
			if out.cooldown > 0 {
				break
			}
			if ctx.Err() != nil {
				return Response{Usage: total}, ctx.Err()
			}
			if attempt < target.spec.Retries {
				if err := pause(ctx, time.Duration(attempt)*attemptBackoff); err != nil {
					return Response{Usage: total}, err
				}
			}
		}
	}
	if len(failures) == 0 {
		return Response{Usage: total}, ErrNoProvidersAvailable
	}
	return Response{Usage: total}, errors.Join(append([]error{ErrNoProvidersAvailable}, failures...)...)
}

var _ Client = (*Router)(nil)
