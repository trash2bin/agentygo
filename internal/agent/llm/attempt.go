// attempt: выполнение одного вызова провайдера: цепочка middleware, стрим, классификация сбоя в cooldown или отмену.
package llm

import (
	"context"
	"slices"
	"time"

	"market-agent/internal/meter"
)

// defaultRetryBackoff пауза перед первым повтором, если провайдер её не объявил:
// миллисекунды слишком коротки — провайдер отвечает той же ошибкой в том же окне
// и попытки тратятся впустую.
const defaultRetryBackoff = time.Second

// defaultRetryBackoffLimit потолок паузы, если провайдер его не объявил: с числом
// попыток из конфига суммарное ожидание одной цели остаётся в секундах.
const defaultRetryBackoffLimit = 8 * time.Second

// запас к расчётному ожиданию токена: округление вниз на границе
// окна лимита возвращает пропуск, из-за которого турн и теряется.
const rateTokenMargin = 10 * time.Millisecond

// сырой результат вызова провайдера до учёта usage.
type attemptOutcome struct {
	response Response
	// canceledErr — сбой на стороне вызывающего (ctx отменён или emit вернул
	// ошибку): не ошибка провайдера, usage не записывается, cooldown не ставится.
	canceledErr error
	callErr     error
	firstEvent  time.Time
	started     time.Time
	waitStarted time.Time
	finished    time.Time
	cooldown    time.Duration
}

// attemptMeta: метаданные одной попытки, которые цепочка пишет через context;
// заводятся и читаются только в callProvider, умирают вместе с попыткой.
type attemptMeta struct {
	waitStarted time.Time
	started     time.Time
	// release — релиз слота, захваченного withSlot: нормальный путь отдаёт
	// его callProvider после классификации, паника — сам слот-кадр.
	release func()
}

type attemptMetaKey struct{}

func withAttemptMeta(ctx context.Context, meta *attemptMeta) context.Context {
	return context.WithValue(ctx, attemptMetaKey{}, meta)
}

func attemptMetaFrom(ctx context.Context) *attemptMeta {
	meta, _ := ctx.Value(attemptMetaKey{}).(*attemptMeta)
	return meta
}

// stampWaitStarted пишет начало ожидания гейта; побеждает первый гейт цепочки,
// чтобы в WaitTimeMillis попало ожидание всех гейтов.
func stampWaitStarted(ctx context.Context, at time.Time) {
	if meta := attemptMetaFrom(ctx); meta != nil && meta.waitStarted.IsZero() {
		meta.waitStarted = at
	}
}

// stampStarted пишет начало вызова адаптера (после гейтов — как раньше).
func stampStarted(ctx context.Context, at time.Time) {
	if meta := attemptMetaFrom(ctx); meta != nil {
		meta.started = at
	}
}

func setSlotRelease(ctx context.Context, release func()) {
	if meta := attemptMetaFrom(ctx); meta != nil {
		meta.release = release
	}
}

// callerPanic: паника emit'а вызывающего, не адаптера — наружу выходит
// исходное значение, а не ошибка попытки.
type callerPanic struct {
	value any
}

// callProvider выполняет один потоковый вызов через цепочку middleware
// провайдера и классифицирует результат: skip провайдера, отмена или cooldown.
func (r *Router) callProvider(
	ctx context.Context,
	target planTarget,
	request Request,
	emit func(StreamEvent) error,
) attemptOutcome {
	attemptRequest := r.attemptRequest(target, request)
	if target.model.ID != request.Model {
		r.logger.Info("LLM request served by fallback model",
			"requested_model", request.Model,
			"model", target.model.ID,
			"provider", target.provider)
	}
	meta := &attemptMeta{}
	ctx = withAttemptMeta(ctx, meta)
	defer func() {
		if meta.release != nil {
			meta.release()
		}
	}()
	started := r.now()
	var out attemptOutcome
	var emitErr error
	out.response, out.callErr = target.client.Stream(ctx, attemptRequest, func(event StreamEvent) error {
		if out.firstEvent.IsZero() {
			out.firstEvent = r.now()
		}
		if err := guardEmit(emit, event); err != nil {
			emitErr = err
			return err
		}
		return nil
	})
	out.started = meta.started
	if out.started.IsZero() {
		out.started = started
	}
	out.finished = r.now()
	out.waitStarted = meta.waitStarted
	if out.waitStarted.IsZero() {
		out.waitStarted = out.started
	}
	if _, ok := skipClass(out.callErr); ok {
		return out
	}
	if out.callErr != nil && (ctx.Err() != nil || emitErr != nil) {
		if ctx.Err() != nil {
			out.canceledErr = ctx.Err()
		} else {
			out.canceledErr = out.callErr
		}
		return out
	}
	if out.callErr != nil {
		wait, pattern := r.cooldownFor(target.spec, out.callErr)
		out.cooldown = wait
		if wait > 0 {
			id := cooldownKey(target.provider, target.model.ID, target.spec.CooldownScope)
			r.setCooldown(id, out.finished.Add(wait), pattern, wait)
			r.logger.Warn("LLM cooldown set",
				"session", request.SessionID,
				"provider", target.provider,
				"model", target.model.ID,
				"pattern", pattern,
				"wait", wait)
		}
	}
	return out
}

// guardEmit помечает панику emit'а вызывающего, чтобы withRecover не принял
// её за сбой адаптера; маркер ставится только вокруг самого вызова callback'а.
func guardEmit(emit func(StreamEvent) error, event StreamEvent) (err error) {
	defer func() {
		if recovered := recover(); recovered != nil {
			panic(callerPanic{value: recovered})
		}
	}()
	return emit(event)
}

// attemptRequest переводит запрос в вид цели: модель провайдера, без
// фолбэков и пула, с разрешённым по capabilities thinking-параметром;
// неподдерживаемый уровень отбрасывается с метрикой.
func (r *Router) attemptRequest(target planTarget, request Request) Request {
	attemptRequest := request
	attemptRequest.Model = target.model.ID
	attemptRequest.ModelFallbacks = nil
	attemptRequest.Pool = ""
	attemptRequest.ThinkingBudget = 0
	attemptRequest.ThinkingEffort = ""
	if request.Thinking == "" {
		return attemptRequest
	}
	capabilities := target.model.Capabilities
	if !slices.Contains(capabilities.ThinkingLevels, request.Thinking) {
		attemptRequest.Thinking = ""
		r.meter.AddLabels(metricThinkingIncompatible, 1,
			meter.Label{Key: "provider", Value: target.provider},
			meter.Label{Key: "model", Value: target.model.ID})
		return attemptRequest
	}
	if budget, ok := capabilities.Thinking.Budget[request.Thinking]; ok {
		attemptRequest.ThinkingBudget = budget
		return attemptRequest
	}
	attemptRequest.ThinkingEffort = capabilities.Thinking.Effort[request.Thinking]
	return attemptRequest
}

func pause(ctx context.Context, duration time.Duration) error {
	timer := time.NewTimer(duration)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return ctx.Err()
	case <-timer.C:
		return nil
	}
}
