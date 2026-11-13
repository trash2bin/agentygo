# Design

## Context

The current per-attempt sequence in `Stream()` is: stamp `waitStarted` -> limiter wait -> slot acquire -> cooldown recheck -> `callProvider` (timeout -> `client.Stream`) -> `recordAttempt`. The chain must reproduce exactly this order, because existing tests lock each step (serialization, cancel-while-waiting, cooldown recheck, rate-limit wait, wait-time accounting). See proposal.md - Why. `callProvider` already invokes the provider through `target.client`, so wrapping the clients map at construction is sufficient; no call-site changes in the loop.

## Goals / Non-Goals

**Goals:**

- One identical chain per provider, assembled once in `NewRouter`, covering the call-scoped concerns: panic recovery, rate limit, serialization slot, timeout.
- Observable behavior preserved for every existing scenario; the only intended delta is panic interception (spec scenario added in this change).
- `Router` sheds the `limiters`/`slots` fields; per-provider gate state lives with the chain.

**Non-Goals:**

- Moving retries, cooldown classification, fallback, and usage accounting into decorators - they need plan state (attempt numbering, shared cooldown map, sink) that a per-provider `Client` wrapper does not have; the router loop keeps them and remains part of the call path.
- A generic middleware registry, ordering config, or third-party middleware - two call-scoped decorators and one builder are enough for now. Возможно, в будущем: more layers (raw-call logging, metrics) drop into the same `Middleware` type.
- Changes to adapters, `loop.go`, or the config schema.

## Decisions

- **Chain order `recover -> rateLimit -> slot -> admit -> timeout -> adapter`, recover outermost.** `admit` is a separate layer applied for every provider, not only serialized ones: the old `Stream` rechecked cooldown after the gates regardless of `serialize_requests`, and a provider that waited on a rate limiter must not enter a cooling-down provider. The rest mirrors today's execution order and puts recovery above every other frame, so a panic in a gate is caught too; slot release runs first during unwind (its `defer` is an inner frame), then recovery converts the panic to an error. Alternative: recovery next to the adapter - rejected, gate panics would escape.
- **Chain built in `NewRouter` after the router value exists, per provider.** Closures capture the limiter, the slot channel, the provider's timeout, and an `admit` hook reading the router's cooldown map (`r.isCoolingDown`), preserving the post-acquisition recheck. Alternative: keep gate state on `Router` and pass it via `context` - rejected as hidden coupling; the closure makes dependencies explicit.
- **Gate outcomes are sentinel errors, not special return values.** Cooldown recheck returns `errSkipProvider`: the router appends the failure, stops the provider's attempts, and records no usage - identical to today's `break` path. Context cancellation during a gate wait surfaces as the gate's error and is mapped to `canceledErr` by the existing `ctx.Err()` check in `callProvider`. Alternative: a typed gate-result struct - rejected, `Client` returns `(Response, error)` and two sentinels cover the semantics.
- **Gate wait time travels via per-attempt context metadata.** `callProvider` injects a fresh `*attemptMeta` into the context it hands to the chain; the rate-limit and slot decorators stamp `waitStarted`, `callProvider` reads it back into `attemptOutcome`. Usage records and `logAttempt` keep their current inputs. Alternative: infer wait from `started` - rejected, it would silently drop gate wait from `WaitTimeMillis`.
- **Recovered panic is an ordinary call error.** It flows through usage recording, error classification (no pattern matches a panic, so no cooldown), retry with backoff, and provider fallback. Deterministic adapter bugs are bounded by the provider's retry count and visible in logs and the `llm_errors` metric.
- **A caller's `emit` panic is not converted.** `callProvider` wraps only the user callback with a `callerPanic` marker; `withRecover` re-panics the original value outward unchanged, so `loop.go` observes exactly what it observed before the change and no usage record or retry is produced.
- **Spec wording matches the Non-Goals boundary.** The delta requirement is phrased as «the call path from router to adapter runs the same operations in the same order for every provider», with only the call-scoped gates forming the decorator chain; retries, usage accounting, and logging stay in the router loop per Non-Goals.

## Risks / Trade-offs

- [Order drift between gates and accounting breaks wait-time semantics] -> chain mirrors the current sequence step for step; locked by the serialization, cancel, recheck, rate-limit tests plus the rewritten panic test.
- [Context-carried metadata is implicit] -> allocated and read only inside `callProvider`, single writer, dies with the attempt.
- [Recovered panics get retried, a burning adapter may waste its retry budget] -> bounded by config `Retries`, then normal fallback/chain exhaustion; the error carries the panic message for diagnosis.
- [Sentinel `errSkipProvider` could leak to callers] -> the router intercepts it before building the joined error, same place the recheck `break` lives today.

## Migration Plan

One commit: chain extraction plus the panic-test rewrite; no config or API changes. Rollback = revert; in-memory cooldown/limit state is unaffected.

## Open Questions

(none - panic interception and full gate scope were decided before this change was written)
