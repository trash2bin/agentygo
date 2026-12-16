package prompts

import (
	"strings"
	"testing"
	"time"
)

// Exact equality is intentional: model-facing texts must not gain trailing
// whitespace or newlines, they land in tool_result and error strings verbatim.
func TestPromptTexts(t *testing.T) {
	cases := []struct {
		name string
		got  string
		want string
	}{
		{
			name: "WrapUp",
			got:  WrapUp(),
			want: "Give the user a concise answer using the information gathered so far. Do not call tools. State any important uncertainty or missing information.\n",
		},
		{
			name: "AskUserDescription",
			got:  AskUserDescription(),
			want: "Ask the user for missing information and wait for a reply. Put questions answered from a list of options into choices, and questions answered in the user's own words into free_text.",
		},
		{
			name: "ToolUnknown",
			got:  ToolUnknown("ghost_tool"),
			want: `unknown tool "ghost_tool"`,
		},
		{
			name: "ToolBudgetReached",
			got:  ToolBudgetReached(),
			want: "tool call budget reached",
		},
		{
			name: "ToolCallLimit",
			got:  ToolCallLimit("search_offers"),
			want: `call limit reached for "search_offers"`,
		},
		{
			name: "ToolArgumentsTooLarge",
			got:  ToolArgumentsTooLarge("write_file", 65536),
			want: `arguments for "write_file" exceed the declared limit of 65536 bytes; send a smaller call`,
		},
		{
			name: "ToolUnavailableFinal",
			got:  ToolUnavailableFinal(),
			want: "tools are unavailable on the final turn",
		},
		{
			name: "ToolArgsInvalidJson",
			got:  ToolArgsInvalidJson(`{"gold":1}`),
			want: `arguments are not valid JSON: {"gold":1}`,
		},
		{
			name: "AskUserDeclined",
			got:  AskUserDeclined(),
			want: "the user declined to answer the questionnaire",
		},
		{
			name: "ToolTimeout",
			got:  ToolTimeout("search_offers", 30*time.Second),
			want: `tool "search_offers" did not finish within 30s and was interrupted` + "\n",
		},
		{
			name: "ToolCallInterrupted",
			got:  ToolCallInterrupted(),
			want: "the previous session ended before this call returned a result\n",
		},
		{
			name: "ToolCallCancelled",
			got:  ToolCallCancelled(),
			want: "this call was cancelled before it returned a result: its outcome is unknown, do not assume it did not run\n",
		},
		{
			name: "ToolNotInteractive",
			got:  ToolNotInteractive("change_server"),
			want: `tool "change_server" cannot wait for the user: only a control tool may declare pending user input`,
		},
		{
			name: "InteractionKindRequired",
			got:  InteractionKindRequired(),
			want: "an interactive tool must declare the kind of the interaction it waits for",
		},
		{
			name: "ToolParkDuplicate",
			got:  ToolParkDuplicate(),
			want: "the tool declared pending user input more than once in one call",
		},
		{
			name: "AskUserSinglePending",
			got:  AskUserSinglePending(),
			want: "another questionnaire is already waiting for the user, so this call was rejected",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if tc.got != tc.want {
				t.Fatalf("%s output mismatch:\n got=%q\nwant=%q", tc.name, tc.got, tc.want)
			}
		})
	}
}

// Модель читает эти тексты как есть: кириллица или пустой вывод регрессия контракта.
func TestModelTextsHaveNoCyrillic(t *testing.T) {
	accessors := map[string]string{
		"WrapUp":                     WrapUp(),
		"AskUserDescription":         AskUserDescription(),
		"AskUserDeclined":            AskUserDeclined(),
		"AskUserSinglePending":       AskUserSinglePending(),
		"AskUserDuplicateQuestionID": AskUserDuplicateQuestionID("q"),
		"ToolUnknown":                ToolUnknown("name"),
		"ToolBudgetReached":          ToolBudgetReached(),
		"ToolCallLimit":              ToolCallLimit("name"),
		"ToolArgumentsTooLarge":      ToolArgumentsTooLarge("name", 1024),
		"ToolUnavailableFinal":       ToolUnavailableFinal(),
		"ToolArgsInvalidJson":        ToolArgsInvalidJson("snippet"),
		"ToolTimeout":                ToolTimeout("name", 30*time.Second),
		"ToolCallInterrupted":        ToolCallInterrupted(),
		"ToolCallCancelled":          ToolCallCancelled(),
		"ToolNotInteractive":         ToolNotInteractive("name"),
		"InteractionKindRequired":    InteractionKindRequired(),
		"ToolParkDuplicate":          ToolParkDuplicate(),
	}
	for name, text := range accessors {
		t.Run(name, func(t *testing.T) {
			if text == "" {
				t.Fatalf("%s rendered empty text", name)
			}
			for _, r := range text {
				if r >= 0x400 && r <= 0x4FF {
					t.Fatalf("%s contains Cyrillic: %q", name, text)
				}
			}
		})
	}
}

func TestToolTextsSubstituteInput(t *testing.T) {
	if first, second := ToolUnknown("a"), ToolUnknown("b"); first == second {
		t.Fatalf("tool name is not substituted: %q", first)
	}
	if snippet := ToolArgsInvalidJson("snippet-marker"); !strings.Contains(snippet, "snippet-marker") {
		t.Fatalf("snippet is not substituted: %q", snippet)
	}
	if message := AskUserDuplicateQuestionID("question-marker"); !strings.Contains(message, "question-marker") {
		t.Fatalf("question id is not substituted: %q", message)
	}
}
