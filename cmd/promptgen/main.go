// Command promptgen writes or verifies the generated prompt API.
package main

import (
	"flag"
	"fmt"
	"os"
	"path/filepath"

	"market-agent/internal/promptgen"
)

func main() {
	source := flag.String("source", "prompts", "directory with prompt template sources")
	output := flag.String("output", "prompts_gen.go", "generated Go source path")
	check := flag.Bool("check", false, "fail if generated output is stale")
	flag.Parse()

	content, err := promptgen.Generate(*source)
	if err != nil {
		fail(err)
	}
	if *check {
		existing, err := os.ReadFile(*output)
		if err != nil || string(existing) != string(content) {
			fail(fmt.Errorf("%s is stale; run go generate ./prompts", *output))
		}
		return
	}
	if err := os.MkdirAll(filepath.Dir(*output), 0o755); err != nil {
		fail(err)
	}
	if err := os.WriteFile(*output, content, 0o644); err != nil {
		fail(err)
	}
}

func fail(err error) {
	fmt.Fprintln(os.Stderr, err)
	os.Exit(1)
}
