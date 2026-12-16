# Tasks

## 1. Контракт в `core`

- [x] 1.1 `core.InteractionKind` + `InteractionKindQuestion = "question"`, поля `Interaction.Kind`, `Interaction.Payload json.RawMessage`, `Reply.Payload json.RawMessage` (`core/types.go`); проверка: тест в `core/types_test.go` — круговой JSON события `interaction` и `Reply` сохраняет вид и полезную нагрузку, а запрос без вида и нагрузки не пишет лишних полей.
- [x] 1.2 `core.ToolDef.Control bool` (json `control,omitempty`); проверка: `go test ./core/`, `TestStartRequestJSONDoesNotCarryProvider` зелёный, новый тест — описание с меткой и без неё сериализуется, как ожидается.
- [x] 1.3 Проверить, что новые поля не ломают существующие литералы: `grep -rn "core.Interaction{\|core.Reply{\|core.ToolDef{\|core.StartRequest{\|core.SessionState{" --include='*.go' .` — все с именованными полями; проверка: `go build ./...` и `go vet ./...` без правок тестов и примеров.

## 2. `tools`: объявление парковки и метка control в контракте

- [x] 2.1 Три текста для модели в `prompts`: `tool_not_interactive.tmpl` (парковать умеет только control-тул), `interaction_kind_required.tmpl` (интерактивный тул обязан назвать вид запроса) и `tool_park_duplicate.tmpl` (объявление ввода дважды в одном вызове), функции `prompts.ToolNotInteractive(name)`, `prompts.InteractionKindRequired()`, `prompts.ToolParkDuplicate()`; проверка: `go test ./prompts/`, в `tools` нет литералов этих текстов (`grep -rn "cannot wait for the user" tools/` пуст).
- [x] 2.2 `tools.Park(core.Interaction) error` и `tools.ParkOf(error) (core.Interaction, bool)`; объявление — неэкспортируемое значение-ошибка, пустой `Kind` объявления не создаёт (возвращается ошибка с текстом из `prompts`); проверка: тест в `tools/tools_test.go` — `ParkOf` разворачивает объявление через обёртки `Registry.Execute`/`Provider.Execute`, объявление без вида не разворачивается.
- [x] 2.3 Метка control в одном месте: `registeredTool` хранит её только в `definition` (`core.ToolDef.Control`), `Discover` её отдаёт, `RegisterRemote(definition, provider)` её сохраняет, `IsControl` читает её; проверка: тест — remote-тул с `Control: true` без `timeout_millis` регистрируется, `IsControl` истинно, `Discover` содержит `control: true`.
- [x] 2.4 Граница исполнения: в `Registry.Execute` объявление парка от тула без метки control превращается в `core.ToolFailureToolError` с `prompts.ToolNotInteractive`, парковки нет; проверка: тест — обычный тул, вернувший `tools.Park(...)`, получает результат-ошибку с причиной `tool_error`, ошибка не разворачивается в объявление (`ParkOf` ложно).

## 3. `internal/control`: встроенный `ask_user` на новом контракте

- [x] 3.1 `control.RegisterAll` объявляет вид `question` и возвращает `tools.Park(interaction)` из хендлера; `AskUserInput.interaction()` больше не принимает `callID` (идентификатор назначает ядро); `control.Session`, `control.ErrParked` и `internal/agentengine/control_session.go` удаляются; проверка: `go build ./...`, `go test ./internal/control/`, `grep -rn "ErrParked\|control.Session" --include='*.go' .` пуст.

## 4. Движок: парковка, результат вызова, эфемерность

