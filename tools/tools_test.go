package tools

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/prompts"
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
		Name:          "lookup",
		TimeoutMillis: 30_000,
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

// Имя control-тула занимает набор его регистрацией: пока тул в реестре, одноимённый
// тул провайдера отклоняется; без control-тула имя свободно.
func TestRegistryReservesControlNamesByRegistration(t *testing.T) {
	handler := func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{}, nil }
	registry := NewRegistry()
	if err := Register(registry, Typed[lookupInput, lookupOutput]{Name: "ask_user", Control: true, Handler: handler}); err != nil {
		t.Fatalf("control registration: %v", err)
	}
	shadow := Typed[lookupInput, lookupOutput]{Name: "ask_user", TimeoutMillis: 30_000, Handler: handler}
	if err := Register(registry, shadow); err == nil {
		t.Fatal("provider tool took the name of a registered control tool")
	}

	free := NewRegistry()
	if err := Register(free, shadow); err != nil {
		t.Fatalf("name is reserved without a control tool: %v", err)
	}
	if free.IsControl("ask_user") {
		t.Fatal("provider tool registered as a control tool")
	}

	duplicate := Typed[lookupInput, lookupOutput]{Name: "lookup", TimeoutMillis: 30_000, Handler: handler}
	if err := Register(free, duplicate); err != nil {
		t.Fatal(err)
	}
	if err := Register(free, duplicate); err == nil {
		t.Fatal("duplicate name was accepted")
	}
}

