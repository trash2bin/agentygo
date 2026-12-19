package llm

import (
	"context"
	"math"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

const (
	metricAttempts             = "llm_attempts"
	metricErrors               = "llm_errors"
	metricCostUSD              = "llm_cost_usd"
	metricRetries              = "llm_retries"
	metricSkips                = "llm_skips"
	metricThinkingIncompatible = "llm_thinking_incompatible"
)

const (
	eventSuccess       = "success"
	eventError         = "error"
	eventRetry         = "retry"
	eventSkipCooldown  = "skip_cooldown"
	eventSkipBusy      = "skip_busy"
	eventSkipRateLimit = "skip_rate_limit"
)

func targetLabels(provider, model, class string) []meter.Label {
	return []meter.Label{
		{Key: "provider", Value: provider},
		{Key: "model", Value: model},
		{Key: "class", Value: class},
	}
}

func (r *Router) recordSkip(session string, target planTarget, class string) {
	r.meter.AddLabels(metricSkips, 1, targetLabels(target.provider, target.model.ID, class)...)
	r.logger.Warn("LLM target skipped",
		"session", session,
		"provider", target.provider,
		"model", target.model.ID,
		"class", class)
}

func (r *Router) recordAttempt(
	ctx context.Context,
	request Request,
	target planTarget,
	attempt,
	attemptNumber int,
	out attemptOutcome,
) (core.Usage, error) {
	usage := out.response.Usage
	usage.Provider = target.provider
	usage.Model = target.model.ID
	usage.ResponseTimeMillis = out.finished.Sub(out.started).Milliseconds()
	if out.firstEvent.IsZero() {
		usage.WaitTimeMillis = out.finished.Sub(out.waitStarted).Milliseconds()
	} else {
		usage.WaitTimeMillis = out.firstEvent.Sub(out.waitStarted).Milliseconds()
	}
	usage.CostUSD = calculateCost(target.model.Pricing, usage)
	usage.Currency = r.registry.Currency
	appendErr := r.usage.AppendUsage(ctx, store.UsageRecord{
		At:                out.started,
		SessionID:         request.SessionID,
		Turn:              request.Turn,
		Attempt:           attemptNumber,
		Provider:          target.provider,
		Model:             target.model.ID,
		ProviderRequestID: out.response.ProviderRequestID,
		Usage:             usage,
		Error:             errorString(out.callErr),
	})
	class := eventSuccess
	if out.callErr != nil {
		class = eventError
	}
	labels := targetLabels(target.provider, target.model.ID, class)
	r.meter.AddLabels(metricAttempts, 1, labels...)
	if out.callErr != nil {
		r.meter.AddLabels(metricErrors, 1, labels...)
	} else {
		r.meter.AddLabels(metricCostUSD, usage.CostUSD, labels...)
	}
	r.logAttempt(target, attempt, usage, out.callErr)
	return usage, appendErr
}

func addAttemptUsage(total, attempt core.Usage) core.Usage {
	total.InputTokens += attempt.InputTokens
	total.OutputTokens += attempt.OutputTokens
	total.ReasoningTokens += attempt.ReasoningTokens
	total.CacheReadTokens += attempt.CacheReadTokens
	total.CacheWriteTokens += attempt.CacheWriteTokens
	total.CostUSD += attempt.CostUSD
	total.Currency = attempt.Currency
	total.Provider = attempt.Provider
	total.Model = attempt.Model
	total.ResponseTimeMillis = attempt.ResponseTimeMillis
	total.WaitTimeMillis = attempt.WaitTimeMillis
	return total
}

func (r *Router) logAttempt(target planTarget, attempt int, usage core.Usage, callErr error) {
	attrs := []any{
		"provider", target.provider,
		"model", target.model.ID,
		"attempt", attempt,
		"input_tokens", usage.InputTokens,
		"output_tokens", usage.OutputTokens,
		"reasoning_tokens", usage.ReasoningTokens,
		"cache_read_tokens", usage.CacheReadTokens,
		"cache_write_tokens", usage.CacheWriteTokens,
		"wait_time_ms", usage.WaitTimeMillis,
		"response_time_ms", usage.ResponseTimeMillis,
		"cost_usd", usage.CostUSD,
		"currency", usage.Currency,
	}
	if callErr != nil {
		r.logger.Warn("LLM provider attempt failed", append(attrs, "error", callErr)...)
		return
	}
	r.logger.Info("LLM provider attempt completed", attrs...)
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
