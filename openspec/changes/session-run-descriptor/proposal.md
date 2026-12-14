# Proposal

## Why

`user_id` в ядре несёт четыре роли сразу: владение диалогом, адресация тулов, занятость и ключ плана. Из-за этого один пользователь не может вести два диалога (второй получает отказ активной сессии, а запуск в другом диалоге замещает чужую паузу), класс прогона приходится кодировать в синтетический `user_id`, фоновый прогон не умеет не создавать диалог, а спросить у ядра «эта сессия ещё идёт» нечем — потребитель держит три несогласованных источника правды о занятости.

## What Changes

- **BREAKING** Занятость ключуется диалогом, а не пользователем: два диалога одного человека исполняются параллельно, замещение паузы действует только в пределах диалога. Сентинел `ErrActiveSession` сохраняется, меняется его смысл.
- `core.StartRequest.Budget` — необязательный готовый бюджет: если задан, `PlanResolver` не вызывается; nil — прежний резолв по `user_id`.
- `core.StartRequest.Ephemeral` — сессия без диалога: не создаёт и не читает историю, не пишет состояние и сообщения, не приостанавливается; результат и учёт usage пишутся как обычно.
- `core.SessionStatus` получает хелперы `Known()`, `Live()`, `Terminal()`; неизвестный статус — ошибка валидации состояния, а не тихое «не живая».
- Публичный API фасада: `State(ctx, sessionID, userID)` отдаёт живое состояние сессии этого процесса или снимок из store, не перевязывая канал; `Active(conversationID)` отвечает, исполняется ли loop по диалогу в этом процессе.
- Спека `transport-protocol`: read-методы состояния у ядра появляются, история по-прежнему читается из store.

## Capabilities

### New Capabilities

(none)

### Modified Capabilities

- `agent-session`: одна активная сессия на диалог; бюджет из запроса или плана; эфемерная сессия.
- `session-store`: план по `user_id` остаётся фолбэком; эфемерная сессия не пишет состояние и историю; статус с хелперами и отказом на неизвестном значении.
- `session-admission`: занятость диалога не путается с ёмкостью приёма.
- `transport-protocol`: состав запроса запуска (бюджет, эфемерность); чтение живого состояния через фасад.

## Impact

- `core/contract.go` (`StartRequest`), `core/types.go` (`SessionStatus` helpers, `SessionState.Validate`), `core/errors.go` (смысл `ErrActiveSession`), `agent/agent.go` (`Agent`), `agent/service.go`.
- `internal/agentengine`: `engine.go` (`byUser` → `byConversation`, порядок `resolveConversation`/`checkStartable`, `prepareStart` с бюджетом из запроса, ветка эфемерной сессии), `attach.go` (`registerShell`), `fsm.go` (`phaseOfStatus`), `parking.go`, `resume.go`, `loop.go` (`finalize`/персист).
- Тесты ядра: `service_test.go`, `admission_test.go`, `parking_test.go`, `budget_test.go`, `attach`/`resume`-тесты.
- Потребитель: `internal/jobs/jobs.go` (эфемерный старт и бюджет из запроса вместо синтетического `user_id` ради бюджета), `internal/pgstore/conversations.go` (`ResolveBudget` без префиксов), `internal/chat/chat.go` (`busy`/`State` через `Active`/`State`), `internal/pgstore/compaction.go` (статусы через `core.SessionStatus`).
