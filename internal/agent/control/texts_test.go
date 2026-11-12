package control

import (
	"testing"

	"market-agent/prompts"
)

// Модель читает Description как есть: кириллица здесь регрессия контракта.
func TestAskUserDescriptionIsEnglishFromPrompts(t *testing.T) {
	want, err := prompts.AskUserDescription(prompts.AskUserDescriptionInput{})
	if err != nil {
		t.Fatalf("render description: %v", err)
	}
	definition, ok := newControlRegistry(t, &fakeSession{}).Definition("ask_user")
	if !ok {
		t.Fatal("ask_user is not registered")
	}
	if definition.Description != want {
		t.Fatalf("description is not taken from prompts:\ngot=%q\nwant=%q", definition.Description, want)
	}
	for _, r := range definition.Description {
		if r >= 0x400 && r <= 0x4FF {
			t.Fatalf("description contains Cyrillic: %q", definition.Description)
		}
	}
}