func TestRegisterRemoteKeepsProviderPath(t *testing.T) {
	registry := NewRegistry()
	provider := &stubProvider{}
	definition := core.ToolDef{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 30_000,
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
		Name:          "lookup",
		TimeoutMillis: 30_000,
		Handler:       func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{Echo: "ok"}, nil },
	}); err != nil {
		t.Fatal(err)
	}
	if err := Register(registry, Typed[panicInput, lookupOutput]{
		Name:          "explode",
		TimeoutMillis: 30_000,
		Handler:       func(context.Context, string, panicInput) (lookupOutput, error) { panic("kaboom") },
	}); err != nil {
		t.Fatal(err)
	}
	calls := []core.ToolCall{
		{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"ok"}`)},
		{ID: "c2", Name: "explode", Arguments: json.RawMessage(`{"trigger":true}`)},
	}
	panicResult := make(chan core.ToolResult, 1)
	panicFailure := make(chan core.ToolFailure, 1)
	results := registry.ExecuteAllWithHook(context.Background(), calls, 2, func(index int, result core.ToolResult, failure core.ToolFailure, _ time.Duration) {
		if result.Name == "explode" {
			panicResult <- result
			panicFailure <- failure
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
	if failure := <-panicFailure; failure != core.ToolFailureToolError {
		t.Fatalf("panic failure = %q, want %q", failure, core.ToolFailureToolError)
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
	results := registry.ExecuteAllWithHook(context.Background(), calls, 2, func(index int, result core.ToolResult, _ core.ToolFailure, _ time.Duration) {
		if result.Error != "" {
			mu.Lock()
			hookFailures[index] = result.Error
			mu.Unlock()
		}
	})
	if results[1].CallID != "c2" || results[1].Name != "missing" || results[1].Error != prompts.ToolUnknown("missing") {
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

type slowProvider struct {
	delay time.Duration
	calls atomic.Int32
}

func (*slowProvider) Discover(context.Context, []string) ([]core.ToolDef, error) { return nil, nil }

func (p *slowProvider) Execute(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	p.calls.Add(1)
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-time.After(p.delay):
		return json.RawMessage(`{"ok":true}`), nil
	}
}

func slowDefinition(timeoutMillis int) core.ToolDef {
	return core.ToolDef{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: timeoutMillis,
	}
}

// Таймаут объявляет сам тул: он ограничивает вызов и даёт модели ошибку вместо падения.
func TestExecuteToolTimeoutIsDeclaredByTool(t *testing.T) {
	call := core.ToolCall{ID: "c1", Name: "search_market", Arguments: json.RawMessage(`{"query":"laptop"}`)}
	t.Run("declared timeout interrupts the call", func(t *testing.T) {
		registry := NewRegistry()
		if err := registry.RegisterRemote(slowDefinition(20), &slowProvider{delay: time.Second}); err != nil {
			t.Fatal(err)
		}
		started := time.Now()
		result, err := registry.Execute(context.Background(), call)
		if err == nil {
			t.Fatal("slow call was accepted")
		}
		if !strings.Contains(result.Error, "did not finish within") {
			t.Errorf("result error = %q, want the timeout message for the model", result.Error)
		}
		if elapsed := time.Since(started); elapsed > 500*time.Millisecond {
			t.Errorf("elapsed = %s, want the call interrupted by its own timeout", elapsed)
		}
	})
	t.Run("call within the declared timeout passes", func(t *testing.T) {
		registry := NewRegistry()
		if err := registry.RegisterRemote(slowDefinition(500), &slowProvider{delay: 20 * time.Millisecond}); err != nil {
			t.Fatal(err)
		}
		if _, err := registry.Execute(context.Background(), call); err != nil {
			t.Fatalf("call within its own timeout: %v", err)
		}
	})
	t.Run("negative timeout runs without a deadline", func(t *testing.T) {
		registry := NewRegistry()
		probe := &deadlineProbe{}
		if err := registry.RegisterRemote(slowDefinition(-1), probe); err != nil {
			t.Fatalf("negative timeout refused: %v", err)
		}
		if _, err := registry.Execute(context.Background(), call); err != nil {
			t.Fatalf("call: %v", err)
		}
		if probe.deadline.Load() {
			t.Error("call got a deadline, want none for a negative timeout")
		}
		limited := NewRegistry()
		positive := &deadlineProbe{}
		if err := limited.RegisterRemote(slowDefinition(20), positive); err != nil {
			t.Fatal(err)
		}
		if _, err := limited.Execute(context.Background(), call); err != nil {
			t.Fatalf("call: %v", err)
		}
		if !positive.deadline.Load() {
			t.Error("call has no deadline, want one for a positive timeout")
		}
	})
	t.Run("tool without declared timeout is refused", func(t *testing.T) {
		registry := NewRegistry()
		err := registry.RegisterRemote(slowDefinition(0), &slowProvider{})
		if err == nil || !strings.Contains(err.Error(), "must declare timeout_millis") {
			t.Fatalf("registration = %v, want a refusal naming the missing timeout", err)
		}
	})
	t.Run("local tool without declared timeout is refused", func(t *testing.T) {
		registry := NewRegistry()
		err := Register(registry, Typed[lookupInput, lookupOutput]{
			Name:    "lookup",
			Handler: func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{}, nil },
		})
		if err == nil || !strings.Contains(err.Error(), "must declare timeout_millis") {
			t.Fatalf("registration = %v, want a refusal naming the missing timeout", err)
		}
	})
}

// Control-тул не ограничен таймаутом: его долгое исполнение это ожидание пользователя.
func TestExecuteControlToolIgnoresToolTimeout(t *testing.T) {
	registry := NewRegistry()
	if err := Register(registry, Typed[lookupInput, lookupOutput]{
		Name:    "ask_user",
		Control: true,
		Handler: func(ctx context.Context, _ string, in lookupInput) (lookupOutput, error) {
			select {
			case <-ctx.Done():
				return lookupOutput{}, ctx.Err()
			case <-time.After(20 * time.Millisecond):
			}
			return lookupOutput{Echo: in.Query}, nil
		},
	}); err != nil {
		t.Fatal(err)
	}
	result, err := registry.Execute(context.Background(), core.ToolCall{Name: "ask_user", Arguments: json.RawMessage(`{"query":"hi"}`)})
	if err != nil {
		t.Fatalf("control call: %v", err)
	}
	if result.Error != "" {
		t.Fatalf("control call error = %q, want it unconstrained by the tool timeout", result.Error)
	}
}

type deadlineProbe struct{ deadline atomic.Bool }

func (*deadlineProbe) Discover(context.Context, []string) ([]core.ToolDef, error) { return nil, nil }

func (p *deadlineProbe) Execute(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	_, ok := ctx.Deadline()
	p.deadline.Store(ok)
	return json.RawMessage(`{}`), nil
}

// Предел аргументов объявляет поставщик тула: без объявления ядро не ограничивает,
// с объявлением превышение становится результатом-ошибкой, а не падением турна.
func TestExecuteHonoursDeclaredArgumentLimit(t *testing.T) {
	registry := NewRegistry()
	provider := &stubProvider{}
	definition := core.ToolDef{
		Name:              "write_file",
		Description:       "Write",
		InputSchema:       json.RawMessage(`{"type":"object","properties":{"content":{"type":"string"}},"required":["content"],"additionalProperties":false}`),
		TimeoutMillis:     30_000,
		MaxArgumentsBytes: 32,
	}
	if err := registry.RegisterRemote(definition, provider); err != nil {
		t.Fatal(err)
	}
	huge := core.ToolCall{ID: "w1", Name: "write_file", Arguments: json.RawMessage(`{"content":"` + strings.Repeat("a", 64) + `"}`)}
	result, err := registry.Execute(context.Background(), huge)
	if err == nil {
		t.Fatal("arguments above the declared limit were executed")
	}
	if result.Error == "" || provider.calls != 0 {
		t.Fatalf("result=%+v provider calls=%d, want a rejected call", result, provider.calls)
	}
	if !strings.Contains(result.Error, "32 bytes") {
		t.Errorf("error = %q, want the declared limit in it", result.Error)
	}

	definition.MaxArgumentsBytes = 0
	undeclared := NewRegistry()
	if err := undeclared.RegisterRemote(definition, provider); err != nil {
		t.Fatal(err)
	}
	if _, err := undeclared.Execute(context.Background(), huge); err != nil {
		t.Fatalf("arguments were rejected without a declared limit: %v", err)
	}
}

// Отклонённый вызов не занимает очередь сторожа частоты: проверки идут до него,
// иначе крупный или невалидный вызов тратил бы токен, который нужен рабочему.
func TestRejectedCallDoesNotSpendRateLimit(t *testing.T) {
	registry := NewRegistry()
	calls := registerLookup(t, registry, nil)
	if err := registry.SetRateLimit("lookup", 0.000001, 1); err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if _, err := registry.Execute(ctx, core.ToolCall{ID: "bad", Name: "lookup", Arguments: json.RawMessage(`{"query":`)}); err == nil {
		t.Fatal("invalid arguments were accepted")
	}
	if _, err := registry.Execute(ctx, core.ToolCall{ID: "good", Name: "lookup", Arguments: json.RawMessage(`{"query":"laptop"}`)}); err != nil {
		t.Fatalf("call after a rejected one was rate limited: %v", err)
	}
	if calls.Load() != 1 {
		t.Fatalf("handler calls = %d, want only the accepted one", calls.Load())
	}
}

// Значения гейта приходят из конфигурации процесса и попадают в лимитер как есть:
// умолчание ядра (5 вызов/с, всплеск 1) и явная настройка ведут себя по-разному.
func TestRateLimitValuesReachTheLimiter(t *testing.T) {
	registry := NewRegistry()
	registerLookup(t, registry, nil)
	if err := registry.SetRateLimit("lookup", 5, 1); err != nil {
		t.Fatal(err)
	}
	limiter := registry.limiters["lookup"]
	if got := float64(limiter.Limit()); got != 5 {
		t.Fatalf("limiter rate = %v, want 5", got)
	}
	if got := limiter.Burst(); got != 1 {
		t.Fatalf("limiter burst = %v, want 1", got)
	}

	if err := registry.SetRateLimit("lookup", 50, 20); err != nil {
		t.Fatal(err)
	}
	limiter = registry.limiters["lookup"]
	if got := float64(limiter.Limit()); got != 50 {
		t.Fatalf("limiter rate = %v, want the configured 50", got)
	}
	if got := limiter.Burst(); got != 20 {
		t.Fatalf("limiter burst = %v, want the configured 20", got)
	}
}

// Занятое имя отбивается раньше схемы и таймаута: оператор видит причину отказа,
// а не первую формальность, которую не прошёл тул провайдера.
func TestRegisterRemoteReportsNameCollisionFirst(t *testing.T) {
	registry := NewRegistry()
	handler := func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{}, nil }
	if err := Register(registry, Typed[lookupInput, lookupOutput]{Name: "ask_user", Control: true, Handler: handler}); err != nil {
		t.Fatalf("control registration: %v", err)
	}
	definition := core.ToolDef{Name: "ask_user", InputSchema: json.RawMessage(`{"type":"bogus"}`)}
	err := registry.RegisterRemote(definition, &stubProvider{})
	if err == nil || !strings.Contains(err.Error(), "already registered") {
		t.Fatalf("collision error = %v, want the name collision to be reported first", err)
	}
}

type funcProvider func(context.Context, string, json.RawMessage) (json.RawMessage, error)

func (f funcProvider) Discover(context.Context, []string) ([]core.ToolDef, error) { return nil, nil }

func (f funcProvider) Execute(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	return f(ctx, name, args)
}

// Причину провала решает ядро: фронт различает исходы по перечислению, а текст
// ошибки остаётся текстом для модели и в причину не превращается.
func TestExecuteCarriesTypedFailure(t *testing.T) {
	definition := core.ToolDef{
		Name:              "lookup",
		Description:       "Lookup",
		InputSchema:       json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","minLength":2}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis:     20,
		MaxArgumentsBytes: 24,
	}
	registry := func(t *testing.T, provider ToolProvider) *Registry {
		t.Helper()
		r := NewRegistry()
		if err := r.RegisterRemote(definition, provider); err != nil {
			t.Fatal(err)
		}
		return r
	}
	ok := funcProvider(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
		return json.RawMessage(`{"ok":true}`), nil
	})
	cases := []struct {
		name  string
		call  core.ToolCall
		build func(t *testing.T) (*Registry, context.Context)
		want  core.ToolFailure
	}{
		{
			name: "unknown tool",
			call: core.ToolCall{ID: "c1", Name: "ghost", Arguments: json.RawMessage(`{}`)},
			build: func(t *testing.T) (*Registry, context.Context) {
				return registry(t, ok), context.Background()
			},
			want: core.ToolFailureUnknownTool,
		},
		{
			name: "arguments above the declared limit",
			call: core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"` + strings.Repeat("a", 32) + `"}`)},
			build: func(t *testing.T) (*Registry, context.Context) {
				return registry(t, ok), context.Background()
			},
			want: core.ToolFailureArgumentsTooLarge,
		},
		{
			name: "invalid json arguments",
			call: core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":`)},
			build: func(t *testing.T) (*Registry, context.Context) {
				return registry(t, ok), context.Background()
			},
			want: core.ToolFailureArgumentsInvalidJSON,
		},
		{
			name: "schema violation",
			call: core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"x"}`)},
			build: func(t *testing.T) (*Registry, context.Context) {
				return registry(t, ok), context.Background()
			},
			want: core.ToolFailureSchemaViolation,
		},
		{
			name: "declared timeout",
			call: core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"laptop"}`)},
			build: func(t *testing.T) (*Registry, context.Context) {
				return registry(t, &slowProvider{delay: time.Second}), context.Background()
			},
			want: core.ToolFailureTimeout,
		},
		{
			name: "handler error",
			call: core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"laptop"}`)},
			build: func(t *testing.T) (*Registry, context.Context) {
				return registry(t, funcProvider(func(context.Context, string, json.RawMessage) (json.RawMessage, error) {
					return nil, errors.New("warehouse is closed")
				})), context.Background()
			},
			want: core.ToolFailureToolError,
		},
		{
			name: "cancelled session context",
			call: core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"query":"laptop"}`)},
			build: func(t *testing.T) (*Registry, context.Context) {
				ctx, cancel := context.WithCancel(context.Background())
				cancel()
				return registry(t, funcProvider(func(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
					return nil, ctx.Err()
				})), ctx
			},
			want: core.ToolFailureCancelled,
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, ctx := tc.build(t)
			result, err := r.Execute(ctx, tc.call)
			if err == nil {
				t.Fatalf("call succeeded, want failure %q", tc.want)
			}
			if result.Error == "" {
				t.Fatal("result has no error text for the model")
			}
			if got := core.FailureOf(err); got != tc.want {
				t.Fatalf("failure = %q, want %q (error: %v)", got, tc.want, err)
			}
		})
	}
}

