# Proposal: NVIDIA NIM provider

## Why

The agent needs a real free-provider path for low-cost development and fallback testing. NVIDIA's hosted API exposes Nemotron 3.5 through a Chat Completions SSE endpoint, while the existing Polza adapter uses the Responses API. Reusing that adapter by changing only the base URL would send an incompatible wire format.

## What changes

- Add an isolated NVIDIA NIM adapter for streamed Chat Completions.
- Register Nemotron 3.5 Lightning 30B and Nemotron 3.5 Super VL 120B in the free pool.
- Set the default plan to use 120B first and 30B as a same-provider fallback, based on the live endpoint results.
- Keep paid Polza available only when its own key is configured; the default plan tries it only after both NVIDIA models fail.
- Record streamed token usage and request latency through the existing router.

## Out of scope

- Images/video in agent messages, despite Super VL supporting multimodal inputs.
- NVIDIA production deployment, account management, or automatic model health probing.
- Changes to the agent loop or the existing Polza Responses adapter.
