// Router — реализация Client: план (модель × провайдер), попытки с лимитами и cooldown, учёт usage.
package llm

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"golang.org/x/time/rate"

	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

var ErrNoProvidersAvailable = errors.New("no providers available")

type Router struct {
	registry Registry
	clients  map[string]Client
	usage    store.UsageSink
	meter    meter.Meter
	logger   *slog.Logger
	// waits: лимитеры скорости провайдеров — общие экземпляры, захваченные
	// замыканием withRateLimit.
	waits map[string]*rate.Limiter

	mu        sync.RWMutex
	cooldowns map[cooldownID]cooldownState
	// affinity: последняя успешная цель (провайдер×модель) каждого диалога;
	// запись обновляется только на успехе, состояние в памяти процесса.
	affinity *affinityMap
	// cacheTTL: объявленный в реестре срок жизни prefix cache модели — предел
	// межрепличного прилипания; у модели без объявления его нет.
	cacheTTL map[string]time.Duration
	now      func() time.Time
}

func NewRouter(
	registry Registry,
	clients map[string]Client,
	usage store.UsageSink,
	metrics meter.Meter,
	logger *slog.Logger,
) (*Router, error) {
	if err := registry.Validate(); err != nil {
		return nil, err
	}
	if len(clients) == 0 || usage == nil {
		return nil, errors.New("provider clients and usage sink are required")
	}
	if metrics == nil {
		metrics = meter.Noop{}
	}
	if logger == nil {
		logger = slog.Default()
	}
	for name := range clients {
		if _, ok := registry.Providers[name]; !ok {
			return nil, fmt.Errorf("client registered for unknown provider %q", name)
		}
	}
	cacheTTL, err := registry.cacheTTLs()
	if err != nil {
		return nil, err
	}
	r := &Router{
		registry:  registry,
		clients:   clients,
		usage:     usage,
		meter:     metrics,
		logger:    logger,
		waits:     newRateLimiters(registry.Providers),
		cooldowns: make(map[cooldownID]cooldownState),
		affinity:  newAffinityMap(),
		cacheTTL:  cacheTTL,
		now:       time.Now,
	}
	r.chainClients()
	return r, nil
}

// chainClients заменяет записи clients на цепочки middleware; вызывается после
// создания Router, чтобы замыкания захватили его состояние (recheck, лимитеры).
func (r *Router) chainClients() {
	chained := make(map[string]Client, len(r.clients))
	for name, raw := range r.clients {
		chained[name] = buildChain(r.registry.Providers[name], raw, r)
	}
	r.clients = chained
}

// cycle — накопленное состояние одного вызова через цепочку целей.
type cycle struct {
	failures []error
	total    core.Usage
	attempts int
}

// targetResult — итог работы с одной целью: успех, терминальная ошибка
// (выход из цепочки) или уход по причине reason с продолжением дальше.
type targetResult struct {
	response Response
	ok       bool
	terminal error
	reason   string
}

func (r *Router) Stream(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
	if emit == nil {
		return Response{}, errors.New("stream callback is required")
	}
	targets, err := r.plan(request)
	if err != nil {
		return Response{}, err
	}
	var cyc cycle
	for i, target := range targets {
		res := r.tryTarget(ctx, request, target, emit, &cyc)
		if res.terminal != nil {
			return Response{Usage: cyc.total}, res.terminal
		}
		if res.ok {
			return res.response, nil
		}
		if i == len(targets)-1 {
			break
		}
		r.logger.Warn("LLM target switch",
			"session", request.SessionID,
			"reason", res.reason,
			"provider", target.provider,
			"model", target.model.ID,
			"target", targets[i+1].provider+"/"+targets[i+1].model.ID)
	}
	return r.exhaust(ctx, request, cyc)
}

// tryTarget обслуживает одну цель: пропуск при активном локдауне или цикл
// ретраев. Накопленное (usage, failures, попытки) пишется в cyc.
func (r *Router) tryTarget(ctx context.Context, request Request, target planTarget, emit func(StreamEvent) error, cyc *cycle) targetResult {
	if r.isCoolingDown(target.spec, target.model.ID) {
		r.recordSkip(request.SessionID, target, eventSkipCooldown)
		cyc.failures = append(cyc.failures, fmt.Errorf("provider %q model %q is in cooldown", target.provider, target.model.ID))
		return targetResult{reason: eventSkipCooldown}
	}
	reason := ""
	for attempt := 1; attempt <= target.spec.Retries; attempt++ {
		out := r.callProvider(ctx, target, request, emit)
		if out.canceledErr != nil {
			return targetResult{terminal: out.canceledErr}
		}
		if class, ok := skipClass(out.callErr); ok {
			r.recordSkip(request.SessionID, target, class)
			cyc.failures = append(cyc.failures, fmt.Errorf("%s %s: %w", target.provider, target.model.ID, out.callErr))
			reason = class
			break
		}
		cyc.attempts++
		usage, appendErr := r.recordAttempt(ctx, request, target, attempt, cyc.attempts, out)
		if appendErr != nil {
			return targetResult{terminal: fmt.Errorf("record LLM usage: %w", appendErr)}
		}
		cyc.total = addAttemptUsage(cyc.total, usage)
		if out.callErr == nil {
			r.setAffinity(request.ConversationID, request.SessionID, target)
			out.response.Usage = cyc.total
			return targetResult{response: out.response, ok: true}
		}
		cyc.failures = append(cyc.failures, fmt.Errorf("%s attempt %d: %w", target.provider, attempt, out.callErr))
		if out.cooldown > 0 {
			reason = "cooldown"
			break
		}
		if ctx.Err() != nil {
			return targetResult{terminal: ctx.Err()}
		}
		if attempt < target.spec.Retries {
			r.meter.AddLabels(metricRetries, 1, targetLabels(target.provider, target.model.ID, eventRetry)...)
			if err := pause(ctx, time.Duration(attempt)*attemptBackoff); err != nil {
				return targetResult{terminal: err}
			}
		} else {
			reason = "attempts_exhausted"
			r.logger.Warn("LLM target attempts exhausted",
				"session", request.SessionID,
				"provider", target.provider,
				"model", target.model.ID,
				"attempts", attempt,
				"error", out.callErr)
		}
	}
	return targetResult{reason: reason}
}

// exhaust завершает цепочку: отмена, лог исчерпания и финальная ошибка.
func (r *Router) exhaust(ctx context.Context, request Request, cyc cycle) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{Usage: cyc.total}, err
	}
	if len(cyc.failures) == 0 {
		return Response{Usage: cyc.total}, ErrNoProvidersAvailable
	}
	reasons := make([]string, 0, len(cyc.failures))
	for _, failure := range cyc.failures {
		reasons = append(reasons, failure.Error())
	}
	r.logger.Error("LLM chain exhausted",
		"session", request.SessionID,
		"attempts", cyc.attempts,
		"failures", strings.Join(reasons, "; "))
	return Response{Usage: cyc.total}, errors.Join(append([]error{ErrNoProvidersAvailable}, cyc.failures...)...)
}

var _ Client = (*Router)(nil)
