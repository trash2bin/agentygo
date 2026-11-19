package llm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"regexp"
	"slices"
	"strings"
	"time"

	"market-agent/internal/core"
)

type Registry struct {
	Models    map[string]ModelSpec    `json:"models"`
	Providers map[string]ProviderSpec `json:"providers"`

	// modelOrder/providerOrder: порядок объявления в конфиге; пусты для реестров, собранных в коде
	modelOrder    []string
	providerOrder []string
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

// waitUntilTomorrow — значение ErrorPattern.Wait: локдаун до следующей полуночи UTC.
const waitUntilTomorrow = "until_tomorrow"

func LoadRegistry(path string) (Registry, error) {
	file, err := os.Open(path)
	if err != nil {
		return Registry{}, err
	}
	defer func() { _ = file.Close() }()
	return DecodeRegistry(file)
}

func DecodeRegistry(reader io.Reader) (Registry, error) {
	data, err := io.ReadAll(reader)
	if err != nil {
		return Registry{}, err
	}
	decoder := json.NewDecoder(bytes.NewReader(data))
	decoder.DisallowUnknownFields()
	var registry Registry
	if err := decoder.Decode(&registry); err != nil {
		return Registry{}, fmt.Errorf("decode model registry: %w", err)
	}
	if err := decoder.Decode(new(any)); !errors.Is(err, io.EOF) {
		if err == nil {
			return Registry{}, errors.New("decode model registry: multiple JSON values")
		}
		return Registry{}, fmt.Errorf("decode model registry: %w", err)
	}
	if registry.modelOrder, err = declaredIDs(data, "models"); err != nil {
		return Registry{}, fmt.Errorf("decode model registry: %w", err)
	}
	if registry.providerOrder, err = declaredIDs(data, "providers"); err != nil {
		return Registry{}, fmt.Errorf("decode model registry: %w", err)
	}
	if err := registry.Validate(); err != nil {
		return Registry{}, err
	}
	return registry, nil
}

// declaredIDs walks the raw JSON to keep section keys in declaration order (maps lose it).
func declaredIDs(data []byte, section string) ([]string, error) {
	dec := json.NewDecoder(bytes.NewReader(data))
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("registry JSON must be an object")
	}
	for dec.More() {
		key, err := dec.Token()
		if err != nil {
			return nil, err
		}
		if key == section {
			return objectKeys(dec)
		}
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	return nil, nil
}

func objectKeys(dec *json.Decoder) ([]string, error) {
	tok, err := dec.Token()
	if err != nil || tok != json.Delim('{') {
		return nil, errors.New("registry section must be an object")
	}
	var keys []string
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return nil, err
		}
		key, ok := tok.(string)
		if !ok {
			return nil, errors.New("registry key must be a string")
		}
		keys = append(keys, key)
		var skip json.RawMessage
		if err := dec.Decode(&skip); err != nil {
			return nil, err
		}
	}
	if _, err := dec.Token(); err != nil {
		return nil, err
	}
	return keys, nil
}

func (r Registry) Validate() error {
	if len(r.Models) == 0 || len(r.Providers) == 0 {
		return errors.New("model registry must define models and providers")
	}
	for id, model := range r.Models {
		if id == "" || model.ID != id || model.Provider == "" {
			return fmt.Errorf("model %q must have matching id and provider", id)
		}
		if _, ok := r.Providers[model.Provider]; !ok {
			return fmt.Errorf("model %q references unknown provider %q", id, model.Provider)
		}
		if !model.Capabilities.Streaming {
			return fmt.Errorf("model %q must support streaming", id)
		}
		if err := validatePrices(model.Pricing); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
		if err := validateThinking(model.Capabilities); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
		if err := validateCacheTTL(model.CacheTTL); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
	}
	for name, provider := range r.Providers {
		if name == "" || provider.Name != name || provider.Pool != "free" && provider.Pool != "paid" {
			return fmt.Errorf("provider %q must have matching name and a valid pool", name)
		}
		if provider.Retries < 1 || provider.TimeoutMillis < 1 || provider.RatePerSecond < 0 ||
			provider.Burst < 0 || provider.RateWaitMillis < 0 ||
			provider.RetryBackoffMillis < 0 || provider.RetryBackoffLimitMillis < 0 {
			return fmt.Errorf("provider %q must define positive retries and timeout", name)
		}
		if provider.RetryBackoffMillis > 0 && provider.RetryBackoffLimitMillis > 0 &&
			provider.RetryBackoffLimitMillis < provider.RetryBackoffMillis {
			return fmt.Errorf("provider %q retry backoff limit is shorter than its base", name)
		}
		if provider.CooldownScope != "" && provider.CooldownScope != cooldownScopeProvider && provider.CooldownScope != cooldownScopeModel {
			return fmt.Errorf("provider %q has invalid cooldown_scope %q", name, provider.CooldownScope)
		}
		for i, pattern := range provider.Patterns {
			if strings.TrimSpace(pattern.Pattern) == "" {
				return fmt.Errorf("provider %q error pattern %d is empty", name, i)
			}
			if _, err := regexp.Compile(pattern.Pattern); err != nil {
				return fmt.Errorf("provider %q error pattern %d is invalid: %w", name, i, err)
			}
			if pattern.Wait != waitUntilTomorrow {
				wait, err := time.ParseDuration(pattern.Wait)
				if err != nil {
					return fmt.Errorf("provider %q error pattern %d has invalid wait: %w", name, i, err)
				}
				if wait <= 0 {
					return fmt.Errorf("provider %q error pattern %d wait must be positive, got %q", name, i, pattern.Wait)
				}
			}
		}
	}
	return nil
}

