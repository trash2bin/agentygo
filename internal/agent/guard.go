package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"unicode/utf8"

	"market-agent/internal/meter"
)

var (
	ErrInputTooLarge   = errors.New("message exceeds the configured size limit")
	ErrPromptInjection = errors.New("message matches a prompt-injection pattern")
)

type InputGuard interface {
	Validate(string) error
}

type GuardConfig struct {
	MaxRunes          int      `json:"max_runes"`
	InjectionPatterns []string `json:"injection_patterns"`
}

type PatternGuard struct {
	maxRunes int
	patterns []*regexp.Regexp
	logger   *slog.Logger
	meter    meter.Meter
}

func NewPatternGuard(config GuardConfig, logger *slog.Logger, metrics ...meter.Meter) (*PatternGuard, error) {
	if config.MaxRunes < 1 {
		return nil, errors.New("guard max_runes must be positive")
	}
	guard := &PatternGuard{maxRunes: config.MaxRunes, logger: logger, meter: meter.Noop{}}
	if len(metrics) > 0 && metrics[0] != nil {
		guard.meter = metrics[0]
	}
	for _, pattern := range config.InjectionPatterns {
		compiled, err := regexp.Compile("(?i)" + pattern)
		if err != nil {
			return nil, fmt.Errorf("compile injection pattern %q: %w", pattern, err)
		}
		guard.patterns = append(guard.patterns, compiled)
	}
	return guard, nil
}

func (g *PatternGuard) Validate(input string) error {
	if utf8.RuneCountInString(input) > g.maxRunes {
		g.meter.Add("user_input_rejected_too_large", 1)
		if g.logger != nil {
			g.logger.Warn("user input rejected", "reason", "too_large")
		}
		return ErrInputTooLarge
	}
	for _, pattern := range g.patterns {
		if pattern.MatchString(input) {
			g.meter.Add("user_input_rejected_injection", 1)
			if g.logger != nil {
				g.logger.Warn("user input rejected", "reason", "prompt_injection")
			}
			return ErrPromptInjection
		}
	}
	return nil
}

var _ InputGuard = (*PatternGuard)(nil)
