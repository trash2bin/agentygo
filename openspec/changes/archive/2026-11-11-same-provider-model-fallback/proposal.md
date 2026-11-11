# Proposal

## Why

The router can retry a provider and switch providers, but it cannot try another model on the same provider. A model-specific access restriction therefore fails a request even when the account can use another model through that provider.

## What Changes

- Add an ordered model fallback list to the session budget.
- Try each fallback model through the configured provider chain and record usage for every attempt.

## Capabilities

### New Capabilities

- `llm-model-fallback`: Ordered fallback between models while using the configured provider chain.

### Modified Capabilities

None.

## Impact

Updates the budget and LLM request types, model router, default plan, and routing tests. No new dependencies.
