package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/control"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/store"
)

func (s *Engine) run(session *runtimeSession, systemPrompt, initialText string) {
	s.execute(session, func() error {
		if err := s.appendSystemPrompt(session, systemPrompt); err != nil {
			return err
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

// execute общая обёртка работы loop для старта и возобновления: паника и ошибка
// финализируют сессию, парковка не финализирует.
func (s *Engine) execute(session *runtimeSession, body func() error) {
	status := core.StatusFailed
	var runErr error
	defer func() {
		if recovered := recover(); recovered != nil {
			runErr = fmt.Errorf("agent loop panic: %v", recovered)
			status = core.StatusFailed
			s.deps.Logger.Error("agent loop panic", "session_id", session.id, "panic", recovered)
		}
		if errors.Is(runErr, control.ErrParked) {
			return
		}
		s.finalize(session, status, runErr)
	}()
	runErr = body()
	// бюджет объясняет прерванный прогон, но не переписывает успешный исход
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

// sessionCancelled: отмена засчитывается, только если провалилась операция самого
// контекста сессии. Внутренний таймаут (свой deadline у записи состояния, у вызова
// LLM или тула) остаётся сбоем, иначе причина теряется за словом canceled.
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
		// бюджет проверяется только в начале турна: стоимость сверх лимита останавливает следующий турн,
		// а не обрезает текущий ответ; лимит ведётся для учёта, а не для обрезки
		if err := session.budget.exhausted(); err != nil {
			return "", err
		}
		turn := session.budget.startTurn()
		finalCall := turn > session.budget.turnLimit()+s.deps.Loop.ExtraTurns
		if turn == session.budget.turnLimit() {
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
			ConversationID: session.conversationID,
			Turn:           turn,
			Model:          session.budget.limit.Model,
			ModelFallbacks: append([]string(nil), session.budget.limit.ModelFallbacks...),
			Pool:           session.budget.limit.Pool,
			Messages:       session.historySnapshot(),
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
			return messageText(response.Message), nil
		}
		results, err := s.executeToolCalls(session, calls)
		if err != nil {
			// сбой или отмена посреди турна: результаты успевших вызовов обязаны дойти
			// до store, иначе продолжение диалога повторит уже сделанное
			if appendErr := s.appendToolResults(session, results, -1); appendErr != nil {
				return "", appendErr
			}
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
			// отказ контрольного тула фронту событием не излучается: он остаётся в истории результатом-ошибкой для модели
			results[i] = result
		}
		if parkIndex >= 0 {
			// порядок обязательный: результаты турна в историю, затем park() одним
			// заходом (запись состояния, освобождение истории, публикация паузы),
			// и только потом опросник фронту: быстрый ответ возобновляет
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
			// поток мог закрыть заместивший паузу Start: сессия уже улажена замещением,
			// и закрытый поток — не сбой прогона, пауза остаётся исходом без финализации
			if err := s.emit(session, core.Event{Kind: core.EventInteraction, Interaction: &interaction}); err != nil {
				if errors.Is(err, errEventStreamClosed) {
					return "", control.ErrParked
				}
				return "", err
			}
			return "", control.ErrParked
		}
		if err := s.appendToolResults(session, results, -1); err != nil {
			return "", err
		}
	}
}

//	пишет результаты турна одним сообщением; skip исключает
//
// висящий вызов, который закроется при возобновлении. Вызов не донёс собственный
// исход, если его прервала отмена сессии: такой вызов получает текст об отмене, а
// сама запись идёт на отвязанном контексте — исход уже произошёл, отмена его не стирает.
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

// отклоняет вызов до исполнения: модель получает результат-ошибку, а фронт — завершение вызова с причиной.
// События начала у такого вызова нет.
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

// выполняет неинтерактивные вызовы турна: недоступный фронт
// обрывает турн до запуска оставшихся вызовов.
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
		// лимит конкретного тула проверяется до списания: отклонённый вызов не расходует общий лимит вызовов
		if limit > 0 && session.toolCounts[call.Name]+1 > limit {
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

func (s *Engine) appendMessage(session *runtimeSession, message core.Message) error {
	return s.appendMessageCtx(session.ctx, session, message)
}

// дописывает сообщение по отвязанному контексту: отмена
// сессии не отменяет уже произошедший исход.
func (s *Engine) appendMessageDetached(session *runtimeSession, message core.Message) error {
	ctx, cancel := s.detachedContext()
	defer cancel()
	return s.appendMessageCtx(ctx, session, message)
}

func (s *Engine) appendMessageCtx(ctx context.Context, session *runtimeSession, message core.Message) error {
	// кривые аргументы модели не должны отравлять историю: невалидный JSON ломает marshal следующих запросов к провайдеру.
	for i := range message.Parts {
		call := message.Parts[i].ToolCall
		if call != nil && !json.Valid(call.Arguments) {
			call.Arguments = json.RawMessage("{}")
		}
	}
	state := s.stateSnapshot(session)
	if !session.ephemeral {
		if err := s.deps.Sessions.CommitTurn(ctx, state, []core.Message{message}); err != nil {
			return err
		}
	}
	session.mu.Lock()
	session.history = append(session.history, message)
	session.mu.Unlock()
	return nil
}

// состояние с обновлёнными счётчиками под session.mu. Зовётся
// только перед фиксацией, поэтому номер здесь и растёт — по одному на запись.
func (s *Engine) stateSnapshot(session *runtimeSession) core.SessionState {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.state.CommitSeq++
	session.state.UpdatedAtUnix = time.Now().Unix()
	session.state.Turns = session.budget.turns
	session.state.ToolCalls = session.budget.toolCalls
	session.state.ToolCounts = copyCounts(session.toolCounts)
	session.state.Usage = session.budget.usage
	session.state.ActiveMillis = session.budget.activeTime().Milliseconds()
	return session.state
}

// снимок живого состояния для чтения: без роста CommitSeq и без записи.
func (s *Engine) liveState(session *runtimeSession) core.SessionState {
	session.mu.Lock()
	defer session.mu.Unlock()
	state := session.state
	state.Turns = session.budget.turns
	state.ToolCalls = session.budget.toolCalls
	state.ToolCounts = copyCounts(session.toolCounts)
	state.Usage = session.budget.usage
	state.ActiveMillis = session.budget.activeTime().Milliseconds()
	return state
}

// поток сессии уже закрыт финалом или снятием паузы.
var errEventStreamClosed = errors.New("session event stream is closed")

// держит sendMu на всё время ожидания фронта: поток закрывает другая горутина.
// Недоставка не ошибка: работа сессии не зависит от того, читает ли фронт.
func (s *Engine) emit(session *runtimeSession, event core.Event) error {
	event.SessionID = session.id
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return errEventStreamClosed
	}
	// свободный буфер принимает событие и после отмены сессии: фронт должен
	// увидеть, чем закрылся уже начатый вызов
	select {
	case session.events <- event:
		session.frontStalled.Store(false)
		return nil
	default:
	}
	if session.frontStalled.Load() {
		return s.dropUnlessRead(session, event)
	}
	if err := session.ctx.Err(); err != nil {
		return err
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

// короткий путь для уже вставшего фронта: без ожидания таймаута на каждом событии.
func (s *Engine) dropUnlessRead(session *runtimeSession, event core.Event) error {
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

// единственная точка записи метрики events_dropped: ненулевое значение
// в проде означает баг транспорта, а не норму (релей читает канал всегда).
func (s *Engine) dropEvent(session *runtimeSession, event core.Event) {
	s.deps.Meter.Add("events_dropped", 1)
	s.deps.Logger.Warn("session event dropped: front is not reading", "session_id", session.id, "kind", event.Kind)
}

func (s *Engine) finalize(session *runtimeSession, status core.SessionStatus, runErr error) {
	session.finalize.Do(func() {
		session.stopGuard()
		result := core.SessionResult{
			Status:           status,
			Turns:            session.budget.turns,
			CostUSD:          session.budget.usage.CostUSD,
			ToolCalls:        session.budget.toolCalls,
			InputTokens:      session.budget.usage.InputTokens,
			OutputTokens:     session.budget.usage.OutputTokens,
			ReasoningTokens:  session.budget.usage.ReasoningTokens,
			CacheReadTokens:  session.budget.usage.CacheReadTokens,
			CacheWriteTokens: session.budget.usage.CacheWriteTokens,
		}
		// сюда идёт только сбой, завершивший сессию: отказы отдельных вызовов
		// остаются в истории сообщений результатами тулов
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

// доставляет события финала с тем же ограничением по времени,
// что и обычный emit: фронт мог перестать читать канал. Недоставка факт для лога,
// исход работы к этому моменту уже записан.
// failureCause: у отменённой сессии причина это сама отмена, сообщать нечего.
func failureCause(status core.SessionStatus, runErr error) string {
	if runErr == nil || status == core.StatusSucceeded || status == core.StatusCancelled {
		return ""
	}
	return runErr.Error()
}

func (s *Engine) sendTerminal(session *runtimeSession, event core.Event) bool {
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

// пишет системный промпт фронта до первого сообщения пользователя.
// История только растёт, поэтому совпадающий с последним записанным промпт не дублируется,
// а отличающийся дописывается как новое системное сообщение.
func (s *Engine) appendSystemPrompt(session *runtimeSession, prompt string) error {
	if prompt == "" || session.lastSystemPrompt() == prompt {
		return nil
	}
	return s.appendMessage(session, core.Message{
		Role:  core.RoleSystem,
		Parts: []core.Part{{Kind: "text", Text: prompt}},
	})
}

// возвращает текст последнего системного сообщения истории.
func (session *runtimeSession) lastSystemPrompt() string {
	session.mu.Lock()
	defer session.mu.Unlock()
	for i := len(session.history) - 1; i >= 0; i-- {
		message := session.history[i]
		if message.Role != core.RoleSystem {
			continue
		}
		for _, part := range message.Parts {
			if part.Kind == "text" {
				return part.Text
			}
		}
		return ""
	}
	return ""
}

// копия среза для отправки провайдеру: сообщения неизменяемы после
// записи (дописывается только срез), поэтому хватает копии заголовков. Правило
// держится на том, что сообщение не правится после appendMessage — новые данные
// это новое сообщение.
func (session *runtimeSession) historySnapshot() []core.Message {
	session.mu.Lock()
	defer session.mu.Unlock()
	return cloneHistory(session.history)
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
