package llm

import (
	"time"

	"github.com/trash2bin/agentygo/core"
)

type Registry struct {
	Models    map[string]ModelSpec    `json:"models"`
	Providers map[string]ProviderSpec `json:"providers"`

	// modelOrder/providerOrder: порядок объявления в конфиге; пусты для реестров, собранных в коде
	modelOrder    []string
	providerOrder []string
	// rules/cacheTTL: производные значения, заполняются derive() при декодировании
	// или при сборке роутера; рантайм разбор не повторяет.
	rules    map[string][]patternRule
	cacheTTL map[string]time.Duration
}

// единственная точка решения «провайдер обслуживает модель»:
// принадлежность объявлена самой моделью, а не порядком в цепочке пула.
func (r Registry) modelForProvider(provider, modelID string) (ModelSpec, bool) {
	model, ok := r.Models[modelID]
	if !ok || model.Provider != provider {
		return ModelSpec{}, false
	}
	return model, true
}

// provider спецификация провайдера по имени: единственная точка чтения Providers.
func (r Registry) provider(name string) (ProviderSpec, bool) {
	spec, ok := r.Providers[name]
	return spec, ok
}

type ModelSpec struct {
	ID           string       `json:"id"`
	Provider     string       `json:"provider"`
	Capabilities Capabilities `json:"capabilities"`
	Pricing      Pricing      `json:"pricing"`
	// CacheTTL: сколько провайдер держит prefix cache модели; предел
	// межрепличного прилипания. Пусто — держится только внутри прогона.
	CacheTTL string `json:"cache_ttl,omitempty"`
}

type Capabilities struct {
	Streaming      bool                 `json:"streaming"`
	ToolCalling    bool                 `json:"tool_calling"`
	ThinkingLevels []core.ThinkingLevel `json:"thinking_levels"`
	Thinking       ThinkingSpec         `json:"thinking"`
}

// объявление thinking-параметра модели: «уровень → значение», ровно один режим из двух.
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
	Name          string  `json:"name"`
	Pool          string  `json:"pool"`
	Retries       int     `json:"retries"`
	TimeoutMillis int64   `json:"timeout_ms"`
	RatePerSecond float64 `json:"rate_per_second,omitempty"`
	Burst         int     `json:"burst,omitempty"`
	// RateWaitMillis предел ожидания токена, когда все цели цепочки пропущены гейтом и роутить больше некуда; 0 — не ждать.
	RateWaitMillis int64 `json:"rate_wait_ms,omitempty"`
	// RetryBackoffMillis пауза перед первым повтором; 0 — значение по умолчанию.
	RetryBackoffMillis int64 `json:"retry_backoff_ms,omitempty"`
	// RetryBackoffLimitMillis потолок паузы между повторами; 0 — значение по умолчанию.
	RetryBackoffLimitMillis int64          `json:"retry_backoff_limit_ms,omitempty"`
	SerializeRequests       bool           `json:"serialize_requests,omitempty"`
	CooldownScope           string         `json:"cooldown_scope,omitempty"`
	Patterns                []ErrorPattern `json:"error_patterns"`
}

// пауза перед первым повтором с учётом умолчания.
func (spec ProviderSpec) RetryBackoff() time.Duration {
	if spec.RetryBackoffMillis <= 0 {
		return defaultRetryBackoff
	}
	return time.Duration(spec.RetryBackoffMillis) * time.Millisecond
}

// потолок паузы с учётом умолчания.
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

// значение ErrorPattern.Wait: локдаун до следующей полуночи UTC.
const waitUntilTomorrow = "until_tomorrow"
