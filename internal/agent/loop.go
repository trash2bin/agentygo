package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"market-agent/internal/agent/control"
	"market-agent/internal/agent/llm"
	"market-agent/internal/agent/prompts"
	"market-agent/internal/core"
	"market-agent/internal/store"
)

func (s *Service) run(session *runtimeSession, initialText string) {
	s.execute(session, func() error {
		if s.deps.Loop.SystemPrompt != "" {
			if err := s.appendMessage(session, core.Message{
				Role:  core.RoleSystem,
				Parts: []core.Part{{Kind: "text", Text: s.deps.Loop.SystemPrompt}},
			}); err != nil {
				return err
			}
		}
		if err := s.appendMessage(session, core.Message{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: initialText}}}); err != nil {
			return err
		}
		text, err := s.runLoop(session)
		if !errors.Is(err, control.ErrParked) {
			session.setFinalText(text)
		}
		return err
	})
}

// finalText пишут горутины старта и возобновления: доступ только под session.mu.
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

// execute — общая обёртка работы loop для старта и возобновления: паника и ошибка
// финализируют сессию, парковка — нет.
func (s *Service) execute(session *runtimeSession, body func() error) {
	status := core.SessionFailed
	var runErr error
	defer func() {
		if recovered := recover(); recovered != nil {
			runErr = fmt.Errorf("agent loop panic: %v", recovered)
			status = core.SessionFailed
			s.deps.Logger.Error("agent loop panic", "session_id", session.id, "panic", recovered)
		}
		if errors.Is(runErr, control.ErrParked) {
			return
		}
		s.finalize(session, status, runErr)
	}()
	runErr = body()
	switch {
	case runErr == nil:
		status = core.SessionSucceeded
	case sessionCancelled(session, runErr):
		status = core.SessionCancelled
	}
}

// sessionCancelled: отмена засчитывается, только если провалилась операция самого
// контекста сессии. Внутренний таймаут (свой deadline у записи состояния, у вызова
// LLM или тула) остаётся сбоем, иначе причина теряется за словом canceled.
func sessionCancelled(session *runtimeSession, runErr error) bool {
	cause := context.Cause(session.ctx)
	return cause != nil && errors.Is(runErr, cause)
}