// Лимит вызовов типизированного тула доезжает до описания, а неположительное значение
// означает «не объявлен».
func TestTypedCallLimitReachesDefinition(t *testing.T) {
	handler := func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{}, nil }
	registry := NewRegistry()
	if err := Register(registry, Typed[lookupInput, lookupOutput]{Name: "limited", TimeoutMillis: 30_000, CallLimit: 3, Handler: handler}); err != nil {
		t.Fatal(err)
	}
	if err := Register(registry, Typed[lookupInput, lookupOutput]{Name: "unlimited", TimeoutMillis: 30_000, Handler: handler}); err != nil {
		t.Fatal(err)
	}
	limits := map[string]int{}
	for _, definition := range registry.Discover() {
		limits[definition.Name] = definition.CallLimit
	}
	if limits["limited"] != 3 || limits["unlimited"] != 0 {
		t.Fatalf("call limits = %v, want 3 and an undeclared zero", limits)
	}
}

// Provider отдаёт описания в порядке имени независимо от порядка регистрации и исполняет
// вызов через реестр; реестр собирается на сессию, поэтому повторная регистрация в тот же
// реестр отбивается, а сборка набора из провайдера повторяема.
func TestProviderAdapterDiscoversSortedAndExecutes(t *testing.T) {
	handler := func(_ context.Context, _ string, in lookupInput) (lookupOutput, error) {
		return lookupOutput{Echo: in.Query}, nil
	}
	consumer := NewRegistry()
	for _, name := range []string{"zeta", "alpha"} {
		if err := Register(consumer, Typed[lookupInput, lookupOutput]{Name: name, TimeoutMillis: 30_000, Handler: handler}); err != nil {
			t.Fatal(err)
		}
	}
	if err := Register(consumer, Typed[lookupInput, lookupOutput]{Name: "alpha", TimeoutMillis: 30_000, Handler: handler}); err == nil {
		t.Fatal("a second registration in the same registry was accepted: the registry is per session")
	}
	provider := NewProvider(consumer)
	for range 2 {
		definitions, err := provider.Discover(context.Background(), nil)
		if err != nil {
			t.Fatal(err)
		}
		names := make([]string, 0, len(definitions))
		for _, definition := range definitions {
			names = append(names, definition.Name)
		}
		if strings.Join(names, ",") != "alpha,zeta" {
			t.Fatalf("discovered names = %v, want sorted by name", names)
		}
	}
	output, err := provider.Execute(context.Background(), "alpha", json.RawMessage(`{"query":"laptop"}`))
	if err != nil || string(output) != `{"echo":"laptop"}` {
		t.Fatalf("execute = %s, %v", output, err)
	}
}

