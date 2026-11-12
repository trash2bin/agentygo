package prompts

import (
	"strings"
	"testing"
)

// Exact equality is intentional: model-facing texts must not gain trailing
// whitespace or newlines, they land in tool_result and error strings verbatim.
func TestGeneratedPromptAccessors(t *testing.T) {
	cases := []struct {
		name string
		got  func() (string, error)
		want string
	}{
		{
			name: "System",
			got:  func() (string, error) { return System(SystemInput{}) },
			want: "You help users compare products across marketplaces. Use available tools to gather current listing details, explain relevant differences, and be clear about uncertainty.\n",
		},
		{
			name: "WrapUp",
			got:  func() (string, error) { return WrapUp(WrapUpInput{}) },
			want: "Give the user a concise answer using the information gathered so far. Do not call tools. State any important uncertainty or missing information.\n",
		},
		{
			name: "AskUserDescription",
			got:  func() (string, error) { return AskUserDescription(AskUserDescriptionInput{}) },
			want: "Ask the user for missing information and wait for a reply.",
		},
		{
			name: "ToolUnknown",
			got:  func() (string, error) { return ToolUnknown(ToolUnknownInput{Name: "ghost_tool"}) },
			want: `unknown tool "ghost_tool"`,
		},
		{
			name: "ToolBudgetReached",
			got:  func() (string, error) { return ToolBudgetReached(ToolBudgetReachedInput{}) },
			want: "tool call budget reached",
		},
		{
			name: "ToolCallLimit",
			got:  func() (string, error) { return ToolCallLimit(ToolCallLimitInput{Name: "search_offers"}) },
			want: `call limit reached for "search_offers"`,
		},
		{
			name: "ToolUnavailableFinal",
			got:  func() (string, error) { return ToolUnavailableFinal(ToolUnavailableFinalInput{}) },
			want: "tools are unavailable on the final turn",
		},
		{
			name: "ToolArgsInvalidJson",
			got:  func() (string, error) { return ToolArgsInvalidJson(ToolArgsInvalidJsonInput{Snippet: `{"gold":1}`}) },
			want: `arguments are not valid JSON: {"gold":1}`,
		},
		{
			name: "AskUserDeclined",
			got:  func() (string, error) { return AskUserDeclined(AskUserDeclinedInput{}) },
			want: "the user declined to answer the questionnaire",
		},
		{
			name: "AskUserSinglePending",
			got:  func() (string, error) { return AskUserSinglePending(AskUserSinglePendingInput{}) },
			want: "another questionnaire is already waiting for the user, so this call was rejected",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got, err := tc.got()
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", tc.name, err)
			}
			if got != tc.want {
				t.Fatalf("%s output mismatch:\n got=%q\nwant=%q", tc.name, got, tc.want)
			}
		})
	}
}

// Модель читает эти тексты как есть: кириллица и пустой вывод — регрессия контракта.
func TestModelTextsHaveNoCyrillic(t *testing.T) {
	accessors := map[string]func() (string, error){
		"System":               func() (string, error) { return System(SystemInput{}) },
		"WrapUp":               func() (string, error) { return WrapUp(WrapUpInput{}) },
		"AskUserDescription":   func() (string, error) { return AskUserDescription(AskUserDescriptionInput{}) },
		"AskUserDeclined":      func() (string, error) { return AskUserDeclined(AskUserDeclinedInput{}) },
		"AskUserSinglePending": func() (string, error) { return AskUserSinglePending(AskUserSinglePendingInput{}) },
		"ToolUnknown":          func() (string, error) { return ToolUnknown(ToolUnknownInput{Name: "name"}) },
		"ToolBudgetReached":    func() (string, error) { return ToolBudgetReached(ToolBudgetReachedInput{}) },
		"ToolCallLimit":        func() (string, error) { return ToolCallLimit(ToolCallLimitInput{Name: "name"}) },
		"ToolUnavailableFinal": func() (string, error) {
			return ToolUnavailableFinal(ToolUnavailableFinalInput{})
		},
		"ToolArgsInvalidJson": func() (string, error) {
			return ToolArgsInvalidJson(ToolArgsInvalidJsonInput{Snippet: "snippet"})
		},
	}
	for name, accessor := range accessors {
		t.Run(name, func(t *testing.T) {
			text, err := accessor()
			if err != nil {
				t.Fatalf("%s: unexpected error: %v", name, err)
			}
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
	first, err := ToolUnknown(ToolUnknownInput{Name: "a"})
	if err != nil {
		t.Fatalf("ToolUnknown: %v", err)
	}
	second, err := ToolUnknown(ToolUnknownInput{Name: "b"})
	if err != nil {
		t.Fatalf("ToolUnknown: %v", err)
	}
	if first == second {
		t.Fatalf("tool name is not substituted: %q", first)
	}

	snippet, err := ToolArgsInvalidJson(ToolArgsInvalidJsonInput{Snippet: "snippet-marker"})
	if err != nil {
		t.Fatalf("ToolArgsInvalidJson: %v", err)
	}
	if !strings.Contains(snippet, "snippet-marker") {
		t.Fatalf("snippet is not substituted: %q", snippet)
	}
}
