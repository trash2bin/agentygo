# Design

См. `proposal.md` — Why. Здесь только текущее состояние, границы и технические решения.

## Context

Пакет `agentygo/agent` сегодня один: и публичный контракт, и машинерия сессии живут в одной папке и делят состояние `runtimeSession` (объявлено в `agent/service.go:78`, используется 11 файлами).

Факты, на которых строится решение:

- Публичный контракт, который реально нужен потребителям: `Agent` (5 методов), `StartRequest`, `Session`, `Dependencies`, `LoopConfig`, `InputGuard`, `PatternGuard`, `GuardConfig`, `NewPatternGuard`, `NewService`. Это `agent/agent.go` (33), `agent/guard.go` (106) и объявления типов из `agent/service.go`.
- Машинерия: `loop.go` (597), `fsm.go` (279), `budget.go` (232), `attach.go` (236), `resume.go` (221), `parking.go` (168), `reply.go` (74), `control_session.go` (22) и тело `service.go` (607) — почти каждая функция это метод на `*Service` с параметром `*runtimeSession`.
- `Dependencies` (11 полей) и `LoopConfig` ссылаются только на публичные пакеты: `llm.Client`, `tools.ToolProvider`, `store.*`, `InputGuard`, `meter.Meter`, `*slog.Logger`.
- `harness` вызывает `agent.NewService(agent.Dependencies{...})`, `service.RegisterFront`, методы `Agent`, а также `agent.PatternGuard`/`GuardConfig`/`NewPatternGuard`. Внутренности сессии не трогает.
- `agent` уже импортирует `agentygo/internal/control`; это остаётся верным и для движка.
- Тесты делят помощников: `test_support_test.go` строит `*Service` через `newTestService`/`newServiceWithProvider`; на них опираются `service_test.go`, `admission_test.go` и остальные. `fsm_test.go` трижды собирает `&Service{deps: ...}` напрямую.

## Goals / Non-Goals

**Goals:**

- Публичный пакет `agent` содержит только контракт и фабрику; ни одного поля `runtimeSession` наружу.
- Машинерия сессии — в приватном `internal/agentengine`, недоступна потребителям.
- Потребители не меняют ни строки: импорты и вызовы остаются те же.
- Тесты остаются тестами: проверки переезжают вместе с кодом, а не переписываются под новую структуру.

**Non-Goals:**

- Фасад `agentygo.New(Config)`, забирающий проводку у потребителей.
- Переупаковка `llm`, `store`, `tools`, `meter`, `prompts`, `cache`.
- Правка поведения сессии, событий, формата store и спек.
- Чистка кода `harness` (TUI) — отдельная работа в отдельной репе.
- Переименование `core` или его разделение.

## Decisions

### D1. Приватный движок + публичный контракт, без фасада

`internal/agentengine` содержит `Engine`, `runtimeSession` и всю машинерию; `agent.Service` — тонкая обёртка, реализующая `Agent` делегированием.

Почему не фасад `agentygo.New(Config)`: он должен забрать проводку, а она у потребителей неслучайна. `harness` в demo-режиме подсовывает свой `llm.Client` (`scriptedDemo`), обнуляет `provider.RatePerSecond` в реестре и меняет состав клиентов роутера. Фасад обязан либо тащить эти рычаги в `Config` (`map[string]core.Client`, override лимитов, demo-хуки), либо ломать режим без ключей. Плюс спека `transport-protocol` прямо запрещает ядру быть прослойкой над хранилищем: фронт читает состояние и историю из `store` теми же интерфейсами, что и ядро, — значит `store/filestore` обязан остаться публичным, и «спрятать почти всё» не получится.

### D2. `internal/store` невозможен по спеке

`transport-protocol` → «Состояние и история читаются из store»: «ядро не выступает прослойкой над хранилищем и read-методов не даёт». Фронт вызывает `LoadState`, `LoadHistory`, `ListConversations`, `LatestSession`, читает `store.UsageRecord`. Значит `store` и `store/filestore` остаются публичными, и `internal/` не может вместить хранилище.

### D3. Движок объявляет зависимости по месту использования

`agentengine` не импортирует `agent` (иначе цикл: `agent` → `agentengine`). Вместо этого движок объявляет собственные узкие интерфейсы там, где их потребляет:

```go
type Guard interface{ Validate(string) error }
```

`agent.Dependencies` транслируется в `agentengine.Deps` в `agent.NewService` — механическое отображение 11 полей.

Проверено на прототипе: интерфейс, объявленный в `internal`, реализуем снаружи, если все типы в его сигнатурах публичные. Для `Guard` (`Validate(string) error`) условие выполнено, поэтому `agent.PatternGuard` удовлетворяет `agentengine.Guard` без импорта.

### D4. Проводные типы уезжают в `core`, в `agent` остаются алиасы

