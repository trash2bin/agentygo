package llm

import "time"

func (r *Router) cooldownUntil(provider, model string) time.Time {
	scope := ""
	if spec, ok := r.registry.provider(provider); ok {
		scope = spec.CooldownScope
	}
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cooldowns[cooldownKey(provider, model, scope)].until
}
