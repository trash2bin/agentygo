// Package control — контракт control-тулов агента (ask_user):
// структуры-аргументы, генерируемые схемы и хендлеры на узком интерфейсе сессии.
package control

import (
	"errors"

	"github.com/invopop/jsonschema"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/prompts"
)

// AskUserInput — аргументы ask_user; идентификатор опроса назначает runtime из
// идентификатора вызова, поэтому поля id в аргументах модели нет. Вопросы идут
// двумя списками: вид вопроса выводится из списка, а не из поля-дискриминатора.
type AskUserInput struct {
	Title    string                  `json:"title,omitempty"`
	FreeText []core.FreeTextQuestion `json:"free_text,omitempty" jsonschema:"minItems=1"`
	Choices  []core.ChoiceQuestion   `json:"choices,omitempty" jsonschema:"minItems=1"`
}

// JSONSchemaExtend требует хотя бы один вопрос: пустой опросник нечего показывать
// фронту, а из двух необязательных списков это не выводится.
func (AskUserInput) JSONSchemaExtend(s *jsonschema.Schema) {
	s.AnyOf = []*jsonschema.Schema{
		{Required: []string{"free_text"}},
		{Required: []string{"choices"}},
	}
}

// interaction собирает опросник и проверяет правило, невыразимое схемой:
// идентификаторы вопросов уникальны в пределах опросника, иначе ответ фронта
// неоднозначен.
func (in AskUserInput) interaction(callID string) (core.Interaction, error) {
	seen := make(map[string]struct{}, len(in.FreeText)+len(in.Choices))
	for _, question := range in.FreeText {
		if _, duplicate := seen[question.ID]; duplicate {
			return core.Interaction{}, errors.New(prompts.AskUserDuplicateQuestionID(question.ID))
		}
		seen[question.ID] = struct{}{}
	}
	for _, question := range in.Choices {
		if _, duplicate := seen[question.ID]; duplicate {
			return core.Interaction{}, errors.New(prompts.AskUserDuplicateQuestionID(question.ID))
		}
		seen[question.ID] = struct{}{}
	}
	return core.Interaction{ID: callID, Title: in.Title, FreeText: in.FreeText, Choices: in.Choices}, nil
}
