# Spec Delta

## ADDED Requirements

### Requirement: NVIDIA NIM Chat Completions adapter

The NVIDIA adapter SHALL use NVIDIA's `/v1/chat/completions` streaming endpoint and SHALL keep its wire format inside the adapter. It SHALL translate streamed text, reasoning, tool calls, and usage into project types.

#### Scenario: Stream text and reasoning

- **WHEN** NVIDIA streams `content` and `reasoning_content` deltas
- **THEN** the adapter emits text and thinking events as each delta arrives

#### Scenario: Assemble streamed tool calls

- **WHEN** NVIDIA sends tool-call IDs, names, and JSON arguments across indexed deltas
- **THEN** the adapter combines each index into an assistant tool-call part with its original ID and complete arguments

#### Scenario: Translate streamed usage

- **WHEN** the stream includes prompt, completion, reasoning, and cached-token usage
- **THEN** the response maps those values into the project's usage record and preserves the provider request ID

#### Scenario: Disable tools on a final turn

- **WHEN** the request is marked final
- **THEN** the adapter sends no tool definitions and sets `tool_choice` to `none`

#### Scenario: Map reasoning levels by model

- **WHEN** a supported thinking level is requested for Lightning 30B or Super VL 120B
- **THEN** the adapter sends the documented `reasoning_budget` or `reasoning_effort` value for that model family
