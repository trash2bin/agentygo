package tools

import (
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

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/prompts"
)

type ToolProvider interface {
	Discover(context.Context, []string) ([]core.ToolDef, error)
	Execute(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

type registeredTool struct {
	definition core.ToolDef
	schema     *jsonschema.Schema
	// control: исполнение вне квот/лимитов и учёта usage.
	control bool
	execute func(context.Context, core.ToolCall) (json.RawMessage, error)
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
	schema := reflector.ReflectFromType(reflect.TypeFor[In]())
	raw, err := json.Marshal(schema)
	if err != nil {
		return nil, err
	}
	if len(raw) > maxSchemaBytes {
		return nil, errors.New("schema exceeds size limit")
	}
	return raw, nil
}

// Typed описание типизированного тула: схема генерируется из In, Out уходит в tool_result.
type Typed[In, Out any] struct {
	Name        string
	Description string
	// Control метка control-тула: исполнение вне квот/лимитов и учёта usage.
	Control bool
	// TimeoutMillis сколько тул может исполняться: > 0 предел, < 0 без ограничения
	// (предел задаёт сторож длительности сессии), 0 не объявлено и тул не регистрируется.
	// Для control-тула не применяется.
	TimeoutMillis int
	// MaxArgumentsBytes сколько терпят аргументы вызова: ≤ 0 не объявлено, ядро не
	// ограничивает.
	MaxArgumentsBytes int
	// CallLimit лимит вызовов тула в сессии: ≤ 0 не объявлен и действует лимит турнов сессии.
	CallLimit int
	Handler   func(ctx context.Context, callID string, in In) (Out, error)
}

// Register добавляет typed-тулз: схема компилируется один раз при регистрации,
// вызов проходит валидацию → unmarshal → хендлер → marshal результата.
func Register[In, Out any](r *Registry, tool Typed[In, Out]) error {
	if tool.Handler == nil {
		return errors.New("tool handler is nil")
	}
	// занятое имя отбивается до генерации схемы: иначе оператор увидит не причину отказа
	if err := r.nameTaken(tool.Name); err != nil {
		return err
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
		definition: core.ToolDef{
			Name: tool.Name, Description: tool.Description, InputSchema: raw,
			CallLimit: tool.CallLimit, TimeoutMillis: tool.TimeoutMillis, MaxArgumentsBytes: tool.MaxArgumentsBytes,
		},
		schema:  compiled,
		control: tool.Control,
		execute: func(ctx context.Context, call core.ToolCall) (json.RawMessage, error) {
			var in In
			if err := json.Unmarshal(call.Arguments, &in); err != nil {
				return nil, fmt.Errorf("invalid arguments: %w", err)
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

// Provider адаптер реестра типизированных тулов к ToolProvider: набор принадлежит
// тому, кто собрал реестр, поэтому контекст и источники ему не нужны, а описания
// отдаются в порядке имени. Реестр собирается на сессию: повторная сборка набора на
// том же реестре отбивается занятым именем.
type Provider struct{ registry *Registry }

func NewProvider(registry *Registry) Provider { return Provider{registry: registry} }

func (p Provider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return p.registry.Discover(), nil
}

func (p Provider) Execute(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error) {
	result, err := p.registry.Execute(ctx, core.ToolCall{Name: name, Arguments: arguments})
	if err != nil {
		return nil, err
	}
	return result.Output, nil
}

func (r *Registry) RegisterRemote(definition core.ToolDef, provider ToolProvider) error {
	if provider == nil {
		return errors.New("tool provider is nil")
	}
	// занятое имя отбивается до компиляции схемы: иначе оператор увидит не причину отказа
	if err := r.nameTaken(definition.Name); err != nil {
		return err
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

// отбивает занятое имя раньше прочих проверок; окончательное решение принимает register под блокировкой
func (r *Registry) nameTaken(name string) error {
	r.mu.RLock()
	defer r.mu.RUnlock()
	if _, exists := r.items[name]; exists {
		return fmt.Errorf("tool %q is already registered", name)
	}
	return nil
}

func (r *Registry) register(item registeredTool) error {
	definition := item.definition
	if !validName.MatchString(definition.Name) {
		return fmt.Errorf("tool name %q is invalid", definition.Name)
	}
	if !item.control && definition.TimeoutMillis == 0 {
		return fmt.Errorf("tool %q must declare timeout_millis", definition.Name)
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

// IsControl true, если name зарегистрирован как control-тул.
func (r *Registry) IsControl(name string) bool {
	r.mu.RLock()
	defer r.mu.RUnlock()
	item, ok := r.items[name]
	return ok && item.control
}

func (r *Registry) Execute(ctx context.Context, call core.ToolCall) (core.ToolResult, error) {
	r.mu.RLock()
	tool, ok := r.items[call.Name]
	limiter := r.limiters[call.Name]
	r.mu.RUnlock()
	if !ok {
		err := failureError(core.ToolFailureUnknownTool, errors.New(prompts.ToolUnknown(call.Name)))
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}, err
	}
	// предел аргументов объявляет поставщик тула: у ядра своего значения нет, поэтому
	// без объявления проверки не происходит
	if limit := tool.definition.MaxArgumentsBytes; limit > 0 && len(call.Arguments) > limit {
		err := failureError(core.ToolFailureArgumentsTooLarge, errors.New(prompts.ToolArgumentsTooLarge(call.Name, limit)))
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}, err
	}
	if err := validateArguments(tool.schema, call.Arguments); err != nil {
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}, err
	}
	// сторож частоты стоит после проверок: отклонённый вызов не занимает место в
	// очереди тех, что дойдут до исполнения
	if limiter != nil {
		if err := limiter.Wait(ctx); err != nil {
			err = classifyFailure(ctx, err)
			return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}, err
		}
	}
	output, err := r.run(ctx, tool, call)
	result := core.ToolResult{CallID: call.ID, Name: call.Name, Output: output}
	if err != nil {
		err = classifyFailure(ctx, err)
		result.Error = err.Error()
		return result, err
	}
	return result, nil
}

// ограничивает исполнение тула объявленным им временем; control-тул не ограничен:
// его долгое исполнение это ожидание пользователя, а не работа.
func (r *Registry) run(ctx context.Context, tool registeredTool, call core.ToolCall) (json.RawMessage, error) {
	if tool.control || tool.definition.TimeoutMillis < 1 {
		return tool.execute(ctx, call)
	}
	timeout := time.Duration(tool.definition.TimeoutMillis) * time.Millisecond
	limited, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	output, err := tool.execute(limited, call)
	if errors.Is(limited.Err(), context.DeadlineExceeded) && ctx.Err() == nil {
		return nil, failureError(core.ToolFailureTimeout, errors.New(prompts.ToolTimeout(call.Name, timeout)))
	}
	return output, err
}

// привязывает к ошибке причину, которую решило само ядро: текст ошибки остаётся текстом для модели и результатом вызова.
func failureError(failure core.ToolFailure, err error) error {
	return &core.ToolFailureError{Failure: failure, Err: err}
}

// доносит причину, уже объявленную раньше (таймаут), а остальное
// делит надвое: отменённый контекст сессии — отмена, прочие ошибки — хендлер тула.
func classifyFailure(ctx context.Context, err error) error {
	var typed *core.ToolFailureError
	if errors.As(err, &typed) {
		return err
	}
	if ctx.Err() != nil {
		return failureError(core.ToolFailureCancelled, err)
	}
	return failureError(core.ToolFailureToolError, err)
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

// отдаёт модели полный verbose-лог v6: дерево причин с путём поля,
// локейшном ключевого слова схемы и формулировкой правила, без сокращений и локализации.
func validateArguments(compiled *jsonschema.Schema, arguments json.RawMessage) error {
	var input any
	if err := json.Unmarshal(arguments, &input); err != nil {
		return failureError(core.ToolFailureArgumentsInvalidJSON, fmt.Errorf("%s: %w", prompts.ToolArgsInvalidJson(argsSnippet(arguments)), err))
	}
	if err := compiled.Validate(input); err != nil {
		if validation, ok := errors.AsType[*jsonschema.ValidationError](err); ok {
			return failureError(core.ToolFailureSchemaViolation, errors.New(validation.GoString()))
		}
		return failureError(core.ToolFailureSchemaViolation, err)
	}
	return nil
}

func argsSnippet(raw json.RawMessage) string {
	if len(raw) > 512 {
		return fmt.Sprintf("%q...", raw[:512])
	}
	return fmt.Sprintf("%q", raw)
}

func (r *Registry) ExecuteAllWithHook(
	ctx context.Context,
	calls []core.ToolCall,
	parallelism int,
	completed func(int, core.ToolResult, core.ToolFailure, time.Duration),
) []core.ToolResult {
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
					completed(i, results[i], core.ToolFailureCancelled, 0)
				}
				return nil
			}
			started := time.Now()
			result, failure := r.executeCall(ctx, calls[i])
			results[i] = result
			if completed != nil {
				completed(i, result, failure, time.Since(started))
			}
			return nil
		})
	}
	_ = group.Wait()
	return results
}

// executeCall converts panics inside a tool into error results so one bad tool
// cannot kill the errgroup goroutine and with it the whole process.
func (r *Registry) executeCall(ctx context.Context, call core.ToolCall) (result core.ToolResult, failure core.ToolFailure) {
	defer func() {
		if recovered := recover(); recovered != nil {
			result = core.ToolResult{CallID: call.ID, Name: call.Name, Error: fmt.Sprintf("panic: %v", recovered)}
			failure = core.ToolFailureToolError
		}
	}()
	result, err := r.Execute(ctx, call)
	if err != nil {
		if result.Error == "" {
			result.Error = err.Error()
		}
		failure = core.FailureOf(err)
	}
	return result, failure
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
