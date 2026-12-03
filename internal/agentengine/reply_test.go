// Ответ на вопрос опросника: проверка идентификаторов вопросов и вариантов.
package agentengine

import (
	"testing"

	"github.com/trash2bin/agentygo/core"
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

// TestValidateReplyAcceptsOwnWordsOnChoice: фронт может дать свой ответ словами —
// вместо выбора у одиночного вопроса и вместе с ним у множественного.
func TestValidateReplyAcceptsOwnWordsOnChoice(t *testing.T) {
	interaction := &core.Interaction{Questions: []core.Question{
		{ID: "color", Kind: core.QuestionSingleChoice, Required: true, Options: []core.Option{{ID: "red"}, {ID: "blue"}}},
	}}
	cases := []struct {
		name   string
		answer core.Answer
		ok     bool
	}{
		{"own words instead of one", core.Answer{QuestionID: "color", Text: "gold"}, true},
		{"own words with one", core.Answer{QuestionID: "color", Values: []string{"red"}, Text: "and gold"}, true},
		{"two options still rejected", core.Answer{QuestionID: "color", Values: []string{"red", "blue"}, Text: "x"}, false},
		{"empty answer rejected", core.Answer{QuestionID: "color"}, false},
	}
	for _, test := range cases {
		err := validateReply(interaction, core.Reply{Answers: []core.Answer{test.answer}})
		if test.ok && err != nil {
			t.Fatalf("%s: rejected: %v", test.name, err)
		}
		if !test.ok && err == nil {
			t.Fatalf("%s: accepted", test.name)
		}
	}
	multi := &core.Interaction{Questions: []core.Question{
		{ID: "tags", Kind: core.QuestionMultiChoice, Required: true, Options: []core.Option{{ID: "a"}, {ID: "b"}}},
	}}
	for _, answer := range []core.Answer{
		{QuestionID: "tags", Values: []string{"a"}, Text: "and c"},
		{QuestionID: "tags", Text: "c"},
	} {
		if err := validateReply(multi, core.Reply{Answers: []core.Answer{answer}}); err != nil {
			t.Fatalf("multi own words rejected: %v", err)
		}
	}
}
