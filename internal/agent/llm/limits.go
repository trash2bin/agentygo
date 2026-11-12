// limits: rate limit провайдеров; слоты сериализации живут в цепочке middleware.
package llm

import (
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
