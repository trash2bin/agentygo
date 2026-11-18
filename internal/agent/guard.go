package agent

import (
	"errors"
	"fmt"
	"log/slog"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"

	"market-agent/internal/meter"
)

var (
	ErrInputTooLarge   = errors.New("message exceeds the configured size limit")
	ErrPromptInjection = errors.New("message matches a prompt-injection pattern")
)

// InputGuard политика входа, обязательная зависимость ядра. Политики нет —
// подставляется NilGuard явно: отсутствие входа в зависимостях остаётся ошибкой
// конфигурации, а не тихо отключённой защитой.
type InputGuard interface {
	Validate(string) error
}

// NilGuard ничего не проверяет: политика входа отключена осознанно.
type NilGuard struct{}

func (NilGuard) Validate(string) error { return nil }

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

func NewPatternGuard(config GuardConfig, logger *slog.Logger, metrics meter.Meter) (*PatternGuard, error) {
	if metrics == nil {
		metrics = meter.Noop{}
	}
	if config.MaxRunes < 1 {
		return nil, errors.New("guard max_runes must be positive")
	}
	guard := &PatternGuard{maxRunes: config.MaxRunes, logger: logger, meter: metrics}
	for _, pattern := range config.InjectionPatterns {
		compiled, err := regexp.Compile("(?i)" + normalizeForMatch(pattern))
		if err != nil {
			return nil, fmt.Errorf("compile injection pattern %q: %w", pattern, err)
		}
		guard.patterns = append(guard.patterns, compiled)
	}
	return guard, nil
}

func (g *PatternGuard) Validate(input string) error {
	if utf8.RuneCountInString(input) > g.maxRunes {
		g.meter.AddLabels("user_input_rejected_too_large", 1, meter.Label{Key: "reason", Value: "too_large"})
		if g.logger != nil {
			g.logger.Warn("user input rejected", "reason", "too_large")
		}
		return ErrInputTooLarge
	}
	normalized := normalizeForMatch(input)
	for _, pattern := range g.patterns {
		if pattern.MatchString(normalized) {
			g.meter.AddLabels("user_input_rejected_injection", 1, meter.Label{Key: "reason", Value: "prompt_injection"})
			if g.logger != nil {
				g.logger.Warn("user input rejected", "reason", "prompt_injection")
			}
			return ErrPromptInjection
		}
	}
	return nil
}

// normalizeForMatch makes input and patterns comparable: lowercase, single
// spaces, no unicode format characters (zero-width spaces, BOM, soft hyphens).
func normalizeForMatch(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	pendingSpace := false
	for _, r := range strings.ToLower(s) {
		switch {
		case unicode.Is(unicode.Cf, r):
			continue
		case unicode.IsSpace(r):
			pendingSpace = true
		default:
			if pendingSpace && b.Len() > 0 {
				b.WriteByte(' ')
			}
			pendingSpace = false
			b.WriteRune(r)
		}
	}
	return b.String()
}

var _ InputGuard = (*PatternGuard)(nil)
