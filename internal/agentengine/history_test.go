package agentengine

import (
	"encoding/json"
	"testing"

	"github.com/trash2bin/agentygo/core"
)

// Дубликат идентификатора вызова в истории: результат закрывает ровно один
// вызов, и новый вызов с тем же id остаётся открытым.
func TestDanglingCallsClosesOneCallPerResult(t *testing.T) {
	history := []core.Message{
		{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user"}}}},
		{Role: core.RoleTool, Parts: []core.Part{{Kind: "tool_result", ToolResult: &core.ToolResult{CallID: "ask-1"}}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{}`)}}}},
	}
	open := OpenToolCalls(history)
	if len(open) != 1 || open[0] != "ask-1" {
		t.Fatalf("open calls = %v, want the second call with the reused id", open)
	}
}
