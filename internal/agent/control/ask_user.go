// Package control — контракт control-тулов агента (ask_user, finish):
// структуры-аргументы, генерируемые схемы и хендлеры на узком интерфейсе сессии.
package control

import (
	"github.com/invopop/jsonschema"

	"market-agent/internal/core"
)

// AskUserInput — аргументы ask_user; источник истины опросника core.Interaction.
type AskUserInput struct {
	core.Interaction
}

// JSONSchemaExtend добавляет условие, которое не выводится из типов:
// вопрос с выбором обязан иметь непустой список вариантов.
func (AskUserInput) JSONSchemaExtend(s *jsonschema.Schema) {
	questions, ok := s.Properties.Get("questions")
	if !ok || questions.Items == nil || questions.Items.Properties == nil {
		return
	}
	minItems := uint64(1)
	kind := &jsonschema.Schema{Enum: []any{string(core.QuestionSingleChoice), string(core.QuestionMultiChoice)}}
	condition := &jsonschema.Schema{Properties: jsonschema.NewProperties(), Required: []string{"kind"}}
	condition.Properties.Set("kind", kind)
	requireOptions := &jsonschema.Schema{Properties: jsonschema.NewProperties(), Required: []string{"options"}}
	requireOptions.Properties.Set("options", &jsonschema.Schema{MinItems: &minItems})
	questions.Items.If = condition
	questions.Items.Then = requireOptions
}
