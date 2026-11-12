// Известные крупные проблемы проекта — закреплены из диалога 2026-11-12.
// Подтесты намеренно пропускаются: это напоминание, а не проверка.
// Проблема закрыта change'ом -> подтест удалить. Смотреть перед началом работы.
package agent

import "testing"

func TestKnownProblems(t *testing.T) {
	t.Run("nvidia-thinking-по-подстроке-имени-модели", func(t *testing.T) {
		t.Skip(`internal/agent/llm/nvidia/client.go makeRequest(): strings.Contains(model, "nemotron-3.5-lightning-30b")
/ "...super-vl-120b" решают reasoning_budget vs reasoning_effort. Любая ДРУГАЯ модель из models.json
молча не получает thinking-параметр вообще, хотя реестр declares thinking_levels и метрика
llm_thinking_incompatible не срабатывает - прямое нарушение «добавление модели без изменения кода».
Плюс medium переводится в low. Фикс: change adapters - параметры thinking из capabilities, не из имени модели.`)
	})

	t.Run("адаптеры-эмитят-разные-потоки-событий", func(t *testing.T) {
		t.Skip(`openai/client.go:72 каждый function_call_arguments.delta уходит фронту как EventStatus
с СЫРЫМ JSON аргументов (CLI печатает '[status] {"query":'); nvidia аргументов не эмитит вообще.
Один и тот же вызов тула даёт фронту разные потоки в зависимости от провайдера -
дыра в абстракции адаптера ровно там, где провайдер пропускает wire-формат наружу.
Фикс: change adapters - канонизация статусных событий обоих адаптеров.`)
	})

	t.Run("итоги-сессии-не-сумма-записей", func(t *testing.T) {
		t.Skip(`Спека usage-accounting: «Итоги сессии - суммирование записей её вызовов». Фактически:
session.usage суммирует только УСПЕШНЫЕ ответы (addUsage после Stream без ошибки),
адаптеры при ошибке возвращают Response{} - usage частично сгенерированного, но упавшего
стрима не записан ни в запись, ни в итог. Провайдер начислил токены - нигде не видно,
бюджет MaxCostUSD при этом недосяг. Фикс: change usage - запись попытки и при ошибке, итог = сумма записей.`)
	})
}
