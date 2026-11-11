package llm

import (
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
	Models         map[string]ModelSpec    `json:"models"`
	Providers      map[string]ProviderSpec `json:"providers"`
	ProviderChains map[string][]string     `json:"provider_chains"`
}

type ModelSpec struct {
	ID           string       `json:"id"`
	Provider     string       `json:"provider"`
	Pool         string       `json:"pool"`
	Capabilities Capabilities `json:"capabilities"`
	Pricing      Pricing      `json:"pricing"`
}

type Capabilities struct {
	Streaming      bool                 `json:"streaming"`
	ToolCalling    bool                 `json:"tool_calling"`
	ThinkingLevels []core.ThinkingLevel `json:"thinking_levels"`
}

type Pricing struct {
	InputPerMillion      float64 `json:"input_per_million"`
	OutputPerMillion     float64 `json:"output_per_million"`
	CacheReadPerMillion  float64 `json:"cache_read_per_million"`
	CacheWritePerMillion float64 `json:"cache_write_per_million"`
	ReasoningPerMillion  float64 `json:"reasoning_per_million"`
}

type ProviderSpec struct {
	Name              string         `json:"name"`
	Pool              string         `json:"pool"`
	Retries           int            `json:"retries"`
	TimeoutMillis     int64          `json:"timeout_ms"`
	RatePerSecond     float64        `json:"rate_per_second,omitempty"`
	Burst             int            `json:"burst,omitempty"`
	SerializeRequests bool           `json:"serialize_requests,omitempty"`
	Patterns          []ErrorPattern `json:"error_patterns"`
}

type ErrorPattern struct {
	Pattern string `json:"pattern"`
	Wait    string `json:"wait"`
}

func LoadRegistry(path string) (Registry, error) {
	file, err := os.Open(path)
	if err != nil {
		return Registry{}, err
	}
	defer file.Close()
	return DecodeRegistry(file)
}

func DecodeRegistry(reader io.Reader) (Registry, error) {
	decoder := json.NewDecoder(reader)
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
	if err := registry.Validate(); err != nil {
		return Registry{}, err
	}
	return registry, nil
}

func (r Registry) Validate() error {
	if len(r.Models) == 0 || len(r.Providers) == 0 {
		return errors.New("model registry must define models and providers")
	}
	for id, model := range r.Models {
		if id == "" || model.ID != id || model.Provider == "" {
			return fmt.Errorf("model %q must have matching id and provider", id)
		}
		provider, ok := r.Providers[model.Provider]
		if !ok {
			return fmt.Errorf("model %q references unknown provider %q", id, model.Provider)
		}
		if model.Pool == "" {
			model.Pool = provider.Pool
		}
		if model.Pool != "free" && model.Pool != "paid" {
			return fmt.Errorf("model %q has invalid pool %q", id, model.Pool)
		}
		if !model.Capabilities.Streaming {
			return fmt.Errorf("model %q must support streaming", id)
		}
		if err := validatePrices(model.Pricing); err != nil {
			return fmt.Errorf("model %q: %w", id, err)
		}
		for _, level := range model.Capabilities.ThinkingLevels {
			if !slices.Contains([]core.ThinkingLevel{core.ThinkingMinimal, core.ThinkingLow, core.ThinkingMedium, core.ThinkingHigh, core.ThinkingMax}, level) {
				return fmt.Errorf("model %q has invalid thinking level %q", id, level)
			}
		}
	}
	for name, provider := range r.Providers {
		if name == "" || provider.Name != name || provider.Pool != "free" && provider.Pool != "paid" {
			return fmt.Errorf("provider %q must have matching name and a valid pool", name)
		}
		if provider.Retries < 1 || provider.TimeoutMillis < 1 || provider.RatePerSecond < 0 || provider.Burst < 0 {
			return fmt.Errorf("provider %q must define positive retries and timeout", name)
		}
		for i, pattern := range provider.Patterns {
			if strings.TrimSpace(pattern.Pattern) == "" {
				return fmt.Errorf("provider %q error pattern %d is empty", name, i)
			}
			if _, err := regexp.Compile(pattern.Pattern); err != nil {
				return fmt.Errorf("provider %q error pattern %d is invalid: %w", name, i, err)
			}
			if _, err := time.ParseDuration(pattern.Wait); err != nil && pattern.Wait != "until_tomorrow" {
				return fmt.Errorf("provider %q error pattern %d has invalid wait: %w", name, i, err)
			}
		}
	}
	for pool, chain := range r.ProviderChains {
		if pool != "free" && pool != "paid" {
			return fmt.Errorf("provider chain has invalid pool %q", pool)
		}
		for _, name := range chain {
			if _, ok := r.Providers[name]; !ok {
				return fmt.Errorf("provider chain %q references unknown provider %q", pool, name)
			}
		}
	}
	return nil
}

func validatePrices(pricing Pricing) error {
	values := []float64{pricing.InputPerMillion, pricing.OutputPerMillion, pricing.CacheReadPerMillion, pricing.CacheWritePerMillion, pricing.ReasoningPerMillion}
	for _, value := range values {
		if value < 0 {
			return errors.New("prices cannot be negative")
		}
	}
	return nil
}

func (r Registry) ProviderChain(pool string) []string {
	if chain, ok := r.ProviderChains[pool]; ok {
		result := append([]string(nil), chain...)
		if pool == "free" {
			result = append(result, r.ProviderChains["paid"]...)
		}
		return result
	}
	chain := make([]string, 0, len(r.Providers))
	for name, provider := range r.Providers {
		if provider.Pool == pool {
			chain = append(chain, name)
		}
	}
	slices.Sort(chain)
	return chain
}
