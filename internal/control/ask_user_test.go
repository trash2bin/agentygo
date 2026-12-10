package control

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"

	jsonschema "github.com/invopop/jsonschema"
	jsonschemav6 "github.com/santhosh-tekuri/jsonschema/v6"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/tools"
)

type fakeSession struct {
	pending []core.Interaction
}

func (s *fakeSession) SetPending(interaction core.Interaction) {
	s.pending = append(s.pending, interaction)
}

func newControlRegistry(t *testing.T, session Session) *tools.Registry {
	t.Helper()
	registry := tools.NewRegistry()
	if err := RegisterAll(registry, session); err != nil {
		t.Fatal(err)
	}
	return registry
}

func rejected(t *testing.T, registry *tools.Registry, call string) string {
	t.Helper()
	result, err := registry.Execute(context.Background(), core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(call)})
	if err == nil {
		t.Fatalf("call accepted: %+v", result)
	}
	if result.Error == "" {
		t.Fatalf("error result is empty for err %v", err)
	}
	return result.Error
}

func TestAskUserRejectsEmptyQuestionID(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"free_text":[{"id":"","title":"Title"}]}`)
	if !strings.Contains(message, "/free_text/0/id") || !strings.Contains(message, "minLength") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyQuestionTitle(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"free_text":[{"id":"q","title":""}]}`)
	if !strings.Contains(message, "/free_text/0/title") || !strings.Contains(message, "minLength") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyOptionID(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"choices":[{"id":"q","title":"Pick","options":[{"id":"","label":"Red"}]}]}`)
	if !strings.Contains(message, "/choices/0/options/0/id") || !strings.Contains(message, "minLength") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyOptionLabel(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"choices":[{"id":"q","title":"Pick","options":[{"id":"red","label":""}]}]}`)
	if !strings.Contains(message, "/choices/0/options/0/label") || !strings.Contains(message, "minLength") {
		t.Fatalf("message = %q", message)
	}
}

// Обязательность вариантов у выбора выражена обычным required: отказ указывает
// на конкретное поле списка выбора, а не на невыполненное условие.
func TestAskUserRejectsChoiceWithoutOptions(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"choices":[{"id":"color","title":"Pick a color"}]}`)
	if !strings.Contains(message, "missing property 'options'") || !strings.Contains(message, "/choices/0") {
		t.Fatalf("message = %q", message)
	}
}

func TestAskUserRejectsEmptyQuestionnaire(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{}`)
	if !strings.Contains(message, "anyOf") || !strings.Contains(message, "missing property 'free_text'") {
		t.Fatalf("message = %q", message)
	}
}

// Поле kind осталось только у старой формы: для новой это поле вне схемы.
func TestAskUserRejectsKindField(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"free_text":[{"id":"q","kind":"text","title":"Title"}]}`)
	if !strings.Contains(message, "additional properties 'kind' not allowed") {
		t.Fatalf("message = %q", message)
	}
}

// Идентификаторы уникальны в пределах опросника: схема это правило не выражает,
// поэтому отказ приходит из хендлера текстом из источника промптов.
func TestAskUserRejectsDuplicateQuestionID(t *testing.T) {
	session := &fakeSession{}
	message := rejected(t, newControlRegistry(t, session), `{"free_text":[{"id":"q","title":"One"}],"choices":[{"id":"q","title":"Two","options":[{"id":"a","label":"A"}]}]}`)
	if message != prompts.AskUserDuplicateQuestionID("q") {
		t.Fatalf("message = %q", message)
	}
	if len(session.pending) != 0 {
		t.Fatalf("rejected call parked the session: %+v", session)
	}
}

func TestAskUserRejectedCallNeverReachesHandler(t *testing.T) {
	session := &fakeSession{}
	registry := newControlRegistry(t, session)
	rejected(t, registry, `{}`)
	if len(session.pending) != 0 {
		t.Fatalf("handler ran on rejected call: %+v", session)
	}
}

// Валидный вызов не ждёт ответа в горутине: он объявляет ожидаемый ввод
// и возвращает сентинел парковки.
func TestAskUserValidCallParksSession(t *testing.T) {
	session := &fakeSession{}
	registry := newControlRegistry(t, session)
	_, err := registry.Execute(context.Background(), core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{"free_text":[{"id":"q","title":"Question?"}]}`)})
	if !errors.Is(err, ErrParked) {
		t.Fatalf("valid call error = %v, want ErrParked", err)
	}
	if len(session.pending) != 1 || session.pending[0].ID != "ask-1" {
		t.Fatalf("interaction id not filled from call id: %+v", session.pending)
	}
}

