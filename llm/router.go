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

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

// причины переключения цели: попадают в лог LLM target switch.
const (
	cooldownReason          = "cooldown"
	attemptsExhaustedReason = "attempts_exhausted"
)

var (
	ErrNoProvidersAvailable = errors.New("no providers available")
	// ErrRateLimited все цели пропущены гейтом лимита: маршрут цел, вызов
	// повторяем после паузы, и фронту это разные действия.
	ErrRateLimited = errors.New("providers are rate limited")
)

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
	return newRouter(registry, clients, usage, metrics, logger, time.Now)
}

// newRouter единственный конструктор: время задаётся здесь и дальше не меняется.
func newRouter(
	registry Registry,
	clients map[string]Client,
	usage store.UsageSink,
	metrics meter.Meter,
	logger *slog.Logger,
	now func() time.Time,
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
	if err := registry.derive(); err != nil {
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
		cacheTTL:  registry.cacheTTL,
		now:       now,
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
	// rateLimited цели, пропущенные гейтом лимита: только по ним считается
	// ожидание, когда роутить больше некуда.
	rateLimited []planTarget
}

// chainResult — итог одного прохода по цепочке: ответ, терминальная ошибка
// (выход из цепочки) или исчерпание без ответа.
type chainResult struct {
	response Response
	terminal error
	ok       bool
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
	res := r.runChain(ctx, request, targets, emit, &cyc)
	if res.ok || res.terminal != nil {
		return res.response, res.terminal
	}
	if !r.awaitRateToken(ctx, request, cyc) {
		return r.exhaust(ctx, request, cyc)
	}
	// повтор считается с чистого листа: попытка после паузы — обычная, а не
	// продолжение пропусков
	retry := cycle{}
	res = r.runChain(ctx, request, targets, emit, &retry)
	if res.ok || res.terminal != nil {
		return res.response, res.terminal
	}
	return r.exhaust(ctx, request, retry)
}

// runChain один проход по цепочке целей.
func (r *Router) runChain(
	ctx context.Context, request Request, targets []planTarget, emit func(StreamEvent) error, cyc *cycle,
) chainResult {
	for i, target := range targets {
		res := r.tryTarget(ctx, request, target, emit, cyc)
		if res.terminal != nil {
			return chainResult{response: Response{Usage: cyc.total}, terminal: res.terminal}
		}
		if res.ok {
			return chainResult{response: res.response, ok: true}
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
	return chainResult{}
}

// retryDelay пауза перед повтором попытки: удвоение от базы цели до её потолка.
func retryDelay(spec ProviderSpec, attempt int) time.Duration {
	base, limit := spec.RetryBackoff(), spec.RetryBackoffLimit()
	delay := base
	for counted := 1; counted < attempt && delay < limit; counted++ {
		delay *= 2
	}
	return min(delay, limit)
}

// retryPause пауза перед повтором: объявленная конфигом база с удвоением, но
// не короче срока, который провайдер назвал в ответе, — раньше него повтор
// бессмыслен.
func retryPause(spec ProviderSpec, attempt int, stated time.Duration) time.Duration {
	return max(retryDelay(spec, attempt), stated)
}

// awaitRateToken ждёт ближайший токен гейта, когда все цели пропущены лимитом
// и ни одна не попробована: роутить некуда, и пропуск равнозначен потере турна.
// Ожидание одно на вызов и только в пределах объявленного у провайдера предела.
func (r *Router) awaitRateToken(ctx context.Context, request Request, cyc cycle) bool {
	if cyc.attempts > 0 || len(cyc.rateLimited) == 0 {
		return false
	}
	wait, ok := r.nearestToken(cyc.rateLimited)
	if !ok {
		return false
	}
	r.logger.Warn("LLM waits for the rate limit window",
		"session", request.SessionID,
		"wait", wait.String(),
		"reasons", len(cyc.failures))
	return pause(ctx, wait) == nil
}

// nearestToken сколько ждать до ближайшего токена среди пропущенных целей;
// false — ни одна цель не объявила предел, покрывающий ожидание.
func (r *Router) nearestToken(targets []planTarget) (time.Duration, bool) {
	best, found := time.Duration(0), false
	for _, target := range targets {
		bound := time.Duration(target.spec.RateWaitMillis) * time.Millisecond
		limiter := r.waits[target.provider]
		if bound <= 0 || limiter == nil {
			continue
		}
		wait := tokenWait(limiter)
		if wait > bound {
			continue
		}
		if !found || wait < best {
			best, found = wait, true
		}
	}
	return best, found
}

// tokenWait остаток до следующего токена без списания: резервация заняла бы
// токен, который гейт потом снова попытается взять через Allow. Запас сверх
// расчёта нужен, чтобы округление вниз не дало промах на границе окна.
func tokenWait(limiter *rate.Limiter) time.Duration {
	tokens := limiter.Tokens()
	if tokens >= 1 {
		return rateTokenMargin
	}
	perSecond := float64(limiter.Limit())
	if perSecond <= 0 {
		return rateTokenMargin
	}
	missing := (1 - tokens) / perSecond * float64(time.Second)
	return time.Duration(missing) + rateTokenMargin
}

// tryTarget обслуживает одну цель: пропуск при активном локдауне или цикл
// ретраев. Накопленное (usage, failures, попытки) пишется в cyc.
func (r *Router) tryTarget(ctx context.Context, request Request, target planTarget, emit func(StreamEvent) error, cyc *cycle) targetResult {
	if r.isCoolingDown(target.spec, target.model.ID) {
		detail := fmt.Errorf("provider %q model %q is in cooldown", target.provider, target.model.ID)
		return r.skipped(request, target, cyc, attemptPolicies[classSkipCooldown], detail)
	}
	for attempt := 1; attempt <= target.spec.Retries; attempt++ {
		out := r.callProvider(ctx, target, request, emit)
		policy := policyFor(out.verdict.class)
		switch policy.action {
		case actionTerminal:
			return targetResult{terminal: out.canceledErr}
		case actionSkip:
			return r.skipped(request, target, cyc, policy, policy.skipErr)
		}
		cyc.attempts++
		usage, appendErr := r.recordAttempt(ctx, request, target, attempt, cyc.attempts, out)
		if appendErr != nil {
			return targetResult{terminal: fmt.Errorf("record LLM usage: %w", appendErr)}
		}
		cyc.total = addAttemptUsage(cyc.total, usage)
		if policy.action == actionSuccess {
			r.setAffinity(request.ConversationID, request.SessionID, target)
			out.response.Usage = cyc.total
			return targetResult{response: out.response, ok: true}
		}
		cyc.failures = append(cyc.failures, fmt.Errorf("%s attempt %d: %w", target.provider, attempt, out.callErr))
		if policy.action == actionNextTarget {
			return targetResult{reason: cooldownReason}
		}
		if ctx.Err() != nil {
			return targetResult{terminal: ctx.Err()}
		}
		if attempt == target.spec.Retries {
			r.logger.Warn("LLM target attempts exhausted",
				"session", request.SessionID,
				"provider", target.provider,
				"model", target.model.ID,
				"attempts", attempt,
				"error", out.callErr)
			return targetResult{reason: attemptsExhaustedReason}
		}
		r.meter.AddLabels(metricRetries, 1, targetLabels(target.provider, target.model.ID, eventRetry)...)
		if err := pause(ctx, retryPause(target.spec, attempt, out.verdict.wait)); err != nil {
			return targetResult{terminal: err}
		}
	}
	return targetResult{reason: attemptsExhaustedReason}
}

// skipped отмечает пропуск цели: событие, накопленная ошибка (detail) и, для
// пропуска гейтом лимита, кандидат на ожидание токена.
func (r *Router) skipped(
	request Request, target planTarget, cyc *cycle, policy attemptPolicy, detail error,
) targetResult {
	r.recordSkip(request.SessionID, target, policy.skipEvent)
	cyc.failures = append(cyc.failures, fmt.Errorf("%s %s: %w", target.provider, target.model.ID, detail))
	if policy.skipEvent == eventSkipRateLimit {
		cyc.rateLimited = append(cyc.rateLimited, target)
	}
	return targetResult{reason: policy.skipEvent}
}

// exhaust завершает цепочку: отмена, лог исчерпания и финальная ошибка.
func (r *Router) exhaust(ctx context.Context, request Request, cyc cycle) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{Usage: cyc.total}, err
	}
	if len(cyc.failures) == 0 {
		return Response{Usage: cyc.total}, ErrNoProvidersAvailable
	}
	base := ErrNoProvidersAvailable
	if cyc.attempts == 0 && len(cyc.rateLimited) > 0 {
		base = ErrRateLimited
	}
	reasons := make([]string, 0, len(cyc.failures))
	for _, failure := range cyc.failures {
		reasons = append(reasons, failure.Error())
	}
	r.logger.Error("LLM chain exhausted",
		"session", request.SessionID,
		"attempts", cyc.attempts,
		"failures", strings.Join(reasons, "; "))
	return Response{Usage: cyc.total}, errors.Join(append([]error{base}, cyc.failures...)...)
}

var _ Client = (*Router)(nil)
