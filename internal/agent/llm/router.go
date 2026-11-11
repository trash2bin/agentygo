package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"regexp"
	"slices"
	"strings"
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
	limiters := make(map[string]*rate.Limiter, len(registry.Providers))
	slots := make(map[string]chan struct{}, len(registry.Providers))
	for name, provider := range registry.Providers {
		if provider.SerializeRequests {
			slots[name] = make(chan struct{}, 1)
		}
		if provider.RatePerSecond <= 0 {
			continue
		}
		burst := provider.Burst
		if burst < 1 {
			burst = 1
		}
		limiters[name] = rate.NewLimiter(rate.Limit(provider.RatePerSecond), burst)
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
		limiters:  limiters,
		slots:     slots,
		cooldowns: make(map[string]time.Time),
		now:       time.Now,
	}, nil
}

func (r *Router) Stream(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
	if emit == nil {
		return Response{}, errors.New("stream callback is required")
	}
	_, ok := r.registry.Models[request.Model]
	if !ok {
		return Response{}, fmt.Errorf("unknown model %q", request.Model)
	}
	modelIDs := []string{request.Model}
	seenModels := map[string]struct{}{request.Model: {}}
	for _, fallback := range request.ModelFallbacks {
		if _, ok := r.registry.Models[fallback]; !ok {
			return Response{}, fmt.Errorf("unknown fallback model %q", fallback)
		}
		if _, exists := seenModels[fallback]; exists {
			continue
		}
		seenModels[fallback] = struct{}{}
		modelIDs = append(modelIDs, fallback)
	}
	var failures []error
	attemptNumber := 0
	seenPairs := map[string]struct{}{}
	for _, modelID := range modelIDs {
		selectedModel := r.registry.Models[modelID]
		chain := append([]string(nil), request.ProviderChain...)
		if len(chain) == 0 {
			chain = []string{selectedModel.Provider}
		}
		for _, providerName := range chain {
			providerSpec, exists := r.registry.Providers[providerName]
			client, hasClient := r.clients[providerName]
			if !exists || !hasClient {
				failures = append(failures, fmt.Errorf("provider %q is not configured", providerName))
				continue
			}
			providerModel, err := r.modelForProvider(providerName, modelID, modelIDs)
			if err != nil {
				failures = append(failures, err)
				continue
			}
			pair := providerName + "\x00" + providerModel.ID
			if _, seen := seenPairs[pair]; seen {
				continue
			}
			seenPairs[pair] = struct{}{}
			if r.isCoolingDown(providerName) {
				failures = append(failures, fmt.Errorf("provider %q is in cooldown", providerName))
				continue
			}
			for attempt := 1; attempt <= providerSpec.Retries; attempt++ {
				attemptNumber++
				waitStarted := r.now()
				if err := r.waitRateLimit(ctx, providerName); err != nil {
					return Response{}, err
				}
				release, err := r.acquireProvider(ctx, providerName)
				if err != nil {
					return Response{}, err
				}
				if r.isCoolingDown(providerName) {
					release()
					failures = append(failures, fmt.Errorf("provider %q entered cooldown while request was queued", providerName))
					break
				}
				attemptRequest := request
				attemptRequest.Model = providerModel.ID
				attemptRequest.ModelFallbacks = nil
				attemptRequest.ProviderChain = nil
				if request.Thinking != "" && !slices.Contains(providerModel.Capabilities.ThinkingLevels, request.Thinking) {
					attemptRequest.Thinking = ""
					r.meter.Add("llm_thinking_incompatible", 1)
				}
				// defer guarantees the serialize slot and attempt context are released even if the client panics;
				// cooldown is set inside so waiters never observe the slot free before the lock
				var response Response
				var callErr error
				var emitErr error
				var canceledErr error
				var firstEvent time.Time
				var finished time.Time
				var cooldown time.Duration
				started := r.now()
				func() {
					defer release()
					attemptCtx, cancel := context.WithTimeout(ctx, time.Duration(providerSpec.TimeoutMillis)*time.Millisecond)
					defer cancel()
					response, callErr = client.Stream(attemptCtx, attemptRequest, func(event StreamEvent) error {
						if firstEvent.IsZero() {
							firstEvent = r.now()
						}
						if err := emit(event); err != nil {
							emitErr = err
							return err
						}
						return nil
					})
					finished = r.now()
					// caller-side failure (ctx canceled or emit rejected): not a provider error, no cooldown
					if callErr != nil && (ctx.Err() != nil || emitErr != nil) {
						if ctx.Err() != nil {
							canceledErr = ctx.Err()
						} else {
							canceledErr = callErr
						}
						return
					}
					if callErr != nil {
						cooldown = r.cooldownFor(providerSpec, callErr)
						if cooldown > 0 {
							r.setCooldown(providerName, finished.Add(cooldown))
						}
					}
				}()
				if canceledErr != nil {
					return Response{}, canceledErr
				}
				usage := response.Usage
				usage.Provider = providerName
				usage.Model = providerModel.ID
				usage.ResponseTimeMillis = finished.Sub(started).Milliseconds()
				if firstEvent.IsZero() {
					usage.WaitTimeMillis = finished.Sub(waitStarted).Milliseconds()
				} else {
					usage.WaitTimeMillis = firstEvent.Sub(waitStarted).Milliseconds()
				}
				usage.CostUSD = calculateCost(providerModel.Pricing, usage)
				appendErr := r.usage.AppendUsage(ctx, store.UsageRecord{
					At:                started,
					SessionID:         request.SessionID,
					Turn:              request.Turn,
					Attempt:           attemptNumber,
					Provider:          providerName,
					Model:             providerModel.ID,
					ProviderRequestID: response.ProviderRequestID,
					Usage:             usage,
					Error:             errorString(callErr),
				})
				r.meter.Add("llm_attempts", 1)
				if callErr != nil {
					r.meter.Add("llm_errors", 1)
					r.logger.Warn("LLM provider attempt failed", "provider", providerName, "model", providerModel.ID, "attempt", attempt, "input_tokens", usage.InputTokens, "output_tokens", usage.OutputTokens, "reasoning_tokens", usage.ReasoningTokens, "cache_read_tokens", usage.CacheReadTokens, "cache_write_tokens", usage.CacheWriteTokens, "wait_time_ms", usage.WaitTimeMillis, "response_time_ms", usage.ResponseTimeMillis, "cost_usd", usage.CostUSD, "error", callErr)
				} else {
					r.meter.Add("llm_cost_usd", usage.CostUSD)
					r.logger.Info("LLM provider attempt completed", "provider", providerName, "model", providerModel.ID, "input_tokens", usage.InputTokens, "output_tokens", usage.OutputTokens, "reasoning_tokens", usage.ReasoningTokens, "cache_read_tokens", usage.CacheReadTokens, "cache_write_tokens", usage.CacheWriteTokens, "wait_time_ms", usage.WaitTimeMillis, "response_time_ms", usage.ResponseTimeMillis, "cost_usd", usage.CostUSD)
				}
				if appendErr != nil {
					return Response{}, fmt.Errorf("record LLM usage: %w", appendErr)
				}
				if callErr == nil {
					response.Usage = usage
					return response, nil
				}
				failures = append(failures, fmt.Errorf("%s attempt %d: %w", providerName, attempt, callErr))
				if cooldown > 0 {
					break
				}
				if ctx.Err() != nil {
					return Response{}, ctx.Err()
				}
				if attempt < providerSpec.Retries {
					if err := pause(ctx, time.Duration(attempt)*100*time.Millisecond); err != nil {
						return Response{}, err
					}
				}
			}
		}
	}
	if len(failures) == 0 {
		return Response{}, ErrNoProvidersAvailable
	}
	return Response{}, errors.Join(append([]error{ErrNoProvidersAvailable}, failures...)...)
}

