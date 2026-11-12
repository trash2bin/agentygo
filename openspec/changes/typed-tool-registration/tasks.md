# Tasks

## 1. Спайк генератора схем

- [x] 1.1 Проверить `invopop/jsonschema` по README на предмет: теги `enum`/`minLength`/`minItems`/`description`, отключение `$defs`/`$ref`, `additionalProperties:false`, механизм `if/then` (extend-хук или пост-обработка). Verify: пробный код компилирует схему для образца `core.Interaction` — без `$ref`, с условием choice→options и enum; решение по библиотеке (или fallback на свой рефлектор) записано в design.md §D1.
- [x] 1.2 Уточнить required-семантику генератора на образце: `id` у Interaction и вопросов опционально (заполняется из call ID), `questions` обязателен, у вариантов `id`+`label`. Verify: сгенерированная схема принимает минимальный валидный вызов из фикстур `service_test` и отклоняет вызов без `questions`.

## 2. Generic-регистрация `Register[In, Out]`

- [x] 2.1 Реализовать `Register[In, Out]` в `tools.Registry`: схема из `In` рефлексией, компиляция один раз при регистрации, обёртка хендлера (валидация → unmarshal → хендлер → marshal `Out`). Verify: unit-тесты — валидный вызов доходит до хендлера, невалидный не доходит и возвращает ошибку с путём поля, `RegisterRemote` не затронут (`go test ./internal/agent/tools/`).
- [x] 2.2 Golden-тесты: снапшот каждой сгенерированной схемы в `testdata/*.json`. Verify: `go test` падает при намеренно изменённом поле структуры и после обновления снапшота — зелёный.

## 3. Пакет `internal/agent/control`

- [x] 3.1 Создать пакет: аргументы `ask_user` (источник истины — `core.Interaction`, согласовать jsonschema-теги) и `finish`, генерация их схем, ручная JSON-схема и ручной цикл валидации удаляются. Verify: тесты покрывают отказы, которые ловил ручной цикл (пустые id/title вопроса и варианта, choice без options, неизвестный kind) — по одному тесту на каждый, `go test ./internal/agent/control/`.
- [x] 3.2 Хендлеры `control` на узком интерфейсе сессии (ждать Reply, запись истории/состояния, emit), реализация интерфейса в `agent` на `runtimeSession`; поведение state machine — портировать как есть, без правок. Verify: существующие сценарные тесты `service_test` (опросник, возобновление, finish) зелёные без ослабления ожиданий.
- [x] 3.3 Метка control-тулов в Registry; `runLoop` делит вызовы по метке (regular — параллельно, control — последовательно, вне квот/лимитов/usage); удалить инлайн-ветки finish/ask_user и skip-list по именам, `askUserDefinition`/`finishDefinition`. Verify: `grep -n 'ask_user\|finish' internal/agent/loop.go` не находит строковых сравнений имен; `go test ./internal/agent/` зелёный.

## 4. Багфиксы истории и ожидания

- [x] 4.1 Тестом зафиксировать фактическую последовательность истории после `ask_user` (makeRequest обоих адаптеров, без сети): `assistant(tool_calls) → tool(result)`, ответ ровно один раз, без user-data дубля — тест красный на текущем поведении; убрать `appendMessage(user/data)` из возобновления. Verify: тест зелёный, дубля ответа в истории нет.
- [x] 4.2 Висячий `finish`: результат дописывается под вызов до финального текста (минимальный вариант). Verify: тест истории после завершения `finish` — ни одного вызова без результата, зелёный.
- [x] 4.3 Ошибки записи при возобновлении (бывшие строки :240/:248): `resetWaiting` + ошибка турна, loop завершается, финализация записывает результат. Verify: два теста со сломанным стабом store (падение append и падение save) — сессия не остаётся в `waiting_reply`, статус ошибки, зелёный.
- [x] 4.4 Скобки приоритета операторов статуса отмены. Verify: таблица тестов на `run` — `context.Canceled`, `DeadlineExceeded` при активном контексте сессии и без — статусы `cancelled`/`failed` соответствуют ожиданиям, зелёный.

## 5. Интеграционный контроль

- [x] 5.1 `go vet ./...` и полный `go test ./...` зелёные. Verify: команды выполнены без ошибок.
- [x] 5.2 `openspec validate typed-tool-registration` зелёный. Verify: команда без ошибок.
- [x] 5.3 Сверка контракта: рукописных JSON-схем в процессе не осталось, все typed-схемы покрыты golden-тестами. Verify: `grep -rn 'InputSchema:' internal/` — только генерация и `RegisterRemote`.

## 6. Удаление finish

- [x] 6.1 Вырезать `finish`: `control/finish.go`, регистрация, поля `Terminal`/`Reject` метки (метка — `bool` + `IsControl`), terminal-ветка в `runLoop`; вызовы на форс-финальном турне получают результат-отказ, история без висячих вызовов. Verify: `grep -rn 'FinishInput\|ControlMeta\|\.Control(' internal/` пуст, `go build ./... && go vet ./...` зелёные.
- [x] 6.2 Тесты: finish-сценарии заменены текстовым завершением и отказом на форс-финальном турне, `TestFinishIsNotRegistered` фиксирует unknown-пусть вызова. Verify: `go test ./...` зелёный (97 тестов).
- [x] 6.3 Спеки: дельты — `agent-session` («Выполнение турна» без finish, сценарий вызовов на форс-финальном турне) и `tool-management` (control-тул только `ask_user`, сценарий finish-отклонения исчезает). Verify: `openspec validate typed-tool-registration` зелёный.

## Workflow follow-up

- Архивировать change после проверки пользователем (отдельный запрос).
