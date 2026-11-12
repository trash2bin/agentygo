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
	"market-agent/prompts"
)

type lookupInput struct {
	Query string `json:"query" jsonschema:"minLength=2"`
}

type lookupOutput struct {
	Echo string `json:"echo"`
}

func registerLookup(t *testing.T, r *Registry, handler func(context.Context, string, lookupInput) (lookupOutput, error)) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	err := Register(r, Typed[lookupInput, lookupOutput]{
		Name: "lookup",
		Handler: func(ctx context.Context, callID string, in lookupInput) (lookupOutput, error) {
			calls.Add(1)
			if handler != nil {
				return handler(ctx, callID, in)
			}
			return lookupOutput{Echo: in.Query}, nil
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	return &calls
}

func TestTypedRegisterValidatesBeforeHandler(t *testing.T) {
	registry := NewRegistry()
	calls := registerLookup(t, registry, nil)
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"laptop"}`)})
	if err != nil {
		t.Fatalf("valid call: %v", err)
	}
	if calls.Load() != 1 || string(result.Output) != `{"echo":"laptop"}` {
		t.Fatalf("calls=%d output=%s", calls.Load(), result.Output)
	}
	result, err = registry.Execute(context.Background(), core.ToolCall{ID: "c2", Name: "lookup", Arguments: json.RawMessage(`{"query":"x"}`)})
	if err == nil {
		t.Fatal("invalid arguments were accepted")
	}
	if !strings.Contains(err.Error(), "/query") {
		t.Fatalf("error has no field path: %v", err)
	}
	if result.Error == "" || calls.Load() != 1 {
		t.Fatalf("result=%+v calls=%d, handler must not run", result, calls.Load())
	}
}

func TestTypedRegisterRejectsUnknownFields(t *testing.T) {
	registry := NewRegistry()
	calls := registerLookup(t, registry, nil)
	if _, err := registry.Execute(context.Background(), core.ToolCall{Name: "lookup", Arguments: json.RawMessage(`{"query":"ok","extra":1}`)}); err == nil {
		t.Fatal("unknown field was accepted")
	}
	if calls.Load() != 0 {
		t.Fatalf("handler ran %d times for rejected call", calls.Load())
	}
}

func TestRegistryRejectsReservedAndDuplicateNames(t *testing.T) {
	registry := NewRegistry()
	if err := Register(registry, Typed[lookupInput, lookupOutput]{
		Name:    "ask_user",
		Handler: func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{}, nil },
	}); err == nil {
		t.Fatal("reserved control name was accepted")
	}
	if err := Register(registry, Typed[lookupInput, lookupOutput]{
		Name:    "ask_user",
		Control: true,
		Handler: func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{}, nil },
	}); err != nil {
		t.Fatalf("control registration: %v", err)
	}
	duplicate := Typed[lookupInput, lookupOutput]{
		Name:    "lookup",
		Handler: func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{}, nil },
	}
	if err := Register(registry, duplicate); err != nil {
		t.Fatal(err)
	}
	if err := Register(registry, duplicate); err == nil {
		t.Fatal("duplicate name was accepted")
	}
}

func TestRegisterRemoteKeepsProviderPath(t *testing.T) {
	registry := NewRegistry()
	provider := &stubProvider{}
	definition := core.ToolDef{
		Name:        "search_market",
		Description: "Search",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
	}
	if err := registry.RegisterRemote(definition, provider); err != nil {
		t.Fatal(err)
	}
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "p1", Name: "search_market", Arguments: json.RawMessage(`{"query":"laptop"}`)})
	if err != nil {
		t.Fatalf("remote call: %v", err)
	}
	if provider.calls != 1 || provider.name != "search_market" || string(provider.args) != `{"query":"laptop"}` {
		t.Fatalf("provider=%+v", provider)
	}
	if string(result.Output) != `{"ok":true}` {
		t.Fatalf("output=%s", result.Output)
	}
	if _, err := registry.Execute(context.Background(), core.ToolCall{Name: "search_market", Arguments: json.RawMessage(`{}`)}); err == nil {
		t.Fatal("remote invalid arguments were accepted")
	}
}

type stubProvider struct {
	calls int
	name  string
	args  json.RawMessage
}

func (*stubProvider) Discover(context.Context, []string) ([]core.ToolDef, error) { return nil, nil }

func (p *stubProvider) Execute(_ context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	p.calls++
	p.name = name
	p.args = append(json.RawMessage(nil), args...)
	return json.RawMessage(`{"ok":true}`), nil
}

type panicInput struct {
	Trigger bool `json:"trigger"`
}

func TestExecuteAllWithHookIsolatesToolPanic(t *testing.T) {
	registry := NewRegistry()
	if err := Register(registry, Typed[lookupInput, lookupOutput]{
		Name:    "lookup",
		Handler: func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{Echo: "ok"}, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := Register(registry, Typed[panicInput, lookupOutput]{
		Name:    "explode",
		Handler: func(context.Context, string, panicInput) (lookupOutput, error) { panic("kaboom") },
	}); err != nil {
		t.Fatal(err)
	}
	calls := []core.ToolCall{
		{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"ok"}`)},
		{ID: "c2", Name: "explode", Arguments: json.RawMessage(`{"trigger":true}`)},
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
	registerLookup(t, registry, nil)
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
	if results[1].CallID != "c2" || results[1].Name != "missing" || results[1].Error != prompts.MustText(prompts.ToolUnknown(prompts.ToolUnknownInput{Name: "missing"})) {
		t.Fatalf("unknown tool result = %+v, want CallID and rendered unknown-tool error", results[1])
	}
	mu.Lock()
	defer mu.Unlock()
	if _, ok := hookFailures[1]; !ok {
		t.Fatalf("hook reported success for unknown tool: results=%+v", results[1])
	}
	if results[0].Error != "" {
		t.Fatalf("healthy tool result = %+v, want collected output", results[0])
	}
}
