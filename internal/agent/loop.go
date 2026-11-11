package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
	"market-agent/internal/store"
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
	} else if errors.Is(runErr, context.Canceled) || errors.Is(runErr, context.DeadlineExceeded) && session.ctx.Err() != nil {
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
		definitions := s.toolDefinitions(session)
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
		if err := s.appendMessage(session, response.Message); err != nil {
			return "", err
		}
		calls := toolCalls(response.Message)
		answer := messageText(response.Message)
		if len(calls) == 0 || finalCall {
			return answer, nil
		}
		if len(calls) == 1 && calls[0].Name == "finish" {
			answer, err := finishAnswer(calls[0])
			if err != nil {
				result := core.ToolResult{CallID: calls[0].ID, Name: calls[0].Name, Error: err.Error()}
				if appendErr := s.appendMessage(session, core.Message{Role: core.RoleTool, Parts: []core.Part{{Kind: "tool_result", ToolResult: &result}}}); appendErr != nil {
					return "", appendErr
				}
				continue
			}
			if answer != "" {
				if err := s.emit(session, core.Event{Kind: core.EventText, Text: answer}); err != nil {
					return "", err
				}
			}
			if err := s.appendMessage(session, core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: answer}}}); err != nil {
				return "", err
			}
			return answer, nil
		}
		results := s.executeToolCalls(session, calls)
		for i, call := range calls {
			if call.Name == "ask_user" {
				result := s.askUser(session, call)
				results[i] = result
				if result.Error != "" {
					s.deps.Logger.Warn("ask_user request rejected", "session_id", session.id, "error", result.Error)
					_ = s.emit(session, core.Event{Kind: core.EventWarning, ToolName: call.Name, Text: result.Error})
				}
			}
			if call.Name == "finish" {
				results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: "finish вызывается отдельно"}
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
		if call.Name == "ask_user" || call.Name == "finish" {
			continue
		}
		definition, exists := session.toolDefs[call.Name]
		if !exists {
			results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: "неизвестный инструмент"}
			continue
		}
		limit := session.budget.MaxTurns
		if definition.CallLimit != nil {
			limit = *definition.CallLimit
		}
		if session.budget.MaxToolCalls >= 0 && session.toolCalls+1 > session.budget.MaxToolCalls || limit > 0 && session.toolCounts[call.Name]+1 > limit {
			results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: "достигнут лимит вызовов инструмента"}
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

func (s *Service) askUser(session *runtimeSession, call core.ToolCall) core.ToolResult {
	if err := tools.ValidateArguments(askUserDefinition().InputSchema, call.Arguments); err != nil {
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: err.Error()}
	}
	var interaction core.Interaction
	if err := json.Unmarshal(call.Arguments, &interaction); err != nil {
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "некорректный опросник"}
	}
	if interaction.ID == "" {
		interaction.ID = call.ID
	}
	if len(interaction.Questions) == 0 {
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "опросник должен содержать вопросы"}
	}
	for _, question := range interaction.Questions {
		if question.ID == "" || question.Title == "" {
			return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "вопросы должны иметь идентификаторы и заголовки"}
		}
		if question.Kind == core.QuestionSingleChoice || question.Kind == core.QuestionMultiChoice {
			if len(question.Options) == 0 {
				return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "вопросы с выбором должны содержать варианты"}
			}
			for _, option := range question.Options {
				if option.ID == "" {
					return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "варианты ответов должны иметь идентификаторы"}
				}
			}
		}
	}
	interactionCopy := interaction
	session.mu.Lock()
	session.waiting = true
	session.state.Status = "waiting_reply"
	session.state.PendingInput = &interactionCopy
	session.mu.Unlock()
	if err := s.saveState(session); err != nil {
		s.resetWaiting(session)
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "не удалось сохранить ожидание ответа"}
	}
	if err := s.emit(session, core.Event{Kind: core.EventInteraction, Interaction: &interaction}); err != nil {
		s.resetWaiting(session)
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "не удалось доставить опросник"}
	}
	select {
	case <-session.ctx.Done():
		return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "сессия отменена"}
	case reply := <-session.replies:
		payload, _ := json.Marshal(reply)
		if err := s.appendMessage(session, core.Message{Role: core.RoleUser, Parts: []core.Part{{Kind: "data", Data: payload}}}); err != nil {
			return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "не удалось сохранить ответ"}
		}
		session.mu.Lock()
		session.waiting = false
		session.state.Status = "running"
		session.state.PendingInput = nil
		session.mu.Unlock()
		if err := s.saveState(session); err != nil {
			return core.ToolResult{CallID: call.ID, Name: call.Name, Error: "не удалось сохранить состояние"}
		}
		encoded, _ := json.Marshal(reply)
		return core.ToolResult{CallID: call.ID, Name: call.Name, Output: encoded}
	}
}

