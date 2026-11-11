package store

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"market-agent/internal/core"
)

func TestResolveBudgetUsesDefaultForUnknownUser(t *testing.T) {
	defaultBudget := core.Budget{MaxTurns: 4, MaxToolCalls: 7, MaxDurationMillis: 1000, Model: "gpt-6-luna", ModelFallbacks: []string{"gpt-6.1-terra"}, ProviderChain: []string{"openai"}}
	storage := NewMemory(defaultBudget)
	got, err := storage.ResolveBudget(context.Background(), "unknown")
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != defaultBudget.Model || got.MaxTurns != defaultBudget.MaxTurns {
		t.Fatalf("resolved budget = %+v, want %+v", got, defaultBudget)
	}
	got.ProviderChain[0] = "changed"
	got.ModelFallbacks[0] = "changed"
	again, _ := storage.ResolveBudget(context.Background(), "unknown")
	if again.ProviderChain[0] != "openai" || again.ModelFallbacks[0] != "gpt-6.1-terra" {
		t.Fatal("returned budget mutated stored default")
	}
}

func TestLoadDefaultBudgetRejectsIncompleteConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(`{"max_turns":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDefaultBudget(path); err == nil {
		t.Fatal("incomplete budget was accepted")
	}
}

func TestLoadDefaultBudgetPreservesFallbackOrder(t *testing.T) {
	budget, err := LoadDefaultBudget("../../configs/default-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(budget.ModelFallbacks) != 1 || budget.ModelFallbacks[0] != "nvidia/nemotron-3.5-lightning-30b-a3b" {
		t.Fatalf("model fallbacks = %v", budget.ModelFallbacks)
	}
}
