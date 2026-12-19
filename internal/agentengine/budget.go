package agentengine

import (
	"errors"
	"sync"
	"time"

	"github.com/trash2bin/agentygo/core"
)

type sessionBudget struct {
	mu              sync.Mutex
	limit           core.Budget
	turns           int
	toolCalls       int
	usage           core.Usage
	activeMillis    int64
	activeSince     time.Time
	toolCallsDenied bool
}

func validateBudget(budget core.Budget) error {
	if budget.MaxTurns < 1 || budget.MaxDurationMillis < 1 || budget.Model == "" || budget.Pool == "" {
		return errors.New("resolved budget is incomplete")
	}
	return nil
}

func newSessionBudget(limit core.Budget) *sessionBudget {
	return &sessionBudget{limit: limit}
}

func budgetFromState(state core.SessionState) *sessionBudget {
	return &sessionBudget{
		limit:        state.Budget,
		turns:        state.Turns,
		toolCalls:    state.ToolCalls,
		usage:        state.Usage,
		activeMillis: state.ActiveMillis,
	}
}

// Счётчики пишет loop, а спрашивает фронт, поэтому читаются под локом бюджета.
func (b *sessionBudget) snapshot() (turns, toolCalls int, usage core.Usage, activeMillis int64) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.turns, b.toolCalls, b.usage, b.activeTimeLocked().Milliseconds()
}

func (b *sessionBudget) turnLimit() int {
	return b.limit.MaxTurns
}

func (b *sessionBudget) startTurn() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.turns++
	return b.turns
}

func (b *sessionBudget) chargeToolCall() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.limit.MaxToolCalls > 0 && b.toolCalls+1 > b.limit.MaxToolCalls {
		b.toolCallsDenied = true
		return &BudgetExhausted{Resource: ResourceToolCalls}
	}
	b.toolCalls++
	return nil
}

func (b *sessionBudget) addUsage(usage core.Usage) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.usage.InputTokens += usage.InputTokens
	b.usage.OutputTokens += usage.OutputTokens
	b.usage.ReasoningTokens += usage.ReasoningTokens
	b.usage.CacheReadTokens += usage.CacheReadTokens
	b.usage.CacheWriteTokens += usage.CacheWriteTokens
	b.usage.CostUSD += usage.CostUSD
	if usage.Currency != "" {
		b.usage.Currency = usage.Currency
	}
	b.usage.WaitTimeMillis += usage.WaitTimeMillis
	b.usage.ResponseTimeMillis += usage.ResponseTimeMillis
}

func (b *sessionBudget) exhausted() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.toolCallsDenied {
		return &BudgetExhausted{Resource: ResourceToolCalls}
	}
	if b.limit.MaxCostUSD > 0 && b.usage.CostUSD >= b.limit.MaxCostUSD {
		return &BudgetExhausted{Resource: ResourceCost}
	}
	return b.durationExhaustedLocked()
}

func (b *sessionBudget) durationExhausted() error {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.durationExhaustedLocked()
}

func (b *sessionBudget) durationExhaustedLocked() error {
	if limit := b.durationLimit(); limit > 0 && b.activeTimeLocked() >= limit {
		return &BudgetExhausted{Resource: ResourceDuration}
	}
	return nil
}

func (b *sessionBudget) durationLimit() time.Duration {
	return time.Duration(b.limit.MaxDurationMillis) * time.Millisecond
}

func (b *sessionBudget) startActive() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.activeSince.IsZero() {
		b.activeSince = time.Now()
	}
}

func (b *sessionBudget) stopActive() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if !b.activeSince.IsZero() {
		b.activeMillis += time.Since(b.activeSince).Milliseconds()
		b.activeSince = time.Time{}
	}
}

func (b *sessionBudget) activeTime() time.Duration {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.activeTimeLocked()
}

func (b *sessionBudget) activeTimeLocked() time.Duration {
	total := time.Duration(b.activeMillis) * time.Millisecond
	if !b.activeSince.IsZero() {
		total += time.Since(b.activeSince)
	}
	return total
}

func (session *runtimeSession) durationExhausted() error {
	session.mu.Lock()
	budget := session.budget
	session.mu.Unlock()
	return budget.durationExhausted()
}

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

func (s *Engine) startBudgetGuard(session *runtimeSession) {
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

func (s *Engine) watchBudget(session *runtimeSession, guard *budgetGuard, limit time.Duration) {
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
