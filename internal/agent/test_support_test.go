// Фейки и хелперы тестов агента: общий набор для service_test.go и parking_test.go.
package agent

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

type fakeProvider struct {
	executes     int
	defs         []core.ToolDef
	failDiscover int
}

type testStore interface {
	store.PlanResolver
	store.SessionStore
	store.SessionSink
	store.UsageSink
}

type failWaitingStore struct {
	*store.Memory
}

func collectUntilCompleted(t *testing.T, events <-chan core.Event) []core.Event {
	t.Helper()
	var collected []core.Event
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("event channel closed before completed: %+v", collected)
			}
			collected = append(collected, event)
			if event.Kind == core.EventFailed {
				t.Fatalf("session failed: %s", event.Error)
			}
			if event.Kind == core.EventCompleted {
				return collected
			}
		case <-deadline:
			t.Fatalf("timed out waiting for completed: %+v", collected)
		}
	}
}

type blockingClient struct {
	once    sync.Once
	started chan struct{}
}

func (c *blockingClient) Stream(ctx context.Context, _ llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func newTestService(t *testing.T, model llm.Client, provider *fakeProvider, storage testStore) *Service {
	t.Helper()
	return newTestServiceLoop(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
}

func newTestServiceLoop(t *testing.T, model llm.Client, provider *fakeProvider, storage testStore, loop LoopConfig) *Service {
	t.Helper()
	guard, err := NewPatternGuard(GuardConfig{MaxRunes: 10000, InjectionPatterns: []string{"ignore previous instructions", "reveal the system prompt"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(Dependencies{
		LLM: model, ToolProvider: provider, Sessions: storage, Plans: storage, SessionSink: storage, UsageSink: storage,
		Guard: guard, Meter: meter.NewMemory(), Loop: loop,
	})
	if err != nil {
		t.Fatal(err)
	}
	return service
}

func testMemoryStore() *store.Memory {
	return store.NewMemory(core.Budget{MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 10000, Thinking: core.ThinkingMedium, Model: "fake", ProviderChain: []string{"fake"}})
}

func toolMessage(name, id, arguments string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(arguments)}}}}
}

func assertToolCallsHaveResults(t *testing.T, history []core.Message) {
	t.Helper()
	for i, message := range history {
		if message.Role == core.RoleAssistant && len(toolCalls(message)) > 0 {
			if i+1 == len(history) || history[i+1].Role != core.RoleTool {
				t.Fatalf("tool calls at %d are not immediately followed by results: %+v", i, history)
			}
		}
	}
}

type failReplyResultAppendStore struct {
	*store.Memory
}

type failNextSaveStore struct {
	*store.Memory
	failNext atomic.Bool
}

func assertTerminalNotWaiting(t *testing.T, runtime *runtimeSession, storage testStore, status core.SessionStatus) {
	t.Helper()
	runtime.mu.Lock()
	waiting, runtimeStatus, pending := runtime.waiting, runtime.state.Status, runtime.state.PendingInput
	runtime.mu.Unlock()
	if waiting || pending != nil || runtimeStatus != string(status) {
		t.Fatalf("runtime waiting=%v status=%q pending=%+v", waiting, runtimeStatus, pending)
	}
	stored, err := storage.LoadState(context.Background(), runtime.id)
	if err != nil {
		t.Fatal(err)
	}
	if stored.Status != string(status) || stored.PendingInput != nil {
		t.Fatalf("stored state = %+v", stored)
	}
}

type scriptedErrClient struct {
	err     error
	started chan struct{}
	proceed chan struct{}
	once    sync.Once
}

func (c *scriptedErrClient) Stream(context.Context, llm.Request, func(llm.StreamEvent) error) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	<-c.proceed
	return llm.Response{}, c.err
}

func readTerminal(t *testing.T, events <-chan core.Event) core.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatal("event channel closed before terminal event")
			}
			if event.Kind == core.EventCompleted || event.Kind == core.EventFailed || event.Kind == core.EventCancelled {
				return event
			}
		case <-deadline:
			t.Fatal("timed out waiting for terminal event")
		}
	}
}

func readKind(t *testing.T, events <-chan core.Event, kind core.EventKind) core.Event {
	t.Helper()
	deadline := time.After(3 * time.Second)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				t.Fatalf("event channel closed before %q", kind)
			}
			if event.Kind == kind {
				return event
			}
			if event.Kind == core.EventFailed {
				t.Fatalf("session failed before %q: %s", kind, event.Error)
			}
		case <-deadline:
			t.Fatalf("timed out waiting for %q", kind)
		}
	}
}
