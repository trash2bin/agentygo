# Tasks

## 1. Выключатель в сборке сервиса

- [x] 1.1 Добавить `Options` (с `DisableAskUser bool`) в `core`, алиасы в `agent` и `agentengine`, поле `Options` в `agent.Dependencies` и отображение в `agentengine.Deps` (`core/options.go`, `agent/deps.go`, `agent/service.go`); проверка: `go build ./...` и `go test ./agent/` проходят без правок существующих тестов — нулевое значение оставляет поведение прежним.
- [x] 1.2 В `buildTools` (`internal/agentengine/engine.go`) не вызывать `control.RegisterAll`, когда флаг включён; проверка: тест в `parking_test.go` собирает сервис с флагом, прогоняет турн и убеждается, что в наборе нет тула `ask_user` и события `EventInteraction` не пришло.
- [x] 1.3 Тест в `reply_test.go`: `Reply` с ответами на опросник в сессию без `ask_user` отклоняется `ErrSessionNotWaiting`, статус сессии не меняется; проверка: `go test ./internal/agentengine/ -run DisabledAskUser`.
- [x] 1.4 Тест в `resume_test.go` на запаркованную до смены флага сессию: состояние с `PendingInput` лежит в store, сервис собран с выключенным тулом; проверка: `Reply` закрывает висящий вызов парным результатом, loop продолжается с сохранённых счётчиков, в истории нет второго результата.

## 2. Резервирование имени control-тула

- [x] 2.1 Убрать литерал `"ask_user"` из `tools.Registry.register` (`tools/tools.go`); проверка: `tools` больше не знает имён control-тулов (`grep -rn '"ask_user"' tools/` пуст).
- [x] 2.2 Переписать `TestRegistryRejectsReservedAndDuplicateNames`: тул с именем зарегистрированного control-тула отклоняется как дубликат, а одноимённый тул в реестре без control-тула регистрируется; проверка: `go test ./tools/`.
- [x] 2.3 Тест движка в `parking_test.go`: сессия без `ask_user` и провайдер, вернувший тул с этим именем; проверка: тул виден модели, вызов уходит провайдеру, сессия не паркуется.
- [x] 2.4 Тест движка в `parking_test.go`: сессия с включённым `ask_user` и провайдер с тулом того же имени; проверка: тул провайдера отклонён на границе и залогирован, сессия продолжает работу с control-тулом.

## 3. Документация и карта ядра

- [x] 3.1 `README.md`: описать `Options.DisableAskUser` рядом с абзацем про `Guard` — выключение встроенного тула видимое, а не через отсутствие поля; проверка: пример сборки `Dependencies` в README соответствует полям структуры.
- [x] 3.2 `examples/basic`: флаг `-no-ask`, прокинутый в `Dependencies`; проверка: `go run ./examples/basic -h` показывает флаг, `go vet ./examples/...` проходит.
- [x] 3.3 Обновить карту `openspec/specs/kernel-architecture/spec.md` (слои, публичная поверхность, точки замены): выключатель `ask_user` и уточнённое правило резервирования имён; проверка: `openspec validate --specs` проходит, в карте нет устаревших утверждений о безусловном control-туле.

## 4. Интеграционная проверка

- [x] 4.1 Полный гейт `./scripts/check.sh` зелёный (gofmt, gofumpt, `go mod tidy -diff`, vet, staticcheck, golangci-lint, `go test -race`).
- [x] 4.2 `openspec validate disable-ask-user --strict` проходит без новых замечаний.

## Workflow follow-up

- Заархивировать change после ревью и прогнать `openspec archive disable-ask-user`.
- Проверить, что дельты слились в `openspec/specs/{tool-management,agent-session,kernel-architecture}/spec.md` и карта ядра не потеряла правки.
