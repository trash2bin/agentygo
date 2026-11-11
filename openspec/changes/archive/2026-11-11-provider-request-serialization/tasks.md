# Tasks

## 1. Router and configuration

- [x] 1.1 Add `serialize_requests` to provider configuration and create one context-aware slot per configured provider
- [x] 1.2 Hold the slot for a single stream attempt, classify cooldown before release, and recheck cooldown after queued acquisition
- [x] 1.3 Enable request serialization for NVIDIA NIM

## 2. Verification

- [x] 2.1 Test serialized concurrent calls, context cancellation while queued, and queued cooldown recheck
- [x] 2.2 Confirm providers without the flag remain concurrent; run Go tests, race checks, vet, staticcheck, build, and OpenSpec validation