func (s *Service) resetWaiting(session *runtimeSession) {
	session.mu.Lock()
	session.waiting = false
	session.state.Status = "running"
	session.state.PendingInput = nil
	session.mu.Unlock()
}

func (s *Service) toolDefinitions(session *runtimeSession) []core.ToolDef {
	definitions := make([]core.ToolDef, 0, len(session.toolDefs)+2)
	definitions = append(definitions, askUserDefinition(), finishDefinition())
	return append(definitions, session.toolSet.Discover()...)
}

func (s *Service) appendMessage(session *runtimeSession, message core.Message) error {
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
		session.state.Status = string(status)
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
				s.deps.Logger.Error("agent session failed", "session_id", session.id, "error", runErr)
			}
		case core.SessionCancelled:
			finalEvent.Kind = core.EventCancelled
		}
		if status == core.SessionSucceeded {
			finalEvent.Text = session.finalText
		}
		s.release(session)
		timer := time.NewTimer(time.Second)
		select {
		case session.events <- finalEvent:
		case <-timer.C:
		}
		timer.Stop()
		session.mu.Lock()
		session.eventsClosed = true
		close(session.events)
		session.mu.Unlock()
	})
}

func askUserDefinition() core.ToolDef {
	return core.ToolDef{
		Name:        "ask_user",
		Description: "Ask the user for missing information and wait for a reply.",
		InputSchema: json.RawMessage(`{
			"type":"object",
			"properties":{
				"id":{"type":"string"},
				"title":{"type":"string"},
				"questions":{
					"type":"array",
					"minItems":1,
					"items":{
						"type":"object",
						"properties":{
							"id":{"type":"string"},
							"kind":{"type":"string","enum":["single_choice","multi_choice","text"]},
							"title":{"type":"string"},
							"required":{"type":"boolean"},
							"options":{
								"type":"array",
								"items":{
									"type":"object",
									"properties":{"id":{"type":"string"},"label":{"type":"string"}},
									"required":["id","label"],
									"additionalProperties":false
								}
							}
						},
						"required":["id","kind","title"],
						"additionalProperties":false
					}
				}
			},
			"required":["questions"],
			"additionalProperties":false
		}`),
	}
}

func finishDefinition() core.ToolDef {
	return core.ToolDef{Name: "finish", Description: "Finish the session and return the final answer.", InputSchema: json.RawMessage(`{"type":"object","properties":{"answer":{"type":"string"}},"required":["answer"],"additionalProperties":false}`)}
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

func finishAnswer(call core.ToolCall) (string, error) {
	if err := tools.ValidateArguments(finishDefinition().InputSchema, call.Arguments); err != nil {
		return "", err
	}
	var payload struct {
		Answer string `json:"answer"`
	}
	if err := json.Unmarshal(call.Arguments, &payload); err != nil || payload.Answer == "" {
		return "", errors.New("finish requires a non-empty answer")
	}
	return payload.Answer, nil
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
