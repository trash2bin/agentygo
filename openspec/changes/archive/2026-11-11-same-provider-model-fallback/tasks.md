# Tasks

## 1. Budget and model configuration

- [x] 1.1 Add ordered `model_fallbacks` to the budget and LLM request; verify JSON loading and cloning preserve the list.
- [x] 1.2 Register Polza's `openai/gpt-6-luna` fallback model with its own price and add it to the default plan; verify the registry loads both Polza models.

## 2. Router fallback

- [x] 2.1 Try models in order through the configured provider chain; verify a model-specific error advances to the next model while provider cooldown skips remaining models.
- [x] 2.2 Record provider, selected model, attempt, usage, cost, and error independently for each attempt; verify a failed primary and successful fallback produce separate records.

## 3. Integration verification

- [x] 3.1 Run a live Polza request with the restricted GPT-6 Luna model first and Xiaomi MiMo as fallback; verify the same Polza provider rejects the first model and the fallback completes.
- [x] 3.2 Run generation, tests, race detection, build, vet, staticcheck, and OpenSpec validation; verify all pass.

## Workflow follow-up

- Commit remains the user's responsibility.
- Archive after user review.
