// attempt: выполнение одного вызова провайдера: таймаут, стрим, классификация сбоя в cooldown или отмену.
package llm

import (
	"context"
	"slices"
	"time"
)

// пауза между ретраями одного провайдера: attempt * attemptBackoff
const attemptBackoff = 100 * time.Millisecond

// attemptOutcome: сырой результат вызова провайдера до учёта usage.
type attemptOutcome struct {
	response Response
	// canceledErr — сбой на стороне вызывающего (ctx отменён или emit вернул
	// ошибку): не ошибка провайдера, usage не записывается, cooldown не ставится.
	canceledErr error
	callErr     error
	firstEvent  time.Time
	started     time.Time
	finished    time.Time
	cooldown    time.Duration
}

// callProvider выполняет один потоковый вызов под таймаут провайдера.
// release обязана быть вызвана до выхода, в том числе при панике клиента —
// иначе слот сериализации навсегда останется занятым.
func (r *Router) callProvider(
	ctx context.Context,
	target planTarget,
	request Request,
	emit func(StreamEvent) error,
	release func()) attemptOutcome {

	defer release()
	attemptRequest := r.attemptRequest(target, request)
	started := r.now()
	attemptCtx, cancel := context.WithTimeout(ctx, time.Duration(target.spec.TimeoutMillis)*time.Millisecond)
	defer cancel()
	var out attemptOutcome
	var emitErr error
	out.response, out.callErr = target.client.Stream(attemptCtx, attemptRequest, func(event StreamEvent) error {
		if out.firstEvent.IsZero() {
			out.firstEvent = r.now()
		}
		if err := emit(event); err != nil {
			emitErr = err
			return err
		}
		return nil
	})
	out.started = started
	out.finished = r.now()
	if out.callErr != nil && (ctx.Err() != nil || emitErr != nil) {
		if ctx.Err() != nil {
			out.canceledErr = ctx.Err()
		} else {
			out.canceledErr = out.callErr
		}
		return out
	}
	if out.callErr != nil {
		out.cooldown = r.cooldownFor(target.spec, out.callErr)
		if out.cooldown > 0 {
			r.setCooldown(target.provider, out.finished.Add(out.cooldown))
		}
	}
	return out
}

// attemptRequest переводит запрос в вид цели: модель провайдера, без
// fallback-цепочек; неподдерживаемый уровень thinking отбрасывается с метрикой.
func (r *Router) attemptRequest(target planTarget, request Request) Request {
	attemptRequest := request
	attemptRequest.Model = target.model.ID
	attemptRequest.ModelFallbacks = nil
	attemptRequest.ProviderChain = nil
	if request.Thinking != "" && !slices.Contains(
		target.model.Capabilities.ThinkingLevels,
		request.Thinking) {

		attemptRequest.Thinking = ""
		r.meter.Add(metricThinkingIncompatible, 1)
	}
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
