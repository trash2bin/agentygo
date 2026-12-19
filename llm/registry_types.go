package llm

import (
	"time"

	"github.com/trash2bin/agentygo/core"
)

type Registry struct {
	Currency  string                  `json:"currency,omitempty"`
	Models    map[string]ModelSpec    `json:"models"`
	Providers map[string]ProviderSpec `json:"providers"`
	Pools     map[string][]string     `json:"pools"`

	modelOrder []string
	rules      map[string][]patternRule
	cacheTTL   map[string]time.Duration
}

func (r Registry) modelForProvider(provider, modelID string) (ModelSpec, bool) {
	model, ok := r.Models[modelID]
	if !ok || model.Provider != provider {
		return ModelSpec{}, false
	}
	return model, true
}

func (r Registry) provider(name string) (ProviderSpec, bool) {
	spec, ok := r.Providers[name]
	return spec, ok
}

type ModelSpec struct {
	ID           string       `json:"id"`
	Provider     string       `json:"provider"`
	Capabilities Capabilities `json:"capabilities"`
	Pricing      Pricing      `json:"pricing"`
	CacheTTL     string       `json:"cache_ttl,omitempty"`
}

type Capabilities struct {
	Streaming      bool                 `json:"streaming"`
	ToolCalling    bool                 `json:"tool_calling"`
	ThinkingLevels []core.ThinkingLevel `json:"thinking_levels"`
	Thinking       ThinkingSpec         `json:"thinking"`
}

// ThinkingSpec объявление thinking-параметра: «уровень → значение», один режим из двух.
type ThinkingSpec struct {
	Budget map[core.ThinkingLevel]int    `json:"budget,omitempty"`
	Effort map[core.ThinkingLevel]string `json:"effort,omitempty"`
}

func (spec ThinkingSpec) empty() bool {
	return len(spec.Budget) == 0 && len(spec.Effort) == 0
}

type Pricing struct {
	InputPerMillion      float64 `json:"input_per_million"`
	OutputPerMillion     float64 `json:"output_per_million"`
	CacheReadPerMillion  float64 `json:"cache_read_per_million"`
	CacheWritePerMillion float64 `json:"cache_write_per_million"`
	ReasoningPerMillion  float64 `json:"reasoning_per_million"`
}

type ProviderSpec struct {
	Name                    string         `json:"name"`
	Retries                 int            `json:"retries"`
	TimeoutMillis           int64          `json:"timeout_ms"`
	RatePerSecond           float64        `json:"rate_per_second,omitempty"`
	Burst                   int            `json:"burst,omitempty"`
	RateWaitMillis          int64          `json:"rate_wait_ms,omitempty"`
	RetryBackoffMillis      int64          `json:"retry_backoff_ms,omitempty"`
	RetryBackoffLimitMillis int64          `json:"retry_backoff_limit_ms,omitempty"`
	SerializeRequests       bool           `json:"serialize_requests,omitempty"`
	CooldownScope           string         `json:"cooldown_scope,omitempty"`
	Patterns                []ErrorPattern `json:"error_patterns"`
}

// RetryBackoff пауза перед первым повтором с учётом умолчания.
func (spec ProviderSpec) RetryBackoff() time.Duration {
	if spec.RetryBackoffMillis <= 0 {
		return defaultRetryBackoff
	}
	return time.Duration(spec.RetryBackoffMillis) * time.Millisecond
}

// RetryBackoffLimit потолок паузы с учётом умолчания.
func (spec ProviderSpec) RetryBackoffLimit() time.Duration {
	if spec.RetryBackoffLimitMillis <= 0 {
		return defaultRetryBackoffLimit
	}
	return time.Duration(spec.RetryBackoffLimitMillis) * time.Millisecond
}

type ErrorPattern struct {
	Pattern string `json:"pattern"`
	Wait    string `json:"wait"`
}

const (
	waitUntilTomorrow = "until_tomorrow"
	defaultCurrency   = "USD"
)
