// middleware: цепочка декораторов вызова провайдера — паника, rate limit, слот сериализации, таймаут.
package llm

import (
	"context"
	"errors"
	"fmt"
	"time"

	"golang.org/x/time/rate"
)

// Middleware — слой декоратора вызова: оборачивает следующий клиент.
type Middleware func(Client) Client

// errSkipProvider: cooldown-recheck в цепочке — роутер прерывает попытки
// провайдера без usage-записи и ретрая, как сегодняшний break.
var errSkipProvider = errors.New("provider recheck skipped the call")

// Цепочка одинакова для всех провайдеров: recover -> rateLimit -> slot -> admit -> timeout -> сырой адаптер;
// admit применяется всегда, даже без сериализации. Вызывается после создания Router: замыкания захватывают r.
func buildChain(spec ProviderSpec, raw Client, r *Router) Client {
	now := func() time.Time { return r.now() }
	admit := func() error {
		if r.isCoolingDown(spec.Name) {
			return errSkipProvider
		}
		return nil
	}
	layers := []Middleware{
		withTimeout(time.Duration(spec.TimeoutMillis)*time.Millisecond, now),
		withAdmit(admit),
	}
	if spec.SerializeRequests {
		layers = append(layers, withSlot(make(chan struct{}, 1), now))
	}
	if limiter := r.waits[spec.Name]; limiter != nil {
		layers = append(layers, withRateLimit(limiter, now))
	}
	layers = append(layers, withRecover())
	client := raw
	for _, layer := range layers {
		client = layer(client)
	}
	return client
}

func withRecover() Middleware {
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

func withRateLimit(limiter *rate.Limiter, now func() time.Time) Middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
			stampWaitStarted(ctx, now())
			if err := limiter.Wait(ctx); err != nil {
				return Response{}, err
			}
			return next.Stream(ctx, request, emit)
		})
	}
}

// withAdmit перепроверяет cooldown после гейтов цепочки.
func withAdmit(admit func() error) Middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
			if err := admit(); err != nil {
				return Response{}, err
			}
			return next.Stream(ctx, request, emit)
		})
	}
}

// withSlot держит слот сериализации на время вызова ниже себя. Нормальный
// путь отдаёт релиз callProvider (после классификации — как раньше); паника
// освобождает слот здесь же, внутренним кадром до внешнего recover.
func withSlot(slot chan struct{}, now func() time.Time) Middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
			stampWaitStarted(ctx, now())
			if err := ctx.Err(); err != nil {
				return Response{}, err
			}
			select {
			case slot <- struct{}{}:
			case <-ctx.Done():
				return Response{}, ctx.Err()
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
			if err := ctx.Err(); err != nil {
				return Response{}, err
			}
			return next.Stream(ctx, request, emit)
		})
	}
}

func withTimeout(timeout time.Duration, now func() time.Time) Middleware {
	return func(next Client) Client {
		return clientFunc(func(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
			stampStarted(ctx, now())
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
