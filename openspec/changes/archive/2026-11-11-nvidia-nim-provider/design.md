# Design

## Context

The existing adapter translates the project request into OpenAI Responses API input and reads Responses SSE events. NVIDIA NIM documents a separate OpenAI-compatible Chat Completions endpoint at `/v1/chat/completions`; its streaming deltas, tool calls, and usage have different shapes. The change adds a dedicated adapter and enables the shared router's provider-level serialized stream slot for NVIDIA, specified in `provider-request-serialization`.

## Decisions

### D1. Use NVIDIA Chat Completions SSE

Send `messages`, function `tools`, and `stream: true` with `stream_options.include_usage`. Translate text and `reasoning_content` deltas to project events. Assemble tool-call deltas by their index and return them as assistant parts once the stream ends. Map prompt/completion, reasoning, and cached tokens into project usage.

### D2. Model-specific reasoning parameters

For Lightning 30B, map the four configured thinking levels to `reasoning_budget` values 2048, 4096, 8192, and 16384. For Super VL 120B, map low/medium to `reasoning_effort: low` and high/max to `high`. These are Chat Completions parameters specific to the model family; no reasoning enable/disable toggle is added.

### D3. Free-only default chain

Use Super VL 120B as the default model and Lightning 30B as its model fallback. Both are registered with zero hosted-endpoint prices. The free chain tries NVIDIA before paid Polza, as required by the LLM abstraction. Polza is registered only when `POLZA_API_KEY` is configured; startup requires the NVIDIA key because NVIDIA is the configured default provider. The NVIDIA provider uses `serialize_requests: true`, one request per two seconds, a one-request burst, a 30-second timeout (`timeout_ms: 30000` in `configs/models.json`), and no provider retry; generic model errors can proceed to the other configured model, while 429 errors cool down the shared NVIDIA provider. Live testing before that limit was applied showed 120B returning in 1–4 seconds, while 30B returned a tool-call error once and then hit the pre-limit 60-second timeout, so the default uses 120B until 30B's hosted endpoint is verified healthy.

### D4. Keep key configuration external

Read `NVIDIA_API_KEY` and optional `NVIDIA_BASE_URL` at startup. Do not write credentials to config files or logs. Polza remains optional and uses its existing key and adapter when configured.

### D5. Text-only integration surface

Hosted endpoint Super VL accepts images and video, but the agent's `core.Message` contract currently carries text and tool parts. The adapter implements that text/tool subset. Multimodal agent input — возможно, в будущем.

## Risks / trade-offs

- Hosted free endpoints may throttle, queue, or be temporarily unavailable. The configured request limiter is deliberately conservative; actual account/model limits remain controlled by NVIDIA.
- Reasoning tokens may be included inside completion token usage; project cost remains zero for these hosted free endpoints.
- A slow 120B fallback can consume the full provider timeout: every attempt is bounded by the provider's `timeout_ms` from the registry (NVIDIA currently 30000 ms; the pre-limit live tests ran with 60000 ms per attempt). The earlier two-minute total ceiling described the pre-limit configuration, not the current one.
