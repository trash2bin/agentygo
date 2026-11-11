package prompts

import "testing"

func TestGeneratedPromptAccessors(t *testing.T) {
	system, err := System(SystemInput{})
	if err != nil || system == "" {
		t.Fatalf("system prompt=%q err=%v", system, err)
	}
	wrap, err := WrapUp(WrapUpInput{})
	if err != nil || wrap == "" {
		t.Fatalf("wrap-up prompt=%q err=%v", wrap, err)
	}
}
