package agentengine

import (
	"context"
	"errors"
	"fmt"
	"strings"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

// внутренний сигнал loop: сессия припаркована, горутина завершается.
var errParked = errors.New("session parked awaiting user reply")

func (s *Engine) run(session *runtimeSession, initialText string) {
	s.execute(session, func() error {
		if err := s.appendMessage(session, core.Message{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: initialText}}}); err != nil {
			return err
		}
		text, err := s.runLoop(session)
		if !errors.Is(err, errParked) {
			session.setFinalText(text)
		}
		return err
	})
}

func (session *runtimeSession) setFinalText(text string) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.finalText = text
}

func (session *runtimeSession) finalAnswer() string {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.finalText
}

func (s *Engine) execute(session *runtimeSession, body func() error) {
	status := core.StatusFailed
	var runErr error
	defer func() {
		if recovered := recover(); recovered != nil {
			runErr = fmt.Errorf("agent loop panic: %v", recovered)
			status = core.StatusFailed
			s.deps.Logger.Error("agent loop panic", "session_id", session.id, "panic", recovered)
		}
		if errors.Is(runErr, errParked) {
			return
		}
		s.finalize(session, status, runErr)
	}()
	runErr = body()
	// бюджет объясняет прерванный прогон, но не переписывает успешный исход.
	if cause := budgetCause(session); cause != nil && runErr != nil {
		runErr = cause
	}
	switch {
	case runErr == nil:
		status = core.StatusSucceeded
	case sessionCancelled(session, runErr):
		status = core.StatusCancelled
	}
}

func budgetCause(session *runtimeSession) error {
	cause := context.Cause(session.ctx)
	var exhausted *BudgetExhausted
	if errors.As(cause, &exhausted) {
		return exhausted
	}
	return nil
}

func sessionCancelled(session *runtimeSession, runErr error) bool {
	if budgetCause(session) != nil {
		return false
	}
	cause := context.Cause(session.ctx)
	return cause != nil && errors.Is(runErr, cause)
}

func (s *Engine) runLoop(session *runtimeSession) (string, error) {
	for {
		if err := session.ctx.Err(); err != nil {
			return "", err
		}
		// перерасход останавливает следующий турн, а не обрезает текущий.
		if err := session.budget.exhausted(); err != nil {
			return "", err
		}
		turn := session.budget.startTurn()
		finalCall := turn > session.budget.turnLimit()+s.deps.Loop.ExtraTurns
		if turn == session.budget.turnLimit() {
			if err := s.emit(session, core.Event{
				Kind: core.EventBudget,
				Text: "Turn limit is almost exhausted.",
				Budget: &core.BudgetEvent{
					Resource: core.ResourceTurns,
					Limit:    int64(session.budget.turnLimit()),
					Used:     int64(turn),
				},
			}); err != nil {
				return "", err
			}
			if s.deps.Loop.WrapUpPrompt != "" {
				if err := s.appendMessage(session, core.Message{
					Role:  core.RoleSystem,
					Parts: []core.Part{{Kind: "text", Text: s.deps.Loop.WrapUpPrompt}},
				}); err != nil {
					return "", err
				}
			}
		}
		definitions := session.toolSet.Discover()
		if finalCall {
			definitions = nil
		}
		systemPrompt, contextMessages := session.modelInput()
		request := llm.Request{
			SessionID:      session.id,
			ConversationID: session.conversationID,
			Turn:           turn,
			Model:          session.budget.limit.Model,
			ModelFallbacks: append([]string(nil), session.budget.limit.ModelFallbacks...),
			Pool:           session.budget.limit.Pool,
			SystemPrompt:   systemPrompt,
			Messages:       contextMessages,
			Tools:          definitions,
			Thinking:       session.budget.limit.Thinking,
			Final:          finalCall,
		}
		response, err := s.deps.LLM.Stream(session.ctx, request, func(chunk llm.StreamEvent) error {
			return s.emit(session, core.Event{
				Kind:       chunk.Kind,
				Text:       chunk.Text,
				ToolCallID: toolCallID(chunk.ToolCall),
				ToolName:   toolName(chunk.ToolCall),
			})
		})
		session.budget.addUsage(response.Usage)
		if err != nil {
			return "", tagLLM(err)
		}
		calls := toolCalls(response.Message)
		if err := s.appendMessage(session, response.Message); err != nil {
			return "", err
		}
		if len(calls) == 0 {
			text := messageText(response.Message)
			if finalCall && strings.TrimSpace(text) == "" {
				return "", &core.BudgetExhausted{Resource: core.ResourceTurns}
			}
			return text, nil
		}
		if finalCall {
			for _, call := range calls {
				rejected := core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.ToolUnavailableFinal()}
				if emitErr := s.emit(session, core.Event{
					Kind: core.EventToolFinished, ToolCallID: call.ID, ToolName: call.Name,
					Error: rejected.Error, Failure: core.ToolFailureUnavailable,
				}); emitErr != nil {
					return "", emitErr
				}
				if appendErr := s.appendMessage(session, core.Message{
					Role:  core.RoleTool,
					Parts: []core.Part{{Kind: "tool_result", ToolResult: &rejected}},
				}); appendErr != nil {
					return "", appendErr
				}
			}
			return "", &core.BudgetExhausted{Resource: core.ResourceTurns}
		}
		results, err := s.executeToolCalls(session, calls)
		if err != nil {
			// результаты успевших вызовов обязаны дойти до store до выхода.
			if appendErr := s.appendToolResults(session, results, -1); appendErr != nil {
				return "", appendErr
			}
			return "", err
		}
		parkIndex := -1
		var parked core.Interaction
		for i, call := range calls {
			if !session.toolSet.IsControl(call.Name) {
				continue
			}
			if parkIndex >= 0 {
				results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.AskUserSinglePending()}
				continue
			}
			result, err := session.toolSet.Execute(session.ctx, call)
			if err != nil {
				if interaction, ok := tools.ParkOf(err); ok {
					// идентификатор запроса назначает runtime из идентификатора вызова.
					interaction.ID = call.ID
					parked = interaction
					parkIndex = i
					continue
				}
				s.deps.Logger.Warn("control tool rejected", "session_id", session.id, "tool", call.Name, "error", err)
			}
			// отказ контрольного тула не излучается событием: он остаётся результатом-ошибкой в истории.
			results[i] = result
		}
		if parkIndex >= 0 {
			// порядок обязательный: результаты в историю, park(), затем Interaction фронту.
			if err := s.appendToolResults(session, results, parkIndex); err != nil {
				return "", err
			}
			if err := s.park(session, parked); err != nil {
				return "", err
			}
			interaction := parked
			// закрытый канал после замещения паузы — пауза без финализации.
			if err := s.emit(session, core.Event{Kind: core.EventInteraction, Interaction: &interaction}); err != nil {
				if errors.Is(err, errEventStreamClosed) {
					return "", errParked
				}
				return "", err
			}
			return "", errParked
		}
		if err := s.appendToolResults(session, results, -1); err != nil {
			return "", err
		}
	}
}

