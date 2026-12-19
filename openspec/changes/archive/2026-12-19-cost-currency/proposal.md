# Proposal

## Why

Стоимость в usage вызовов и в итоге сессии — число без единицы измерения, а имя поля `cost_usd` молчаливо утверждает доллары. Провайдер может выставлять счёт не в USD: цены задаются в реестре моделей, значит и валюта стоимости известна там же. Фронту нужен машиночитаемый код валюты, чтобы показывать число в той валюте, в которой оно посчитано, без пересчёта на стороне ядра.

## What Changes

- Необязательное поле верхнего уровня `currency` в реестре моделей: код ISO 4217, по умолчанию `USD`; невалидный код отклоняет загрузку. Валюта одна на весь реестр.
- `core.Usage.Currency` и `core.SessionResult.Currency`: стоимость размечена кодом валюты реестра, без конвертации — цена и токены умножаются как раньше.
- Код валюты едет из реестра через роутер (usage попыток и ответа вызова) через бюджет сессии в итог и терминальное событие; старые записи без поля читаются пустым кодом.
- Вне скоупа: конвертация валют (курсы, FX), переименование `cost_usd`/`max_cost_usd`, валюта стоимости тулов, изменение имени метрики `llm_cost_usd`.

## Capabilities

### New Capabilities

(none)

### Modified Capabilities

- `llm-abstraction`: реестр объявляет валюту прайсов; usage вызова несёт код валюты реестра.
- `usage-accounting`: запись попытки и итог сессии несут валюту стоимости.
- `agent-session`: финализация пишет итоговую стоимость с валютой.

## Impact

- `core/types.go` (`Usage.Currency`, `SessionResult.Currency`), `llm/registry_types.go`, `llm/registry_validate.go`, `llm/registry_derived.go`, `llm/accounting.go`, `internal/agentengine/budget.go`, `internal/agentengine/loop.go`, `internal/agentengine/resume.go`.
- Тесты: `llm/registry_test.go`, `llm/accounting_test.go`, `internal/agentengine/loop_test.go`.
- `examples/basic/models.json`: поле `currency` в примере реестра.
- Потребитель: фронт берёт валюту из результата/usage и рисует число без пересчёта.