func (s *Service) runLoop(session *runtimeSession) (string, error) {
	for {
		if err := session.ctx.Err(); err != nil {
			return "", err
		}
		if session.budget.MaxDurationMillis > 0 && session.activeDuration() > time.Duration(session.budget.MaxDurationMillis)*time.Millisecond {
			return "", errors.New("session duration budget exhausted")
		}
		if session.budget.MaxCostUSD > 0 && session.usage.CostUSD >= session.budget.MaxCostUSD {
			return "", errors.New("session cost budget exhausted")
		}
		session.turns++
		turn := session.turns
		finalCall := turn > session.budget.MaxTurns+s.deps.Loop.ExtraTurns
		if turn == session.budget.MaxTurns {
			if err := s.emit(session, core.Event{Kind: core.EventBudget, Text: "Turn limit is almost exhausted."}); err != nil {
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
		request := llm.Request{
			SessionID:      session.id,
			Turn:           turn,
			Model:          session.budget.Model,
			ModelFallbacks: append([]string(nil), session.budget.ModelFallbacks...),
			Pool:           session.budget.Pool,
			Messages:       cloneHistory(session.state.History),
			Tools:          definitions,
			Thinking:       session.budget.Thinking,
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
		addUsage(&session.usage, response.Usage)
		if err != nil {
			return "", err
		}
		calls := toolCalls(response.Message)
		if err := s.appendMessage(session, response.Message); err != nil {
			return "", err
		}
		if len(calls) == 0 {
			return messageText(response.Message), nil
		}
		if finalCall {
			for _, call := range calls {
				rejected := core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.ToolUnavailableFinal()}
				if appendErr := s.appendMessage(session, core.Message{
					Role:  core.RoleTool,
					Parts: []core.Part{{Kind: "tool_result", ToolResult: &rejected}},
				}); appendErr != nil {
					return "", appendErr
				}
			}
			return messageText(response.Message), nil
		}
		results, err := s.executeToolCalls(session, calls)
		if err != nil {
			return "", err
		}
		parkIndex := -1
		for i, call := range calls {
			if !session.toolSet.IsControl(call.Name) {
				continue
			}
			if parkIndex >= 0 {
				// в сессии один ожидающий ввод: остальные интерактивные вызовы турна отклоняются
				results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.AskUserSinglePending()}
				continue
			}
			result, err := session.toolSet.Execute(session.ctx, call)
			if err != nil {
				if errors.Is(err, control.ErrParked) {
					parkIndex = i
					continue
				}
				s.deps.Logger.Warn("control tool rejected", "session_id", session.id, "tool", call.Name, "error", err)
			}
			results[i] = result
			if result.Error != "" {
				if err := s.emit(session, core.Event{Kind: core.EventWarning, ToolName: call.Name, Text: result.Error}); err != nil {
					return "", err
				}
			}
		}
		if parkIndex >= 0 {
			// порядок обязательный: результаты турна в историю, затем park() —
			// запись состояния, освобождение истории и публикация паузы одним
			// заходом, и только потом опросник фронту: быстрый ответ возобновляет
			// сессию по состоянию, дописанному до публикации.
			if err := s.appendToolResults(session, results, parkIndex); err != nil {
				return "", err
			}
			session.mu.Lock()
			pending := session.state.PendingInput
			session.mu.Unlock()
			if pending == nil {
				return "", errors.New("parked session has no pending interaction")
			}
			if err := s.park(session); err != nil {
				return "", err
			}
			interaction := *pending
			if err := s.emit(session, core.Event{Kind: core.EventInteraction, Interaction: &interaction}); err != nil {
				return "", err
			}
			return "", control.ErrParked
		}
		if err := s.appendToolResults(session, results, -1); err != nil {
			return "", err
		}
	}
}

// appendToolResults пишет результаты турна одним сообщением; skip исключает
// висящий вызов, который закроется при возобновлении.
func (s *Service) appendToolResults(session *runtimeSession, results []core.ToolResult, skip int) error {
	parts := make([]core.Part, 0, len(results))
	for i := range results {
		if i == skip || results[i].CallID == "" {
			continue
		}
		parts = append(parts, core.Part{Kind: "tool_result", ToolResult: &results[i]})
	}
	if len(parts) == 0 {
		return nil
	}
	return s.appendMessage(session, core.Message{Role: core.RoleTool, Parts: parts})
}

// executeToolCalls выполняет неинтерактивные вызовы турна: недоступный фронт
// обрывает турн до запуска оставшихся вызовов.
func (s *Service) executeToolCalls(session *runtimeSession, calls []core.ToolCall) ([]core.ToolResult, error) {
	results := make([]core.ToolResult, len(calls))
	eligible := make([]core.ToolCall, 0, len(calls))
	indices := make([]int, 0, len(calls))
	for i, call := range calls {
		if session.toolSet.IsControl(call.Name) {
			continue
		}
		definition, exists := session.toolSet.Definition(call.Name)
		if !exists {
			results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.ToolUnknown(call.Name)}
			continue
		}
		limit := session.budget.MaxTurns
		if definition.CallLimit != nil {
			limit = *definition.CallLimit
		}
		if session.budget.MaxToolCalls >= 0 && session.toolCalls+1 > session.budget.MaxToolCalls {
			results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.ToolBudgetReached()}
			continue
		}
		if limit > 0 && session.toolCounts[call.Name]+1 > limit {
			results[i] = core.ToolResult{CallID: call.ID, Name: call.Name, Error: prompts.ToolCallLimit(call.Name)}
			continue
		}
		session.toolCalls++
		session.toolCounts[call.Name]++
		eligible = append(eligible, call)
		indices = append(indices, i)
		if err := s.emit(session, core.Event{Kind: core.EventToolStarted, ToolCallID: call.ID, ToolName: call.Name}); err != nil {
			return results, err
		}
	}
	if len(eligible) == 0 {
		return results, nil
	}
	// хук вызывается параллельно, поэтому ошибка отправки фиксируется под мьютексом
	var hookMu sync.Mutex
	var hookErr error
	executed := session.toolSet.ExecuteAllWithHook(
		session.ctx, eligible, s.deps.Loop.MaxToolParallelism,
		func(index int, result core.ToolResult, duration time.Duration) {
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
			if err := s.emit(session, core.Event{Kind: kind, ToolCallID: result.CallID, ToolName: result.Name, Text: text}); err != nil {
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
	session.mu.Lock()
	session.state.History = append(session.state.History, message)
	session.mu.Unlock()
	return s.saveState(session)
}

// saveState: горячий путь, контекст сессии.
func (s *Service) saveState(session *runtimeSession) error {
	return s.deps.Sessions.SaveState(session.ctx, s.stateSnapshot(session))
}

// stateSnapshot: состояние с обновлёнными счётчиками под session.mu.
func (s *Service) stateSnapshot(session *runtimeSession) core.SessionState {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.state.UpdatedAtUnix = time.Now().Unix()
	session.state.Turns = session.turns
	session.state.ToolCalls = session.toolCalls
	session.state.ToolCounts = copyCounts(session.toolCounts)
	session.state.Usage = session.usage
	session.state.ActiveMillis = session.activeTime().Milliseconds()
	return session.state
}

// errEventStreamClosed — поток сессии уже закрыт финалом или снятием паузы.
var errEventStreamClosed = errors.New("session event stream is closed")

// emit держит sendMu на всё время ожидания фронта: поток закрывает другая горутина.
// Недоставка — не ошибка: работа сессии не зависит от того, читает ли фронт.
func (s *Service) emit(session *runtimeSession, event core.Event) error {
	event.SessionID = session.id
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return errEventStreamClosed
	}
	if session.frontStalled.Load() {
		return s.dropUnlessRead(session, event)
	}
	timer := time.NewTimer(time.Duration(s.deps.Loop.EventSendTimeoutMillis) * time.Millisecond)
	defer timer.Stop()
	select {
	case <-session.ctx.Done():
		return session.ctx.Err()
	case session.events <- event:
		return nil
	case <-timer.C:
		session.frontStalled.Store(true)
		s.dropEvent(session, event)
		return nil
	}
}

// dropUnlessRead — короткий путь для уже вставшего фронта: без ожидания таймаута
// на каждом событии.
func (s *Service) dropUnlessRead(session *runtimeSession, event core.Event) error {
	if err := session.ctx.Err(); err != nil {
		return err
	}
	select {
	case session.events <- event:
		session.frontStalled.Store(false)
	default:
		s.dropEvent(session, event)
	}
	return nil
}

// dropEvent — единственная точка записи метрики events_dropped: ненулевое значение
// в проде означает баг транспорта, а не норму (релей читает канал всегда).
func (s *Service) dropEvent(session *runtimeSession, event core.Event) {
	s.deps.Meter.Add("events_dropped", 1)
	s.deps.Logger.Warn("session event dropped: front is not reading", "session_id", session.id, "kind", event.Kind)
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
		// сюда идёт только сбой, завершивший сессию: отказы отдельных вызовов
		// остаются в истории сообщений результатами тулов
		result.Error = failureCause(status, runErr)
		session.mu.Lock()
		session.stopActive()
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
		case core.SessionFailed:
			finalEvent.Kind = core.EventFailed
			finalEvent.Error = "Could not complete the request."
			if runErr != nil {
				finalEvent.Error = runErr.Error()
				s.deps.Logger.Error("agent session failed", "session_id", session.id, "error", runErr)
			}
		case core.SessionCancelled:
			finalEvent.Kind = core.EventCancelled
		}
		s.release(session)
		if text := session.finalAnswer(); status == core.SessionSucceeded && text != "" {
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

// sendTerminal доставляет события финала с тем же ограничением по времени,
// что и обычный emit: фронт мог перестать читать канал. Недоставка — факт для лога,
// исход работы к этому моменту уже записан.
// failureCause: у отменённой сессии причина это сама отмена, сообщать нечего.
func failureCause(status core.SessionStatus, runErr error) string {
	if runErr == nil || status == core.SessionSucceeded || status == core.SessionCancelled {
		return ""
	}
	return runErr.Error()
}

func (s *Service) sendTerminal(session *runtimeSession, event core.Event) bool {
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return false
	}
	if session.frontStalled.Load() {
		select {
		case session.events <- event:
			session.frontStalled.Store(false)
			return true
		default:
			return false
		}
	}
	timer := time.NewTimer(time.Duration(s.deps.Loop.EventSendTimeoutMillis) * time.Millisecond)
	defer timer.Stop()
	select {
	case session.events <- event:
		return true
	case <-timer.C:
		return false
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
