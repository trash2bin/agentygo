# Tasks

## 1. Разбиение router.go по файлам

- [x] 1.1 Вынести план (валидация моделей, дедуп пар провайдер×модель, `modelForProvider`) в `plan.go` — проверка: `go build ./...`
- [x] 1.2 Вынести выполнение одной попытки (`callProvider`, `attemptOutcome`, `attemptRequest`, `pause`, `attemptBackoff`) в `attempt.go` — проверка: `go build ./...`
- [x] 1.3 Вынести учёт попытки (`recordAttempt`, `logAttempt`, `calculateCost`, константы метрик) в `accounting.go` — проверка: `go build ./...`
- [x] 1.4 Вынести локдауны в `cooldown.go`, rate limit и слоты сериализации в `limits.go` — проверка: `go build ./...`
- [x] 1.5 Заменить хардкод: `waitUntilTomorrow` рядом с `ErrorPattern`, `attemptBackoff`, константы имён метрик, struct-ключ пары вместо `"\x00"`, склейка двух копий лога в `logAttempt` — проверка: `rg` не находит магических строк, `go vet ./...`

## 2. Реструктуризация Stream()

- [x] 2.1 Переписать `Stream()` как конвейер plan → attempt → record с двумя уровнями вложенности, тело старого замыкания — в `callProvider` — проверка: 15 исходных тестов `router_test.go` проходят без правок

## 3. Контрактные тесты по докам

- [x] 3.1 Тесты валидации: nil emit, неизвестная модель/fallback, провайдер вне конфига — `stream_test.go`, проверка: `go test ./internal/agent/llm/`
- [x] 3.2 Тест исчерпания цепочки: `errors.Is(ErrNoProvidersAvailable)`, причины по провайдерам, нумерация попыток в usage-записях — проверка: `go test ./internal/agent/llm/`
- [x] 3.3 Тесты локдауна: `until_tomorrow` → полночь UTC и длительность `2m` из конфига — проверка: `go test ./internal/agent/llm/`
- [x] 3.4 Тест thinking: неподдерживаемый уровень отброшен с метрикой, поддержанный дошёл до провайдера — проверка: `go test ./internal/agent/llm/`
- [x] 3.5 Тест таймаута провайдера: deadline в ошибке вызова и в usage-записи — проверка: `go test ./internal/agent/llm/`
- [x] 3.6 Тест rate limit: повторный вызов ждёт интервал лимитера — проверка: `go test ./internal/agent/llm/`

## 4. Интеграционная проверка

- [x] 4.1 Полный прогон: `gofmt -l internal/agent/llm/` пусто, `go vet ./...`, `go test ./... -count=1` → 110 passed
- [x] 4.2 Прогон с детектором гонок: `go test -race ./internal/agent/...` → все зелёные

## Workflow follow-up

- Коммит делает пользователь (предложить команду, не выполнять самостоятельно).
- Архивировать change после ревью: `openspec archive llm-router-split`.
