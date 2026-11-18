package parser

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"market-agent/internal/cache"
	"market-agent/internal/core"
)

type flakyClient struct {
	discoverCalls int
	executeCalls  int
}

func (c *flakyClient) Discover(context.Context, []string) ([]core.ToolDef, error) {
	c.discoverCalls++
	if c.discoverCalls < 3 {
		return nil, errors.New("temporary parser failure")
	}
	return []core.ToolDef{{Name: "search", InputSchema: json.RawMessage(`{"type":"object"}`)}}, nil
}

func (c *flakyClient) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	c.executeCalls++
	if c.executeCalls < 2 {
		return nil, errors.New("temporary parser failure")
	}
	return json.RawMessage(`{"ok":true}`), nil
}

func TestCachedProviderRetriesAndCachesDiscovery(t *testing.T) {
	client := &flakyClient{}
	toolCache, _ := cache.NewMemory(10)
	provider, err := NewCachedProviderWithRetry(client, toolCache, time.Minute, 3, time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	first, err := provider.Discover(ctx, []string{"b", "a", "a"})
	if err != nil || len(first) != 1 || client.discoverCalls != 3 {
		t.Fatalf("definitions=%v calls=%d err=%v", first, client.discoverCalls, err)
	}
	if _, err := provider.Discover(ctx, []string{"a", "b"}); err != nil || client.discoverCalls != 3 {
		t.Fatalf("cached discovery made extra call: calls=%d err=%v", client.discoverCalls, err)
	}
	output, err := provider.Execute(ctx, "search", json.RawMessage(`{}`))
	if err != nil || string(output) != `{"ok":true}` || client.executeCalls != 2 {
		t.Fatalf("output=%s calls=%d err=%v", output, client.executeCalls, err)
	}
}

// Провайдер объявляет тулам время худшего случая: ретраи и паузы знает только он,
// объявленное клиентом значение не перетирается.
func TestCachedProviderDeclaresToolTimeout(t *testing.T) {
	client := &timeoutClient{}
	toolCache, _ := cache.NewMemory(10)
	provider, err := NewCachedProviderWithRetry(client, toolCache, time.Minute, 3, 10*time.Second)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	definitions, err := provider.Discover(ctx, []string{"m"})
	if err != nil {
		t.Fatalf("discover: %v", err)
	}
	// худший случай: 3 попытки по 10с плюс паузы 100мс и 200мс
	if definitions[0].TimeoutMillis != 30_300 {
		t.Errorf("declared timeout = %d, want 30300", definitions[0].TimeoutMillis)
	}
	if definitions[1].TimeoutMillis != 5_000 {
		t.Errorf("client-declared timeout = %d, want it preserved", definitions[1].TimeoutMillis)
	}
	if definitions[2].TimeoutMillis != -1 {
		t.Errorf("unbounded declaration = %d, want it passed through", definitions[2].TimeoutMillis)
	}
	cached, err := provider.Discover(ctx, []string{"m"})
	if err != nil || cached[0].TimeoutMillis != 30_300 || cached[2].TimeoutMillis != -1 {
		t.Fatalf("cached definitions = %v, err=%v", cached, err)
	}
}

type timeoutClient struct{}

func (*timeoutClient) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return []core.ToolDef{
		{Name: "search", InputSchema: json.RawMessage(`{"type":"object"}`)},
		{Name: "list", InputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMillis: 5000},
		{Name: "unbounded", InputSchema: json.RawMessage(`{"type":"object"}`), TimeoutMillis: -1},
	}, nil
}

func (*timeoutClient) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{}`), nil
}
