# Tasks

## 1. Подготовка и страховка

- [x] 1.1 Скопировать `cmd/harness`, `internal/harness`, `configs/harness`, `configs/models.json` в `.extracted/harness`, а `cmd/agentd`, `internal/parser`, `configs/{agent,guard,default-plan,models}.json`, `quiz_project.md` — в `.extracted/market-agent`; проверка — `diff -r` между каждым исходным каталогом и копией возвращает 0 до удаления исходников.
- [x] 1.2 Добавить `.extracted/` в `.gitignore`; проверка — `git check-ignore -q .extracted/harness` завершается успешно.
- [x] 1.3 Скопировать `default-plan.json` в `internal/store/testdata` и `internal/agent/llm/testdata`, `guard.json` в `internal/agent/testdata`, `models.json` в `internal/agent/llm/testdata` и заменить пути в четырёх тестах на `testdata/`; проверка — `go test ./internal/store ./internal/agent ./internal/agent/llm` проходит до переезда.

## 2. Модуль agentygo

- [x] 2.1 Удалить из ядра вынесенные `cmd`, `internal/parser`, `internal/harness`, `configs` и `.harness`; проверка — `ls -d cmd internal/parser internal/harness configs` сообщает об отсутствии, а `.extracted/*` остаётся на месте.
- [x] 2.2 Сменить путь модуля на `agentygo`; проверка — `go list -m` выводит ровно `agentygo`.
- [x] 2.3 Переместить `internal/agent` → `agent`, `agent/llm` → `llm`, `agent/tools` → `tools`, `agent/prompts` → `prompts`, `agent/control` → `internal/control`, `internal/core` → `core`, `internal/store` → `store`, `internal/meter` → `meter`, `internal/cache` → `cache`; проверка — `ls -d agent core llm store tools prompts meter cache internal/control internal/transports` перечисляет все каталоги.
- [x] 2.4 Заменить во всех `.go`, включая тесты и `scripts/tool_errors.go`, префиксы `market-agent/internal/<пакет>` на `agentygo/<пакет>`; исключение — `control` становится `agentygo/internal/control`; проверка — `rg 'market-agent/internal' --glob '*.go'` не даёт совпадений.
- [x] 2.5 Выполнить `gofmt -w .` и `go mod tidy`; проверка — `go mod tidy -diff` пуст, а `rg 'charm|bubbletea|glamour' go.mod` не даёт совпадений.

## 3. Документация и проверки

- [x] 3.1 Обновить строку контекста в `openspec/config.yaml` под новую иерархию; проверка — `openspec context --json` по-прежнему возвращает root, а `rg 'монолит cmd/agentd' openspec/config.yaml` не даёт совпадений.
- [x] 3.2 Обновить ссылки на пути в `AGENTS.md` (`internal/agent/fsm.go`, `internal/agent/prompts/*.tmpl` и др.) под новую иерархию; проверка — `rg 'internal/agent|internal/core' AGENTS.md` не даёт совпадений.
- [x] 3.3 Прогнать `go test -race ./...` и `./scripts/check.sh`; проверка — оба завершаются без ошибок, а `openspec validate extract-agentygo-core` не возвращает замечаний.

## 4. Переименование каталога

- [x] 4.1 Переименовать каталог репы `/Users/ivan/code/market-agent` в `/Users/ivan/code/agentygo` после всех правок; проверка — `git -C /Users/ivan/code/agentygo status --short` показывает артефакты change и удалённые каталоги.

## Workflow follow-up

- Пользователь создаёт репозиторий на GitHub и пушит в него `agentygo`; коммит делает пользователь в момент пуша, до начала работ он не требуется.
- Пользователь перемещает `.extracted/harness` и `.extracted/market-agent` в отдельные каталоги, создаёт там репозитории и подключает их к ядру через `require agentygo v0.0.0` + `replace => ../agentygo` или общий `go.work`.
- Пользователь архивирует change после проверки результата.
