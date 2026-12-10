//go:build ignore

// Сборка лога ошибок инструментов по реальному пути service → loop → registry
// с scripted LLM. Запуск из корня: go run scripts/tool_errors.go
package main

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/trash2bin/agentygo/agent"
	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

const outDir = "openspec/changes/typed-tool-registration"

type toolCase struct {
	name      string
	tool      string
	arguments string
}

type caseLog struct {
	Case         string       `json:"case"`
	Tool         string       `json:"tool"`
	Arguments    string       `json:"arguments"`
	Error        string       `json:"error"`
	ModelRequest *llm.Request `json:"model_request"`
}

type emptyProvider struct{}

func (emptyProvider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return []core.ToolDef{}, nil
}

func (emptyProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return nil, fmt.Errorf("no provider tools")
}

func main() {
	cases := []toolCase{
		{"not-json", "ask_user", `{"questions": [{"id": "q",`},
		{"empty-object", "ask_user", `{}`},
		{"wrong-type", "ask_user", `{"questions":"nope"}`},
		{"multiple-violations", "ask_user", `{"questions":[{"id":"","kind":"survey","title":""}]}`},
		{"choice-without-options", "ask_user", `{"questions":[{"id":"color","kind":"single_choice","title":"Pick a color"}]}`},
		{"unknown-field", "ask_user", `{"questions":[{"id":"q","kind":"text","title":"T"}],"bogus":1}`},
		{"unknown-tool", "definitely_not_a_tool", `{"x":1}`},
	}
	logs := make([]caseLog, 0, len(cases))
	for i, c := range cases {
		entry, err := runCase(i, c)
		if err != nil {
			fmt.Fprintf(os.Stderr, "%s: %v\n", c.name, err)
			os.Exit(1)
		}
		logs = append(logs, entry)
	}
	if err := writeLogs(logs); err != nil {
		fmt.Fprintln(os.Stderr, err)
		os.Exit(1)
	}
	for _, e := range logs {
		fmt.Printf("[%s] %s\n%s\n\n%s\n\n", e.Case, e.Tool, e.Arguments, e.Error)
	}
}

func runCase(index int, c toolCase) (caseLog, error) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage(c.tool, c.arguments)},
		{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "done"}}}},
	}}
	storage := store.NewMemory(core.Budget{
		MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 10000,
		Thinking: core.ThinkingMedium, Model: "fake", Pool: "free",
	})
	service, err := agent.NewService(agent.Dependencies{
		LLM: model, Tools: singleProvider(emptyProvider{}), Sessions: storage, Plans: storage,
		SessionSink: storage, UsageSink: storage, Guard: agent.NilGuard{}, Meter: meter.NewMemory(),
		Loop: agent.LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err != nil {
		return caseLog{}, err
	}
	if err := service.RegisterFront("cli"); err != nil {
		return caseLog{}, err
	}
	session, err := service.Start(context.Background(), agent.StartRequest{
		FrontID: "cli", UserID: fmt.Sprintf("u%d", index), Text: "hello",
	})
	if err != nil {
		return caseLog{}, err
	}
	if err := awaitCompleted(session.Events, 15*time.Second); err != nil {
		return caseLog{}, fmt.Errorf("%s: %w", c.name, err)
	}
	if len(model.Requests) < 2 {
		return caseLog{}, fmt.Errorf("%s: expected 2 requests, got %d", c.name, len(model.Requests))
	}
	request := model.Requests[1]
	errText, ok := findError(request)
	if !ok {
		return caseLog{}, fmt.Errorf("%s: no tool error in turn-2 request", c.name)
	}
	return caseLog{Case: c.name, Tool: c.tool, Arguments: c.arguments, Error: errText, ModelRequest: &request}, nil
}

func toolMessage(name, arguments string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
		Kind:     "tool_call",
		ToolCall: &core.ToolCall{ID: "call-" + name, Name: name, Arguments: json.RawMessage(arguments)},
	}}}
}

func awaitCompleted(events <-chan core.Event, timeout time.Duration) error {
	deadline := time.After(timeout)
	for {
		select {
		case event, ok := <-events:
			if !ok {
				return fmt.Errorf("events closed before completed")
			}
			if event.Kind == core.EventCompleted {
				return nil
			}
		case <-deadline:
			return fmt.Errorf("timeout waiting for completed")
		}
	}
}

func findError(request llm.Request) (string, bool) {
	for _, message := range request.Messages {
		for _, part := range message.Parts {
			if part.Kind == "tool_result" && part.ToolResult != nil && part.ToolResult.Error != "" {
				return part.ToolResult.Error, true
			}
		}
	}
	return "", false
}

func writeLogs(logs []caseLog) error {
	encoded, err := json.MarshalIndent(logs, "", "  ")
	if err != nil {
		return err
	}
	if err := os.WriteFile(outDir+"/tool-errors.json", append(encoded, '\n'), 0o644); err != nil {
		return err
	}
	var text strings.Builder
	for _, entry := range logs {
		fmt.Fprintf(&text, "[%s] %s\n%s\n\n%s\n\n", entry.Case, entry.Tool, entry.Arguments, entry.Error)
	}
	return os.WriteFile(outDir+"/tool-errors.txt", []byte(text.String()), 0o644)
}

// singleProvider отдаёт один и тот же провайдер любой сессии: процесс обслуживает
// одного владельца, адрес сессии провайдеру не нужен.
func singleProvider(provider tools.ToolProvider) func(core.SessionRef) tools.ToolProvider {
	return func(core.SessionRef) tools.ToolProvider { return provider }
}
