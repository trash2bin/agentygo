package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"market-agent/internal/agent/control"
	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
	"market-agent/internal/store"
	"market-agent/prompts"
)

func (s *Service) run(session *runtimeSession, initialText string) {
	status := core.SessionFailed
	var runErr error
	defer func() {
		if recovered := recover(); recovered != nil {
			runErr = fmt.Errorf("agent loop panic: %v", recovered)
			status = core.SessionFailed
			s.deps.Logger.Error("agent loop panic", "session_id", session.id, "panic", recovered)
		}
		s.finalize(session, status, runErr)
	}()
	if s.deps.Loop.SystemPrompt != "" {
		if err := s.appendMessage(session, core.Message{Role: core.RoleSystem, Parts: []core.Part{{Kind: "text", Text: s.deps.Loop.SystemPrompt}}}); err != nil {
			runErr = err
			return
		}
	}
	if err := s.appendMessage(session, core.Message{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: initialText}}}); err != nil {
		runErr = err
		return
	}
	session.finalText, runErr = s.runLoop(session)
	if runErr == nil {
		status = core.SessionSucceeded
	} else if (errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded)) && session.ctx.Err() != nil {
		status = core.SessionCancelled
	}
}

func (s *Service) runLoop(session *runtimeSession) (string, error) {
	for turn := 1; ; turn++ {
		if err := session.ctx.Err(); err != nil {
			return "", err
		}
		if elapsed := time.Since(session.started); session.budget.MaxDurationMillis > 0 && elapsed > time.Duration(session.budget.MaxDurationMillis)*time.Millisecond {
			return "", errors.New("session duration budget exhausted")
		}
		if session.budget.MaxCostUSD > 0 && session.usage.CostUSD >= session.budget.MaxCostUSD {
			return "", errors.New("session cost budget exhausted")
		}
		session.turns = turn
		finalCall := turn > session.budget.MaxTurns+s.deps.Loop.ExtraTurns
		if turn == session.budget.MaxTurns {
			if err := s.emit(session, core.Event{Kind: core.EventBudget, Text: "Лимит ходов почти исчерпан."}); err != nil {
				return "", err
			}
			if s.deps.Loop.WrapUpPrompt != "" {
				if err := s.appendMessage(session, core.Message{Role: core.RoleSystem, Parts: []core.Part{{Kind: "text", Text: s.deps.Loop.WrapUpPrompt}}}); err != nil {
					return "", err
				}
			}
		}
		definitions := session.toolSet.Discover()
		if finalCall {
			definitions = nil
		}
		request := llm.Request{
			SessionID:      session.id,
			Turn:           turn,
			Model:          session.budget.Model,
			ModelFallbacks: append([]string(nil), session.budget.ModelFallbacks...),
			ProviderChain:  append([]string(nil), session.budget.ProviderChain...),
			Messages:       cloneHistory(session.state.History),
			Tools:          definitions,
			Thinking:       session.budget.Thinking,
			Final:          finalCall,
		}
		response, err := s.deps.LLM.Stream(session.ctx, request, func(chunk llm.StreamEvent) error {
			return s.emit(session, core.Event{Kind: chunk.Kind, Text: chunk.Text, ToolCallID: toolCallID(chunk.ToolCall), ToolName: toolName(chunk.ToolCall)})
		})
		if err != nil {
			return "", err
		}
		addUsage(&session.usage, response.Usage)
		calls := toolCalls(response.Message)
		if err := s.appendMessage(session, response.Message); err != nil {
			return "", err
		}
		if len(calls) == 0 {
			return messageText(response.Message), nil
		}
		if finalCall {
			for _, call := range calls {
				rejected := core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.MustText(prompts.ToolUnavailableFinal(prompts.ToolUnavailableFinalInput{}))}
				if appendErr := s.appendMessage(session, core.Message{Role: core.RoleTool, Parts: []core.Part{{Kind: "tool_result", ToolResult: &rejected}}}); appendErr != nil {
					return "", appendErr
				}
			}
			return messageText(response.Message), nil
		}
		results := s.executeToolCalls(session, calls)
		for i, call := range calls {
			if !session.toolSet.IsControl(call.Name) {
				continue
			}
			result, err := session.toolSet.Execute(session.ctx, call)
			if err != nil {
				if errors.Is(err, control.ErrResumption) {
					return "", err
				}
				s.deps.Logger.Warn("control tool rejected", "session_id", session.id, "tool", call.Name, "error", err)
			}
			results[i] = result
			if result.Error != "" {
				_ = s.emit(session, core.Event{Kind: core.EventWarning, ToolName: call.Name, Text: result.Error})
			}
		}
		parts := make([]core.Part, 0, len(results))
		for i := range results {
			parts = append(parts, core.Part{Kind: "tool_result", ToolResult: &results[i]})
		}
		if err := s.appendMessage(session, core.Message{Role: core.RoleTool, Parts: parts}); err != nil {
			return "", err
		}
	}
}

