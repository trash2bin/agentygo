# Tasks

## 1. Дроп событий вместо abort

- [x] 1.1 `internal/agent/loop.go`: `emit` при истечении таймаута пишет лог и метрику (`events_dropped`) и возвращает доставку-допуск вместо ошибки; отправка в закрытый поток остаётся ошибкой — проверка: существующие тесты финализации зелёные, `go build ./...`
- [x] 1.2 `internal/agent/service.go`/`loop.go`: атомарный флаг `frontStalled` на `runtimeSession` — после первого таймаута `emit` делает неблокирующую отправку, успех сбрасывает флаг — проверка: тест «мёртвый фронт не замедляет loop» (серия событий при полном канале завершается без ожидания таймаута на каждом)
- [x] 1.3 Переписать `TestTurnAbortsWhenFrontStopsReadingDuringTools` в `parking_contract_test.go`: фронт перестал читать → вызовы тулов выполняются, сессия финализируется успешно, пропущенные события восстанавливаются из стора — проверка: тест зелёный, `go test ./internal/agent/ -run 'Front|TurnAborts'`
- [x] 1.4 Тест недоставки: метрика `events_dropped` растёт, лог содержит запись о недоставке, терминальный исход в сторе не изменён — проверка: `go test ./internal/agent/`

## 2. Read-методы публичного API

- [x] 2.1 `internal/agent/agent.go`: в интерфейс `Agent` добавлены `GetState(ctx, sessionID) (core.SessionState, error)` и `GetHistory(ctx, sessionID) ([]core.Message, error)`; реализация в `service.go` поверх `Sessions.LoadState`/`LoadHistory`, отсутствующая сессия → `ErrSessionNotFound` — проверка: тесты «снимок работающей сессии», «снимок после финализации», «несуществующая сессия» зелёные
- [x] 2.2 Тест восстановления: обрыв до Interaction → сессия запаркована → `GetState` возвращает `PendingInput`, `GetHistory` — сообщения без живого канала — проверка: `go test ./internal/agent/ -run GetState`
- [x] 2.3 Тест после рестарт-симуляции: состояние записано в стор, runtime-сессии нет → оба метода читают из стора — проверка: `go test ./internal/agent/`

## 3. Интеграция

- [x] 3.1 Обновить стабы/адаптеры, реализующие `Agent` (CLI, тестовые), под новый интерфейс — проверка: `go build ./... && go vet ./...`
- [x] 3.2 Полный прогон `go test ./... -count=1` и `go test -race ./internal/agent/...` — зелёные
- [x] 3.3 `openspec validate` для change — без ошибок

## Workflow follow-up

- После ревью: `openspec sync` дельт в главные спеки и архивация change (делает пользователь/отдельный проход)
