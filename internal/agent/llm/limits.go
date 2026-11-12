// limits: rate limit и слоты сериализации запросов по провайдерам.
package llm

import (
	"context"

	"golang.org/x/time/rate"
)

func newRateLimiters(providers map[string]ProviderSpec) map[string]*rate.Limiter {
	limiters := make(map[string]*rate.Limiter, len(providers))
	for name, provider := range providers {
		if provider.RatePerSecond <= 0 {
			continue
		}
		burst := provider.Burst
		if burst < 1 {
			burst = 1
		}
		limiters[name] = rate.NewLimiter(rate.Limit(provider.RatePerSecond), burst)
	}
	return limiters
}

func newSlots(providers map[string]ProviderSpec) map[string]chan struct{} {
	slots := make(map[string]chan struct{}, len(providers))
	for name, provider := range providers {
		if provider.SerializeRequests {
			slots[name] = make(chan struct{}, 1)
		}
	}
	return slots
}

func (r *Router) waitRateLimit(ctx context.Context, provider string) error {
	if limiter := r.limiters[provider]; limiter != nil {
		return limiter.Wait(ctx)
	}
	return nil
}

// acquireProvider берёт слот сериализации провайдера и возвращает его релиз;
// ожидание слота уважает отмену ctx.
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
