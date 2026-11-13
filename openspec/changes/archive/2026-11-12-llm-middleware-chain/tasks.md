# Tasks

## 1. Каркас цепочки

- [x] 1.1 Создать `middleware.go`: тип `Middleware func(Client) Client` и `buildChain(spec ProviderSpec, raw Client, r *Router) Client` с композицией recover -> rateLimit -> slot -> timeout — проверка: `go build ./...`
- [x] 1.2 Реализовать `withRecover`: паника кадра ниже перехватывается и возвращается как ошибка вызова с текстом паники — проверка: `go test ./internal/agent/llm/ -run Panic` (после переписывания теста в группе 3)

## 2. Перенос гейтов в цепочку

- [x] 2.1 `withTimeout` по `spec.TimeoutMillis`, таймаут убирается из `callProvider` — проверка: `go test ./internal/agent/llm/ -run Timeout`
- [x] 2.2 `withRateLimit`: ожидание лимитера внутри цепочки пишет `waitStarted` в `attemptMeta`, который заводит и читает `callProvider`; usage `WaitTimeMillis` и логи не меняются — проверка: `go test ./internal/agent/llm/ -run 'RateLimit|Serializes'`
- [x] 2.3 `withSlot` с хуком `admit` (recheck cooldown после захвата слота) и сентинелом `errSkipProvider`: `Stream` теряет прямые вызовы `waitRateLimit`/`acquireProvider`, поля `Router.limiters`/`Router.slots` удаляются — проверка: `go test ./internal/agent/llm/ -run 'Serializes|Slot|Rechecks|Cancels'`

## 3. Семантика паники

- [x] 3.1 Переписать `TestRouterSerializeSlotReleasedAfterClientPanic`: паника не доходит до вызывающего, `Stream` завершается успехом через ретрай (`panicOnceClient`), первый вызов виден в usage-записи с ошибкой, слот свободен для последующего запроса — проверка: `go test ./internal/agent/llm/ -run Panic -v`

## 4. Интеграционная проверка

- [x] 4.1 `gofmt -l internal/agent/llm/` пусто, `go vet ./...`, полный `go test ./... -count=1` — все зелёные, 15 исходных роутер-тестов пройдены (кроме намеренно переписанного)
- [x] 4.2 `go test -race ./internal/agent/...` — все зелёные

## 5. Фиксы ревью

- [x] 5.1 `withAdmit` — отдельный слой цепочки, всегда (админ-замыкание безусловно, `withSlot` только захват/релиз): порядок recover -> rateLimit -> slot -> admit -> timeout -> adapter + белый-бокс тест — проверка: `go test ./internal/agent/llm/ -run Rechecks -count=5`
- [x] 5.2 `callerPanic` — маркер паники emit'а вызывающего, `withRecover` пере-панит исходное значение наружу, паника адаптера остаётся ошибкой попытки + тест — проверка: `go test ./internal/agent/llm/ -run EmitPanic -count=5`
- [x] 5.3 Дельта-спека: требование переформулировано как «путь вызова с одинаковым составом и порядком операций» + керри-сигнатуры `withX() Middleware`, тип `Middleware` используется в `buildChain` — проверка: `openspec validate llm-middleware-chain`

## Workflow follow-up

- Коммит делает пользователь (предложить команду, не выполнять самостоятельно).
- Архивировать change: `openspec archive llm-middleware-chain` — при архивации дельта `llm-abstraction` синкается в мейн-спеку (новый сценарий «Паника адаптера»).
