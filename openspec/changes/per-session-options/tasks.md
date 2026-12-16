# Tasks

## 1. Контракт в `core`

- [x] 1.1 JSON-теги группы: `DisableAskUser` → `json:"disable_ask_user,omitempty"`,
  `SkipInvalidProviderTools` → `json:"skip_invalid_provider_tools,omitempty"` (`core/options.go`);
  проверка: тест в `core/types_test.go` — нулевая группа маршалится в `{}`, группа с включённым
  выключателем несёт только своё поле под ожидаемым именем, разбор обратно даёт ту же группу.
- [x] 1.2 `core.StartRequest.Options *core.Options` (json `options,omitempty`) в `core/contract.go`
  и `core.SessionState.Options *core.Options` (json `options,omitempty`) в `core/types.go`;
  проверка: тест в `core/types_test.go` — `StartRequest` без группы не содержит в JSON ни
  `options`, ни слова `tool` (`TestStartRequestJSONDoesNotCarryProvider` зелёный), состояние с
  `&Options{}` пишет `"options":{}`, состояние без группы поля не пишет, круговой JSON сохраняет
  группу и указатель.
- [x] 1.3 Проверить, что новые поля не ломают литералы: `grep -rn "core.Options{\|agent.Options{\|core.StartRequest{\|agent.StartRequest{\|core.SessionState{\|SessionState{" --include='*.go' .`
  — все с именованными полями; проверка: `go build ./... && go vet ./...` без правок тестов,
  примеров и `examples/stand`.

## 2. Движок: снимок эффективной группы и чтение её вместо сборки

- [x] 2.1 Эффективная группа считается один раз: `effectiveOptions(core.Options, *core.Options) *core.Options`
  (группа запроса копией, иначе копия сборки; `nil` в результате не возвращается) и пишется в
  `session.state.Options` в `prepareStart` до `buildTools` (`internal/agentengine/start.go`);
  проверка: тесты в `start_test.go` — сессия с выключенным своими опциями `ask_user` при
  включённой сборке получает набор без него, сессия с включённым своими опциями при выключенной
  сборке получает `ask_user`, запуск без группы наследует сборку; в store первая же фиксация
  старта несёт снимок.
- [x] 2.2 `buildTools` читает группу сессии: хелпер `optionsOf(session) core.Options` под
  `session.mu` отдаёт `*session.state.Options`, при `nil` — `s.deps.Options`; на это значение
  замыкаются и условная регистрация `control.RegisterAll`, и решение
  `SkipInvalidProviderTools`; проверка: `grep -rn "deps.Options" --include='*.go' internal/`
  показывает только `optionsOf`; тесты в `provider_test.go` — невалидный тул провайдера
  пропускается в сессии с включённым выключателем, а соседняя сессия того же движка получает
  отказ старта, и наоборот; control-тул провайдера в эфемерной сессии по-прежнему отклоняется.
- [x] 2.3 Возобновление паузы и привязка берут группу из состояния: `resume` и
  `resumeInterrupted` идут через `adopt`, поэтому правок в них не требуется — это фиксируется
  тестами; проверка: тесты в `pause_test.go`/`resume_test.go`/`attach_test.go` — пауза с
  выключенным `ask_user`, возобновлённая после рестарта сервисом с включённым умолчанием, набора с
  `ask_user` не получает; пауза, паркованная `ask_user`, под сервисом с выключенным умолчанием
  сохраняет тул и возобновляется; привязка к оборванной сессии собирает набор по снимку.
- [x] 2.4 Состояние без снимка (запись `v0.1.7`) читается как группа сборки: `optionsOf` с `nil`
  возвращает `s.deps.Options`, `SessionState.Validate` не меняется; проверка: тест в
  `resume_test.go` — состояние в store обнулено по полю `options`, пауза возобновляется по группе
  сборки сервиса.
- [x] 2.5 Замещение не наследует группу: новый запуск в диалоге берёт свою группу, замещённая
  пауза фиксируется со своим снимком; проверка: тест в `start_test.go` — запуск с другой группой
  замещает паузу, в store у замещённой сессии остаётся её группа, у новой — её.
