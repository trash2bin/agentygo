# Design

## Context

`Router` is the only implementation of the `Client` interface that `loop.go` calls; all retry/fallback/limit/cooldown behavior lives behind that single entry point (see proposal.md - Why). The constraint is zero behavior change: the existing 15 router tests encode the contract from the `llm-abstraction` and `llm-model-fallback` specs and must pass unmodified. Cooldown state is time-dependent and can change mid-stream (a first attempt locks a provider before later plan entries run), so not everything can be precomputed up front.

## Goals / Non-Goals

**Goals:**

- One responsibility per file inside the `llm` package; `Stream()` readable as a two-level loop over a prepared plan.
- A named seam (`plan → attempt → record`) that a future middleware chain can wrap at the attempt level.
- Hardcode cleanup: named constants for metric names, `until_tomorrow`, retry backoff; struct key instead of the `"\x00"` separator; one log helper instead of two copies.

**Non-Goals:**

- Middleware chain / `Client` decorators — отложено, «возможно, в будущем»: retry, cooldown, and fallback need router state (plan, lockout map) and do not decompose into plain decorators; the seam this change creates is the prerequisite.
- Regex precompilation of error patterns — отложено: classification runs only on failed attempts, and precompiling would put execution concerns into config types.
- Recovering panics inside the router — не меняется: the current test requires panics to propagate to `loop.go`, which recovers them (see Open Questions).
- Spec changes: behavior is identical, so the change sets `skip_specs: true`.

## Decisions

- **Same-package file split, not a subpackage.** `planTarget`, cooldown maps, and `registry.modelOrder` are package-internal; a subpackage would force exporting seams and rewriting 533 lines of white-box tests. Alternative considered: `router/` subpackage — rejected for API churn with no isolation benefit, the package stays under 1.5k lines total.
- **Plan holds static facts only; dynamic checks stay in the loop.** Validation, provider/model resolution, and (provider, model) dedup are computed in `plan()`; cooldown checks and slot waits stay in `Stream()` because lockouts evolve during the stream. Alternative: fully precomputed attempt list — rejected, it would break the spec scenario where a cooldown skips remaining models.
- **Static failures travel inside `planTarget.err`.** Unconfigured-provider and no-model failures are produced during planning but appended in execution order, so the joined error string matches the old one instead of grouping all planning errors first.
- **`attemptOutcome` struct replaces seven closure variables.** `canceledErr` makes explicit the contract that caller-side failures (ctx cancel, emit rejection) are not provider errors: no usage record, no cooldown. `callProvider` takes `release` and defers it first, so the serialization slot survives a client panic (the original deferred `release` only after the request was built).
- **Constants over literals** (`metricAttempts`, `waitUntilTomorrow`, `attemptBackoff`) keep config vocabulary in `registry.go` and meter names in `accounting.go`, so a renamed metric or config token has one edit point.

## Risks / Trade-offs

- [Subtle ordering drift in usage append vs metrics vs logs] → the exact sequence was preserved (append → attempts metric → branch → log → append-error check); locked by the original tests plus 8 new contract tests, full suite and `-race` green.
- [Joined error message formatting changes break callers matching on strings] → failures keep their order and wording; only `errors.Is(ErrNoProvidersAvailable)` and message content are asserted, both preserved.
- [`recordAttempt` takes 7 parameters] → accepted over an extra grouping struct: each argument is a distinct input; grouping would add a type used once.

## Migration Plan

Internal refactor in one commit; no config, API, or wire changes. Rollback = revert the commit, no data or state involved (cooldown state is in-memory by spec).

## Open Questions

- Spec `llm-abstraction` requires «перехват паник» in the middleware chain, but `TestRouterSerializeSlotReleasedAfterClientPanic` requires panics to propagate to `loop.go`. Which wins is a spec-level decision, deferred until the middleware-chain change (C) is proposed.
