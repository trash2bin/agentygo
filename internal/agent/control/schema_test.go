package control

import (
	"encoding/json"
	"reflect"
	"slices"
	"strings"
	"testing"

	jsonschema "github.com/invopop/jsonschema"
	jsonschemav6 "github.com/santhosh-tekuri/jsonschema/v6"
)

func spikeSchema(t *testing.T) (*jsonschema.Schema, json.RawMessage) {
	t.Helper()
	reflector := &jsonschema.Reflector{DoNotReference: true, Anonymous: true}
	schema := reflector.ReflectFromType(reflect.TypeOf(AskUserInput{}))
	raw, err := json.Marshal(schema)
	if err != nil {
		t.Fatalf("marshal schema: %v", err)
	}
	return schema, raw
}

func compiledSpike(t *testing.T) *jsonschemav6.Schema {
	t.Helper()
	_, raw := spikeSchema(t)
	compiler := jsonschemav6.NewCompiler()
	var document any
	if err := json.Unmarshal(raw, &document); err != nil {
		t.Fatalf("decode schema: %v", err)
	}
	if err := compiler.AddResource("urn:market-agent:spike", document); err != nil {
		t.Fatalf("add resource: %v", err)
	}
	compiled, err := compiler.Compile("urn:market-agent:spike")
	if err != nil {
		t.Fatalf("compile schema: %v", err)
	}
	return compiled
}

func TestSpikeSchemaWithoutRefsCompiles(t *testing.T) {
	schema, raw := spikeSchema(t)
	if schema.Ref != "" || len(schema.Definitions) != 0 {
		t.Fatalf("schema references definitions: ref=%q defs=%d", schema.Ref, len(schema.Definitions))
	}
	if strings.Contains(string(raw), `"$ref"`) || strings.Contains(string(raw), `"$defs"`) {
		t.Fatalf("schema contains $ref/$defs: %s", raw)
	}
	_ = compiledSpike(t)
}

func TestSpikeSchemaCoversEnumAndChoiceCondition(t *testing.T) {
	schema, _ := spikeSchema(t)
	questions, ok := schema.Properties.Get("questions")
	if !ok {
		t.Fatal("questions property missing")
	}
	if questions.MinItems == nil || *questions.MinItems != 1 {
		t.Fatalf("questions minItems = %v, want 1", questions.MinItems)
	}
	item := questions.Items
	if item == nil {
		t.Fatal("questions items missing")
	}
	kind, ok := item.Properties.Get("kind")
	if !ok || len(kind.Enum) != 3 {
		t.Fatalf("kind enum = %+v, want 3 values", kind.Enum)
	}
	if item.If == nil || item.Then == nil {
		t.Fatalf("choice condition missing: if=%+v then=%+v", item.If, item.Then)
	}
	options, ok := item.Then.Properties.Get("options")
	if !ok || options.MinItems == nil || *options.MinItems != 1 {
		t.Fatalf("then.options = %+v, want minItems 1", options)
	}
}

func validateSpike(t *testing.T, call string) error {
	t.Helper()
	var input any
	if err := json.Unmarshal([]byte(call), &input); err != nil {
		t.Fatalf("decode call: %v", err)
	}
	return compiledSpike(t).Validate(input)
}

func TestSpikeSchemaRequiredSemantics(t *testing.T) {
	schema, _ := spikeSchema(t)
	if len(schema.Required) != 1 || schema.Required[0] != "questions" {
		t.Fatalf("root required = %v, want [questions]", schema.Required)
	}
	if _, ok := schema.Properties.Get("id"); ok {
		t.Fatal("interaction id must not be a model field: it is assigned from the call id")
	}
	questions, _ := schema.Properties.Get("questions")
	item := questions.Items
	for _, name := range []string{"id", "kind", "title"} {
		found := slices.Contains(item.Required, name)
		if !found {
			t.Errorf("question required = %v, want %q", item.Required, name)
		}
	}
	if slices.Contains(schema.Required, "id") {
		t.Fatal("interaction id must be optional: it is filled from the call id")
	}
	options, _ := item.Properties.Get("options")
	for _, name := range []string{"id", "label"} {
		if !slices.Contains(options.Items.Required, name) {
			t.Errorf("option required = %v, want %q", options.Items.Required, name)
		}
	}
}

func TestSpikeSchemaValidatesFixtureCall(t *testing.T) {
	minimal := `{"questions":[{"id":"q","kind":"text","title":"Question?"}]}`
	if err := validateSpike(t, minimal); err != nil {
		t.Fatalf("minimal fixture call rejected: %v", err)
	}
	if err := validateSpike(t, `{}`); err == nil {
		t.Fatal("call without questions accepted")
	}
}
