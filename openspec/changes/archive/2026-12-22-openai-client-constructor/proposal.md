# Proposal

## Why

Потребитель вынужден сам импортировать `openai-go`, чтобы собрать SDK-клиент для
`llm/openai.New(*sdk.Client)`, и вручную выключать ретраи SDK (`option.WithMaxRetries(0)`),
хотя политика ретраев принадлежит реестру и роутеру ядра. Знание про SDK и протокол
утекает в приложение. Готовый конструктор адаптера по ключу и базовому URL возвращает
эту сборку в ядро.

## What Changes

- `llm/openai.NewClient(apiKey, baseURL string) (*Client, error)`: сам создаёт SDK-клиент;
  ключ обязателен, пустой `baseURL` — endpoint провайдера по умолчанию, непустой обязан быть
  абсолютным http(s) URL, ошибка не пересказывает значение URL; ретраи SDK выключены
  (`option.WithMaxRetries(0)`).
- `llm/openai.New(*sdk.Client)` остаётся для ручной сборки с опциями SDK.
- Примеры и README ядра переходят на `NewClient`; потребитель переключается на него и
  перестаёт импортировать `openai-go` напрямую.
- Вне скоупа: изменение адаптера NVIDIA, политика ретраев SDK при ручной сборке через `New`.

## Capabilities

### New Capabilities

(none)

### Modified Capabilities

- `llm-abstraction`: готовый конструктор OpenAI-адаптера по ключу и базовому URL; ретраи SDK
  выключены, повторами управляет роутер.
- `kernel-architecture`: публичная поверхность `llm/openai` дополняется `NewClient`; отложенное
  решение про двойные ретраи снято для готового конструктора.

## Impact

- `llm/openai/client.go`, `llm/openai/client_test.go`.
- `examples/basic/main.go`, `examples/stand/main.go`, `README.md`.
- `openspec/specs/kernel-architecture/spec.md` (карта ядра).
- Потребитель (`night-shift-agent`): `internal/llm/client.go` вызывает `openai.NewClient`,
  прямой импорт `openai-go` уходит.