- [x] 2.6 `liveState` отдаёт копию группы, чтобы `Agent.State` не переписывал настройки сессии
  через возвращённый снимок (`internal/agentengine/history.go`); проверка: тест в `state_test.go`
  — правка поля группы в снимке, полученном от `State`, не меняет набор тулов следующего
  возобновления сессии.
- [x] 2.7 Эфемерная сессия: состояние не пишется, но группа запроса действует на её набор;
  проверка: тест в `start_test.go`/`provider_test.go` — эфемерный запуск с включённым в группе
  запроса пропуском невалидного тула пропускает control-тул провайдера, в store не появляется
  записи состояния.

## 3. Хранилища

- [x] 3.1 `store.cloneState` копирует группу новым указателем (`store/store.go`); проверка: тест в
  `store/store_test.go` — правка группы в прочитанном снимке не меняет сохранённое состояние и не
  видна следующему чтению.
- [x] 3.2 Файловое хранилище переносит группу через JSON: тест в `store/filestore/store_test.go` —
  состояние с `&core.Options{DisableAskUser: true}` после записи и повторного `Open` читается с
  той же группой, состояние без группы читается с `Options == nil`; проверка: `go test ./store/...`.

## 4. Карта ядра и документация

- [x] 4.1 Описательная часть `openspec/specs/kernel-architecture/spec.md`: в абзаце про
  `LoopConfig`/`Options` («Точки замены») — группа сборки как умолчание процесса, группа запроса
  и снимок эффективной группы в состоянии; в перечне публичной поверхности — группа у запроса
  запуска и у состояния; пункт «Настройки поведения и цикла на сессию» в «Отложено» сужается до
  `LoopConfig`; проверка: `openspec validate --specs` без новых замечаний (существующее
  предупреждение о длинном требовании в `transport-protocol` остаётся единственным).
- [x] 4.2 `README.md`: в раздел про `Options` — персессионная группа (умолчание сборки, поле
  запроса, снимок в состоянии, состояние прежней версии, имена полей JSON) и фраза в «Many
  sessions in one process» о том, что роли в одном процессе различаются группой, а не вторым
  сервисом; проверка: сверено с `go doc ./core` (`Options`, `StartRequest`, `SessionState`),
  имена полей и JSON-ключи совпадают, раздел не противоречит дельтам.

## 5. Гейт и релиз

- [x] 5.1 `./scripts/check.sh` зелёный целиком (gofmt, gofumpt, `go mod tidy -diff`, vet,
  staticcheck, golangci-lint, `go test -race`); проверка: код выхода 0.
- [x] 5.2 `./scripts/check.sh api` зелёный против `v0.1.7` без маркера `BREAKING`: изменение
  только аддитивное, теги полей `apidiff` не считает; если `apidiff` всё же назвал
  несовместимость — остановиться и спросить владельца, самостоятельно версию не поднимать.
- [x] 5.3 `openspec validate per-session-options --strict` без замечаний; проверка: команда
  завершается успешно.
- [x] 5.4 Остановиться и спросить владельца про `VERSION`: рекомендация — патч `v0.1.8`
  (аддитивные поля), маркер `BREAKING` не нужен; поднимать `VERSION` только после ответа.

## Workflow follow-up

- Заархивировать change после ревью: `openspec archive per-session-options`.
- Проверить, что дельты слились в
  `openspec/specs/{agent-session,session-store,tool-management,transport-protocol,kernel-architecture}/spec.md`
  и правки описательной части карты ядра не потерялись.
- Отметить для release notes тега: группа выключателей на сессию (`StartRequest.Options`), снимок
  эффективной группы в состоянии (`SessionState.Options`), JSON-имена полей группы.
- Потребитель (`night-shift-agent`): один `Service` на процесс; запуск verify с
  `Options: &core.Options{DisableAskUser: true}`, запуск ops — со своей группой; манифест править
  `GOWORK=off go mod tidy`, `go work sync` не запускать.
