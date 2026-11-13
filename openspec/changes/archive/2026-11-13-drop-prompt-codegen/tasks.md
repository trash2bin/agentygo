## 1. Ручные функции вместо генерации

- [x] 1.1 Переписать `prompts/prompts.go`: `mustRender` вместо `render`+`MustText`, десять функций с параметрами вместо структур
- [x] 1.2 Удалить `prompts/prompts_gen.go`, `prompts/stale_test.go`, директиву `//go:generate`
- [x] 1.3 Удалить `internal/promptgen` и `cmd/promptgen`

## 2. Места вызова

- [x] 2.1 Обновить `internal/agent/loop.go`, `resume.go`, `control/register.go`, `tools/tools.go`, `cmd/agentd/main.go`
- [x] 2.2 Обновить тесты, которые сверяют тексты промптов

## 3. Проверка

- [x] 3.1 `prompts/prompts_test.go` перевести на новые сигнатуры, не меняя ожидаемых текстов
- [x] 3.2 `gofmt`, `go build ./...`, `go vet ./...`, `go test ./... -count=1`, `-race`
- [x] 3.3 Синхронизировать дельту в `openspec/specs/prompt-management` и заархивировать change
