// Ответ на вопрос опросника: проверка идентификаторов вопросов и вариантов.
package agent

import (
	"testing"

	"market-agent/internal/core"
)

func TestValidateReplyChecksQuestionIDsAndOptions(t *testing.T) {
	interaction := &core.Interaction{Questions: []core.Question{
		{ID: "color", Kind: core.QuestionSingleChoice, Required: true, Options: []core.Option{{ID: "red"}, {ID: "blue"}}},
		{ID: "notes", Kind: core.QuestionText},
	}}
	if err := validateReply(interaction, core.Reply{Answers: []core.Answer{{QuestionID: "color", Values: []string{"green"}}}}); err == nil {
		t.Fatal("unknown option was accepted")
	}
	if err := validateReply(interaction, core.Reply{Answers: []core.Answer{{QuestionID: "color", Values: []string{"red"}}, {QuestionID: "notes", Text: "optional"}}}); err != nil {
		t.Fatalf("valid answers rejected: %v", err)
	}
	if err := validateReply(interaction, core.Reply{Text: "fallback text"}); err != nil {
		t.Fatalf("text fallback rejected: %v", err)
	}
	if err := validateReply(interaction, core.Reply{Declined: true}); err != nil {
		t.Fatalf("decline rejected: %v", err)
	}
}
