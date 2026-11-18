package agent

import (
	"errors"
	"fmt"
	"sync"
	"time"

	"market-agent/internal/core"
)

// BudgetResource идёт в причину завершения сессии, поэтому это часть контракта.
type BudgetResource string

const (
	ResourceTurns     BudgetResource = "turns"
	ResourceToolCalls BudgetResource = "tool_calls"
	ResourceCost      BudgetResource = "cost"
	ResourceDuration  BudgetResource = "duration"
)

// BudgetExhausted это контролируемое исчерпание ресурса: сессия финализируется с причиной, а не как сбой.
type BudgetExhausted struct {
	Resource BudgetResource
}

func (e *BudgetExhausted) Error() string {
	switch e.Resource {
	case ResourceCost:
		return "session cost budget exhausted"
	case ResourceDuration:
		return "session duration budget exhausted"
	case ResourceToolCalls:
		return "session tool calls budget exhausted"
	}
	return fmt.Sprintf("session %s budget exhausted", e.Resource)
}

// sessionBudget ведёт расход сессии: списание и проверка ресурсов в одной точке, loop читает только вердикт.
// Счётчики меняет только горутина loop, активное время считается под session.mu.
type sessionBudget struct {
	limit        core.Budget
	turns        int
	toolCalls    int
	usage        core.Usage
	activeMillis int64
	activeSince  time.Time
	// toolCallsDenied: ресурс исчерпан в момент отказа, а не при равенстве счётчика лимиту:
	// израсходованная норма не мешает модели ответить, отказанный вызов терминален.
	toolCallsDenied bool
}

func validateBudget(budget core.Budget) error {
	if budget.MaxTurns < 1 || budget.MaxDurationMillis < 1 || budget.Model == "" {
		return errors.New("resolved budget is incomplete")
	}
	return nil
}

func newSessionBudget(limit core.Budget) sessionBudget {
	return sessionBudget{limit: limit}
}

// budgetFromState продолжает расход из сохранённого состояния, а не начинает его заново.
func budgetFromState(state core.SessionState) sessionBudget {
	return sessionBudget{
		limit:        state.Budget,
		turns:        state.Turns,
		toolCalls:    state.ToolCalls,
		usage:        state.Usage,
		activeMillis: state.ActiveMillis,
	}
}

func (b *sessionBudget) turnLimit() int {
	return b.limit.MaxTurns
}

func (b *sessionBudget) startTurn() int {
	b.turns++
	return b.turns
}

// chargeToolCall: неположительный MaxToolCalls означает «без лимита».
func (b *sessionBudget) chargeToolCall() error {
	if b.limit.MaxToolCalls > 0 && b.toolCalls+1 > b.limit.MaxToolCalls {
		b.toolCallsDenied = true
		return &BudgetExhausted{Resource: ResourceToolCalls}
	}
	b.toolCalls++
	return nil
}

func (b *sessionBudget) addUsage(usage core.Usage) {
	b.usage.InputTokens += usage.InputTokens
	b.usage.OutputTokens += usage.OutputTokens
	b.usage.ReasoningTokens += usage.ReasoningTokens
	b.usage.CacheReadTokens += usage.CacheReadTokens
	b.usage.CacheWriteTokens += usage.CacheWriteTokens
	b.usage.CostUSD += usage.CostUSD
	b.usage.WaitTimeMillis += usage.WaitTimeMillis
	b.usage.ResponseTimeMillis += usage.ResponseTimeMillis
}

// exhausted проверяется в начале каждого турна; неположительные лимиты стоимости и вызовов означают «без лимита».
func (b *sessionBudget) exhausted() error {
	if b.toolCallsDenied {
		return &BudgetExhausted{Resource: ResourceToolCalls}
	}
	if b.limit.MaxCostUSD > 0 && b.usage.CostUSD >= b.limit.MaxCostUSD {
		return &BudgetExhausted{Resource: ResourceCost}
	}
	return b.durationExhausted()
}

// durationExhausted нужна сторожу: он проверяет только время, без стоимости.
func (b *sessionBudget) durationExhausted() error {
	if limit := b.durationLimit(); limit > 0 && b.activeTime() >= limit {
		return &BudgetExhausted{Resource: ResourceDuration}
	}
	return nil
}

func (b *sessionBudget) durationLimit() time.Duration {
	return time.Duration(b.limit.MaxDurationMillis) * time.Millisecond
}

// startActive/stopActive вызываются только под session.mu.
func (b *sessionBudget) startActive() {
	if b.activeSince.IsZero() {
		b.activeSince = time.Now()
	}
}

func (b *sessionBudget) stopActive() {
	if !b.activeSince.IsZero() {
		b.activeMillis += time.Since(b.activeSince).Milliseconds()
		b.activeSince = time.Time{}
	}
}

func (b *sessionBudget) activeTime() time.Duration {
	total := time.Duration(b.activeMillis) * time.Millisecond
	if !b.activeSince.IsZero() {
		total += time.Since(b.activeSince)
	}
	return total
}

// durationExhausted читает бюджет под session.mu, сторож работает в своей горутине.
func (session *runtimeSession) durationExhausted() error {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.budget.durationExhausted()
}

// budgetGuard отменяет сессию по активному времени, не дожидаясь границы турна.
// Работает только пока loop активен, парковка его снимает.
type budgetGuard struct {
	stop chan struct{}
	once sync.Once
}

func (g *budgetGuard) Stop() {
	if g == nil {
		return
	}
	g.once.Do(func() { close(g.stop) })
}

func budgetWatchInterval(limit time.Duration) time.Duration {
	interval := limit / 10
	if interval < 10*time.Millisecond {
		interval = 10 * time.Millisecond
	}
	if interval > time.Second {
		interval = time.Second
	}
	return interval
}

func (s *Service) startBudgetGuard(session *runtimeSession) {
	session.mu.Lock()
	limit := session.budget.durationLimit()
	guard := &budgetGuard{stop: make(chan struct{})}
	if limit > 0 {
		session.guard = guard
	}
	session.mu.Unlock()
	if limit <= 0 {
		return
	}
	go s.watchBudget(session, guard, limit)
}

func (s *Service) watchBudget(session *runtimeSession, guard *budgetGuard, limit time.Duration) {
	ticker := time.NewTicker(budgetWatchInterval(limit))
	defer ticker.Stop()
	for {
		select {
		case <-guard.stop:
			return
		case <-session.ctx.Done():
			return
		case <-ticker.C:
			if err := session.durationExhausted(); err != nil {
				// парковка снимает сторож под session.mu: снятый сторож не отменяет контекст,
				// иначе пауза публикуется с отменённым контекстом
				if !session.guardHeld(guard) {
					return
				}
				s.deps.Logger.Warn("session duration budget exhausted", "session_id", session.id)
				session.cancel(err)
				return
			}
		}
	}
}

func (session *runtimeSession) guardHeld(guard *budgetGuard) bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.guard == guard
}

func (session *runtimeSession) stopGuard() {
	session.mu.Lock()
	guard := session.guard
	session.guard = nil
	session.mu.Unlock()
	guard.Stop()
}
