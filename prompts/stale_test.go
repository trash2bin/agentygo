package prompts

import (
	"os"
	"testing"

	"market-agent/internal/promptgen"
)

// Spec prompt-management: regeneration must match the template sources. Running
// it as a test puts the check where `go test ./...` already runs.
func TestGeneratedPromptsAreUpToDate(t *testing.T) {
	want, err := promptgen.Generate(".")
	if err != nil {
		t.Fatalf("generate: %v", err)
	}
	got, err := os.ReadFile("prompts_gen.go")
	if err != nil {
		t.Fatalf("read prompts_gen.go: %v", err)
	}
	if string(got) != string(want) {
		t.Fatal("prompts_gen.go is stale: run go generate ./prompts")
	}
}
