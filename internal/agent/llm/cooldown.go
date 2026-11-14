// cooldown: локдауны по паттернам ошибок из конфига, состояние в памяти процесса.
// Ключ состояния — провайдер, при охвате «model» — пара (провайдер, модель).
package llm

import (
	"regexp"
	"strings"
	"time"
)

// Область локдауна из cooldown_scope конфига провайдера; пустое значение — provider.
const (
	cooldownScopeProvider = "provider"
	cooldownScopeModel    = "model"
)

// cooldownID: ключ состояния локдауна; model пуст при охвате provider.
type cooldownID struct {
	provider string
	model    string
}

type cooldownState struct {
	until   time.Time
	pattern string
	wait    time.Duration
}

func cooldownKey(provider, model, scope string) cooldownID {
	if scope == cooldownScopeModel {
		return cooldownID{provider: provider, model: model}
	}
	return cooldownID{provider: provider}
}

// cooldownFor возвращает ожидание и сработавший паттерн; 0 — паттерн не найден.
func (r *Router) cooldownFor(provider ProviderSpec, callErr error) (time.Duration, string) {
	message := strings.ToLower(callErr.Error())
	for _, pattern := range provider.Patterns {
		compiled, err := regexp.Compile("(?i)" + pattern.Pattern)
		if err != nil || !compiled.MatchString(message) {
			continue
		}
		if pattern.Wait == waitUntilTomorrow {
			now := r.now().UTC()
			tomorrow := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
			return tomorrow.Sub(now), pattern.Pattern
		}
		wait, _ := time.ParseDuration(pattern.Wait)
		return wait, pattern.Pattern
	}
	return 0, ""
}

func (r *Router) isCoolingDown(spec ProviderSpec, model string) bool {
	id := cooldownKey(spec.Name, model, spec.CooldownScope)
	r.mu.RLock()
	state, ok := r.cooldowns[id]
	r.mu.RUnlock()
	if !ok {
		return false
	}
	if r.now().Before(state.until) {
		return true
	}
	r.mu.Lock()
	state, ok = r.cooldowns[id]
	if !ok {
		r.mu.Unlock()
		return false
	}
	if r.now().Before(state.until) {
		r.mu.Unlock()
		return true
	}
	delete(r.cooldowns, id)
	r.mu.Unlock()
	attrs := []any{"provider", id.provider, "pattern", state.pattern, "wait", state.wait}
	if id.model != "" {
		attrs = append(attrs, "model", id.model)
	}
	r.logger.Warn("LLM cooldown released", attrs...)
	return false
}

func (r *Router) setCooldown(id cooldownID, until time.Time, pattern string, wait time.Duration) {
	r.mu.Lock()
	if current, ok := r.cooldowns[id]; !ok || until.After(current.until) {
		r.cooldowns[id] = cooldownState{until: until, pattern: pattern, wait: wait}
	}
	r.mu.Unlock()
}

func (r *Router) CooldownUntil(provider, model string) time.Time {
	scope := ""
	if spec, ok := r.registry.Providers[provider]; ok {
		scope = spec.CooldownScope
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cooldowns[cooldownKey(provider, model, scope)].until
}
