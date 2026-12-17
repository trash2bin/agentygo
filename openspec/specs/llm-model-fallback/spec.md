# llm-model-fallback Specification

## Purpose
Allows a session to continue with an alternate model on the same provider when a model-specific error prevents the selected model from answering.

## Requirements

### Requirement: Ordered model fallback

The system SHALL try the selected model first, then the models declared in the request's fallback list, in order, each on a provider that serves it according to the session's provider chain. It SHALL advance to the next model after retries are exhausted for a model-specific error that does not place the provider in cooldown.

#### Scenario: Restricted model falls back on the same provider

- **GIVEN** a session selects a restricted model and configures an allowed fallback model on the same provider
- **WHEN** the selected model returns an access error without putting the provider in cooldown
- **THEN** the system attempts the fallback model through that provider and may complete the request

#### Scenario: Provider cooldown skips its remaining models

- **GIVEN** a model attempt places its provider in cooldown
- **WHEN** the router considers later fallback models on that provider
- **THEN** it skips those attempts until the cooldown expires

#### Scenario: Fallback model lives on another provider

- **GIVEN** the session pool chain lists several providers and the fallback model is served by a later provider in the chain
- **WHEN** the selected model is exhausted on the first provider serving it
- **THEN** the fallback model is attempted on the next provider in the chain that declares it

### Requirement: Model fallback attempts are accounted separately

The system SHALL record each attempted model with its provider, attempt number, latency, usage, cost, and error, using that model's configured pricing.

#### Scenario: Failed primary and successful fallback are recorded

- **GIVEN** a primary model fails and a fallback model succeeds
- **WHEN** the router completes the request
- **THEN** usage records identify both models and the successful response reports the fallback model's usage and cost

### Requirement: No implicit model substitution

The router SHALL attempt only the requested model and the models declared in the request's fallback list. It SHALL NOT choose another model of the same provider when neither is served by it, and SHALL fail the call with the pool and the requested models listed instead.

#### Scenario: Provider does not serve the requested models

- **WHEN** a provider in the chain declares neither the requested model nor any declared fallback model
- **THEN** the provider receives no call and is not reported as a failed attempt while other targets remain

#### Scenario: Fallback served by another model

- **WHEN** a request is answered by a declared fallback model
- **THEN** the attempt is logged with the requested and the served model ids, and the usage record carries the served model
