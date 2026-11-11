package tools

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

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

type panicTool struct{}

func (t *panicTool) Definition() core.ToolDef {
	return core.ToolDef{Name: "explode", InputSchema: json.RawMessage(`{"type":"object"}`)}
}

func (*panicTool) Execute(context.Context, json.RawMessage) (json.RawMessage, error) {
	panic("kaboom")
}

func TestExecuteAllWithHookIsolatesToolPanic(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testTool{}); err != nil {
		t.Fatal(err)
	}
	if err := registry.Register(&panicTool{}); err != nil {
		t.Fatal(err)
	}
	calls := []core.ToolCall{
		{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"ok"}`)},
		{ID: "c2", Name: "explode", Arguments: json.RawMessage(`{}`)},
	}
	panicResult := make(chan core.ToolResult, 1)
	results := registry.ExecuteAllWithHook(context.Background(), calls, 2, func(index int, result core.ToolResult, _ time.Duration) {
		if result.Name == "explode" {
			panicResult <- result
		}
	})
	if len(results) != 2 {
		t.Fatalf("len(results) = %d", len(results))
	}
	select {
	case result := <-panicResult:
		if !strings.Contains(result.Error, "panic:") {
			t.Fatalf("panic result error = %q, want panic marker", result.Error)
		}
	default:
		t.Fatal("hook was not called for the panicking tool")
	}
	if results[1].CallID != "c2" || results[1].Name != "explode" || !strings.Contains(results[1].Error, "panic:") {
		t.Fatalf("panic result = %+v, want populated error result", results[1])
	}
	if results[0].Error != "" || len(results[0].Output) == 0 {
		t.Fatalf("healthy tool result = %+v, want collected output", results[0])
	}
}

func TestExecuteAllWithHookUnknownToolReportsFailure(t *testing.T) {
	registry := NewRegistry()
	if err := registry.Register(&testTool{}); err != nil {
		t.Fatal(err)
	}
	calls := []core.ToolCall{
		{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"ok"}`)},
		{ID: "c2", Name: "missing", Arguments: json.RawMessage(`{}`)},
	}
	var mu sync.Mutex
	hookFailures := map[int]string{}
	results := registry.ExecuteAllWithHook(context.Background(), calls, 2, func(index int, result core.ToolResult, _ time.Duration) {
		if result.Error != "" {
			mu.Lock()
			hookFailures[index] = result.Error
			mu.Unlock()
		}
	})
	if results[1].CallID != "c2" || results[1].Name != "missing" || results[1].Error == "" {
		t.Fatalf("unknown tool result = %+v, want CallID and non-empty Error", results[1])
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := hookFailures[1]; !ok {
		t.Fatalf("hook reported success for unknown tool: results=%+v", results[1])
	}
	if results[0].Error != "" {
		t.Fatalf("healthy tool result = %+v", results[0])
	}
}
