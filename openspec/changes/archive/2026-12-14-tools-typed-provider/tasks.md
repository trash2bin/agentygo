# Tasks

## 1. Контракт ядра

- [x] 1.1 `core.ToolDef.CallLimit`: `*int` → `int`, неположительное значение — «не объявлено»; обновить чтение лимита в `internal/agentengine/loop.go`; проверка — `go build ./... && go test ./internal/agentengine ./core`
- [x] 1.2 `agent.Options`: поле `SkipInvalidProviderTools` (нулевое значение — отказ запуска); проверка — `go build ./agent`
- [x] 1.3 Привести фикстуры и тесты, заполняющие `CallLimit` (`internal/agentengine/budget_test.go`, `llm/nvidia/client_test.go`); проверка — `go test ./...`

## 2. Тулы: типизированный провайдер и политика сборки

- [x] 2.1 `tools.Typed.CallLimit int` и запись в `ToolDef` в `tools.Register`; проверка — тест «лимит вызова typed-тула исчерпан»
- [x] 2.2 `tools.Provider` — адаптер `*tool.Registry` к `ToolProvider`: `Discover` отдаёт описания в порядке имени, `Execute` исполняет по имени и аргументам; дока про «реестр на сессию»; проверка — тесты адаптера (порядок, исполнение, неизвестный тул, повторная сборка набора)
- [x] 2.3 `Engine.buildTools`: ошибка `RegisterRemote` роняет запуск; при `Options.SkipInvalidProviderTools` — лог и пропуск (прежнее поведение); проверка — тесты «старт падает на битой схеме, на нулевом `timeout_millis`, на дубликате имени control-тула» и «с выключателем старт проходит»
- [x] 2.4 Убедиться, что при отказе сборки набора в store не остаётся состояния сессии и записи результата; проверка — тест по `session-store` «Отказ запуска до регистрации сессии»
- [x] 2.5 В `examples/basic/models.json` объявить соответствие уровней `max` → `high` (сейчас модель объявляет только `low|medium|high`); проверка — `go run ./examples/basic` собирается и `max` не теряется

## 3. Тесты и пример

- [x] 3.1 Переписать тесты `tools/tools_test.go` под новый `Provider` и `CallLimit`; проверка — `go test ./tools`
- [x] 3.2 Показать в `examples/basic` сборку набора через `tools.Register` + `tools.Provider` вместо ручного `ToolProvider`; проверка — `go build ./... && go vet ./...`

## 4. Спеки и документация

- [x] 4.1 Синхронизировать дельты в `openspec/specs/tool-management/spec.md`, `kernel-architecture/spec.md`, `prompt-management/spec.md`; проверка — `openspec validate --specs` без находок
- [x] 4.2 Обновить `README.md` (пример провайдера из реестра, выключатель `Options`, `call_limit`) и карту ядра (`kernel-architecture`: публичная поверхность, `store.UsageReader` в «Отложено»); проверка — раздел README совпадает с `core/types.go`

## 5. Гейт и объявление версии

- [x] 5.1 Локальный гейт (`./scripts/check.sh fmt`, `lint`, `test`) зелёный; шаг `api` не запускается: `VERSION` поднимается один раз на релиз v0.1.5 в конце конвейера change'ей
- [x] 5.2 Ломающее change'а отмечено для общего маркера `BREAKING` версии v0.1.5 (файл создаётся на шаге релиза): смена типа `CallLimit` (`*int` → `int`) и смысл `call_limit: 0`/отрицательного значения, отказ запуска на невалидном туле провайдера по умолчанию (возврат — `Options.SkipInvalidProviderTools`)
