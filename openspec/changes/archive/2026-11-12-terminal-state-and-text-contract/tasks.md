# Tasks

## 1. Терминальное состояние без ожидания

- [x] 1.1 В `finalize` (`internal/agent/loop.go`) сбрасывать ожидаемый ввод (`state.PendingInput = nil`, `waiting = false`) под мьютексом сессии перед записью терминального состояния — верификация: `go build ./...` проходит, существующие тесты `go test ./internal/agent/` зелёные
- [x] 1.2 Добавить тест инварианта: отмена во время ожидания Reply (`Stop` на приостановленной сессии) → в store состояние со статусом `cancelled` и `PendingInput == nil` (зеркально `assertSessionFailedNotWaiting`) — верификация: тест падает без правки 1.1 и проходит с ней, `go test -run TestCancelledSessionStoresNoPendingInput ./internal/agent/`

## 2. Контракт финального текста и нормализация провайдера

- [x] 2.1 Добавить `EventFinalText EventKind = "final_text"` в `internal/core/types.go`; в `finalize` при успешном статусе и непустом `session.finalText` перед событием завершения эмитить `EventFinalText`, текст в `EventCompleted` больше не заполняться — верификация: новый тест читает события `final_text` → `completed` (последовательность, `completed.Text == ""`), `go test -run TestFinalTextEvent ./internal/agent/` зелёный
- [x] 2.2 Перенести ассерт финального текста из `service_test.go:392` (`completed.Text != "Found a laptop for $42."`) на чтение события `final_text` — верификация: `go test ./internal/agent/` зелёный, в тестах нет обращений к `completed.Text`
- [x] 2.3 CLI не должен печатать финальный текст повторно (стрим уже напечатан `EventText`) — верификация: тест `cmd/agentd`, прогоняющий `printEvents` с событиями `text` + `final_text` + `completed` через `io.Writer`, показывает, что `final_text` не даёт вывода; `go test ./cmd/agentd/` зелёный
- [x] 2.4 openai-адаптер (`internal/agent/llm/openai`): `response.incomplete` возвращает ошибку с причиной (`incomplete_details.reason`), а не успешный ответ с обрезанным текстом (нормализация к поведению nvidia) — верификация: тест адаптера на incomplete-событие падает до правки и проходит после, `go test ./internal/agent/llm/...` зелёный
- [x] 2.5 `EventFailed` несёт реальную причину (`runErr`) вместо «Не удалось завершить запрос.»; текст события — человекочитаемый формат адаптера, verbose-лог остаётся в логе — верификация: тест: ScriptedClient возвращает ошибку провайдера → событие failed содержит её текст, `go test -run TestFailedEventCarriesReason ./internal/agent/` зелёный

## 3. Гигиена тестов и документации

- [x] 3.1 Ростер-тест `TestServiceSkipsInvalidParserToolAndContinues` (`service_test.go:63`): заменить ассерт точной строки `strings.Join(names, ",")` на независимые проверки — `broken_tool` отсутствует в `Discover()`, `ask_user`/`list_market`/`search_market` присутствуют, `executes == 1` остаётся — верификация: `go test -run TestServiceSkipsInvalidParserToolAndContinues ./internal/agent/` зелёный; временная правка любого из ожидаемых имён больше не ломает тест
- [x] 3.2 Убрать удалённый тул `finish` из шапки пакета `internal/agent/control/ask_user.go` («control-тулов агента (ask_user, finish)») — верификация: `grep -rn "finish" internal/agent/control/ask_user.go` без совпадений, `go build ./...` проходит

## 4. Интеграционная проверка

- [x] 4.1 Полный прогон: `go build ./... && go test ./...` — все пакеты зелёные
- [x] 4.2 `openspec validate terminal-state-and-text-contract` проходит без ошибок

## Workflow follow-up

- Отдельный change: фолбэк роутера после частичной доставки текста — правило «фолбэк только до первой текстовой части» против события сброса буфера (выбор в design того change).
- Синхронизация устаревших упоминаний `finish` в основных спеках (`agent-session`, `tool-management`) после удаления тула.
- Закрепить контракт границы «агент ↔ фронт» в AGENTS.md одной строкой-указателем на спеку transport-protocol, если пользователь подтвердит.
- Архивировать change после ревью и применения.
