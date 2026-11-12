// Известные крупные проблемы проекта — закреплены из диалога 2026-11-12.
// Подтесты намеренно пропускаются: это напоминание, а не проверка.
// Проблема закрыта change'ом -> подтест удалить. Смотреть перед началом работы.
package agent

import "testing"

func TestKnownProblems(t *testing.T) {
	t.Run("зависший-emit-блокирует-сессию-навсегда", func(t *testing.T) {
		t.Skip(`loop.go emit(): select только на ctx.Done() и session.events (буфер 256), без таймаута.
Фронт перестал читать канал -> loop вечен, finalize/release не вызываются,
byUser[userID] залипает, Start() всегда ErrActiveSession до рестарта процесса.
sendTerminalEvent защищён таймером 1с, обычный emit - нет; сессия живёт на
context.Background() без дедлайна; проверка MaxDurationMillis только в начале турна.
Фикс: change lifecycle (emit-таймаут / дедлайн сессии / разблокировка при смерти фронта).`)
	})

	t.Run("молчаливая-подмена-модели-в-plan", func(t *testing.T) {
		t.Skip(`internal/agent/llm/plan.go modelForProvider(), уровень 3: если у провайдера из цепочки
нет ни запрошенной модели, ни model_fallbacks - берётся ПЕРВАЯ модель провайдера из конфига.
Юзер запросил nemotron - получил gpt-6-luna по другому прайсу, ни лога, ни метрики.
Между провайдерами модели не взаимозаменяемы - подмена ломает намерение.
Фикс: change router - подмена только в пределах явных model_fallbacks, кросс-провайдерный фолбэк логируется.`)
	})

	t.Run("мёртвый-механизм-пулов", func(t *testing.T) {
		t.Skip(`internal/agent/llm/registry.go Registry.ProviderChain(pool) вызывается только в тестах.
Спека llm-abstraction «Цепочка провайдеров из плана» обещает free->paid, код этого не делает:
default-plan.json держит ["nvidia","polza"] статически, но ни одной polza-модели в model_fallbacks нет -
легитимного переключения не существует, оно работает только на подмене из п.2.
Мёртвое присваивание model.Pool = provider.Pool внутри range - пишет в копию.
Фикс: change router - пул подключается по спеке, в default-plan явный фолбэк на модель polza.`)
	})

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
