package tools

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"

	invopop "github.com/invopop/jsonschema"
	"github.com/santhosh-tekuri/jsonschema/v6"
	"golang.org/x/sync/errgroup"
	"golang.org/x/time/rate"

	"market-agent/internal/core"
)

type ToolProvider interface {
	Discover(context.Context, []string) ([]core.ToolDef, error)
	Execute(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

// ControlMeta — метка control-тула: исполнение вне квот/лимитов и учёта usage.
type ControlMeta struct {
	// Terminal: завершает сессию, валиден только как единственный вызов ответа.
	Terminal bool
	// Reject — текст результата, когда terminal-тулз вызван не один.
	Reject string
}

type registeredTool struct {
	definition core.ToolDef
	schema     *jsonschema.Schema
	control    *ControlMeta
	mapError   func(error) error
	execute    func(context.Context, core.ToolCall) (json.RawMessage, error)
}

type Registry struct {
	mu       sync.RWMutex
	items    map[string]registeredTool
	limiters map[string]*rate.Limiter
}

var validName = regexp.MustCompile(`^[a-zA-Z0-9_-]{1,64}$`)

const maxSchemaBytes = 64 << 10

func NewRegistry() *Registry {
	return &Registry{items: make(map[string]registeredTool), limiters: make(map[string]*rate.Limiter)}
}

// SchemaOf строит JSON Schema аргументов In рефлексией: без $ref/$defs, чужие поля запрещены.
func SchemaOf[In any]() (json.RawMessage, error) {
	reflector := &invopop.Reflector{DoNotReference: true, Anonymous: true}
	schema := reflector.ReflectFromType(reflect.TypeOf((*In)(nil)).Elem())
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSchemaBytes {
		return nil, errors.New("schema exceeds size limit")
	}
	return raw, nil
}

// Typed — описание типизированного тула: схема генерируется из In, Out уходит в tool_result.
type Typed[In, Out any] struct {
	Name        string
	Description string
	Control     *ControlMeta
	// MapError переводит ошибки валидации в сообщение, которое модель получит в результате.
	MapError func(error) error
	Handler  func(ctx context.Context, callID string, in In) (Out, error)
}

// Register добавляет typed-тулз: схема компилируется один раз при регистрации,
// вызов проходит валидацию → строгий unmarshal → хендлер → marshal результата.
func Register[In, Out any](r *Registry, tool Typed[In, Out]) error {
	if tool.Handler == nil {
		return errors.New("tool handler is nil")
	}
	raw, err := SchemaOf[In]()
	if err != nil {
		return fmt.Errorf("tool %q schema generation failed: %w", tool.Name, err)
	}
	compiled, err := compileSchema(raw)
	if err != nil {
		return fmt.Errorf("tool %q has invalid JSON Schema: %w", tool.Name, err)
	}
	return r.register(registeredTool{
		definition: core.ToolDef{Name: tool.Name, Description: tool.Description, InputSchema: raw},
		schema:     compiled,
		control:    tool.Control,
		mapError:   tool.MapError,
		execute: func(ctx context.Context, call core.ToolCall) (json.RawMessage, error) {
			var in In
			decoder := json.NewDecoder(bytes.NewReader(call.Arguments))
			decoder.DisallowUnknownFields()
			if err := decoder.Decode(&in); err != nil {
				return nil, fmt.Errorf("некорректные аргументы: %w", err)
			}
			out, err := tool.Handler(ctx, call.ID, in)
			if err != nil {
				return nil, err
			}
			encoded, err := json.Marshal(out)
			if err != nil {
				return nil, fmt.Errorf("encode tool result: %w", err)
			}
			return encoded, nil
		},
	})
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
		execute: func(ctx context.Context, call core.ToolCall) (json.RawMessage, error) {
			return provider.Execute(ctx, definition.Name, call.Arguments)
		},
	})
}

func (r *Registry) register(item registeredTool) error {
	definition := item.definition
	if !validName.MatchString(definition.Name) {
		return fmt.Errorf("tool name %q is invalid", definition.Name)
	}
	if item.control == nil && (definition.Name == "ask_user" || definition.Name == "finish") {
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

// Definition возвращает описание зарегистрированного тула по имени.
func (r *Registry) Definition(name string) (core.ToolDef, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	item, ok := r.items[name]
	if !ok {
		return core.ToolDef{}, false
	}
	return item.definition, true
}

// Control возвращает метку control-тула; для обычных и неизвестных тулов — false.
func (r *Registry) Control(name string) (ControlMeta, bool) {
	r.mu.RLock()
	defer r.mu.RUnlock()
	item, ok := r.items[name]
	if !ok || item.control == nil {
		return ControlMeta{}, false
	}
	return *item.control, true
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
		if tool.mapError != nil {
			err = tool.mapError(err)
		}
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}, err
	}
	output, err := tool.execute(ctx, call)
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

func validateArguments(compiled *jsonschema.Schema, arguments json.RawMessage) error {
	var input any
	if err := json.Unmarshal(arguments, &input); err != nil {
		return fmt.Errorf("arguments are not valid JSON: %w", err)
	}
	return compiled.Validate(input)
}

// ValidateArguments компилирует схему на каждый вызов — используется только
// до перехода loop на typed-регистрацию, в горячем пути не применяется.
func ValidateArguments(schemaJSON, arguments json.RawMessage) error {
	compiled, err := compileSchema(schemaJSON)
	if err != nil {
		return err
	}
	return validateArguments(compiled, arguments)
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
