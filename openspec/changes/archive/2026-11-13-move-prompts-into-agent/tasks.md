## 1. Переезд

- [x] 1.1 `git mv prompts internal/agent/prompts` — содержимое пакета не меняется
- [x] 1.2 Обновить 9 импортов: `internal/agent/{loop,resume}.go`, `internal/agent/control/`, `internal/agent/tools/`, `cmd/agentd/main.go`

## 2. Документы

- [x] 2.1 `AGENTS.md`: путь источника промптов
- [x] 2.2 `prompt-management`: путь `prompts/` → `internal/agent/prompts/`
- [x] 2.3 Синхронизировать дельту в основную спеку и заархивировать change

## 3. Проверка

- [x] 3.1 `gofmt`, `go build ./...`, `go vet ./...`, `go test ./... -count=1`
- [x] 3.2 Убедиться, что `prompts` собирается только как часть агента (нет внешних импортёров)
