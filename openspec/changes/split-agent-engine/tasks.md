# Tasks

## 1. Движок: каркас и перенос машинерии

- [ ] 1.1 Создать `internal/agentengine` и перенести туда `git mv` файлы `agent/{loop,fsm,parking,resume,budget,attach,reply,control_session}.go`; проверка — `ls internal/agentengine` содержит восемь файлов, `ls agent` их не содержит.
- [ ] 1.2 Перенести объявление `runtimeSession` из `agent/service.go` в `internal/agentengine`, оставив в `service.go` только публичные типы; проверка — `rg 'type runtimeSession' agent/` пусто, `go build ./internal/agentengine` падает только на отсутствующих символах движка.
- [ ] 1.3 Объявить в движке `Engine` с полями зависимостей (`deps`, `admission`, `fronts`, `sessions`, `byUser`) и перевести методы с `*Service` на `*Engine`; проверка — `go build ./internal/agentengine`.
- [ ] 1.4 Объявить `Deps` и узкие интерфейсы по месту использования (`Guard`); проверка — `rg 'agentygo/agent"' internal/agentengine` пусто, `go list -deps ./internal/agentengine | rg 'agentygo/agent$'` пусто.
- [ ] 1.5 Перенести тело `service.go` (приём, `resolveConversation`, `prepareStart`, `register`, `discardStart`, `buildTools`, `Reply`, `Stop`, `release`, `newSessionID`, `replyTexts`) в движок; проверка — `go build ./internal/agentengine` без ошибок.

## 2. Публичный контракт

- [ ] 2.1 Оставить в `agent` типы `Agent`, `StartRequest`, `Session`, `Dependencies`, `LoopConfig`, `InputGuard`, `PatternGuard`, `GuardConfig`, `NewPatternGuard`; проверка — `go doc agentygo/agent` перечисляет ровно этот состав плюс `Service` и `NewService`.
- [ ] 2.2 Переписать `agent.Service` как тонкую обёртку над `*agentengine.Engine`, транслируя `Dependencies` в `agentengine.Deps` в `NewService`; проверка — `go build ./agent`, обёртка не содержит полей `runtimeSession`.
- [ ] 2.3 Реализовать пять методов `Agent` делегированием; проверка — `go build ./agent` и `var _ Agent = (*Service)(nil)` компилируется.
- [ ] 2.4 Проверить, что публичный состав не изменился: сравнить `go doc -all agentygo/agent` до и после переноса; проверка — список экспортируемых имён совпадает, новых внутренних типов нет.

## 3. Тесты

- [ ] 3.1 Перенести `git mv` в `internal/agentengine` тесты `service_test.go`, `admission_test.go`, `fsm_test.go`, `parking_test.go`, `resume_test.go`, `loop_test.go`, `budget_test.go`, `cancel_test.go`, `repair_test.go`, `timeout_test.go`, `reply_test.go`, `filestore_test.go`, `test_support_test.go`; проверка — `go vet ./internal/agentengine` находит только ошибки имён.
- [ ] 3.2 Поправить в перенесённых тестах только имена типов (`Service` → `Engine`, `Dependencies` → `Deps`); проверка — `go test ./internal/agentengine` зелёный без изменения утверждений.
- [ ] 3.3 Оставить в `agent` `guard_test.go` и добавить компактный тест фабрики: `NewService` возвращает `Agent`, неполные зависимости дают ошибку; проверка — `go test ./agent`.
- [ ] 3.4 Убедиться, что тест-детектор записи статуса мимо двери переехал вместе с `fsm.go`; проверка — `rg -n 'мимо двери|status' internal/agentengine/fsm_test.go` находит детектор, `go test ./internal/agentengine -run FSM` зелёный.

## 4. Конфигурация и документация

- [ ] 4.1 Перенести исключение `funlen` для `runLoop` с `agent/loop.go` на `internal/agentengine/loop.go`; проверка — `./scripts/check.sh lint` даёт `0 issues`.
- [ ] 4.2 Обновить `AGENTS.md` (путь двери `agent/fsm.go` → `internal/agentengine/fsm.go`) и `openspec/config.yaml`, если там назван путь машинерии; проверка — `rg 'agent/fsm.go' AGENTS.md openspec/config.yaml` пусто.
- [ ] 4.3 Удалить из `internal/` пустые каталоги, если остались; проверка — `find internal -type d -empty` пусто.

## 5. Проверка

- [ ] 5.1 `go test -race ./...` в `agentygo` зелёный.
- [ ] 5.2 `./scripts/check.sh` в `agentygo` завершается `OK` без находок линтеров.
- [ ] 5.3 `harness` собирается и проходит тесты **без единой правки**: `cd ../harness && go build ./... && go test ./...`.
- [ ] 5.4 `rg 'runtimeSession' agent` пусто — внутреннее состояние наружу не торчит.
- [ ] 5.5 `openspec validate split-agent-engine` проходит.

## Workflow follow-up

- После проверки архивировать change: `/opsx-archive split-agent-engine`.
- Чистка TUI-кода `harness` — отдельная работа в репе `harness`, не входит в этот change.
