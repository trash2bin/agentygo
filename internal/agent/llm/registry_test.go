package llm

import (
	"fmt"
	"strings"
	"testing"
)

func TestLoadDefaultRegistry(t *testing.T) {
	registry, err := LoadRegistry("../../../configs/models.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(registry.Models) != 7 || len(registry.ProviderChain("paid")) != 1 || registry.ProviderChain("paid")[0] != "polza" {
		t.Fatalf("unexpected registry size: %d models, chain %v", len(registry.Models), registry.ProviderChain("paid"))
	}
	if chain := registry.ProviderChain("free"); len(chain) != 2 || chain[0] != "nvidia" || chain[1] != "polza" {
		t.Fatalf("unexpected free fallback chain: %v", chain)
	}
	if !registry.Providers["nvidia"].SerializeRequests {
		t.Fatal("NVIDIA provider request serialization is disabled")
	}
	for _, id := range []string{"nvidia/nemotron-3.5-lightning-30b-a3b", "nvidia/nemotron-3.5-super-vl-120b-a12b"} {
		model, ok := registry.Models[id]
		if !ok || model.Provider != "nvidia" || model.Pool != "free" || model.Pricing.InputPerMillion != 0 || model.Pricing.OutputPerMillion != 0 {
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

func TestDecodeRegistryRejectsInvalidErrorPatternAndReference(t *testing.T) {
	input := `{"models":{"m":{"id":"m","provider":"p","pool":"paid","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","pool":"paid","retries":1,"timeout_ms":1,"error_patterns":[{"pattern":"[","wait":"1s"}]}}}`
	if _, err := DecodeRegistry(strings.NewReader(input)); err == nil {
		t.Fatal("invalid regex was accepted")
	}
}

func TestDecodeRegistryRejectsNonPositiveWait(t *testing.T) {
	template := `{"models":{"m":{"id":"m","provider":"p","pool":"paid","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","pool":"paid","retries":1,"timeout_ms":1,"error_patterns":[{"pattern":"429","wait":"%s"}]}}}`
	for _, wait := range []string{"-5m", "0s"} {
		if _, err := DecodeRegistry(strings.NewReader(fmt.Sprintf(template, wait))); err == nil {
			t.Errorf("negative/zero wait %q was accepted", wait)
		}
	}
}

func TestDecodeRegistryPreservesModelDeclarationOrder(t *testing.T) {
	input := `{"models":{"zz-first":{"id":"zz-first","provider":"p","pool":"paid","capabilities":{"streaming":true},"pricing":{}},"aaa-second":{"id":"aaa-second","provider":"p","pool":"paid","capabilities":{"streaming":true},"pricing":{}}},"providers":{"p":{"name":"p","pool":"paid","retries":1,"timeout_ms":1}}}`
	registry, err := DecodeRegistry(strings.NewReader(input))
	if err != nil {
		t.Fatal(err)
	}
	if len(registry.modelOrder) != 2 || registry.modelOrder[0] != "zz-first" || registry.modelOrder[1] != "aaa-second" {
		t.Fatalf("model declaration order = %v, want [zz-first aaa-second]", registry.modelOrder)
	}
}
