// accounting: запись одной попытки: usage-запись, метрики и логи провайдера.
package llm

import (
	"context"
	"math"
	"time"

	"market-agent/internal/core"
	"market-agent/internal/store"
)

const (
	metricAttempts             = "llm_attempts"
	metricErrors               = "llm_errors"
	metricCostUSD              = "llm_cost_usd"
	metricThinkingIncompatible = "llm_thinking_incompatible"
)

// recordAttempt сохраняет попытку отдельной usage-записью и возвращает
// заполненный usage для успешного ответа.
func (r *Router) recordAttempt(
	ctx context.Context,
	request Request,
	target planTarget,
	attempt,
	attemptNumber int,
	waitStarted time.Time,
	out attemptOutcome) (core.Usage, error) {

	usage := out.response.Usage
	usage.Provider = target.provider
	usage.Model = target.model.ID
	usage.ResponseTimeMillis = out.finished.Sub(out.started).Milliseconds()
	if out.firstEvent.IsZero() {
		usage.WaitTimeMillis = out.finished.Sub(waitStarted).Milliseconds()
	} else {
		usage.WaitTimeMillis = out.firstEvent.Sub(waitStarted).Milliseconds()
	}
	usage.CostUSD = calculateCost(target.model.Pricing, usage)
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
	r.meter.Add(metricAttempts, 1)
	if out.callErr != nil {
		r.meter.Add(metricErrors, 1)
	} else {
		r.meter.Add(metricCostUSD, usage.CostUSD)
	}
	r.logAttempt(target, attempt, usage, out.callErr)
	return usage, appendErr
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
