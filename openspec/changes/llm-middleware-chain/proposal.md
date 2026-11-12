# Proposal

## Why

The `llm-abstraction` spec requires that every provider call runs through a middleware chain with an identical composition (panic interception, logging, usage accounting, retries, rate limits, timeouts), but today those concerns are spread across ad-hoc method calls inside `Stream()` and `callProvider()`: limiters and serialization slots are hand-driven in the loop, the timeout is buried in `callProvider`, and a panicking adapter escapes the router entirely and kills the whole session in `loop.go` instead of becoming an attempt failure. The plan/attempt/record split from `llm-router-split` left a clean seam (`target.client` in `callProvider`) where the chain can now be assembled.

## What Changes

- Introduce `Middleware func(Client) Client`; `NewRouter` wraps every provider client with the same chain: recover -> rate limit -> serialization slot (with a cooldown recheck hook) -> per-provider timeout -> raw adapter.
- Adapter panics are intercepted at the router boundary and converted into a call error: the attempt is recorded, goes through the normal retry/fallback rules, and the session continues instead of dying in `loop.go`'s recover. **BREAKING** for `TestRouterSerializeSlotReleasedAfterClientPanic`, which currently asserts panic propagation; `loop.go`'s recover stays as the last line of defense.
- Gate failures keep their current semantics through sentinel errors: a cooldown recheck after a slot wait produces no usage record and no retry (skip to the next provider), a cancelled context aborts without recording.
- Gate wait time (`waitStarted`) moves into the chain and is handed back to accounting via per-attempt metadata carried in the context, so usage records and logs are unchanged.
- `Router` loses its `limiters`/`slots` fields; they live in the per-provider chain closures. Retries, cooldown classification, fallback, and usage accounting stay in the router loop - they need plan state that a per-provider decorator does not have.

## Capabilities

### New Capabilities

(none)

### Modified Capabilities

- `llm-abstraction`: the "Цепочка middleware вызова LLM" requirement gains a scenario for adapter panic interception (panic -> recorded call error -> retry/fallback, session continues). Rate limit, slot, and timeout behavior is observable-identical, so their existing scenarios carry over unchanged.

## Impact

- `internal/agent/llm`: new `middleware.go`, changes to `router.go`, `attempt.go`, `limits.go`; `Router.limiters`/`Router.slots` removed.
- `internal/agent/llm/router_test.go`: panic test rewritten from "propagates" to "recovered as attempt failure, slot released"; slot/cancel/cooldown-recheck tests must pass as-is.
- `internal/agent/loop.go`: unchanged (its recover remains as a safety net).
- No config, wire, or API changes.
