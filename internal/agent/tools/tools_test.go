package tools

import (
	"context"
	"encoding/json"
	"sync/atomic"
	"testing"

	"market-agent/internal/core"
)

type testTool struct{ calls atomic.Int32 }

func (t *testTool) Definition() core.ToolDef {
	return core.ToolDef{Name: "lookup", InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","minLength":2}},"required":["query"],"additionalProperties":false}`)}
}

func (t *testTool) Execute(_ context.Context, input json.RawMessage) (json.RawMessage, error) {
	t.calls.Add(1)
	return input, nil
}

func TestRegistryValidatesSchemaBeforeExecution(t *testing.T) {
	tool := &testTool{}
	registry := NewRegistry()
	if err := registry.Register(tool); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Execute(context.Background(), core.ToolCall{Name: "lookup", Arguments: json.RawMessage(`{"query":"laptop"}`)}); err != nil {
		t.Fatal(err)
	}
	if _, err := registry.Execute(context.Background(), core.ToolCall{Name: "lookup", Arguments: json.RawMessage(`{"query":"x"}`)}); err == nil {
		t.Fatal("invalid arguments were accepted")
	}
	if got := tool.calls.Load(); got != 1 {
		t.Fatalf("tool executed %d times, want 1", got)
	}
}

func TestRegistryRejectsReservedAndDuplicateNames(t *testing.T) {
	registry := NewRegistry()
	reserved := &testTool{}
	if err := registry.Register(&namedTool{name: "finish", schema: reserved.Definition().InputSchema}); err == nil {
		t.Fatal("reserved control name was accepted")
	}
	tool := &namedTool{name: "lookup", schema: reserved.Definition().InputSchema}
	if err := registry.Register(tool); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(tool); err == nil {
		t.Fatal("duplicate name was accepted")
	}
}

type namedTool struct {
	name   string
	schema json.RawMessage
}

func (t *namedTool) Definition() core.ToolDef {
	return core.ToolDef{Name: t.name, InputSchema: t.schema}
}

func (*namedTool) Execute(context.Context, json.RawMessage) (json.RawMessage, error) { return nil, nil }
