# Tasks

## 1. Двери и сверка владельца

- [x] 1.1 `agent.Agent`, `agent.Service`, `agentengine.Engine`: `Reply(ctx, sessionID, userID, reply)`, `Stop(ctx, sessionID, userID)`, `Active(conversationID, userID) bool`; пустой идентификатор — ошибка «session id and user id are required», как в `State`; проверка — тесты в `internal/agentengine` и `agent`
- [x] 1.2 Живая ветка: сверка с `session.userID` → `ErrSessionOwned`, состояние не меняется; в `Reply` — до `Guard.Validate`; проверка — тесты «чужой Reply отклонён и текст не проверялся guard-ом», «чужой Stop не отменяет сессию, результат не пишется»
- [x] 1.3 Отвязанная ветка (`replyDetached`, `stopDetached`): сверка с `state.UserID` до любых переходов и записей; проверка — тесты «чужой Reply на паузу в store», «чужой Stop на осиротевшую сессию и паузу в store» — статус в store не меняется, запись результата не появляется
- [x] 1.4 `Active`: сверка с `session.userID`; чужой или неизвестный диалог — `false`; проверка — тест «признак исполнения чужого диалога ложен»
- [x] 1.5 Обновить вызовы `Reply`/`Stop`/`Active` в `examples/basic`, `examples/stand`, `scripts/tool_errors.go` и тестовых хелперах; проверка — `go build ./...`, `go test ./...`

## 2. Спеки и документация

- [x] 2.1 Дельты `transport-protocol` и `agent-session` синхронизировать в основные спеки; проверка — `openspec validate --specs` без находок
- [x] 2.2 Карта ядра (`openspec/specs/kernel-architecture/spec.md`): сигнатуры дверей и строка про `Agent.Active(conversationID, userID)`, граница «инвариант адресации, не аутентификация»; проверка — карта совпадает с публичной поверхностью
- [x] 2.3 `README.md`: адресация дверей парой «сессия, пользователь», `ErrSessionOwned`, граница проверки; проверка — раздел совпадает со спекой

## 3. Гейт и объявление версии

- [x] 3.1 `./scripts/check.sh fmt`, `lint`, `test` зелёные
- [x] 3.2 `VERSION` → `v0.1.6`; файл `BREAKING` с первой строкой `v0.1.6` и описанием ломающих изменений (сигнатуры `Reply`/`Stop`/`Active`, `ErrSessionOwned` на чужой сессии); проверка — `./scripts/check.sh api` зелёный
- [x] 3.3 Отметить для release notes тега: новые сигнатуры дверей и отказ `ErrSessionOwned` на чужой сессии