func (s *Service) executeToolCalls(session *runtimeSession, calls []core.ToolCall) []core.ToolResult {
	results := make([]core.ToolResult, len(calls))
	eligible := make([]core.ToolCall, 0, len(calls))
	indices := make([]int, 0, len(calls))
	for i, call := range calls {
		if session.toolSet.IsControl(call.Name) {
			continue
		}
		definition, exists := session.toolSet.Definition(call.Name)
		if !exists {
			results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.MustText(prompts.ToolUnknown(prompts.ToolUnknownInput{Name: call.Name}))}
			continue
		}
		limit := session.budget.MaxTurns
		if definition.CallLimit != nil {
			limit = *definition.CallLimit
		}
		if session.budget.MaxToolCalls >= 0 && session.toolCalls+1 > session.budget.MaxToolCalls {
			results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.MustText(prompts.ToolBudgetReached(prompts.ToolBudgetReachedInput{}))}
			continue
		}
		if limit > 0 && session.toolCounts[call.Name]+1 > limit {
			results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.MustText(prompts.ToolCallLimit(prompts.ToolCallLimitInput{Name: call.Name}))}
			continue
		}
		session.toolCalls++
		session.toolCounts[call.Name]++
		eligible = append(eligible, call)
		indices = append(indices, i)
		_ = s.emit(session, core.Event{Kind: core.EventToolStarted, ToolCallID: call.ID, ToolName: call.Name})
	}
	if len(eligible) == 0 {
		return results
	}
	executed := session.toolSet.ExecuteAllWithHook(session.ctx, eligible, s.deps.Loop.MaxToolParallelism, func(index int, result core.ToolResult, duration time.Duration) {
		_ = s.deps.UsageSink.AppendToolUsage(context.Background(), store.ToolUsageRecord{
			At: time.Now(), SessionID: session.id, ToolName: eligible[index].Name,
			DurationMS: duration.Milliseconds(), Succeeded: result.Error == "",
		})
		s.deps.Meter.Add("tool_calls", 1)
		kind := core.EventToolFinished
		text := ""
		if result.Error != "" {
			kind = core.EventWarning
			text = result.Error
		}
		_ = s.emit(session, core.Event{Kind: kind, ToolCallID: result.CallID, ToolName: result.Name, Text: text})
	})
	for i, result := range executed {
		results[indices[i]] = result
	}
	return results
}

func (s *Service) appendMessage(session *runtimeSession, message core.Message) error {
	// кривые аргументы модели не должны отравлять историю: невалидный JSON ломает marshal следующих запросов к провайдеру.
	for i := range message.Parts {
		call := message.Parts[i].ToolCall
		if call != nil && !json.Valid(call.Arguments) {
			call.Arguments = json.RawMessage("{}")
		}
	}
	if err := s.deps.Sessions.AppendHistory(session.ctx, session.id, []core.Message{message}); err != nil {
		return err
	}
	session.state.History = append(session.state.History, message)
	return s.saveState(session)
}

