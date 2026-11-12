package control

import (
	"bytes"
	"encoding/json"
	"flag"
	"os"
	"path/filepath"
	"testing"

	"market-agent/internal/agent/tools"
)

var updateSchemas = flag.Bool("update", false, "перезаписать снапшоты схем из текущих структур")

// goldenSchemas — каждая сгенерированная typed-схема обязана иметь снапшот.
var goldenSchemas = []struct {
	name   string
	schema func() (json.RawMessage, error)
}{
	{"ask_user", func() (json.RawMessage, error) { return tools.SchemaOf[AskUserInput]() }},
	{"finish", func() (json.RawMessage, error) { return tools.SchemaOf[FinishInput]() }},
}

func TestGoldenSchemas(t *testing.T) {
	for _, entry := range goldenSchemas {
		t.Run(entry.name, func(t *testing.T) {
			raw, err := entry.schema()
			if err != nil {
				t.Fatalf("generate schema: %v", err)
			}
			path := filepath.Join("testdata", entry.name+".json")
			if *updateSchemas {
				if err := os.MkdirAll("testdata", 0o755); err != nil {
					t.Fatalf("create testdata: %v", err)
				}
				pretty := &bytes.Buffer{}
				if err := json.Indent(pretty, raw, "", "  "); err != nil {
					t.Fatalf("indent schema: %v", err)
				}
				if err := os.WriteFile(path, append(pretty.Bytes(), '\n'), 0o644); err != nil {
					t.Fatalf("write snapshot: %v", err)
				}
			}
			want, err := os.ReadFile(path)
			if err != nil {
				t.Fatalf("read snapshot: %v", err)
			}
			if !jsonEqual(raw, want) {
				t.Fatalf("schema drifted from snapshot %s:\ngot:  %s\nwant: %s\nобновите снапшот: go test ./internal/agent/control/ -update", path, raw, want)
			}
		})
	}
}

func jsonEqual(got, want []byte) bool {
	var a, b bytes.Buffer
	if err := json.Compact(&a, got); err != nil {
		return false
	}
	if err := json.Compact(&b, want); err != nil {
		return false
	}
	return bytes.Equal(a.Bytes(), b.Bytes())
}