func (s *Engine) finalize(session *runtimeSession, status core.SessionStatus, runErr error) {
	session.finalize.Do(func() {
		session.stopGuard()
		turns, toolCalls, usage, _ := session.budget.snapshot()
		reason, resource := classifyStopReason(status, runErr)
		result := core.SessionResult{
			Status:           status,
			Reason:           reason,
			BudgetResource:   resource,
			Turns:            turns,
			CostUSD:          usage.CostUSD,
			Currency:         usage.Currency,
			ToolCalls:        toolCalls,
			InputTokens:      usage.InputTokens,
			OutputTokens:     usage.OutputTokens,
			ReasoningTokens:  usage.ReasoningTokens,
			CacheReadTokens:  usage.CacheReadTokens,
			CacheWriteTokens: usage.CacheWriteTokens,
		}
		result.Error = failureCause(status, runErr)
		session.mu.Lock()
		session.budget.stopActive()
		session.mu.Unlock()
		session.clearPending()
		if err := s.transition(session, finalEvent(status)); err != nil {
			s.deps.Logger.Error("finalize session", "session_id", session.id, "error", err)
		}
		if err := s.persistDetached(session); err != nil {
			s.deps.Logger.Error("save final session state", "session_id", session.id, "error", err)
		}
		if err := s.deps.SessionSink.AppendSession(context.Background(), store.SessionRecord{
			ID: session.id, UserID: session.userID, Result: result,
		}); err != nil {
			s.deps.Logger.Error("write session result", "session_id", session.id, "error", err)
		}
		finalEvent := core.Event{SessionID: session.id, Kind: core.EventCompleted, Result: &result}
		switch status {
		case core.StatusFailed:
			finalEvent.Kind = core.EventFailed
			finalEvent.Error = "Could not complete the request."
			if runErr != nil {
				finalEvent.Error = runErr.Error()
				s.deps.Logger.Error("agent session failed", "session_id", session.id, "error", runErr)
			}
		case core.StatusCancelled:
			finalEvent.Kind = core.EventCancelled
		}
		s.dropSlot(session)
		s.release(session)
		if text := session.finalAnswer(); status == core.StatusSucceeded && text != "" {
			finalText := core.Event{SessionID: session.id, Kind: core.EventFinalText, Text: text}
			if !s.sendTerminal(session, finalText) {
				s.deps.Logger.Error("terminal event not delivered", "session_id", session.id, "kind", finalText.Kind)
			}
		}
		if !s.sendTerminal(session, finalEvent) {
			s.deps.Logger.Error("terminal event not delivered", "session_id", session.id, "kind", finalEvent.Kind)
		}
		s.closeEvents(session)
	})
}

func failureCause(status core.SessionStatus, runErr error) string {
	if runErr == nil || status == core.StatusSucceeded || status == core.StatusCancelled {
		return ""
	}
	return runErr.Error()
}
