package agentengine

import (
	"context"
	"strings"
	"sync"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/store"
)

// appendToolResults пишет результаты турна одним сообщением; skip исключает висящий вызов.
// При отмене сессии запись идёт на отвязанном контексте, чтобы исход не потерялся.
func (s *Engine) appendToolResults(session *runtimeSession, results []core.ToolResult, skip int) error {
	cancelled := session.ctx.Err()
	parts := make([]core.Part, 0, len(results))
	for i := range results {
		if i == skip || results[i].CallID == "" {
			continue
		}
		result := results[i]
		if cancelled != nil && result.Error == cancelled.Error() {
			result.Error = prompts.ToolCallCancelled()
		}
		parts = append(parts, core.Part{Kind: "tool_result", ToolResult: &result})
	}
	if len(parts) == 0 {
		return nil
	}
	message := core.Message{Role: core.RoleTool, Parts: parts}
	if cancelled != nil {
		return s.appendMessageDetached(session, message)
	}
	return s.appendMessage(session, message)
}

func (s *Engine) rejectToolCall(
	session *runtimeSession, results []core.ToolResult, index int, call core.ToolCall, failure core.ToolFailure, message string,
) error {
	result := core.ToolResult{CallID: call.ID, Name: call.Name, Error: message}
	results[index] = result
	return s.emit(session, core.Event{
		Kind: core.EventToolFinished, ToolCallID: call.ID, ToolName: call.Name,
		Error: result.Error, Failure: failure,
	})
}

func (s *Engine) executeToolCalls(session *runtimeSession, calls []core.ToolCall) ([]core.ToolResult, error) {
	results := make([]core.ToolResult, len(calls))
	eligible := make([]core.ToolCall, 0, len(calls))
	indices := make([]int, 0, len(calls))
	for i, call := range calls {
		if session.toolSet.IsControl(call.Name) {
			continue
		}
		definition, exists := session.toolSet.Definition(call.Name)
		if !exists {
			if err := s.rejectToolCall(session, results, i, call, core.ToolFailureUnknownTool, prompts.ToolUnknown(call.Name)); err != nil {
				return results, err
			}
			continue
		}
		limit := session.budget.turnLimit()
		if definition.CallLimit > 0 {
			limit = definition.CallLimit
		}
		// лимит тула проверяется до списания: отклонённый вызов не расходует общий лимит.
		if limit > 0 && session.toolCount(call.Name)+1 > limit {
			if err := s.rejectToolCall(session, results, i, call, core.ToolFailureCallLimit, prompts.ToolCallLimit(call.Name)); err != nil {
				return results, err
			}
			continue
		}
		if err := session.budget.chargeToolCall(); err != nil {
			if rejectErr := s.rejectToolCall(session, results, i, call, core.ToolFailureBudget, prompts.ToolBudgetReached()); rejectErr != nil {
				return results, rejectErr
			}
			continue
		}
		session.incToolCount(call.Name)
		eligible = append(eligible, call)
		indices = append(indices, i)
		if err := s.emit(session, core.Event{Kind: core.EventToolStarted, ToolCallID: call.ID, ToolName: call.Name}); err != nil {
			return results, err
		}
	}
	if len(eligible) == 0 {
		return results, nil
	}
	var hookMu sync.Mutex
	var hookErr error
	executed := session.toolSet.ExecuteAllWithHook(
		session.ctx, eligible, s.deps.Loop.MaxToolParallelism,
		func(index int, result core.ToolResult, failure core.ToolFailure, duration time.Duration) {
			_ = s.deps.UsageSink.AppendToolUsage(context.Background(), store.ToolUsageRecord{
				At: time.Now(), SessionID: session.id, ToolName: eligible[index].Name,
				DurationMS: duration.Milliseconds(), Succeeded: result.Error == "",
			})
			s.deps.Meter.Add("tool_calls", 1)
			event := core.Event{
				Kind: core.EventToolFinished, ToolCallID: result.CallID, ToolName: result.Name,
				Error: result.Error, Failure: failure,
			}
			// вывод в событии только на успехе: причину отказа несут Error и Failure.
			if failure == "" && result.Error == "" {
				event.Output = result.Output
			}
			if err := s.emit(session, event); err != nil {
				hookMu.Lock()
				if hookErr == nil {
					hookErr = err
				}
				hookMu.Unlock()
			}
		})
	for i, result := range executed {
		results[indices[i]] = result
	}
	return results, hookErr
}

func toolCalls(message core.Message) []core.ToolCall {
	var calls []core.ToolCall
	for _, part := range message.Parts {
		if part.ToolCall != nil {
			calls = append(calls, *part.ToolCall)
		}
	}
	return calls
}

func messageText(message core.Message) string {
	var text strings.Builder
	for _, part := range message.Parts {
		if part.Text != "" {
			text.WriteString(part.Text)
		}
	}
	return text.String()
}
