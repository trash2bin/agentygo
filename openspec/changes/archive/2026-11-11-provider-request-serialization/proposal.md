# Proposal: Provider request serialization

## Why

Some hosted providers allow only one active streamed generation per account/model. Concurrent requests can trigger provider errors and cooldowns for every user sharing that provider. The router needs a per-provider setting that queues those requests instead of sending them concurrently.

## What changes

- Add a `serialize_requests` flag to each provider configuration.
- When enabled, allow one in-flight LLM stream for that provider and queue other calls.
- Honor caller cancellation while waiting and release the slot after each provider attempt ends.
- Enable the flag for NVIDIA NIM, whose free endpoints may have strict concurrency limits.

## Out of scope

- Cross-process or distributed coordination between multiple agent instances.
- Reserving a provider slot for an entire user session, including tool execution and time between model turns.
- Configurable queue length or rejection policies.
