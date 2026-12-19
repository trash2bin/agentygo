# Tasks

## 1. Реестр

- [x] 1.1 `llm.Registry.Currency` (JSON `currency`, omitempty); `Validate` отклоняет код не из трёх заглавных латинских букв; `derive` подставляет `USD` при пустом значении; проверка — `llm/registry_test.go` (дефолт, объявленная валюта, невалидные коды)
- [x] 1.2 Пример реестра `examples/basic/models.json` объявляет `currency`

## 2. Проводка валюты

- [x] 2.1 `core.Usage.Currency` и `core.SessionResult.Currency` (omitempty); проверка — `core/types_test.go` и тесты учёта
- [x] 2.2 `recordAttempt` ставит валюту реестра в usage и в лог-атрибут; `addAttemptUsage` переносит её в сумму; `addUsage` бюджета сохраняет её; проверка — `llm/accounting_test.go`
- [x] 2.3 `finalize` и `recordDetachedResult` переносят валюту из usage в `SessionResult`; проверка — `internal/agentengine/loop_test.go`

## 3. Спеки и версия

- [x] 3.1 Дельты `llm-abstraction`, `usage-accounting`, `agent-session` синхронизированы в основные спеки; проверка — `openspec validate --specs` без находок
- [x] 3.2 `VERSION` поднят до `v0.1.10`, маркер `BREAKING` прошлого релиза удалён; проверка — `./scripts/check.sh api`

## 4. Гейт

- [x] 4.1 `./scripts/check.sh` зелёный
- [x] 4.2 Отметить для release notes тега: валюта стоимости из реестра в usage и итоге сессии
