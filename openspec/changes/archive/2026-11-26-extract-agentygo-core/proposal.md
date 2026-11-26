# Proposal

## Why

Ядро агента уже отделено от фронтов на уровне кода: `agent.Service` получает всё через `Dependencies`, а `core` содержит только типы событий и сессий. Но ядро лежит в том же модуле `market-agent`, что и CLI маркетплейса, TUI-стенд и их конфиги; импортировать `internal`-пакеты из другого проекта нельзя. Нужно сделать ядро самостоятельным локальным модулем `agentygo`, сохранив его текущую git-историю и не смешивая с вайбкодом стенда.

## What Changes

- **BREAKING** Путь модуля меняется с `market-agent` на `agentygo`; все импорты `market-agent/internal/...` заменяются на `agentygo/...`.
- Пакеты ядра выводятся из `internal/`: `agent`, `core`, `llm` (включая `nvidia` и `openai`), `tools`, `prompts`, `store` (включая `filestore`), `meter`, `cache`. `control` остаётся приватным как `agentygo/internal/control`.
- `cmd/agentd`, `internal/parser`, `configs/{agent,guard,default-plan,models}.json` и `quiz_project.md` выносятся из репозитория ядра в игнорируемый каталог `.extracted/market-agent`. `cmd/harness`, `internal/harness/localtools`, `configs/harness/*` и запись `.harness/` — в `.extracted/harness`. Оттуда пользователь переместит их в отдельные репы; свои `.git` и имена на этом шаге не нужны.
- Тесты ядра перестают читать рабочие конфиги приложений: `models.json`, `guard.json` и `default-plan.json` копируются в `testdata` рядом с тестами.
- Гейт и CI остаются в репозитории ядра; после появления модулей потребителей они подключают ядро через `require agentygo v0.0.0` и `replace => ../agentygo` либо через общий `go.work`.

## Capabilities

### New Capabilities

- нет

### Modified Capabilities

- нет

Поведения на уровнеспеки нет: это переупаковка модуля и файловой иерархии. Change объявляет `skip_specs: true`.

## Impact

- `go.mod`, все `.go`-файлы ядра и тестов (пути импортов), `scripts/tool_errors.go`.
- Иерархия: текущая репа становится `~/code/agentygo`; вынесенные части приложений лежат в `.extracted/*` внутри неё до перемещения пользователем.
- Зависимости: charm/bubbletea/glamour уходят из `go.mod` ядра после `go mod tidy`; `openai-go`, `jsonschema` и `x/*` остаются.
- `scripts/check.sh` и `.gitlab-ci.yml` остаются в ядре и должны проходить там.
- Уже незакоммиченные правки `LatestSession` и `reply.go` сохраняются как есть и в этот change не входят.
