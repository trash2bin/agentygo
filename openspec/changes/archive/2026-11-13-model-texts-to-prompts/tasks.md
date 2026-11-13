# Tasks

## 1. Шаблоны промптов

- [x] 1.1 Создать в `prompts/` шаблоны модельного входа (один текст — один файл, имена `snake_case`): `ask_user_description`, три ошибки control-хендлера на английском (`control_err_save_wait`, `control_err_deliver`, `control_err_wait_cancelled`), `tool_unknown` (`unknown tool "{{.Name}}"`), `tool_budget_reached` (`tool call budget reached`), `tool_call_limit` (`call limit reached for "{{.Name}}"`), `tool_unavailable_final` (`tools are unavailable on the final turn`), `tool_args_invalid_json` (`arguments are not valid JSON: {{.Snippet}}`); верификация: `go generate ./...` проходит, в `prompts/prompts_gen.go` появились соответствующие функции с типизированными `Input`
- [x] 1.2 Добавить рендеры новых шаблонов в `prompts/prompts_test.go` (непустой вывод + ожидаемые фрагменты: английский в `ControlErrSaveWait`, подстановка имени в `ToolUnknown`, сниппет аргументов в `ToolArgsInvalidJSON`); верификация: `go test ./prompts/` зелёный

## 2. control/register.go — английский из источника

- [x] 2.1 Заменить Description `ask_user` и три русских `fmt.Errorf` на рендеры сгенерированных функций; обёртка ошибок — `fmt.Errorf("%s: %w", rendered, err)`, четвёртая строка (`ErrResumption` sentinel) не меняется; верификация: `grep -rn "[а-яА-ЯёЁ]" internal/agent/control/*.go` не находит строк вне комментариев, `go build ./...` зелёный
- [x] 2.2 В `internal/agent/control` добавить тест, фиксирующий английские тексты `ToolResult.Error` на путях BeginWait/Deliver/WaitReply и непустой английский Description из `prompts`; верификация: `go test ./internal/agent/control/` зелёный, тест падает при возврате русской строки

## 3. loop.go и tools.go — модельные тексты из источника

- [x] 3.1 Заменить в `loop.go` литералы `tools are unavailable on the final turn`, `tool call budget reached` на рендеры промптов и `unknown tool %q` / `call limit reached for %q` (строки ~100, 152 и формирование ToolResult при ошибке вызова); события фронту (`Лимит ходов почти исчерпан.`) не трогать — вне скоупа; верификация: `grep -n "unavailable on the final\|budget reached\|unknown tool\|call limit" internal/agent/loop.go` пуст
- [x] 3.2 В `tools.go` заменить `unknown tool %q` в `Execute` на общий рендер `ToolUnknown`, а префикс `arguments are not valid JSON: %s` — на рендер `tool_args_invalid_json` с `%w`-обёрткой в коде (verbose-лог v6 остаётся как есть); верификация: `grep -n "unknown tool\|arguments are not valid JSON" internal/agent/tools/tools.go` пуст, `go test ./internal/agent/tools/` зелёный
- [x] 3.3 Обновить тесты, зависящие от текстов: `internal/agent/service_test.go` ~325 (`unknown tool "ghost_tool"`), ~650 (`arguments are not valid JSON:`), ~723 (`tools are unavailable`), и `internal/agent/tools/tools_test.go` при необходимости; верификация: `go test ./internal/agent/` зелёный

## 4. Интеграционная проверка

- [x] 4.1 Полный инвентарный grep: в `internal/agent/*.go`, `internal/agent/control/*.go`, `internal/agent/tools/*.go` (без `_test.go`) не осталось модельных литералов и кириллицы — `grep -rn "[а-яА-ЯёЁ]" ...` пуст либо каждая строка отбрасывается по границе из design.md «Текст вне модельного входа»; верификация: вывод разобран, находок вне границы нет
- [x] 4.2 `go vet ./...` и `go test ./...` зелёные; верификация: обе команды с кодом 0
- [x] 4.3 `openspec validate "model-texts-to-prompts" --strict` без ошибок; верификация: команда с кодом 0

## Workflow follow-up

- Предложить пользователю коммит после apply (коммиты делает пользователь).
- Контракт в AGENTS.md и тест-напоминание `internal/agent/known_problems_test.go` созданы на этапе планирования, не в apply.
