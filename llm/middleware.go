// middleware: цепочка декораторов вызова провайдера — паника, rate limit, слот сериализации, таймаут.
package llm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/time/rate"
)

// слой декоратора вызова: оборачивает следующий клиент
type middleware func(Client) Client

// Маркеры пропуска гейтов: цепочка трактует их как «следующая цель», а не
// как ошибку провайдера — без cooldown и без записи в error-метрику.
var (
	errSkipProvider  = errors.New("provider recheck skipped the call")
	errSkipBusy      = errors.New("provider serialization slot is busy")
	errSkipRateLimit = errors.New("provider rate limit exhausted")
)

// единственная проверка отмены в декораторах: ни слот, ни гейт,
// ни таймаут не начинают работу, которую вызывающий уже отменил.
func checkCanceled(ctx context.Context) error {
	return ctx.Err()
}

// возвращает класс пропуска для типизированного маркера.
func skipClass(err error) (attemptClass, bool) {
	switch {
	case errors.Is(err, errSkipProvider):
		return classSkipCooldown, true
	case errors.Is(err, errSkipBusy):
		return classSkipBusy, true
	case errors.Is(err, errSkipRateLimit):
		return classSkipRateLimit, true
	}
	return classOK, false
}

// Цепочка одинакова для всех провайдеров: recover -> slot -> admit -> rateLimit -> timeout -> сырой адаптер;
// слот и cooldown проверяются до списания токена rate limit, чтобы пропуск
// не сжигал лимит. admit применяется всегда, даже без сериализации. Вызывается
// после создания Router: замыкания захватывают r.
func buildChain(spec ProviderSpec, raw Client, r *Router) Client {
	now := func() time.Time { return r.now() }
	admit := func(request Request) error {
		if r.isCoolingDown(spec, request.Model) {
			return errSkipProvider
		}
		return nil
	}
	layers := []middleware{
		withTimeout(time.Duration(spec.TimeoutMillis)*time.Millisecond, now),
	}
	if limiter := r.waits[spec.Name]; limiter != nil {
		layers = append(layers, withRateLimit(limiter, now))
	}
	layers = append(layers, withAdmit(admit))
	if spec.SerializeRequests {
		layers = append(layers, withSlot(make(chan struct{}, 1), now))
	}
	layers = append(layers, withRecover())
	client := raw
	for _, layer := range layers {
		client = layer(client)
	}
	return client
}

func withRecover() middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (response Response, err error) {
			defer func() {
				recovered := recover()
				if cp, ok := recovered.(callerPanic); ok {
					panic(cp.value)
				}
				if recovered != nil {
					response = Response{}
					err = fmt.Errorf("provider call panicked: %v", recovered)
				}
			}()
			return next.Stream(ctx, request, emit)
		})
	}
}

func withRateLimit(limiter *rate.Limiter, now func() time.Time) middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
			stampWaitStarted(ctx, now())
			if err := checkCanceled(ctx); err != nil {
				return Response{}, err
			}
			if !limiter.Allow() {
				return Response{}, errSkipRateLimit
			}
			return next.Stream(ctx, request, emit)
		})
	}
}

// withAdmit перепроверяет cooldown после гейтов цепочки.
func withAdmit(admit func(Request) error) middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
			if err := admit(request); err != nil {
				return Response{}, err
			}
			return next.Stream(ctx, request, emit)
		})
	}
}

// withSlot держит слот сериализации на время вызова ниже себя; занятый слот —
// мгновенный пропуск, не ожидание. Нормальный путь отдаёт релиз callProvider
// (после классификации — как раньше); паника освобождает слот здесь же,
// внутренним кадром до внешнего recover.
func withSlot(slot chan struct{}, now func() time.Time) middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
			stampWaitStarted(ctx, now())
			if err := checkCanceled(ctx); err != nil {
				return Response{}, err
			}
			select {
			case slot <- struct{}{}:
			default:
				return Response{}, errSkipBusy
			}
			released := false
			release := func() {
				if released {
					return
				}
				released = true
				<-slot
			}
			defer func() {
				if recovered := recover(); recovered != nil {
					release()
					panic(recovered)
				}
			}()
			setSlotRelease(ctx, release)
			if err := checkCanceled(ctx); err != nil {
				return Response{}, err
			}
			return next.Stream(ctx, request, emit)
		})
	}
}

func withTimeout(timeout time.Duration, now func() time.Time) middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
			stampStarted(ctx, now())
			if err := checkCanceled(ctx); err != nil {
				return Response{}, err
			}
			ctx, cancel := context.WithTimeout(ctx, timeout)
			defer cancel()
			return next.Stream(ctx, request, emit)
		})
	}
}

type clientFunc func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error)

func (f clientFunc) Stream(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
	return f(ctx, request, emit)
}
