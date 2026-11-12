# Proposal

## Why

`internal/agent/llm/router.go` had grown to 379 lines with a 173-line `Stream()` method: four nested loops (model → provider → retry → closure), seven shared closure variables, and inline copies of logging, metrics, cooldown, and rate-limit logic. The router is the single important element of the LLM layer and the base for a future middleware chain (per the `llm-abstraction` spec), so its structure needs a seam that supports incremental growth without a rewrite.

## What Changes

- Split the router into single-responsibility files in the same `llm` package: `router.go` (orchestration), `plan.go` (model × provider plan), `attempt.go` (one provider call), `accounting.go` (usage records, metrics, logs), `cooldown.go` (provider lockouts), `limits.go` (rate limits and serialization slots).
- Restructure `Stream()` from nested iteration into a `plan → attempt → record` pipeline; the attempt body moves out of an inline closure into `callProvider`, returning a typed `attemptOutcome`.
- Replace hardcoded values with named constants (metric names, `until_tomorrow`, retry backoff) and the `"\x00"` pair separator with a struct key; deduplicate the two copy-pasted attempt log calls into one helper.
- No behavior change: the router keeps implementing `Client` with the same semantics for retries, cooldowns, serialization, thinking downgrade, and usage accounting.

## Capabilities

### New Capabilities

None.

### Modified Capabilities

None. This is a pure refactor; spec-level behavior is unchanged, so the change sets `skip_specs: true`.

## Impact

Internal only: files under `internal/agent/llm/` and its tests. No API, config, dependency, or wire-format changes. Existing tests (15 router tests plus suite) assert the preserved behavior; new contract tests lock previously uncovered doc scenarios (`until_tomorrow` and duration cooldowns, thinking pass-through, provider timeout, rate limiting, exhausted-chain error).
