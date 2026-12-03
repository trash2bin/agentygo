// Package control — контракт control-тулов агента (ask_user):
// структуры-аргументы, генерируемые схемы и хендлеры на узком интерфейсе сессии.
package control

import (
	"github.com/invopop/jsonschema"

	"github.com/trash2bin/agentygo/core"
)

// AskUserInput — аргументы ask_user; идентификатор опроса назначает runtime из
// идентификатора вызова, поэтому поля id в аргументах модели нет.
type AskUserInput struct {
	Title     string          `json:"title,omitempty"`
	Questions []core.Question `json:"questions" jsonschema:"minItems=1"`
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
