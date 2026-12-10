package agentengine

import (
	"testing"

	"github.com/trash2bin/agentygo/llm"
)

// Частота тулов — настройка процесса: незаданные значения получают умолчание
// ядра, заданные — сохраняются как есть и доходят до реестра тулов сессии.
func TestEngineAppliesDefaultToolRateGate(t *testing.T) {
	storage := testMemoryStore()
	engine, err := New(Deps{
		LLM: &llm.ScriptedClient{}, Tools: staticProvider(&fakeProvider{}),
		Sessions: storage, Plans: storage, Conversations: storage,
		SessionSink: storage, UsageSink: storage, Guard: passGuard{},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := engine.deps.Loop.ToolRatePerSecond; got != 5 {
		t.Fatalf("default tool rate = %v, want 5", got)
	}
	if got := engine.deps.Loop.ToolRateBurst; got != 1 {
		t.Fatalf("default tool rate burst = %v, want 1", got)
	}
}

func TestEngineKeepsConfiguredToolRateGate(t *testing.T) {
	storage := testMemoryStore()
	engine, err := New(Deps{
		LLM: &llm.ScriptedClient{}, Tools: staticProvider(&fakeProvider{}),
		Sessions: storage, Plans: storage, Conversations: storage,
		SessionSink: storage, UsageSink: storage, Guard: passGuard{},
		Loop: LoopConfig{ToolRatePerSecond: 50, ToolRateBurst: 20},
	})
	if err != nil {
		t.Fatal(err)
	}
	if got := engine.deps.Loop.ToolRatePerSecond; got != 50 {
		t.Fatalf("tool rate = %v, want the configured 50", got)
	}
	if got := engine.deps.Loop.ToolRateBurst; got != 20 {
		t.Fatalf("tool rate burst = %v, want the configured 20", got)
	}
}
