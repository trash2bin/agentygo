# Design

## Context

The router currently chooses one model and then applies its provider chain. Provider cooldowns and per-provider retries are already tracked centrally.

## Goals / Non-Goals

**Goals:**

- Keep an ordered list of alternate models in the session budget.
- Account for every attempt using the model actually sent to the provider.

**Non-Goals:**

- Automatic model discovery or fallback selection based on quality.
- Changing the provider cooldown policy.

## Decisions

- Store model fallbacks next to the primary model in the default budget and copy them into each LLM request.
- Try models in order, with the existing provider chain and retry policy applied to each model.
- If a failure puts the provider in cooldown, skip the remaining models for that provider. Model-specific access errors do not cool down the whole provider, so the next model can be tried immediately.
- Keep the selected model ID in every usage record and use that model's configured prices.

## Risks / Trade-offs

- **Fallback requests can add cost:** Keep the list explicit and short; the session budget and provider account limit remain active.
- **Incorrect model IDs or pricing can misroute or miscount:** Require each fallback to exist in the registry and add integration coverage for the configured Polza models.