// Набор движка поверх Provider сохраняет типизированную причину провала: адаптер ошибку
// не переупаковывает.
func TestProviderAdapterCarriesTypedFailure(t *testing.T) {
	consumer := NewRegistry()
	if err := Register(consumer, Typed[lookupInput, lookupOutput]{
		Name: "lookup", TimeoutMillis: 30_000,
		Handler: func(context.Context, string, lookupInput) (lookupOutput, error) { return lookupOutput{}, nil },
	}); err != nil {
		t.Fatal(err)
	}
	provider := NewProvider(consumer)
	definitions, err := provider.Discover(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	engineSet := NewRegistry()
	for _, definition := range definitions {
		if err := engineSet.RegisterRemote(definition, provider); err != nil {
			t.Fatal(err)
		}
	}
	cases := []struct {
		name string
		call core.ToolCall
		want core.ToolFailure
	}{
		{name: "unknown tool", call: core.ToolCall{ID: "c1", Name: "missing"}, want: core.ToolFailureUnknownTool},
		{name: "schema violation", call: core.ToolCall{ID: "c2", Name: "lookup", Arguments: json.RawMessage(`{"query":"x"}`)}, want: core.ToolFailureSchemaViolation},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			result, err := engineSet.Execute(context.Background(), tc.call)
			if err == nil {
				t.Fatalf("call succeeded, want failure %q", tc.want)
			}
			if result.Error == "" {
				t.Fatal("result has no error text for the model")
			}
			if got := core.FailureOf(err); got != tc.want {
				t.Fatalf("failure = %q, want %q (error: %v)", got, tc.want, err)
			}
		})
	}
}

