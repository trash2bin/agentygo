package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
)

// Публичная фабрика: политика входа обязательна, а «ничего не проверять»
// выражается явным NilGuard, а не пропущенной зависимостью.
func TestNewServiceRequiresInputGuard(t *testing.T) {
	deps := fullDeps(t)
	deps.Guard = nil
	if _, err := NewService(deps); err == nil {
		t.Fatal("service was assembled without an input policy")
	}
	deps.Guard = NilGuard{}
	if _, err := NewService(deps); err != nil {
		t.Fatalf("explicit NilGuard rejected: %v", err)
	}
}

func TestNewServiceReturnsAgent(t *testing.T) {
	deps := fullDeps(t)
	deps.Guard = NilGuard{}
	var assembled any
	service, err := NewService(deps)
	if err != nil {
		t.Fatalf("assemble service: %v", err)
	}
	assembled = service
	if _, ok := assembled.(Agent); !ok {
		t.Fatalf("service does not implement Agent: %T", assembled)
	}
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatalf("register front: %v", err)
	}
}

func fullDeps(t *testing.T) Dependencies {
	t.Helper()
	storage := store.NewMemory(core.Budget{
		MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 60000,
		Thinking: core.ThinkingMedium, Model: "fake", Pool: "free",
	})
	return Dependencies{
		LLM:          &llm.ScriptedClient{},
		ToolProvider: noTools{},
		Sessions:     storage, Plans: storage, SessionSink: storage,
		UsageSink: storage, Conversations: storage,
		Guard: NilGuard{},
	}
}

type noTools struct{}

func (noTools) Discover(context.Context, []string) ([]core.ToolDef, error) { return nil, nil }

func (noTools) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}
