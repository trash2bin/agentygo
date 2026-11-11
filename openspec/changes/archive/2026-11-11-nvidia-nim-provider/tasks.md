# Tasks

## 1. Adapter

- [x] 1.1 Implement NVIDIA Chat Completions request mapping for history, tool schemas/results, final tool prohibition, and model-specific reasoning parameters — verified by request conversion tests
- [x] 1.2 Implement SSE parsing for text, reasoning, indexed tool-call deltas, provider request ID, and token usage — verified with httptest stream fixtures
- [x] 1.3 Return bounded HTTP errors and honor context cancellation — verified with httptest error and cancellation cases

## 2. Registry and startup

- [x] 2.1 Register the two Nemotron 3.5 models and the conservative free-provider limiter/error patterns
- [x] 2.2 Read `NVIDIA_API_KEY` and optional base URL; keep Polza optional; configure the default plan to use NVIDIA before paid fallbacks
- [x] 2.3 Update the backend foundation and vertical-slice docs where the NVIDIA provider changes their earlier assumptions

## 3. Verification

- [x] 3.1 Run full Go tests, race checks, vet, staticcheck, and OpenSpec validation
- [ ] 3.2 Complete a successful 30B live call with streaming, usage, latency, and zero recorded cost. 120B is verified by direct CLI completion and a two-turn `search_market` tool round trip; 30B returned a tool-call 400 and a 60-second timeout without tools in the pre-limit test, so recheck after endpoint recovery.
- [x] 3.3 Exercise a same-provider fallback — live CLI run failed/timed out on 30B, completed on 120B, and did not call Polza
