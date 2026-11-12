// cooldown: локдауны провайдеров по паттернам ошибок из конфига, состояние в памяти процесса.
package llm

import (
	"regexp"
	"strings"
	"time"
)

func (r *Router) cooldownFor(provider ProviderSpec, callErr error) time.Duration {
	message := strings.ToLower(callErr.Error())
	for _, pattern := range provider.Patterns {
		compiled, err := regexp.Compile("(?i)" + pattern.Pattern)
		if err != nil || !compiled.MatchString(message) {
			continue
		}
		if pattern.Wait == waitUntilTomorrow {
			now := r.now().UTC()
			tomorrow := time.Date(now.Year(), now.Month(), now.Day()+1, 0, 0, 0, 0, time.UTC)
			return tomorrow.Sub(now)
		}
		wait, _ := time.ParseDuration(pattern.Wait)
		return wait
	}
	return 0
}

func (r *Router) isCoolingDown(provider string) bool {
	r.mu.RLock()
	until := r.cooldowns[provider]
	r.mu.RUnlock()
	return r.now().Before(until)
}

func (r *Router) setCooldown(provider string, until time.Time) {
	r.mu.Lock()
	if current, ok := r.cooldowns[provider]; !ok || until.After(current) {
		r.cooldowns[provider] = until
	}
	r.mu.Unlock()
}

func (r *Router) CooldownUntil(provider string) time.Time {
	r.mu.RLock()
	defer r.mu.RUnlock()
	return r.cooldowns[provider]
}
