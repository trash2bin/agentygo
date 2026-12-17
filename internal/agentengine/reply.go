package agentengine

import (
	"fmt"

	"github.com/trash2bin/agentygo/core"
)

type questionSpec struct {
	choice   *core.ChoiceQuestion
	required bool
}

func invalidReply(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{core.ErrInvalidReply}, args...)...)
}

func validateReplyShape(reply core.Reply) error {
	if reply.Cancel {
		if reply.Declined || reply.Text != "" || len(reply.Answers) > 0 || len(reply.Payload) > 0 {
			return invalidReply("cancel cannot be combined with other outcomes")
		}
		return nil
	}
	if reply.Declined {
		if len(reply.Answers) > 0 || len(reply.Payload) > 0 {
			return invalidReply("decline cannot be combined with answers or payload")
		}
		return nil
	}
	outcomes := 0
	if reply.Text != "" {
		outcomes++
	}
	if len(reply.Answers) > 0 {
		outcomes++
	}
	if len(reply.Payload) > 0 {
		outcomes++
	}
	switch {
	case outcomes == 0:
		return invalidReply("reply is empty")
	case outcomes > 1:
		return invalidReply("reply mixes text, answers and payload")
	}
	return nil
}

// нормализует Reply по ожидающему опроснику и проверяет ответы.
func validateReply(interaction *core.Interaction, reply core.Reply) (core.Reply, error) {
	if interaction == nil {
		return core.Reply{}, invalidReply("session has no pending interaction")
	}
	if reply.Declined {
		return reply, nil
	}
	if reply.Text != "" && len(reply.Answers) == 0 && len(reply.Payload) == 0 {
		if len(interaction.FreeText) != 1 || len(interaction.Choices) != 0 {
			return core.Reply{}, invalidReply("text answer requires a single free-text question; use answers")
		}
		reply.Answers = []core.Answer{{QuestionID: interaction.FreeText[0].ID, Text: reply.Text}}
		reply.Text = ""
	}
	if len(reply.Payload) > 0 {
		if len(interaction.FreeText)+len(interaction.Choices) > 0 {
			return core.Reply{}, invalidReply("payload does not answer questions; use answers")
		}
		return reply, nil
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
			return core.Reply{}, invalidReply("unknown question id %q", answer.QuestionID)
		}
		if _, duplicate := answers[answer.QuestionID]; duplicate {
			return core.Reply{}, invalidReply("duplicate answer for question %q", answer.QuestionID)
		}
		answers[answer.QuestionID] = answer
	}
	for _, question := range interaction.FreeText {
		answer, exists := answers[question.ID]
		if !exists {
			if question.Required {
				return core.Reply{}, invalidReply("answer required for question %q", question.ID)
			}
			continue
		}
		if answer.Text == "" || len(answer.Values) > 0 {
			return core.Reply{}, invalidReply("question %q requires a text answer", question.ID)
		}
	}
	for _, question := range interaction.Choices {
		answer, exists := answers[question.ID]
		if !exists {
			if question.Required {
				return core.Reply{}, invalidReply("answer required for question %q", question.ID)
			}
			continue
		}
		if err := checkChoiceAnswer(question, answer); err != nil {
			return core.Reply{}, fmt.Errorf("%w: %w", core.ErrInvalidReply, err)
		}
	}
	return reply, nil
}

func checkChoiceAnswer(question core.ChoiceQuestion, answer core.Answer) error {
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