func (s *Service) saveState(session *runtimeSession) error {
	session.state.UpdatedAtUnix = time.Now().Unix()
	return s.deps.Sessions.SaveState(session.ctx, session.state)
}

func (s *Service) emit(session *runtimeSession, event core.Event) error {
	event.SessionID = session.id
	select {
	case <-session.ctx.Done():
		return session.ctx.Err()
	case session.events <- event:
		return nil
	}
}

func (s *Service) finalize(session *runtimeSession, status core.SessionStatus, runErr error) {
	session.finalize.Do(func() {
		result := core.SessionResult{
			Status:           status,
			Turns:            session.turns,
			CostUSD:          session.usage.CostUSD,
			ToolCalls:        session.toolCalls,
			InputTokens:      session.usage.InputTokens,
			OutputTokens:     session.usage.OutputTokens,
			ReasoningTokens:  session.usage.ReasoningTokens,
			CacheReadTokens:  session.usage.CacheReadTokens,
			CacheWriteTokens: session.usage.CacheWriteTokens,
		}
		session.mu.Lock()
		session.state.Status = string(status)
		session.state.PendingInput = nil
		session.waiting = false
		session.mu.Unlock()
		if err := s.deps.Sessions.SaveState(context.Background(), session.state); err != nil {
			s.deps.Logger.Error("save final session state", "session_id", session.id, "error", err)
		}
		if err := s.deps.SessionSink.AppendSession(context.Background(), store.SessionRecord{ID: session.id, UserID: session.userID, Result: result}); err != nil {
			s.deps.Logger.Error("write session result", "session_id", session.id, "error", err)
		}
		finalEvent := core.Event{SessionID: session.id, Kind: core.EventCompleted, Result: &result}
		switch status {
		case core.SessionFailed:
			finalEvent.Kind = core.EventFailed
			finalEvent.Error = "Не удалось завершить запрос."
			if runErr != nil {
				finalEvent.Error = runErr.Error()
				s.deps.Logger.Error("agent session failed", "session_id", session.id, "error", runErr)
			}
		case core.SessionCancelled:
			finalEvent.Kind = core.EventCancelled
		}
		s.release(session)
		if status == core.SessionSucceeded && session.finalText != "" {
			sendTerminalEvent(session, core.Event{SessionID: session.id, Kind: core.EventFinalText, Text: session.finalText})
		}
		sendTerminalEvent(session, finalEvent)
		session.mu.Lock()
		session.eventsClosed = true
		close(session.events)
		session.mu.Unlock()
	})
}

// sendTerminalEvent доставляет события финала с ограниченным ожиданием:
// фронт мог перестать читать канал.
func sendTerminalEvent(session *runtimeSession, event core.Event) {
	timer := time.NewTimer(time.Second)
	defer timer.Stop()
	select {
	case session.events <- event:
	case <-timer.C:
	}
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

func cloneHistory(messages []core.Message) []core.Message {
	cloned := make([]core.Message, len(messages))
	copy(cloned, messages)
	return cloned
}

func addUsage(total *core.Usage, current core.Usage) {
	total.InputTokens += current.InputTokens
	total.OutputTokens += current.OutputTokens
	total.ReasoningTokens += current.ReasoningTokens
	total.CacheReadTokens += current.CacheReadTokens
	total.CacheWriteTokens += current.CacheWriteTokens
	total.CostUSD += current.CostUSD
	total.WaitTimeMillis += current.WaitTimeMillis
	total.ResponseTimeMillis += current.ResponseTimeMillis
}

func toolCallID(call *core.ToolCall) string {
	if call == nil {
		return ""
	}
	return call.ID
}

func toolName(call *core.ToolCall) string {
	if call == nil {
		return ""
	}
	return call.Name
}
