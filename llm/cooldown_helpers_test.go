package llm

import "time"

// cooldownUntil когда истекает локдаун цели; zero — локдауна нет. Нужен только
// тестам: продакшн-код спрашивает isCoolingDown.
func (r *Router) cooldownUntil(provider, model string) time.Time {
	scope := ""
	if spec, ok := r.registry.provider(provider); ok {
		scope = spec.CooldownScope
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cooldowns[cooldownKey(provider, model, scope)].until
}