func validateCacheTTL(value string) error {
	if value == "" {
		return nil
	}
	ttl, err := time.ParseDuration(value)
	if err != nil {
		return fmt.Errorf("cache_ttl: %w", err)
	}
	if ttl <= 0 {
		return fmt.Errorf("cache_ttl must be positive, got %q", value)
	}
	return nil
}

// разбирает объявленные сроки prefix cache один раз на старте: на
// планировании нужен только поиск по модели, ошибок разбора там быть не может.
func (r Registry) cacheTTLs() (map[string]time.Duration, error) {
	ttls := make(map[string]time.Duration, len(r.Models))
	for id, model := range r.Models {
		if model.CacheTTL == "" {
			continue
		}
		ttl, err := time.ParseDuration(model.CacheTTL)
		if err != nil {
			return nil, fmt.Errorf("model %q: cache_ttl: %w", id, err)
		}
		ttls[id] = ttl
	}
	return ttls, nil
}

func validateThinking(capabilities Capabilities) error {
	levels := capabilities.ThinkingLevels
	for _, level := range levels {
		if !knownThinkingLevel(level) {
			return fmt.Errorf("invalid thinking level %q", level)
		}
	}
	thinking := capabilities.Thinking
	if len(thinking.Budget) > 0 && len(thinking.Effort) > 0 {
		return errors.New("declares both thinking budget and effort")
	}
	switch {
	case len(levels) == 0 && !thinking.empty():
		return errors.New("declares thinking parameters without thinking levels")
	case len(levels) > 0 && thinking.empty():
		return errors.New("declares thinking levels without a thinking parameter")
	}
	for level, budget := range thinking.Budget {
		if !knownThinkingLevel(level) {
			return fmt.Errorf("thinking budget has invalid level %q", level)
		}
		if !slices.Contains(levels, level) {
			return fmt.Errorf("thinking budget declares level %q absent from thinking_levels", level)
		}
		if budget <= 0 {
			return fmt.Errorf("thinking budget for level %q must be positive, got %d", level, budget)
		}
	}
	for level, effort := range thinking.Effort {
		if !knownThinkingLevel(level) {
			return fmt.Errorf("thinking effort has invalid level %q", level)
		}
		if !slices.Contains(levels, level) {
			return fmt.Errorf("thinking effort declares level %q absent from thinking_levels", level)
		}
		if strings.TrimSpace(effort) == "" {
			return fmt.Errorf("thinking effort for level %q is empty", level)
		}
	}
	for _, level := range levels {
		if _, ok := thinking.Budget[level]; ok {
			continue
		}
		if _, ok := thinking.Effort[level]; !ok {
			return fmt.Errorf("thinking parameter misses declared level %q", level)
		}
	}
	return nil
}

func knownThinkingLevel(level core.ThinkingLevel) bool {
	return slices.Contains([]core.ThinkingLevel{
		core.ThinkingMinimal, core.ThinkingLow, core.ThinkingMedium, core.ThinkingHigh, core.ThinkingMax,
	}, level)
}

func validatePrices(pricing Pricing) error {
	values := []float64{
		pricing.InputPerMillion, pricing.OutputPerMillion, pricing.CacheReadPerMillion,
		pricing.CacheWritePerMillion, pricing.ReasoningPerMillion,
	}
	for _, value := range values {
		if value < 0 {
			return errors.New("prices cannot be negative")
		}
	}
	return nil
}

// ProviderChain строит цепочку пула в порядке объявления провайдеров: free —
// бесплатные, затем платные; paid — только платные. Реестры, собранные в коде,
// обходятся по имени провайдера.
func (r Registry) ProviderChain(pool string) ([]string, error) {
	if pool != "free" && pool != "paid" {
		return nil, fmt.Errorf("provider pool %q is not free or paid", pool)
	}
	chain := make([]string, 0, len(r.Providers))
	pools := []string{pool}
	if pool == "free" {
		pools = append(pools, "paid")
	}
	for _, poolName := range pools {
		for _, name := range r.providerNames() {
			if provider, ok := r.Providers[name]; ok && provider.Pool == poolName {
				chain = append(chain, name)
			}
		}
	}
	return chain, nil
}

func (r Registry) providerNames() []string {
	if len(r.providerOrder) > 0 {
		return r.providerOrder
	}
	names := make([]string, 0, len(r.Providers))
	for name := range r.Providers {
		names = append(names, name)
	}
	slices.Sort(names)
	return names
}
