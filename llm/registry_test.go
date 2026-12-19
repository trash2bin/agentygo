package llm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/store"
)

func TestLoadDefaultRegistry(t *testing.T) {
	registry, err := LoadRegistry("testdata/models.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(registry.Models) != 7 {
		t.Fatalf("unexpected registry size: %d models", len(registry.Models))
	}
	if registry.Currency != "USD" {
		t.Fatalf("default registry currency = %q, want USD", registry.Currency)
	}
	paid, err := registry.ProviderChain("paid")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(paid, []string{"openai", "anthropic", "polza"}) {
		t.Fatalf("paid chain = %v", paid)
	}
	free, err := registry.ProviderChain("free")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(free, []string{"nvidia", "openai", "anthropic", "polza"}) {
		t.Fatalf("free chain = %v, want free providers then paid ones", free)
	}
	if !registry.Providers["nvidia"].SerializeRequests {
		t.Fatal("NVIDIA provider request serialization is disabled")
	}
	scopes := map[string]string{"nvidia": "provider", "openai": "provider", "anthropic": "provider", "polza": "model"}
	for name, want := range scopes {
		if got := registry.Providers[name].CooldownScope; got != want {
			t.Fatalf("provider %q cooldown_scope = %q, want %q", name, got, want)
		}
	}
	for _, id := range []string{"nvidia/nemotron-3.5-lightning-30b-a3b", "nvidia/nemotron-3.5-super-vl-120b-a12b"} {
		model, ok := registry.Models[id]
		if !ok || model.Provider != "nvidia" || model.Pricing.InputPerMillion != 0 || model.Pricing.OutputPerMillion != 0 {
			t.Fatalf("unexpected NVIDIA model config %q: %+v", id, model)
		}
	}
	if model, ok := registry.Models["xiaomi/mimo-v2.6-flash"]; !ok || model.Provider != "polza" {
		t.Fatalf("unexpected Polza model config: %+v", model)
	}
	if model, ok := registry.Models["openai/gpt-6-luna"]; !ok || model.Provider != "polza" {
		t.Fatalf("unexpected Polza fallback model config: %+v", model)
	}
	lightning := registry.Models["nvidia/nemotron-3.5-lightning-30b-a3b"].Capabilities.Thinking
	if lightning.Budget[core.ThinkingHigh] != 8192 || len(lightning.Effort) != 0 {
		t.Fatalf("Lightning thinking declaration = %+v, want a budget", lightning)
	}
	super := registry.Models["nvidia/nemotron-3.5-super-vl-120b-a12b"].Capabilities.Thinking
	if super.Effort[core.ThinkingMedium] != "medium" || len(super.Budget) != 0 {
		t.Fatalf("Super VL thinking declaration = %+v, want medium effort", super)
	}
	for id, model := range registry.Models {
		for _, level := range model.Capabilities.ThinkingLevels {
			if _, ok := model.Capabilities.Thinking.Budget[level]; ok {
				continue
			}
			if _, ok := model.Capabilities.Thinking.Effort[level]; !ok {
				t.Fatalf("model %q declares level %q without a thinking parameter", id, level)
			}
		}
	}
}

func TestDecodeRegistryValidatesCooldownScope(t *testing.T) {
	const base = `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1%s}},"pools":{"paid":["p"]}}`
	registry, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(base, "")))
	if err != nil {
		t.Fatal(err)
	}
	if registry.Providers["p"].CooldownScope != "" {
		t.Fatalf("default cooldown_scope = %q, want empty (provider)", registry.Providers["p"].CooldownScope)
	}
	for _, scope := range []string{"provider", "model"} {
		if _, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(base, `,"cooldown_scope":"`+scope+`"`))); err != nil {
			t.Errorf("cooldown_scope %q rejected: %v", scope, err)
		}
	}
	if _, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(base, `,"cooldown_scope":"instance"`))); err == nil || !strings.Contains(err.Error(), "cooldown_scope") {
		t.Fatalf("invalid cooldown_scope error = %v, want rejection", err)
	}
}