`StartRequest`, `Session` и `LoopConfig` объявляются в `core`, а в `agent` остаются алиасы (`type Session = core.Session` и т.п.). Так движок может возвращать и принимать их, не импортируя `agent`, а публичный API потребителей не меняется: литералы `agent.StartRequest{...}` и `agent.LoopConfig{...}` продолжают компилироваться, `go doc agentygo/agent` сохраняет прежние имена.

Туда же переезжают публичные типы, которые используются движком и остаются частью контракта: `BudgetResource` с константами, `BudgetExhausted`, и сентинелы ошибок (`ErrSessionNotFound`, `ErrActiveSession` и остальные). Иначе движок либо не смог бы их вернуть, либо пришлось бы транслировать ошибки в обёртке — и `errors.Is` у потребителей сломался бы. `ErrConversationOwned` остаётся алиасом `store.ErrConversationOwned` в `agent`: `core` не может сослаться на `store`, не создав цикл.

`Dependencies` остаётся в `agent`: она ссылается на `tools.ToolProvider`, `store.*`, `llm.Client`, а те уже импортируют `core`. Движок объявляет зеркальный `Deps` (11 полей) и получает его поэлементным отображением в `NewService`.

### D5. Дверь переезжает целиком

`fsm.go` — единственная точка смены фазы и статуса. Он переезжает в `agentengine` целиком, вместе с таблицей переходов и тестом-детектором, который ловит запись статуса мимо двери. Дробить дверь между пакетами нельзя: две точки записи — ровно тот дефект, который детектор ищет.

### D6. Тесты едут с кодом

Помощники из `test_support_test.go` строят `*Service` напрямую, поэтому переезжают в `agentengine` вместе с `service_test.go`, `admission_test.go`, `fsm_test.go`, `parking_test.go`, `resume_test.go`, `loop_test.go`, `budget_test.go`, `attach`-зависимыми, `cancel_test.go`, `repair_test.go`, `timeout_test.go`, `reply_test.go`, `filestore_test.go`.

В публичном `agent` остаются `guard_test.go` (проверяет `PatternGuard`) и новый компактный тест фабрики: `NewService` возвращает `Agent`, а невалидные зависимости дают ошибку.

### D7. `cache` остаётся публичной утилитой ядра

Рассматривался вариант «`parser` объявляет свой `Cache`-интерфейс на два метода» (consumer-owned interface). Отвергнут: тогда `agentygo/cache` остаётся в дереве без единого потребителя — тот же «висит» , с которого начался разговор. Текущее состояние (`cache` с `NewDefault`, `parser` импортирует его) оставляем.

## Risks / Trade-offs

- **Вторая точка записи статуса** → `fsm.go` переезжает одним файлом, переходы и детектор не меняются; `go test ./agent/... ./internal/...` после переноса.
- **Цикл импортов `agent ↔ agentengine`** → проверка `go list -deps agentygo/internal/agentengine | grep agentygo/agent` должна быть пустой; движок не импортирует публичный пакет.
- **Утечка внутренностей через публичную обёртку** → обёртка хранит только `*agentengine.Engine` и `Dependencies`; проверка `go doc agentygo/agent` до и после совпадает по составу.
- **Массовая правка тестов вместо переноса** → тесты переносятся `git mv`, правки допускаются только в именах типов движка (`Service` → `Engine`) и помощниках.
- **Потребители ломаются** → `harness` собирается и проходит `go test ./...` без единой правки; если правка всё же нужна — это признак того, что наружу протекло лишнее.
- **Правила линтера теряют актуальность** → исключения `funlen` для `runLoop` переезжают на `internal/agentengine/loop.go`, `Stream` остаётся на `llm/openai/client.go`.
- **Цена без выигрыша в поведении** → изменение ничего не даёт функционально; единственная ценность — граница модуля. Если на середине окажется, что обёртка требует копирования состояния, работу надо остановить и вернуться к плоской раскладке, а не тащить костыли.

## Migration Plan

Порядок фиксирован: после каждого шага гейт зелёный, дерево компилируется.

1. Создать `internal/agentengine`, перенести `git mv` машинерию (`loop`, `fsm`, `parking`, `resume`, `budget`, `attach`, `reply`, `control_session`) и `runtimeSession`.
2. Объявить в движке `Engine`, `Deps` и узкие интерфейсы; перевести методы на `Engine`.
3. Перенести тесты и помощников в `agentengine`, поправить имена типов.
4. Оставить в `agent` контракт: `agent.go`, `guard.go`, `deps.go`, `service.go`-обёртку с `NewService`.
5. Обновить `openspec/config.yaml` и `AGENTS.md`, если там названы пути `agent/fsm.go`.
6. Прогнать `go test -race ./...`, `./scripts/check.sh`, сборку `harness`.

Откат — `git restore` по перенесённым путям: коммит с плоской раскладкой остаётся в истории, отдельная ветка не нужна.

## Open Questions

- Имя пакета `agentengine` против `engine`/`runtime` — косметика, решается при создании папки и не влияет на план.
- Развод `llm` (контракт против `registry/router/accounting`) — возможно, в будущем, отдельным change; сейчас не трогаем.
