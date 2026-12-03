package agentengine

import (
	"errors"
	"fmt"

	"github.com/trash2bin/agentygo/core"
)

func validateReply(interaction *core.Interaction, reply core.Reply) error {
	if interaction == nil {
		return errors.New("session has no pending interaction")
	}
	// отказ и свободный текст закрывают вызов без ответов: проверять нечего,
	// обязательные вопросы остаются без ответа по решению пользователя.
	if reply.Declined || reply.Text != "" {
		return nil
	}
	questions := make(map[string]core.Question, len(interaction.Questions))
	for _, question := range interaction.Questions {
		questions[question.ID] = question
	}
	answers := make(map[string]core.Answer, len(reply.Answers))
	for _, answer := range reply.Answers {
		if _, exists := questions[answer.QuestionID]; !exists {
			return fmt.Errorf("unknown question id %q", answer.QuestionID)
		}
		if _, duplicate := answers[answer.QuestionID]; duplicate {
			return fmt.Errorf("duplicate answer for question %q", answer.QuestionID)
		}
		answers[answer.QuestionID] = answer
	}
	for _, question := range interaction.Questions {
		answer, exists := answers[question.ID]
		if !exists {
			if question.Required {
				return fmt.Errorf("answer required for question %q", question.ID)
			}
			continue
		}
		switch question.Kind {
		case core.QuestionText:
			if answer.Text == "" || len(answer.Values) > 0 {
				return fmt.Errorf("question %q requires a text answer", question.ID)
			}
		case core.QuestionSingleChoice, core.QuestionMultiChoice:
			// фронт может прислать свой ответ словами вместо варианта или вместе с
			// ним: выбор одного варианта остаётся выбором одного, текст не мешает
			if len(answer.Values) == 0 && answer.Text == "" {
				return fmt.Errorf("question %q requires a selection or a text answer", question.ID)
			}
			if question.Kind == core.QuestionSingleChoice && len(answer.Values) > 1 {
				return fmt.Errorf("question %q takes a single selection", question.ID)
			}
			allowed := make(map[string]struct{}, len(question.Options))
			for _, option := range question.Options {
				allowed[option.ID] = struct{}{}
			}
			seen := make(map[string]struct{}, len(answer.Values))
			for _, value := range answer.Values {
				if _, ok := allowed[value]; !ok {
					return fmt.Errorf("unknown option %q for question %q", value, question.ID)
				}
				if _, duplicate := seen[value]; duplicate {
					return fmt.Errorf("duplicate option %q for question %q", value, question.ID)
				}
				seen[value] = struct{}{}
			}
		default:
			return fmt.Errorf("unsupported question kind %q", question.Kind)
		}
	}
	return nil
}
