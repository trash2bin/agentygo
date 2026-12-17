# Tasks

## 1. Reply называет один исход

- [x] 1.1 `core`: комментарии к полям `Reply` (какой исход чем выражается), сентинел `ErrInvalidReply` и алиас в `agent`; тест JSON-формы `Reply` без изменений тегов.
- [x] 1.2 `internal/agentengine`: проверка формы `Reply` (пустой, смешение исходов, `Cancel` с полями, `Payload` на опросник) в `validateReplyInput` после сверки владельца и до guard, с ошибкой, обёрнутой `ErrInvalidReply`; нормализация `Text` в `Answers` при единственном free-text вопросе без choices и ошибка `ErrInvalidReply` иначе; ошибки `validateReply` (неизвестный вопрос, обязательный вопрос без ответа) тоже оборачивать `ErrInvalidReply`.
- [x] 1.3 Тесты `internal/agentengine`: текст → `Answers` с `QuestionID` при одном free-text вопросе; `Text` при choices/нескольких вопросах, смешение, пустой `Reply`, `Payload` на опросник, `Declined+Answers`, `Cancel+Answers` дают `ErrInvalidReply` и не меняют состояние; `Declined: true` с `Text` по-прежнему отказ с сообщением. Перевести существующие тесты, где `Reply{Text}` использовался как отказ, на `Declined: true` или `Answers`.
- [x] 1.4 `README.md` и примеры: описать новые правила `Reply`; `examples/basic` и `examples/stand` проверить на соответствие (отказ через `Declined`, ответы через `Answers`/`Text`).

## 2. Исчерпание лимита турнов

- [x] 2.1 `internal/agentengine/loop.go`: на финальном вызове (после `ExtraTurns`) при вызовах тулов (даже с текстом) закрыть каждый вызов результатом-отказом и вернуть `BudgetExhausted{Resource: ResourceTurns}`; при пустом тексте без вызовов — тоже; при тексте без вызовов — успех как раньше.
- [x] 2.2 Тесты `loop_test.go`: финальный текст → `succeeded`; вызовы на финальном вызове → `failed`, `stop_reason=budget`, `budget_resource=turns`, закрытые вызовы в истории; пустой финальный текст → `budget`/`turns`; проверить отсутствие висячих вызовов после финализации.
- [x] 2.3 `README.md` и спека (уже в дельте): описать условие исчерпания турнов; `ResourceTurns` больше не мёртвая константа — проверить грепом, что она возвращается путём ядра.

## 3. Типизированные события бюджета и предупреждений

- [x] 3.1 `core`: `BudgetEvent{Resource, Limit, Used}`, поле `Event.Budget *BudgetEvent`; `WarningCode` с константой `WarningReplyNotWaiting`, поле `Event.WarningCode`; JSON-теги `omitempty`; тесты JSON.
- [x] 3.2 `internal/agentengine`: событие бюджета в `loop.go` заполняет `Budget` (`turns`, `MaxTurns`, номер турна); предупреждение в `rejectReply` заполняет `WarningCode`; тесты ловят поля без разбора `Text`.
- [x] 3.3 Обновить карту ядра `openspec/specs/kernel-architecture/spec.md` (публичная поверхность `core`) и `README.md` (список полей события).

## 4. Пулы провайдеров из реестра

- [x] 4.1 `llm`: `Registry.Pools map[string][]string`, удалить `ProviderSpec.Pool`; `Validate` — непустые пулы, без повторов и неизвестных провайдеров, каждый провайдер входит хотя бы в один пул (детерминированные ошибки); `ProviderChain` берёт цепочку только из `Pools`, возвращает копию, неизвестный пул — ошибка с именем. Обновить `registry_decode.go`/`registry_derived.go`/`registry_pool.go` и их тесты.
- [x] 4.2 `internal/agentengine/budget.go` и `core/types.go`: `validateBudget` и `SessionState.Validate` требуют непустые `Model` и `Pool`; тесты «пустой пул — ошибка подготовки», «пустая модель — ошибка»; поправить фикстуры бюджетов без `Pool`.
- [x] 4.3 `store/store.go`: `LoadDefaultBudget` требует непустой пул и модель, не `free`/`paid`; обновить `store/store_test.go` и `testdata/default-plan.json`.
- [x] 4.4 Данные и примеры: `llm/testdata/models.json` (секция `pools` и удаление `pool` у провайдеров), inline-реестры в тестах (`loop_test.go`, `registry_test.go` helpers), `examples/basic/models.json`, `examples/stand/models.json`, флаги `-pool` в примерах, `scripts/tool_errors.go`; `README.md` и спеки.
- [x] 4.5 Проверить, что старый реестр с полем `pool` падает понятной ошибкой загрузки (`unknown field "pool"`); добавить тест.

## 5. Проверка и релиз

- [x] 5.1 `./scripts/check.sh` зелёный; `openspec validate core-contract-fixes` зелёный; `grep` по коду не находит зашитых `free`/`paid` пулов и `ProviderSpec.Pool`.
- [x] 5.2 Объявить ломающее изменение: поднять `VERSION` до `v0.1.9` (решение владельца: остаёмся на линии `0.1.x`).
