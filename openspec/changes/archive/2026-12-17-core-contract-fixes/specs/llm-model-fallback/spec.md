# Spec Delta

## MODIFIED Requirements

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