func (r *Router) modelForProvider(provider, requested string, candidates []string) (ModelSpec, error) {
	model := r.registry.Models[requested]
	if model.Provider == provider {
		return model, nil
	}
	// rule: requested model if it belongs to the provider, else first request-carried model for it, else the provider's first declared model (config order; sorted ids for code-built registries)
	for _, id := range candidates {
		if candidate := r.registry.Models[id]; candidate.Provider == provider {
			return candidate, nil
		}
	}
	order := r.registry.modelOrder
	if len(order) == 0 {
		order = make([]string, 0, len(r.registry.Models))
		for id := range r.registry.Models {
			order = append(order, id)
		}
		slices.Sort(order)
	}
	for _, id := range order {
		if candidate, ok := r.registry.Models[id]; ok && candidate.Provider == provider {
			return candidate, nil
		}
	}
	return ModelSpec{}, fmt.Errorf("provider %q has no configured model", provider)
}

func (r *Router) waitRateLimit(ctx context.Context, provider string) error {
	if limiter := r.limiters[provider]; limiter != nil {
		return limiter.Wait(ctx)
	}
	return nil
}

func (r *Router) acquireProvider(ctx context.Context, provider string) (func(), error) {
	slot := r.slots[provider]
	if slot == nil {
		return func() {}, nil
	}
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	select {
	case slot <- struct{}{}:
		if err := ctx.Err(); err != nil {
			<-slot
			return nil, err
		}
		return func() { <-slot }, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

func (r *Router) cooldownFor(provider ProviderSpec, callErr error) time.Duration {
	message := strings.ToLower(callErr.Error())
	for _, pattern := range provider.Patterns {
		compiled, err := regexp.Compile("(?i)" + pattern.Pattern)
		if err != nil || !compiled.MatchString(message) {
			continue
		}
		if pattern.Wait == "until_tomorrow" {
			now := r.now().UTC()
			tomorrow := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
			return tomorrow.Sub(now)
		}
		wait, _ := time.ParseDuration(pattern.Wait)
		return wait
	}
	return 0
}

func (r *Router) isCoolingDown(provider string) bool {
	r.mu.RLock()
	until := r.cooldowns[provider]
	r.mu.RUnlock()
	return r.now().Before(until)
}

func (r *Router) setCooldown(provider string, until time.Time) {
	r.mu.Lock()
	if current, ok := r.cooldowns[provider]; !ok || until.After(current) {
		r.cooldowns[provider] = until
	}
	r.mu.Unlock()
}

func (r *Router) CooldownUntil(provider string) time.Time {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cooldowns[provider]
}

func calculateCost(pricing Pricing, usage core.Usage) float64 {
	input := math.Max(0, float64(usage.InputTokens-usage.CacheReadTokens-usage.CacheWriteTokens))
	output := math.Max(0, float64(usage.OutputTokens-usage.ReasoningTokens))
	cost := input*pricing.InputPerMillion + output*pricing.OutputPerMillion
	cost += float64(usage.CacheReadTokens) * pricing.CacheReadPerMillion
	cost += float64(usage.CacheWriteTokens) * pricing.CacheWritePerMillion
	cost += float64(usage.ReasoningTokens) * pricing.ReasoningPerMillion
	return cost / 1_000_000
}

func errorString(err error) string {
	if err == nil {
		return ""
	}
	return err.Error()
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}

var _ Client = (*Router)(nil)
