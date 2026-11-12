package llm

import (
	"fmt"
	"slices"
	"strings"
	"testing"
)

func TestLoadDefaultRegistry(t *testing.T) {
	registry, err := LoadRegistry("../../../configs/models.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(registry.Models) != 7 {
		t.Fatalf("unexpected registry size: %d models", len(registry.Models))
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
}

func TestProviderChainPreservesProviderDeclarationOrder(t *testing.T) {
	input := `{
		"models": {"m": {"id":"m","provider":"paid-first","capabilities":{"streaming":true},"pricing":{}}},
		"providers": {
			"paid-first": {"name":"paid-first","pool":"paid","retries":1,"timeout_ms":1},
			"free-a": {"name":"free-a","pool":"free","retries":1,"timeout_ms":1},
			"paid-second": {"name":"paid-second","pool":"paid","retries":1,"timeout_ms":1},
			"free-b": {"name":"free-b","pool":"free","retries":1,"timeout_ms":1}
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
		t.Fatalf("free chain = %v, want declaration order %v", free, want)
	}
	paid, err := registry.ProviderChain("paid")
	if err != nil {
		t.Fatal(err)
	}
	if want := []string{"paid-first", "paid-second"}; !slices.Equal(paid, want) {
		t.Fatalf("paid chain = %v, want declaration order %v", paid, want)
	}
}

func TestProviderChainOfCodeBuiltRegistryUsesProviderNameOrder(t *testing.T) {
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
	if !strings.Contains(err.Error(), `provider pool "gold" is not free or paid`) {
		t.Fatalf("error = %v", err)
	}
}

func TestDecodeRegistryRejectsModelPoolField(t *testing.T) {
	input := `{"models":{"m":{"id":"m","provider":"p","pool":"paid","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","pool":"paid","retries":1,"timeout_ms":1}}}`
	if _, err := DecodeRegistry(strings.NewReader(input)); err == nil || !strings.Contains(err.Error(), "unknown field") {
		t.Fatalf("model pool field error = %v, want unknown field", err)
	}
}

func TestDecodeRegistryRejectsProviderWithoutPool(t *testing.T) {
	input := `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","retries":1,"timeout_ms":1}}}`
	if _, err := DecodeRegistry(strings.NewReader(input)); err == nil {
		t.Fatal("provider without a pool was accepted")
	}
}

func TestDecodeRegistryRejectsInvalidErrorPatternAndReference(t *testing.T) {
	input := `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","pool":"paid","retries":1,"timeout_ms":1,"error_patterns":[{"pattern":"[","wait":"1s"}]}}}`
	if _, err := DecodeRegistry(strings.NewReader(input)); err == nil {
		t.Fatal("invalid regex was accepted")
	}
}

func TestDecodeRegistryRejectsNonPositiveWait(t *testing.T) {
	template := `{"models":{"m":{"id":"m","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","pool":"paid","retries":1,"timeout_ms":1,"error_patterns":[{"pattern":"429","wait":"%s"}]}}}`
	for _, wait := range []string{"-5m", "0s"} {
		if _, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(template, wait))); err == nil {
			t.Errorf("negative/zero wait %q was accepted", wait)
		}
	}
}

func TestDecodeRegistryPreservesModelDeclarationOrder(t *testing.T) {
	input := `{"models":{"zz-first":{"id":"zz-first","provider":"p","capabilities":{"streaming":true},"pricing":{}},"aaa-second":{"id":"aaa-second","provider":"p","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","pool":"paid","retries":1,"timeout_ms":1}}}`
	registry, err := DecodeRegistry(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(registry.modelOrder) != 2 || registry.modelOrder[0] != "zz-first" || registry.modelOrder[1] != "aaa-second" {
		t.Fatalf("model declaration order = %v, want [zz-first aaa-second]", registry.modelOrder)
	}
}