- [x] 4.1 `loop.go`: ветка парковки читает `tools.ParkOf(err)` и передаёт объявление в `s.park(session, interaction)`; `Engine.park` пишет `PendingInput`/`PendingCallID` (идентификатор — идентификатор вызова) под `session.mu` до `transition(evPark)` и `persistDetached`, `abortPark` объявленный ввод снимает; эфемерная сессия в `park` отказывает; проверка: тесты в `pause_test.go` — в store пауза лежит с видом и нагрузкой, при сбое фиксации ввода в состоянии нет.
- [x] 4.2 Отказы вокруг объявления: хендлер, объявивший ввод и вернувший другую ошибку, парковки не даёт; два объявления в возвращённой ошибке одного вызова отклоняются границей исполнения; второй control-вызов в турне получает прежний результат-ошибку; проверка: тесты в `pause_test.go`, статус ожидания в store не появляется.
- [x] 4.3 `buildTools`: control-описание провайдера не получает `SetRateLimit`, а для эфемерной сессии считается невалидным тулом (отказ старта, при `SkipInvalidProviderTools` — лог и пропуск); проверка: тесты в `provider_test.go`/`parking_test.go` — control-тул приложения исполняется без ожидания гейта частоты, эфемерный запуск с ним отклоняется.
- [x] 4.4 `closePendingInput`: имя берётся из вызова с `ID == state.PendingCallID` в истории; ответ с нагрузкой пишется выводом как есть, ответ на опросник — прежним `json.Marshal(reply)`, отказ — `prompts.AskUserDeclined`; признак отказа сохраняет прежнее правило плюс нагрузку (`answered := len(Answers) > 0 || len(Payload) > 0`); проверка: тесты в `resume_test.go` — тул приложения после возобновления получает своё имя и нагрузку, `ask_user` получает прежний JSON, отказ даёт ошибку.
- [x] 4.5 `Attach` после рестарта: `attachParked` отдаёт тот же вид и ту же нагрузку, что при парковке; проверка: тест в `attach_test.go` с парковкой от тула приложения и новым сервисом на том же store.
- [x] 4.6 `replyTexts` включает `string(reply.Payload)` — политика ввода видит нагрузку; проверка: тест в `ownership_test.go` — guard, отклоняющий нагрузку, отклоняет `Reply` до захвата паузы, состояние паузы не меняется.
- [x] 4.7 `validateReply` для запроса с нагрузкой: ответ с нагрузкой проходит, ответы на незаданные вопросы отклоняются как раньше; проверка: тесты в `reply_test.go` (кода в `validateReply` не требуется, поведение фиксируется тестом).
- [x] 4.8 `store.cloneState` копирует `PendingInput.Kind` и `PendingInput.Payload`; проверка: тест в `store/store_test.go` — правка вида и нагрузки в прочитанном снимке не меняет сохранённое состояние.

## 5. Карта ядра и документация

- [x] 5.1 Обновить описательную часть карты `openspec/specs/kernel-architecture/spec.md` (слои, публичная поверхность, точки замены, «Отложено»): роль `internal/control` без записи в состояние, `tools.Park`/`ParkOf`, метка control в `core.ToolDef`, `Interaction.Kind`/`Payload`, `Reply.Payload`, хук возобновления и настройки на сессию в «Отложено»; проверка: `openspec validate --specs` без новых замечаний, в карте нет утверждения «единственный паркующий тул — ask_user».
- [x] 5.2 `README.md`: раздел про паркующий тул приложения (метка control, `tools.Park`, вид и нагрузка, имя и форма результата на возобновлении) и про версию (`v0.1.7`, аддитивно); проверка: сверено с публичной поверхностью (`go doc ./core`, `go doc ./tools`), примеры в README соответствуют полям структур, раздел не противоречит дельтам.

## 6. Гейт и релиз

- [x] 6.1 `./scripts/check.sh` зелёный целиком (gofmt, gofumpt, `go mod tidy -diff`, vet, staticcheck, golangci-lint, `go test -race`); проверка: код выхода 0.
- [x] 6.2 `./scripts/check.sh api` зелёный против `v0.1.6` без маркера `BREAKING`: изменение только аддитивное; если `apidiff` всё же назвал несовместимость — остановиться и спросить владельца (минор или маркер), самостоятельно версию не поднимать.
- [x] 6.3 `openspec validate parking-tools-and-session-options --strict` без замечаний; проверка: команда завершается успешно.

## Workflow follow-up

- Заархивировать change после ревью: `openspec archive parking-tools-and-session-options`.
- Проверить, что дельты слились в `openspec/specs/{tool-management,agent-session,transport-protocol,session-store,user-input-guard,kernel-architecture}/spec.md` и правки карты ядра не потерялись.
- Отметить для release notes тега: паркующий тул приложения (`tools.Park`, метка control в описании тула), вид и полезная нагрузка интерактивного запроса и ответа.
- Потребитель (`night-shift-agent`, пинит `v0.1.6`): подключить ядро через `go.work`, зарегистрировать `request_approval` с меткой control и `tools.Park`, рисовать карточку по `Kind`/`Payload`, отвечать `core.Reply{Payload: ...}`, отдать verify-сессии провайдера без изменяющих тулов; манифест править с `GOWORK=off go mod tidy`, `go work sync` не запускать.