func inputSchema(t *testing.T) (*jsonschema.Schema, json.RawMessage) {
	t.Helper()
	reflector := &jsonschema.Reflector{DoNotReference: true, Anonymous: true}
	schema := reflector.ReflectFromType(reflect.TypeFor[AskUserInput]())
	raw, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	return schema, raw
}

func compiledInputSchema(t *testing.T) *jsonschemav6.Schema {
	t.Helper()
	_, raw := inputSchema(t)
	compiler := jsonschemav6.NewCompiler()
	var document any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	if err := compiler.AddResource("urn:market-agent:ask-user", document); err != nil {
		t.Fatalf("add resource: %v", err)
	}
	compiled, err := compiler.Compile("urn:market-agent:ask-user")
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	return compiled
}

func TestAskUserSchemaWithoutRefsCompiles(t *testing.T) {
	schema, raw := inputSchema(t)
	if schema.Ref != "" || len(schema.Definitions) != 0 {
		t.Fatalf("schema references definitions: ref=%q defs=%d", schema.Ref, len(schema.Definitions))
	}
	if strings.Contains(string(raw), `"$ref"`) || strings.Contains(string(raw), `"$defs"`) {
		t.Fatalf("schema contains $ref/$defs: %s", raw)
	}
	_ = compiledInputSchema(t)
}

// Схема опроса не содержит условных конструкций: правило «у выбора есть варианты»
// видно модели как обычная обязательность поля.
func TestAskUserSchemaHasNoConditionalKeywords(t *testing.T) {
	schema, raw := inputSchema(t)
	for _, keyword := range []string{`"if"`, `"then"`, `"else"`, `"oneOf"`, `"not"`} {
		if strings.Contains(string(raw), keyword) {
			t.Fatalf("schema contains %s: %s", keyword, raw)
		}
	}
	if len(schema.AnyOf) != 2 {
		t.Fatalf("root anyOf = %+v, want two branches", schema.AnyOf)
	}
	choices, ok := schema.Properties.Get("choices")
	if !ok || choices.Items == nil {
		t.Fatal("choices items missing")
	}
	if choices.MinItems == nil || *choices.MinItems != 1 {
		t.Fatalf("choices minItems = %v, want 1", choices.MinItems)
	}
	options, ok := choices.Items.Properties.Get("options")
	if !ok || options.MinItems == nil || *options.MinItems != 1 {
		t.Fatalf("choices.options = %+v, want minItems 1", options)
	}
	if !slices.Contains(choices.Items.Required, "options") {
		t.Fatalf("choices required = %v, want options", choices.Items.Required)
	}
}

func validateInput(t *testing.T, call string) error {
	t.Helper()
	var input any
	if err := json.Unmarshal([]byte(call), &input); err != nil {
		t.Fatalf("decode call: %v", err)
	}
	return compiledInputSchema(t).Validate(input)
}

