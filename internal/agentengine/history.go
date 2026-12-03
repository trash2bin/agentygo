package agentengine

import (
	"slices"

	"github.com/trash2bin/agentygo/core"
)

// возвращает вызовы истории без парного результата: каждый
// результат закрывает ровно один вызов с тем же идентификатором (FIFO),
// поэтому дубликат id в истории не закрывает вызовы пачкой.
func DanglingCalls(history []core.Message) []core.ToolCall {
	var open []core.ToolCall
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolCall != nil {
				open = append(open, *part.ToolCall)
			}
			if part.ToolResult != nil {
				if index := slices.IndexFunc(open, func(call core.ToolCall) bool { return call.ID == part.ToolResult.CallID }); index >= 0 {
					open = append(open[:index], open[index+1:]...)
				}
			}
		}
	}
	return open
}

// возвращает идентификаторы висящих вызовов для проверок состояния.
func OpenToolCalls(history []core.Message) []string {
	dangling := DanglingCalls(history)
	open := make([]string, 0, len(dangling))
	for _, call := range dangling {
		open = append(open, call.ID)
	}
	return open
}
