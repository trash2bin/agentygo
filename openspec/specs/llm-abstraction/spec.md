# llm-abstraction Specification

## Purpose
Defines the shared contract for streaming LLM providers and the router behavior that selects, limits, and accounts for provider calls.

## Requirements

### Requirement: Per-provider request serialization

The router SHALL support a provider configuration flag `serialize_requests`. When enabled, at most one LLM streaming attempt may be active for that provider within a single router instance, across its models and sessions. Additional calls SHALL wait for the slot and SHALL honor their context cancellation. The slot SHALL be released when the provider attempt ends, including on errors.

#### Scenario: Concurrent users share a serialized provider

- **WHEN** two sessions call the same provider while `serialize_requests` is enabled
- **THEN** the second provider call waits until the first stream ends

#### Scenario: Queued request is cancelled

- **WHEN** a caller context is cancelled while waiting for the provider slot
- **THEN** the router returns the cancellation without sending a provider request

#### Scenario: First request places provider in cooldown

- **WHEN** a queued call acquires the slot after the previous attempt put the provider into cooldown
- **THEN** the queued call skips the provider without sending another request

#### Scenario: Serialization is disabled

- **WHEN** `serialize_requests` is omitted or false
- **THEN** the router preserves the provider's existing concurrent behavior