func TestAskUserSchemaRequiredSemantics(t *testing.T) {
	schema, _ := inputSchema(t)
	if len(schema.Required) != 0 {
		t.Fatalf("root required = %v, want none: at least one list is required via anyOf", schema.Required)
	}
	if _, ok := schema.Properties.Get("id"); ok {
		t.Fatal("interaction id must not be a model field: it is assigned from the call id")
	}
	for _, name := range []string{"free_text", "choices"} {
		questions, ok := schema.Properties.Get(name)
		if !ok || questions.Items == nil {
			t.Fatalf("%s items missing", name)
		}
		for _, field := range []string{"id", "title"} {
			if !slices.Contains(questions.Items.Required, field) {
				t.Errorf("%s required = %v, want %q", name, questions.Items.Required, field)
			}
		}
	}
	choices, _ := schema.Properties.Get("choices")
	options, _ := choices.Items.Properties.Get("options")
	for _, name := range []string{"id", "label"} {
		if !slices.Contains(options.Items.Required, name) {
			t.Errorf("option required = %v, want %q", options.Items.Required, name)
		}
	}
}

func TestAskUserSchemaValidatesFixtureCall(t *testing.T) {
	minimal := `{"free_text":[{"id":"q","title":"Question?"}]}`
	if err := validateInput(t, minimal); err != nil {
		t.Fatalf("minimal fixture call rejected: %v", err)
	}
	if err := validateInput(t, `{}`); err == nil {
		t.Fatal("call without questions accepted")
	}
}

var updateSchemas = flag.Bool("update", false, "rewrite schema snapshots from the current structs")

// goldenSchemas — каждая сгенерированная typed-схема обязана иметь снапшот.
var goldenSchemas = []struct {
	name   string
	schema func() (json.RawMessage, error)
}{
	{"ask_user", func() (json.RawMessage, error) { return tools.SchemaOf[AskUserInput]() }},
}

func TestGoldenSchemas(t *testing.T) {
	for _, entry := range goldenSchemas {
		t.Run(entry.name, func(t *testing.T) {
			raw, err := entry.schema()
			if err != nil {
				t.Fatalf("generate schema: %v", err)
			}
			path := filepath.Join("testdata", entry.name+".json")
			if *updateSchemas {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatalf("create testdata: %v", err)
				}
				pretty := &bytes.Buffer{}
				if err := json.Indent(pretty, raw, "", "  "); err != nil {
					t.Fatalf("indent schema: %v", err)
				}
				if err := os.WriteFile(path, append(pretty.Bytes(), '\n'), 0o644); err != nil {
					t.Fatalf("write snapshot: %v", err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read snapshot: %v", err)
			}
			if !jsonEqual(raw, want) {
				t.Fatalf("schema drifted from snapshot %s:\ngot:  %s\nwant: %s\nupdate the snapshot: go test ./internal/agent/control/ -update", path, raw, want)
			}
		})
	}
}

func jsonEqual(got, want []byte) bool {
	var a, b bytes.Buffer
	if err := json.Compact(&a, got); err != nil {
		return false
	}
	if err := json.Compact(&b, want); err != nil {
		return false
	}
	return bytes.Equal(a.Bytes(), b.Bytes())
}

// Идентификатор опроса назначает runtime: присланное моделью поле отклоняется схемой.
func TestAskUserRejectsModelChosenID(t *testing.T) {
	message := rejected(t, newControlRegistry(t, &fakeSession{}), `{"id":"model-chosen","free_text":[{"id":"q","title":"Question?"}]}`)
	if !strings.Contains(message, "additional properties 'id' not allowed") {
		t.Errorf("rejection does not point at the model-chosen field: %q", message)
	}
}

// Модель читает Description как есть: кириллица здесь регрессия контракта.
func TestAskUserDescriptionIsEnglishFromPrompts(t *testing.T) {
	want := prompts.AskUserDescription()
	definition, ok := newControlRegistry(t, &fakeSession{}).Definition("ask_user")
	if !ok {
		t.Fatal("ask_user is not registered")
	}
	if definition.Description != want {
		t.Fatalf("description is not taken from prompts:\ngot=%q\nwant=%q", definition.Description, want)
	}
	for _, r := range definition.Description {
		if r >= 0x400 && r <= 0x4FF {
			t.Fatalf("description contains Cyrillic: %q", definition.Description)
		}
	}
}
