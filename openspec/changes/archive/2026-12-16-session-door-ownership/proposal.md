# Proposal

## Why

У `Agent` пять дверей к сессии, и контракт не согласован: `Attach` и `State` адресуются парой «сессия, пользователь» и сверяют владельца, а `Reply`, `Stop` и `Active` — одним идентификатором, без сверки. Идентификаторы сессии и диалога уезжают наружу (поток событий, трейсы, логи), поэтому «кто держит id, тот и хозяин» противоречит модели владения, которую спека уже объявляет для `Attach`, `State` и продолжения диалога (`ErrConversationOwned`): чужой диалог продолжить нельзя, а чужую сессию дёрнуть можно. Ядро вызывающего не аутентифицирует, сверка владельца — инвариант адресации (fail-closed против ошибки потребителя), но он должен быть тотальным, а не в половине дверей.

## What Changes

- **BREAKING**: `Reply`, `Stop` и `Active` адресуются владельцем так же, как `Attach` и `State`: `Reply(ctx, sessionID, userID, reply)`, `Stop(ctx, sessionID, userID)`, `Active(conversationID, userID)`.
- Сверка владельца идёт и в живой ветке (сессия процесса), и в отвязанной (состояние из store): `session.userID`/`state.UserID` против переданного; расхождение — тот же `ErrSessionOwned`, состояние сессии не меняется.
- В `Reply` сверка владельца стоит до `InputGuard`: guard проверяет ввод владельца, а не текст чужого запроса.
- `Active` на чужой или неизвестный диалог отвечает `false`: ошибки у признака нет, от «не идёт» это неотличимо и ничего не раскрывает.
- Спека явно фиксирует границу: проверка владельца — инвариант адресации, а не аутентификация; вход в сессию авторизует приложение и передаёт владельца.
- Вне скоупа: связанная с пользователем ручка фасада (`svc.User(userID).Reply(...)`), аутентификация в ядре, capability-адресация по одному id.

## Capabilities

### New Capabilities

(none)

### Modified Capabilities

- `transport-protocol`: двери сессии адресуются владельцем (публичный API, `Reply` как вход, признак исполнения по диалогу); правило сверки владельца и его граница.
- `agent-session`: остановка сессии и остановка сессии без исполнителя в процессе сверяют владельца.

## Impact

- `agent/agent.go` (сигнатуры `Agent`), `agent/service.go`, `internal/agentengine/engine.go` (`Reply`, `Stop`, `Active`), `internal/agentengine/resume.go` (`replyDetached`, `stopDetached`).
- Тесты ядра: `attach_test.go`, `pause_test.go`, `resume_test.go`, `stop_test.go`, `start_test.go`, `state_test.go`, `helpers_test.go`.
- `examples/basic`, `examples/stand`, `scripts/tool_errors.go` — вызовы `Reply`/`Stop`/`Active`.
- `VERSION` → `v0.1.6` и маркер `BREAKING`: ломается сам контракт адресации, а не добавляется возможность.
- Спеки: `transport-protocol`, `agent-session`; карта ядра (`kernel-architecture`) и `README.md`.
- Потребитель: правятся точки вызова `Reply`/`Stop`/`Active`; владельца он уже знает (идентификатор пользователя из аутентификации).
