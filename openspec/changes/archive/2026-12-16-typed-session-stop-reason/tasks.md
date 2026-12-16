# Tasks

## 1. Тип причины и поле результата

- [x] 1.1 `core.StopReason` и константы (`completed`, `budget`, `cancelled`, `llm_error`, `storage_error`, `internal_error`), `Known()`; `SessionResult.Reason`, `SessionResult.BudgetResource` (omitempty); проверка — `core/types_test.go`
- [x] 1.2 Проверка аддитивности: запись результата без `reason` читается пустой причиной; проверка — тест store/декодирования

## 2. Классификация в движке

- [x] 2.1 Внутренняя пометка источника ошибки (LLM, store, подготовка) на местах возникновения; `finalize` разбирает: отмена контекста → `cancelled`, `*core.BudgetExhausted` → `budget` с ресурсом, помеченная ошибка → её причина, остальное и паника → `internal_error`; успех → `completed`; проверка — тесты на каждый исход в `loop_test.go`, `budget_test.go`, `state_test.go`
- [x] 2.2 `recordDetachedResult` и запись отменённой без исполнителя сессии ставят `cancelled`; проверка — тесты `stop_test.go`, `resume_test.go`
- [x] 2.3 Проверить, что причина попадает и в запись результата, и в терминальное событие (через `Result`) без отдельного поля; проверка — тест `events_test.go` на `failed` с причиной

## 3. Спеки и документация

- [x] 3.1 Дельты `agent-session` и `transport-protocol` синхронизировать в основные спеки; проверка — `openspec validate --specs` без находок
- [x] 3.2 Карта ядра (`kernel-architecture`): `SessionResult`/`StopReason` в строке `core`; `README.md`: перечисление причин остановки; проверка — совпадает со спекой

## 4. Гейт

- [x] 4.1 `./scripts/check.sh fmt`, `lint`, `test` зелёные
- [x] 4.2 Отметить для release notes тега: типизированная причина остановки в `SessionResult` и терминальном событии
