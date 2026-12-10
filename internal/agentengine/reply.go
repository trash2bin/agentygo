package agentengine

import (
	"errors"
	"fmt"

	"github.com/trash2bin/agentygo/core"
)

// questionSpec сводит оба списка опросника к одному виду: nil choice означает
// вопрос свободного текста.
type questionSpec struct {
	choice   *core.ChoiceQuestion
	required bool
}

func validateReply(interaction *core.Interaction, reply core.Reply) error {
	if interaction == nil {
		return errors.New("session has no pending interaction")
	}
	// отказ и свободный текст закрывают вызов без ответов: проверять нечего,
	// обязательные вопросы остаются без ответа по решению пользователя.
	if reply.Declined || reply.Text != "" {
		return nil
	}
	specs := make(map[string]questionSpec, len(interaction.FreeText)+len(interaction.Choices))
	for i := range interaction.FreeText {
		question := interaction.FreeText[i]
		specs[question.ID] = questionSpec{required: question.Required}
	}
	for i := range interaction.Choices {
		question := interaction.Choices[i]
		specs[question.ID] = questionSpec{choice: &interaction.Choices[i], required: question.Required}
	}
	answers := make(map[string]core.Answer, len(reply.Answers))
	for _, answer := range reply.Answers {
		if _, exists := specs[answer.QuestionID]; !exists {
			return fmt.Errorf("unknown question id %q", answer.QuestionID)
		}
		if _, duplicate := answers[answer.QuestionID]; duplicate {
			return fmt.Errorf("duplicate answer for question %q", answer.QuestionID)
		}
		answers[answer.QuestionID] = answer
	}
	for _, question := range interaction.FreeText {
		answer, exists := answers[question.ID]
		if !exists {
			if question.Required {
				return fmt.Errorf("answer required for question %q", question.ID)
			}
			continue
		}
		if answer.Text == "" || len(answer.Values) > 0 {
			return fmt.Errorf("question %q requires a text answer", question.ID)
		}
	}
	for _, question := range interaction.Choices {
		answer, exists := answers[question.ID]
		if !exists {
			if question.Required {
				return fmt.Errorf("answer required for question %q", question.ID)
			}
			continue
		}
		if err := checkChoiceAnswer(question, answer); err != nil {
			return err
		}
	}
	return nil
}

func checkChoiceAnswer(question core.ChoiceQuestion, answer core.Answer) error {
	// фронт может прислать свой ответ словами вместо варианта или вместе с
	// ним: выбор одного варианта остаётся выбором одного, текст не мешает
	if len(answer.Values) == 0 && answer.Text == "" {
		return fmt.Errorf("question %q requires a selection or a text answer", question.ID)
	}
	if !question.Multiple && len(answer.Values) > 1 {
		return fmt.Errorf("question %q takes a single selection", question.ID)
	}
	allowed := make(map[string]struct{}, len(question.Options))
	for _, option := range question.Options {
		allowed[option.ID] = struct{}{}
	}
	picked := make(map[string]struct{}, len(answer.Values))
	for _, value := range answer.Values {
		if _, ok := allowed[value]; !ok {
			return fmt.Errorf("unknown option %q for question %q", value, question.ID)
		}
		if _, duplicate := picked[value]; duplicate {
			return fmt.Errorf("duplicate option %q for question %q", value, question.ID)
		}
		picked[value] = struct{}{}
	}
	return nil
}
