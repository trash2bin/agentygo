// registry_derived: производные значения реестра: разобранные ожидания, скомпилированные
// паттерны и сроки prefix cache. Считаются один раз, рантайм читает только их.
package llm

import (
	"fmt"
	"regexp"
	"time"
)

// patternRule: паттерн ошибки провайдера в готовом к употреблению виде.
type patternRule struct {
	source        string
	re            *regexp.Regexp
	wait          time.Duration
	untilTomorrow bool
}

// compilePattern разбирает объявление паттерна: регулярка и срок. Единственное
// место этого разбора — его зовут Validate (проверка) и derive (хранение).
func compilePattern(provider string, index int, pattern ErrorPattern) (patternRule, error) {
	compiled, err := regexp.Compile("(?i)" + pattern.Pattern)
	if err != nil {
		return patternRule{}, fmt.Errorf("provider %q error pattern %d is invalid: %w", provider, index, err)
	}
	rule := patternRule{source: pattern.Pattern, re: compiled, untilTomorrow: pattern.Wait == waitUntilTomorrow}
	if rule.untilTomorrow {
		return rule, nil
	}
	wait, err := time.ParseDuration(pattern.Wait)
	if err != nil {
		return patternRule{}, fmt.Errorf("provider %q error pattern %d has invalid wait: %w", provider, index, err)
	}
	if wait <= 0 {
		return patternRule{}, fmt.Errorf("provider %q error pattern %d wait must be positive, got %q",
			provider, index, pattern.Wait)
	}
	rule.wait = wait
	return rule, nil
}

// derive разбирает производные значения реестра; ошибки те же, что у Validate,
// но нужны и для реестров, собранных в коде.
func (r *Registry) derive() error {
	rules := make(map[string][]patternRule, len(r.Providers))
	for name, spec := range r.Providers {
		for index, pattern := range spec.Patterns {
			rule, err := compilePattern(name, index, pattern)
			if err != nil {
				return err
			}
			rules[name] = append(rules[name], rule)
		}
	}
	ttls, err := r.cacheTTLs()
	if err != nil {
		return err
	}
	r.rules, r.cacheTTL = rules, ttls
	return nil
}

// patternRules паттерны провайдера; nil — провайдер не объявлял ни одного.
func (r Registry) patternRules(provider string) []patternRule {
	return r.rules[provider]
}
