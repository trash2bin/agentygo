# Tasks

## 1. Адаптер

- [x] 1.1 `llm/openai.NewClient(apiKey, baseURL string) (*Client, error)`: валидация ключа и URL без эха значения, пустой URL — дефолт провайдера, `option.WithMaxRetries(0)`; проверка — `llm/openai/client_test.go` (валидация, путь и заголовок запроса, ровно одна попытка на 429)
- [x] 1.2 Примеры `examples/basic/main.go`, `examples/stand/main.go` и README ядра переведены на `NewClient` без импорта `openai-go`

## 2. Спеки и карта

- [x] 2.1 Дельта `llm-abstraction` про конструктор OpenAI-адаптера
- [x] 2.2 Карта `kernel-architecture`: `llm/openai` в публичной поверхности с `NewClient`, отложенное решение про двойные ретраи снято для готового конструктора

## 3. Потребитель

- [x] 3.1 `night-shift-agent`: `internal/llm/client.go` вызывает `openai.NewClient`, правило импорта `llm` без `openai-go`, `GOWORK=off go mod tidy` убирает прямую зависимость

## 4. Гейт

- [x] 4.1 `./scripts/check.sh` ядра зелёный; `night-shift-agent` собирается и проходит свои тесты против локального ядра через `go.work`
