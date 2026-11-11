# Design

## Decisions

### D1. Use a context-aware per-provider semaphore

`serialize_requests: true` creates a one-slot semaphore in the LLM router. Every model and user routed through that router instance shares the same slot. Calls wait for the slot with their request context; cancellation while queued returns without calling the provider.

The slot covers one provider attempt, from immediately before the stream call through success/failure classification. It is released before usage persistence and before the agent executes tools. This matches hosted concurrency limits without blocking the provider for an entire user session.

### D2. Recheck cooldown after acquiring the slot

A request may pass the initial cooldown check and wait behind another stream. If that stream causes a provider cooldown, the queued request checks cooldown again after acquiring the slot and skips the provider.

### D3. Keep serialization opt-in

Providers without the flag retain concurrent behavior. NVIDIA NIM enables it because its free hosted endpoint has a single-active-stream constraint in the intended account setup.

## Risks / trade-offs

- Waiting requests consume their session duration while queued; cancellation releases them without a provider call.
- Coordination is scoped to one router instance. Separate instances or deployed processes need shared coordination only if they share a provider key/account and the concurrency limit requires a cluster-wide cap; that is возможно, в будущем.
