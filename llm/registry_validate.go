package llm

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"

	"github.com/trash2bin/agentygo/core"
)

func (r Registry) Validate() error {
	if len(r.Models) == 0 || len(r.Providers) == 0 {
		return errors.New("model registry must define models and providers")
	}
	for id, model := range r.Models {
		if id == "" || model.ID != id || model.Provider == "" {
			return fmt.Errorf("model %q must have matching id and provider", id)
		}
		if _, ok := r.Providers[model.Provider]; !ok {
			return fmt.Errorf("model %q references unknown provider %q", id, model.Provider)
		}
		if !model.Capabilities.Streaming {
			return fmt.Errorf("model %q must support streaming", id)
		}
		if err := validatePrices(model.Pricing); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
		if err := validateThinking(model.Capabilities); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
		if err := validateCacheTTL(model.CacheTTL); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
	}
	for name, provider := range r.Providers {
		if name == "" || provider.Name != name || provider.Pool != "free" && provider.Pool != "paid" {
			return fmt.Errorf("provider %q must have matching name and a valid pool", name)
		}
		if provider.Retries < 1 || provider.TimeoutMillis < 1 || provider.RatePerSecond < 0 ||
			provider.Burst < 0 || provider.RateWaitMillis < 0 ||
			provider.RetryBackoffMillis < 0 || provider.RetryBackoffLimitMillis < 0 {
			return fmt.Errorf("provider %q must define positive retries and timeout", name)
		}
		if provider.RetryBackoffMillis > 0 && provider.RetryBackoffLimitMillis > 0 &&
			provider.RetryBackoffLimitMillis < provider.RetryBackoffMillis {
			return fmt.Errorf("provider %q retry backoff limit is shorter than its base", name)
		}
		if provider.CooldownScope != "" && provider.CooldownScope != cooldownScopeProvider && provider.CooldownScope != cooldownScopeModel {
			return fmt.Errorf("provider %q has invalid cooldown_scope %q", name, provider.CooldownScope)
		}
		for i, pattern := range provider.Patterns {
			if strings.TrimSpace(pattern.Pattern) == "" {
				return fmt.Errorf("provider %q error pattern %d is empty", name, i)
			}
			if _, err := compilePattern(name, i, pattern); err != nil {
				return err
			}
		}
	}
	return nil
}

func validateCacheTTL(value string) error {
	if value == "" {
		return nil
	}
	ttl, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("cache_ttl: %w", err)
	}
	if ttl <= 0 {
		return fmt.Errorf("cache_ttl must be positive, got %q", value)
	}
	return nil
}

func (r Registry) cacheTTLs() (map[string]time.Duration, error) {
	ttls := make(map[string]time.Duration, len(r.Models))
	for id, model := range r.Models {
		if model.CacheTTL == "" {
			continue
		}
		ttl, err := time.ParseDuration(model.CacheTTL)
		if err != nil {
			return nil, fmt.Errorf("model %q: cache_ttl: %w", id, err)
		}
		ttls[id] = ttl
	}
	return ttls, nil
}

func validateThinking(capabilities Capabilities) error {
	levels := capabilities.ThinkingLevels
	for _, level := range levels {
		if !knownThinkingLevel(level) {
			return fmt.Errorf("invalid thinking level %q", level)
		}
	}
	thinking := capabilities.Thinking
	if len(thinking.Budget) > 0 && len(thinking.Effort) > 0 {
		return errors.New("declares both thinking budget and effort")
	}
	switch {
	case len(levels) == 0 && !thinking.empty():
		return errors.New("declares thinking parameters without thinking levels")
	case len(levels) > 0 && thinking.empty():
		return errors.New("declares thinking levels without a thinking parameter")
	}
	for level, budget := range thinking.Budget {
		if !knownThinkingLevel(level) {
			return fmt.Errorf("thinking budget has invalid level %q", level)
		}
		if !slices.Contains(levels, level) {
			return fmt.Errorf("thinking budget declares level %q absent from thinking_levels", level)
		}
		if budget <= 0 {
			return fmt.Errorf("thinking budget for level %q must be positive, got %d", level, budget)
		}
	}
	for level, effort := range thinking.Effort {
		if !knownThinkingLevel(level) {
			return fmt.Errorf("thinking effort has invalid level %q", level)
		}
		if !slices.Contains(levels, level) {
			return fmt.Errorf("thinking effort declares level %q absent from thinking_levels", level)
		}
		if strings.TrimSpace(effort) == "" {
			return fmt.Errorf("thinking effort for level %q is empty", level)
		}
	}
	for _, level := range levels {
		if _, ok := thinking.Budget[level]; ok {
			continue
		}
		if _, ok := thinking.Effort[level]; !ok {
			return fmt.Errorf("thinking parameter misses declared level %q", level)
		}
	}
	return nil
}

func knownThinkingLevel(level core.ThinkingLevel) bool {
	return slices.Contains([]core.ThinkingLevel{
		core.ThinkingMinimal, core.ThinkingLow, core.ThinkingMedium, core.ThinkingHigh, core.ThinkingMax,
	}, level)
}

func validatePrices(pricing Pricing) error {
	values := []float64{
		pricing.InputPerMillion, pricing.OutputPerMillion, pricing.CacheReadPerMillion,
		pricing.CacheWritePerMillion, pricing.ReasoningPerMillion,
	}
	for _, value := range values {
		if value < 0 {
			return errors.New("prices cannot be negative")
		}
	}
	return nil
}