type approvalInput struct {
	Summary string `json:"summary"`
}

func registerApproval(t *testing.T, r *Registry, handler func(context.Context, string, approvalInput) (struct{}, error)) {
	t.Helper()
	err := Register(r, Typed[approvalInput, struct{}]{
		Name: "request_approval", Control: true,
		Handler: func(ctx context.Context, callID string, in approvalInput) (struct{}, error) {
			return handler(ctx, callID, in)
		},
	})
	if err != nil {
		t.Fatal(err)
	}
}

func TestParkDeclarationSurvivesExecutionAndProvider(t *testing.T) {
	registry := NewRegistry()
	payload := json.RawMessage(`{"plan":"restart nginx"}`)
	registerApproval(t, registry, func(context.Context, string, approvalInput) (struct{}, error) {
		return struct{}{}, Park(core.Interaction{Kind: "approval", Title: "Approve", Payload: payload})
	})
	call := core.ToolCall{ID: "c1", Name: "request_approval", Arguments: json.RawMessage(`{"summary":"restart nginx"}`)}
	_, err := registry.Execute(context.Background(), call)
	declared, ok := ParkOf(err)
	if !ok {
		t.Fatalf("registry error = %v, want a park declaration", err)
	}
	if declared.Kind != "approval" || string(declared.Payload) != string(payload) {
		t.Fatalf("declared interaction = %+v", declared)
	}
	_, providerErr := NewProvider(registry).Execute(context.Background(), "request_approval", call.Arguments)
	throughProvider, ok := ParkOf(providerErr)
	if !ok || throughProvider.Kind != "approval" {
		t.Fatalf("provider error = %v, want the same declaration", providerErr)
	}
}

