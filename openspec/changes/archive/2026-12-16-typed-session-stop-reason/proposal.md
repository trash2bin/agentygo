# Proposal

## Why

`SessionResult` несёт статус и строку ошибки, и `failed` покрывает разом исчерпание бюджета (причём какого из четырёх ресурсов — только текстом), выдохшийся провайдер, сбой store и панику. Фронт, решающий по машиночитаемым полям, вынужден разбирать прозу `Error` — ровно то, что уже исправлено для провала вызова тула типизированной причиной. Причина остановки нужна и записи результата в store, и терминальному событию: оно уже несёт результат целиком.

## What Changes

- `core.SessionResult.Reason core.StopReason` и `BudgetResource` (заполняется только при `budget`): значения `completed`, `budget`, `cancelled`, `llm_error`, `storage_error`, `internal_error`.
- Причина классифицируется там, где ошибка возникла (обёртка источника в движке), а не угадывается по типу в точке финализации; в результат её кладёт `finalize`, запись результата и терминальное событие получают её без отдельной проводки.
- Пустая причина у записей, созданных до появления поля, читается как «не классифицировано»: поле аддитивное.
- Вне скоупа: типизированная причина сбоя провайдера LLM (лимит, отказ модели), исходы паузы `superseded`/`expired` в записи результата (у них свои виды терминальных событий и записи результата нет), коды ошибок для фронта.

## Capabilities

### New Capabilities

(none)

### Modified Capabilities

- `agent-session`: финализация пишет в результат типизированную причину остановки; перечисление причин и правило, где они возникают.
- `transport-protocol`: терминальное событие несёт результат с типизированной причиной остановки.

## Impact

- `core/types.go` (`StopReason`, `SessionResult.Reason`, `SessionResult.BudgetResource`), `internal/agentengine/loop.go` (`finalize`, классификация), `internal/agentengine/resume.go` (`recordDetachedResult`), `internal/agentengine/history.go`/`start.go`/`parking.go` (пометка источника ошибки).
- Тесты ядра: `loop_test.go`, `state_test.go`, `stop_test.go`, `resume_test.go`, `persistence_test.go`, `events_test.go`, `budget_test.go`.
- Спеки: `agent-session`, `transport-protocol`; карта ядра (`kernel-architecture`) и `README.md`.
- Потребитель: различает исходы `failed` и ресурс исчерпанного бюджета без разбора `Error`.
