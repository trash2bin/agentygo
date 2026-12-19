package llm

import (
	"fmt"
	"regexp"
	"time"
)

type patternRule struct {
	source        string
	re            *regexp.Regexp
	wait          time.Duration
	untilTomorrow bool
}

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

func (r *Registry) derive() error {
	if r.Currency == "" {
		r.Currency = defaultCurrency
	}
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

func (r Registry) patternRules(provider string) []patternRule {
	return r.rules[provider]
}