func TestParkWithoutKindDeclaresNothing(t *testing.T) {
	err := Park(core.Interaction{Title: "Approve"})
	if err == nil || err.Error() != prompts.InteractionKindRequired() {
		t.Fatalf("park without kind = %v, want the kind requirement text", err)
	}
	if _, ok := ParkOf(err); ok {
		t.Fatal("park without kind produced a declaration")
	}
	registry := NewRegistry()
	registerApproval(t, registry, func(context.Context, string, approvalInput) (struct{}, error) {
		return struct{}{}, Park(core.Interaction{Title: "Approve"})
	})
	_, err = registry.Execute(context.Background(), core.ToolCall{ID: "c1", Name: "request_approval", Arguments: json.RawMessage(`{"summary":"x"}`)})
	if err == nil || err.Error() != prompts.InteractionKindRequired() || core.FailureOf(err) != core.ToolFailureToolError {
		t.Fatalf("execution error = %v (failure %q)", err, core.FailureOf(err))
	}
}

func TestRemoteControlToolKeepsControlMark(t *testing.T) {
	registry := NewRegistry()
	definition := core.ToolDef{
		Name: "request_approval", Description: "Approve",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"summary":{"type":"string"}},"additionalProperties":false}`),
		Control:     true,
	}
	if err := registry.RegisterRemote(definition, testProvider{}); err != nil {
		t.Fatalf("control definition without timeout_millis rejected: %v", err)
	}
	if !registry.IsControl("request_approval") {
		t.Fatal("remote control tool lost the control mark")
	}
	found := false
	for _, discovered := range registry.Discover() {
		if discovered.Name == "request_approval" {
			found = discovered.Control
		}
	}
	if !found {
		t.Fatal("discovered definitions lost the control mark")
	}
}

func TestNonControlToolCannotPark(t *testing.T) {
	registry := NewRegistry()
	err := Register(registry, Typed[approvalInput, struct{}]{
		Name: "request_approval", TimeoutMillis: 30_000,
		Handler: func(context.Context, string, approvalInput) (struct{}, error) {
			return struct{}{}, Park(core.Interaction{Kind: "approval", Title: "Approve"})
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "c1", Name: "request_approval", Arguments: json.RawMessage(`{"summary":"x"}`)})
	if err == nil || result.Error != prompts.ToolNotInteractive("request_approval") {
		t.Fatalf("result = %+v, err = %v, want the interactive-tool rejection", result, err)
	}
	if core.FailureOf(err) != core.ToolFailureToolError {
		t.Fatalf("failure = %q, want tool_error", core.FailureOf(err))
	}
	if _, ok := ParkOf(err); ok {
		t.Fatal("non-control park declaration survived the execution boundary")
	}
}

func TestDuplicateParkDeclarationRejected(t *testing.T) {
	registry := NewRegistry()
	registerApproval(t, registry, func(context.Context, string, approvalInput) (struct{}, error) {
		return struct{}{}, errors.Join(
			Park(core.Interaction{Kind: "approval", Title: "First"}),
			Park(core.Interaction{Kind: "approval", Title: "Second"}),
		)
	})
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "c1", Name: "request_approval", Arguments: json.RawMessage(`{"summary":"x"}`)})
	if err == nil || result.Error != prompts.ToolParkDuplicate() {
		t.Fatalf("result = %+v, err = %v, want the duplicate declaration rejection", result, err)
	}
	if _, ok := ParkOf(err); ok {
		t.Fatal("duplicate declaration was accepted as a single one")
	}
}

type testProvider struct{}

func (testProvider) Discover(context.Context, []string) ([]core.ToolDef, error) { return nil, nil }

func (testProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return nil, errors.New("remote execution is not expected")
}