func TestFreeProviderRetriesFitSessionDurationBudget(t *testing.T) {
	registry, err := LoadRegistry("testdata/models.json")
	if err != nil {
		t.Fatal(err)
	}
	budget, err := store.LoadDefaultBudget("testdata/default-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"nvidia", "polza"} {
		provider := registry.Providers[name]
		if provider.Retries != 3 {
			t.Errorf("provider %q retries = %d, want 3", name, provider.Retries)
		}
		backoff := time.Duration(0)
		for attempt := 1; attempt < provider.Retries; attempt++ {
			backoff += retryDelay(provider, attempt)
		}
		attemptBudget := time.Duration(provider.Retries)*time.Duration(provider.TimeoutMillis)*time.Millisecond + backoff
		if sessionBudget := time.Duration(budget.MaxDurationMillis) * time.Millisecond; attemptBudget > sessionBudget {
			t.Errorf("provider %q attempt budget %v exceeds session max_duration_ms %d", name, attemptBudget, budget.MaxDurationMillis)
		}
	}
}

func thinkingRegistryJSON(capabilities string) string {
	return `{"models":{"m":{"id":"m","provider":"p","capabilities":{` + capabilities + `},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1}},"pools":{"paid":["p"]}}`
}

func TestDecodeRegistryValidatesThinkingDeclaration(t *testing.T) {
	tests := []struct {
		name         string
		capabilities string
		wantErr      string
	}{
		{
			name:         "budget declaration",
			capabilities: `"streaming":true,"thinking_levels":["low","medium"],"thinking":{"budget":{"low":1024,"medium":4096}}`,
		},
		{
			name:         "effort declaration",
			capabilities: `"streaming":true,"thinking_levels":["low"],"thinking":{"effort":{"low":"low"}}`,
		},
		{
			name:         "no thinking at all",
			capabilities: `"streaming":true`,
		},
		{
			name:         "declared level has no parameter",
			capabilities: `"streaming":true,"thinking_levels":["low","medium"],"thinking":{"budget":{"low":1024}}`,
			wantErr:      `misses declared level "medium"`,
		},
		{
			name:         "parameter declares an undeclared level",
			capabilities: `"streaming":true,"thinking_levels":["low"],"thinking":{"budget":{"low":1024,"medium":4096}}`,
			wantErr:      `absent from thinking_levels`,
		},
		{
			name:         "both modes declared",
			capabilities: `"streaming":true,"thinking_levels":["low"],"thinking":{"budget":{"low":1024},"effort":{"low":"low"}}`,
			wantErr:      "both thinking budget and effort",
		},
		{
			name:         "non-positive budget",
			capabilities: `"streaming":true,"thinking_levels":["low"],"thinking":{"budget":{"low":0}}`,
			wantErr:      "must be positive",
		},
		{
			name:         "levels without a declaration",
			capabilities: `"streaming":true,"thinking_levels":["low"]`,
			wantErr:      "without a thinking parameter",
		},
		{
			name:         "declaration without levels",
			capabilities: `"streaming":true,"thinking":{"effort":{"low":"low"}}`,
			wantErr:      "without thinking levels",
		},
		{
			name:         "unknown thinking level",
			capabilities: `"streaming":true,"thinking_levels":["turbo"],"thinking":{"effort":{"turbo":"turbo"}}`,
			wantErr:      `invalid thinking level "turbo"`,
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeRegistry(strings.NewReader(thinkingRegistryJSON(test.capabilities)))
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("registry rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestDecodeRegistryValidatesCacheTTL(t *testing.T) {
	tests := []struct {
		name     string
		cacheTTL string
		wantErr  string
	}{
		{name: "declared window", cacheTTL: `,"cache_ttl":"5m"`},
		{name: "not declared"},
		{name: "not a duration", cacheTTL: `,"cache_ttl":"five minutes"`, wantErr: "cache_ttl"},
		{name: "not positive", cacheTTL: `,"cache_ttl":"-1s"`, wantErr: "must be positive"},
		{name: "zero", cacheTTL: `,"cache_ttl":"0s"`, wantErr: "must be positive"},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			input := `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true}` + test.cacheTTL + `}},
				"providers":{"p":{"name":"p","retries":1,"timeout_ms":1}},"pools":{"paid":["p"]}}`
			_, err := DecodeRegistry(strings.NewReader(input))
			if test.wantErr == "" {
				if err != nil {
					t.Fatalf("registry rejected: %v", err)
				}
				return
			}
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestRegistryExposesDeclaredCacheTTLs(t *testing.T) {
	input := `{"models":{
			"cached":{"id":"cached","provider":"p","capabilities":{"streaming":true},"cache_ttl":"5m"},
			"plain":{"id":"plain","provider":"p","capabilities":{"streaming":true}}},
		"providers":{"p":{"name":"p","retries":1,"timeout_ms":1}},"pools":{"paid":["p"]}}`
	registry, err := DecodeRegistry(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	ttls, err := registry.cacheTTLs()
	if err != nil {
		t.Fatal(err)
	}
	if len(ttls) != 1 || ttls["cached"] != 5*time.Minute {
		t.Fatalf("cache ttls = %v, want only cached=5m", ttls)
	}
}

func TestProviderChainPreservesDeclaredPoolOrder(t *testing.T) {
	input := `{
		"models": {"m": {"id":"m","provider":"paid-first","capabilities":{"streaming":true},"pricing":{}}},
		"providers": {
			"paid-first": {"name":"paid-first","retries":1,"timeout_ms":1},
			"free-a": {"name":"free-a","retries":1,"timeout_ms":1},
			"paid-second": {"name":"paid-second","retries":1,"timeout_ms":1},
			"free-b": {"name":"free-b","retries":1,"timeout_ms":1}
		},
		"pools": {
			"free": ["free-a", "free-b", "paid-first", "paid-second"],
			"paid": ["paid-first", "paid-second"]
		}
	}`
	registry, err := DecodeRegistry(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	free, err := registry.ProviderChain("free")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"free-a", "free-b", "paid-first", "paid-second"}; !slices.Equal(free, want) {
		t.Fatalf("free chain = %v, want declared order %v", free, want)
	}
	paid, err := registry.ProviderChain("paid")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"paid-first", "paid-second"}; !slices.Equal(paid, want) {
		t.Fatalf("paid chain = %v, want declared order %v", paid, want)
	}
}

func TestProviderChainUsesArbitraryPoolNames(t *testing.T) {
	input := `{
		"models": {"m": {"id":"m","provider":"p1","capabilities":{"streaming":true},"pricing":{}}},
		"providers": {
			"p1": {"name":"p1","retries":1,"timeout_ms":1},
			"p2": {"name":"p2","retries":1,"timeout_ms":1},
			"p3": {"name":"p3","retries":1,"timeout_ms":1}
		},
		"pools": {
			"smart": ["p1", "p2"],
			"stupid": ["p3"]
		}
	}`
	registry, err := DecodeRegistry(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	smart, err := registry.ProviderChain("smart")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(smart, []string{"p1", "p2"}) {
		t.Fatalf("smart chain = %v", smart)
	}
	stupid, err := registry.ProviderChain("stupid")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(stupid, []string{"p3"}) {
		t.Fatalf("stupid chain = %v", stupid)
	}
}

func TestProviderChainOfCodeBuiltRegistry(t *testing.T) {
	registry := testRegistry()
	paid, err := registry.ProviderChain("paid")
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(paid, []string{"p1", "p2"}) {
		t.Fatalf("paid chain = %v", paid)
	}
}

func TestProviderChainRejectsUnknownPool(t *testing.T) {
	registry := testRegistry()
	chain, err := registry.ProviderChain("gold")
	if err == nil || chain != nil {
		t.Fatalf("chain=%v err=%v, want a planning error instead of an empty chain", chain, err)
	}
	if !strings.Contains(err.Error(), `unknown provider pool "gold"`) {
		t.Fatalf("error = %v", err)
	}
}

func TestDecodeRegistryRejectsModelPoolField(t *testing.T) {
	input := `{"models":{"m":{"id":"m","provider":"p","pool":"paid","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1}},"pools":{"paid":["p"]}}`
	if _, err := DecodeRegistry(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("model pool field error = %v, want unknown field", err)
	}
}

func TestDecodeRegistryRejectsProviderPoolField(t *testing.T) {
	input := `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","pool":"paid","retries":1,"timeout_ms":1}},"pools":{"paid":["p"]}}`
	if _, err := DecodeRegistry(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("provider pool field error = %v, want unknown field", err)
	}
}

func TestDecodeRegistryRejectsProviderOutsidePools(t *testing.T) {
	input := `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1},"orphan":{"name":"orphan","retries":1,"timeout_ms":1}},"pools":{"paid":["p"]}}`
	if _, err := DecodeRegistry(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), "not referenced by any pool") {
		t.Fatalf("provider outside pools error = %v", err)
	}
}

func TestDecodeRegistryRejectsBrokenPools(t *testing.T) {
	const base = `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1}},"pools":%s}`
	for _, test := range []struct {
		name    string
		pools   string
		wantErr string
	}{
		{name: "empty chain", pools: `{"paid":[]}`, wantErr: `pool "paid"`},
		{name: "empty name", pools: `{"":["p"]}`, wantErr: `pool ""`},
		{name: "unknown provider", pools: `{"paid":["ghost"]}`, wantErr: `unknown provider "ghost"`},
		{name: "repeated provider", pools: `{"paid":["p","p"]}`, wantErr: `repeats provider "p"`},
	} {
		t.Run(test.name, func(t *testing.T) {
			_, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(base, test.pools)))
			if err == nil || !strings.Contains(err.Error(), test.wantErr) {
				t.Fatalf("error = %v, want %q", err, test.wantErr)
			}
		})
	}
}

func TestDecodeRegistryRejectsInvalidErrorPatternAndReference(t *testing.T) {
	input := `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1,"error_patterns":[{"pattern":"[","wait":"1s"}]}},"pools":{"paid":["p"]}}`
	if _, err := DecodeRegistry(strings.NewReader(input)); err == nil {
		t.Fatal("invalid regex was accepted")
	}
}

func TestDecodeRegistryRejectsNonPositiveWait(t *testing.T) {
	template := `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1,"error_patterns":[{"pattern":"429","wait":"%s"}]}},"pools":{"paid":["p"]}}`
	for _, wait := range []string{"-5m", "0s"} {
		if _, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(template, wait))); err == nil {
			t.Errorf("negative/zero wait %q was accepted", wait)
		}
	}
}

func TestDecodeRegistryPreservesModelDeclarationOrder(t *testing.T) {
	input := `{"models":{"zz-first":{"id":"zz-first","provider":"p","capabilities":{"streaming":true},"pricing":{}},"aaa-second":{"id":"aaa-second","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1}},"pools":{"paid":["p"]}}`
	registry, err := DecodeRegistry(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(registry.modelOrder) != 2 || registry.modelOrder[0] != "zz-first" || registry.modelOrder[1] != "aaa-second" {
		t.Fatalf("model declaration order = %v, want [zz-first aaa-second]", registry.modelOrder)
	}
}

func TestDecodeRegistryCurrency(t *testing.T) {
	const format = `{"currency":%q,"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1}},"pools":{"paid":["p"]}}`
	registry, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(format, "")))
	if err != nil {
		t.Fatal(err)
	}
	if registry.Currency != "USD" {
		t.Fatalf("default registry currency = %q, want USD", registry.Currency)
	}
	registry, err = DecodeRegistry(strings.NewReader(fmt.Sprintf(format, "RUB")))
	if err != nil {
		t.Fatal(err)
	}
	if registry.Currency != "RUB" {
		t.Fatalf("declared registry currency = %q, want RUB", registry.Currency)
	}
	for _, currency := range []string{"rub", "RUBLE", "US", "US1", "$"} {
		_, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(format, currency)))
		if err == nil || !strings.Contains(err.Error(), "ISO 4217") {
			t.Fatalf("decode registry with currency %q = %v, want ISO 4217 error", currency, err)
		}
	}
}
