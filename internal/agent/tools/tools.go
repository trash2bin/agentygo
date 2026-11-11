package tools

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	"market-agent/internal/core"
)

type Tool interface {
	Definition() core.ToolDef
	Execute(context.Context, json.RawMessage) (json.RawMessage, error)
}

type ToolProvider interface {
	Discover(context.Context, []string) ([]core.ToolDef, error)
	Execute(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

type Registry struct {
	mu       sync.RWMutex
	items    map[string]registeredTool
	limiters map[string]*rate.Limiter
}

type registeredTool struct {
	definition core.ToolDef
	schema     *jsonschema.Schema
	execute    func(context.Context, json.RawMessage) (json.RawMessage, error)
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

const maxSchemaBytes = 64 << 10

func NewRegistry() *Registry {
	return &Registry{items: make(map[string]registeredTool), limiters: make(map[string]*rate.Limiter)}
}

func (r *Registry) Register(tool Tool) error {
	if tool == nil {
		return errors.New("tool is nil")
	}
	definition := tool.Definition()
	if definition.Name == "" {
		return errors.New("tool name is empty")
	}
	compiled, err := compileSchema(definition.InputSchema)
	if err != nil {
		return fmt.Errorf("tool %q has invalid JSON Schema: %w", definition.Name, err)
	}
	return r.register(registeredTool{definition: definition, schema: compiled, execute: tool.Execute})
}

func (r *Registry) RegisterRemote(definition core.ToolDef, provider ToolProvider) error {
	if provider == nil {
		return errors.New("tool provider is nil")
	}
	compiled, err := compileSchema(definition.InputSchema)
	if err != nil {
		return fmt.Errorf("tool %q has invalid JSON Schema: %w", definition.Name, err)
	}
	return r.register(registeredTool{
		definition: definition,
		schema:     compiled,
		execute: func(ctx context.Context, input json.RawMessage) (json.RawMessage, error) {
			return provider.Execute(ctx, definition.Name, input)
		},
	})
}

func (r *Registry) register(item registeredTool) error {
	definition := item.definition
	if !validName.MatchString(definition.Name) {
		return fmt.Errorf("tool name %q is invalid", definition.Name)
	}
	if definition.Name == "ask_user" || definition.Name == "finish" {
		return fmt.Errorf("tool name %q is reserved", definition.Name)
	}
	if len(definition.InputSchema) > maxSchemaBytes {
		return fmt.Errorf("tool %q schema exceeds %d bytes", definition.Name, maxSchemaBytes)
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, exists := r.items[definition.Name]; exists {
		return fmt.Errorf("tool %q is already registered", definition.Name)
	}
	r.items[definition.Name] = item
	return nil
}

func (r *Registry) Discover() []core.ToolDef {
	r.mu.RLock()
	defer r.mu.RUnlock()
	definitions := make([]core.ToolDef, 0, len(r.items))
	for _, item := range r.items {
		definitions = append(definitions, item.definition)
	}
	slices.SortFunc(definitions, func(a, b core.ToolDef) int { return strings.Compare(a.Name, b.Name) })
	return definitions
}

func (r *Registry) Execute(ctx context.Context, call core.ToolCall) (core.ToolResult, error) {
	r.mu.RLock()
	tool, ok := r.items[call.Name]
	limiter := r.limiters[call.Name]
	r.mu.RUnlock()
	if !ok {
		err := fmt.Errorf("unknown tool %q", call.Name)
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}, err
	}
	if limiter != nil {
		if err := limiter.Wait(ctx); err != nil {
			return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}, err
		}
	}
	if err := validateArguments(tool.schema, call.Arguments); err != nil {
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}, err
	}
	output, err := tool.execute(ctx, call.Arguments)
	result := core.ToolResult{CallID: call.ID, Name: call.Name, Output: output}
	if err != nil {
		result.Error = err.Error()
		return result, err
	}
	return result, nil
}

func (r *Registry) SetRateLimit(name string, ratePerSecond float64, burst int) error {
	if ratePerSecond < 0 || burst < 0 {
		return errors.New("tool rate limit cannot be negative")
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, ok := r.items[name]; !ok {
		return fmt.Errorf("unknown tool %q", name)
	}
	if ratePerSecond == 0 {
		delete(r.limiters, name)
		return nil
	}
	if burst < 1 {
		burst = 1
	}
	r.limiters[name] = rate.NewLimiter(rate.Limit(ratePerSecond), burst)
	return nil
}

func ValidateArguments(schemaJSON, arguments json.RawMessage) error {
	compiled, err := compileSchema(schemaJSON)
	if err != nil {
		return err
	}
	return validateArguments(compiled, arguments)
}

func validateArguments(compiled *jsonschema.Schema, arguments json.RawMessage) error {
	var input any
	if err := json.Unmarshal(arguments, &input); err != nil {
		return fmt.Errorf("arguments are not valid JSON: %w", err)
	}
	return compiled.Validate(input)
}

func (r *Registry) ExecuteAll(ctx context.Context, calls []core.ToolCall, parallelism int) []core.ToolResult {
	return r.ExecuteAllWithHook(ctx, calls, parallelism, nil)
}

func (r *Registry) ExecuteAllWithHook(ctx context.Context, calls []core.ToolCall, parallelism int, completed func(int, core.ToolResult, time.Duration)) []core.ToolResult {
	results := make([]core.ToolResult, len(calls))
	if parallelism < 1 {
		parallelism = 1
	}
	semaphore := make(chan struct{}, parallelism)
	var group errgroup.Group
	for i := range calls {
		group.Go(func() error {
			select {
			case semaphore <- struct{}{}:
				defer func() { <-semaphore }()
			case <-ctx.Done():
				results[i] = core.ToolResult{CallID: calls[i].ID, Name: calls[i].Name, Error: ctx.Err().Error()}
				if completed != nil {
					completed(i, results[i], 0)
				}
				return nil
			}
			started := time.Now()
			result := r.executeCall(ctx, calls[i])
			results[i] = result
			if completed != nil {
				completed(i, result, time.Since(started))
			}
			return nil
		})
	}
	_ = group.Wait()
	return results
}

// executeCall converts panics inside a tool into error results so one bad tool
// cannot kill the errgroup goroutine and with it the whole process.
func (r *Registry) executeCall(ctx context.Context, call core.ToolCall) (result core.ToolResult) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = core.ToolResult{CallID: call.ID, Name: call.Name, Error: fmt.Sprintf("panic: %v", recovered)}
		}
	}()
	result, err := r.Execute(ctx, call)
	if err != nil && result.Error == "" {
		result.Error = err.Error()
	}
	return result
}

func compileSchema(raw json.RawMessage) (*jsonschema.Schema, error) {
	if len(raw) == 0 || len(raw) > maxSchemaBytes || !json.Valid(raw) {
		return nil, errors.New("schema must be valid JSON under the size limit")
	}
	var document any
	if err := json.Unmarshal(raw, &document); err != nil {
		return nil, err
	}
	compiler := jsonschema.NewCompiler()
	if err := compiler.AddResource("urn:market-agent:tool-schema", document); err != nil {
		return nil, err
	}
	return compiler.Compile("urn:market-agent:tool-schema")
}
