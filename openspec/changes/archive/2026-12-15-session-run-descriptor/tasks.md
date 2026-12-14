# Tasks

## 1. Контракт ядра

- [x] 1.1 `core.StartRequest`: поля `Budget *Budget` и `Ephemeral bool`; проверка — `go build ./core ./agent`
- [x] 1.2 `core.SessionStatus`: `Known()`, `Live()`, `Terminal()`; `SessionState.Validate()` отклоняет неизвестный статус; проверка — табличный тест в `core`
- [x] 1.3 Текст `core.ErrActiveSession` про занятость диалога; проверка — `go test ./core ./internal/agentengine`

## 2. Движок: занятость по диалогу

- [x] 2.1 `byUser` → `byConversation` в `engine.go`: `checkStartable`, `register`, `discardStart`, `release`, `userSession`; проверка — два диалога одного пользователя исполняются параллельно
- [x] 2.2 Порядок старта: `resolveConversation` до проверки занятости; проверка — отказ по владению не ждёт ёмкость, новый диалог не конфликтует
- [x] 2.3 Замещение паузы только в своём диалоге; `registerShell` ключует занятость по `state.ConversationID`; проверка — пауза в другом диалоге переживает запуск
- [x] 2.4 Переписать тесты занятости: `service_test.go` (конкурентный запуск, гонка старта и ответа), `admission_test.go`, `parking_test.go`, хелпер `startSlot`; проверка — `go test ./internal/agentengine`

## 3. Движок: бюджет из запроса и эфемерная сессия

- [x] 3.1 `prepareStart`: бюджет из `request.Budget`, иначе `Plans.ResolveBudget(ctx, userID)`; проверка — тест «бюджет из запроса, резолвер не вызван» и «nil — резолвер вызван»
- [x] 3.2 Эфемерная сессия: без `Conversations.*`, `LoadHistory`, `CommitTurn`, `persistDetached`; `ask_user` в набор не входит; `Ephemeral` с непустым `ConversationID` — ошибка запроса; проверка — тесты «в store нет диалога, сообщений и состояния, запись результата и usage есть», «в наборе нет control-тула», «отказ при непустом ConversationID»
- [x] 3.3 Проверить `store.Memory`, `store/filestore` и потребителей на запись результата и usage без состояния сессии; проверка — `go test ./store/...`

## 4. Фасад: чтение состояния

- [x] 4.1 `Agent.State(ctx, sessionID, userID)` и `Agent.Active(conversationID)`; реализация в `agent.Service`/движке; проверка — тесты «живая сессия из памяти с актуальными счётчиками», «завершённая или чужая из store», «чужая сессия — ошибка владения», «State не перевязывает канал и не возобновляет прогон»
- [x] 4.2 `Active` истинен только пока loop идёт (пауза, завершённая и отсутствующая — ложь); проверка — тесты на паузе и после финализации
- [x] 4.3 Заменить перечисления статусов в ядре на хелперы `core` (`phaseOfStatus`, `SessionActive`-подобные проверки); проверка — `rg 'StatusRunning|StatusWaiting' internal/agentengine` даёт только `fsm`/`Validate`

## 5. Спеки и документация

- [x] 5.1 Синхронизировать дельты в `openspec/specs/agent-session/spec.md`, `session-store/spec.md`, `session-admission/spec.md`, `transport-protocol/spec.md`; проверка — `openspec validate --specs` без находок
- [x] 5.2 Обновить карту ядра (`kernel-architecture`: публичная поверхность `Agent`, `StartRequest`) и `README.md` (бюджет в запросе, эфемерная сессия, чтение состояния); проверка — раздел README совпадает с `agent/agent.go`

## 6. Гейт и объявление версии

- [x] 6.1 Локальный гейт (`./scripts/check.sh fmt`, `lint`, `test`) зелёный; шаг `api` не запускается: `VERSION` поднимается один раз на релиз v0.1.5 в конце конвейера change'ей
- [x] 6.2 Ломающее change'а отмечено для общего маркера `BREAKING` версии v0.1.5 (файл создаётся на шаге релиза): смысл `ErrActiveSession` (занятость диалога, второй диалог пользователя проходит), замещение паузы только в пределах своего диалога; `Agent.State`/`Agent.Active` и поля `StartRequest` аддитивны
