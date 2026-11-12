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
	limiters map[string]*rate.Limiter
	slots    map[string]chan struct{}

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
	return &Router{
		registry:  registry,
		clients:   clients,
		usage:     usage,
		meter:     metrics,
		logger:    logger,
		limiters:  newRateLimiters(registry.Providers),
		slots:     newSlots(registry.Providers),
		cooldowns: make(map[string]time.Time),
		now:       time.Now,
	}, nil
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
	attemptNumber := 0
	for _, target := range targets {
		if target.err != nil {
			failures = append(failures, target.err)
			continue
		}
		if r.isCoolingDown(target.provider) {
			failures = append(failures, fmt.Errorf("provider %q is in cooldown", target.provider))
			continue
		}
		for attempt := 1; attempt <= target.spec.Retries; attempt++ {
			attemptNumber++
			waitStarted := r.now()
			if err := r.waitRateLimit(ctx, target.provider); err != nil {
				return Response{}, err
			}
			release, err := r.acquireProvider(ctx, target.provider)
			if err != nil {
				return Response{}, err
			}
			if r.isCoolingDown(target.provider) {
				release()
				failures = append(failures, fmt.Errorf("provider %q entered cooldown while request was queued", target.provider))
				break
			}
			out := r.callProvider(ctx, target, request, emit, release)
			if out.canceledErr != nil {
				return Response{}, out.canceledErr
			}
			usage, appendErr := r.recordAttempt(ctx, request, target, attempt, attemptNumber, waitStarted, out)
			if appendErr != nil {
				return Response{}, fmt.Errorf("record LLM usage: %w", appendErr)
			}
			if out.callErr == nil {
				out.response.Usage = usage
				return out.response, nil
			}
			failures = append(failures, fmt.Errorf("%s attempt %d: %w", target.provider, attempt, out.callErr))
			if out.cooldown > 0 {
				break
			}
			if ctx.Err() != nil {
				return Response{}, ctx.Err()
			}
			if attempt < target.spec.Retries {
				if err := pause(ctx, time.Duration(attempt)*attemptBackoff); err != nil {
					return Response{}, err
				}
			}
		}
	}
	if len(failures) == 0 {
		return Response{}, ErrNoProvidersAvailable
	}
	return Response{}, errors.Join(append([]error{ErrNoProvidersAvailable}, failures...)...)
}

var _ Client = (*Router)(nil)
