// Возобновление запаркованной сессии: захват ожидания, закрытие висящего
// tool_call и продолжение loop с сохранённых счётчиков в новой горутине.
package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/control"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/store"
)

// captureParked забирает запаркованную сессию в работу под мьютексом: вход,
// заставший фиксацию паузы, сначала ждёт её публикации.
func (s *Engine) captureParked(session *runtimeSession) error {
	session.awaitPublication()
	if !s.tryTransition(session, evCapture) {
		if session.answerTaken() {
			return ErrReplyAlreadySubmitted
		}
		return ErrSessionNotWaiting
	}
	if session.expiryReached() {
		s.settleParked(session, core.StatusExpired)
		return ErrSessionExpired
	}
	return nil
}

// replyDetached это Reply на сессию без живого канала (рестарт процесса или иной инстанс).
// Срок жизни проверяется по сохранённому состоянию, поэтому пауза не висит вечно:
// отмена и истечение фиксируют терминальный статус, живая пауза даёт ErrSessionDetached.
func (s *Engine) replyDetached(ctx context.Context, sessionID string, reply core.Reply) error {
	state, err := s.detachedState(ctx, sessionID)
	if err != nil {
		if reply.Cancel && errors.Is(err, ErrSessionDetached) {
			s.settleDetached(state, core.StatusCancelled)
			return nil
		}
		return err
	}
	return ErrSessionDetached
}

// stopDetached закрывает сессию, которой нет в памяти процесса: осиротевшую
// исполнявшуюся или паузу без канала. Терминальная сессия не переписывается,
// повторный Stop вторую запись результата не пишет.
func (s *Engine) stopDetached(ctx context.Context, sessionID string) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	state, err := s.deps.Sessions.LoadState(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrSessionNotFound
		}
		return fmt.Errorf("load session state: %w", err)
	}
	if !state.Status.Live() {
		return ErrSessionFinished
	}
	if expiredAt(state) {
		s.settleDetached(state, core.StatusExpired)
		return ErrSessionExpired
	}
	s.settleDetached(state, core.StatusCancelled)
	s.recordDetachedResult(state)
	return nil
}

// recordDetachedResult пишет запись результата сессии без исполнителя: счётчики
// и стоимость берутся из сохранённого состояния, своей работы у неё не осталось.
func (s *Engine) recordDetachedResult(state core.SessionState) {
	result := core.SessionResult{
		Status:           core.StatusCancelled,
		Turns:            state.Turns,
		CostUSD:          state.Usage.CostUSD,
		ToolCalls:        state.ToolCalls,
		InputTokens:      state.Usage.InputTokens,
		OutputTokens:     state.Usage.OutputTokens,
		ReasoningTokens:  state.Usage.ReasoningTokens,
		CacheReadTokens:  state.Usage.CacheReadTokens,
		CacheWriteTokens: state.Usage.CacheWriteTokens,
	}
	if err := s.deps.SessionSink.AppendSession(context.Background(), store.SessionRecord{
		ID: state.ID, UserID: state.UserID, Result: result,
	}); err != nil {
		s.deps.Logger.Error("write session result", "session_id", state.ID, "error", err)
	}
}

// detachedState читает состояние паузы, за которой нет runtime: единственный
// источник срока жизни в этом случае это store.
func (s *Engine) detachedState(ctx context.Context, sessionID string) (core.SessionState, error) {
	state, err := s.deps.Sessions.LoadState(ctx, sessionID)
	if err != nil {
		return core.SessionState{}, ErrSessionNotFound
	}
	switch {
	case state.Status == core.StatusExpired:
		return state, ErrSessionExpired
	case phaseOfStatus(state.Status) == phasePaused:
	default:
		return core.SessionState{}, ErrSessionNotFound
	}
	if expiredAt(state) {
		s.settleDetached(state, core.StatusExpired)
		return state, ErrSessionExpired
	}
	return state, ErrSessionDetached
}

// settleDetached фиксирует терминальный статус сессии, к которой не подключён фронт:
// исполнителя нет, поэтому переход проверяется по сохранённому статусу.
func (s *Engine) settleDetached(state core.SessionState, status core.SessionStatus) {
	event, ok := terminalEvent(status)
	if !ok {
		s.deps.Logger.Error("unknown detached outcome", "session_id", state.ID, "status", status)
		return
	}
	session := detachedSession(state)
	session.clearPending()
	if err := s.transition(session, event); err != nil {
		s.deps.Logger.Error("settle detached session", "session_id", state.ID, "status", status, "error", err)
		return
	}
	if err := s.persistDetached(session); err != nil {
		s.deps.Logger.Error("save detached session status", "session_id", state.ID, "status", status, "error", err)
	}
}

func (s *Engine) resume(session *runtimeSession, reply core.Reply) {
	// паузу мог снять другой инстанс: терминальный статус в store — уже не пауза,
	// и оживлять его нельзя, поэтому проверка идёт до захвата исполнителя
	state, stateErr := s.deps.Sessions.LoadState(session.ctx, session.id)
	if stateErr == nil && phaseOfStatus(state.Status) != phasePaused {
		s.abandonStalePark(session, state)
		return
	}
	s.execute(session, func() error {
		if stateErr != nil {
			return fmt.Errorf("load parked session state: %w", stateErr)
		}
		if err := state.Validate(); err != nil {
			return fmt.Errorf("parked session state is incomplete: %w", err)
		}
		history, err := s.deps.Sessions.LoadHistory(session.ctx, state.ConversationID)
		if err != nil {
			return fmt.Errorf("load parked conversation history: %w", err)
		}
		contextMessages, err := s.deps.Sessions.LoadContext(session.ctx, state.ConversationID)
		if err != nil {
			return fmt.Errorf("load parked conversation context: %w", err)
		}
		// старый висящий вызов не должен мешать возобновлению: закрывается до проверки
		repairs := interruptedResults(history, state.PendingCallID)
		repaired := append(append([]core.Message{}, history...), repairs...)
		if err := validatePause(state, repaired); err != nil {
			return fmt.Errorf("parked session state is incomplete: %w", err)
		}
		s.adopt(session, state, history, contextMessages)
		if err := s.transition(session, evResume); err != nil {
			return err
		}
		for _, message := range repairs {
			if err := s.appendMessage(session, message); err != nil {
				return err
			}
		}
		if err := s.buildTools(session.ctx, session, state.Sources); err != nil {
			return err
		}
		if err := s.closePendingInput(session, state, reply); err != nil {
			return err
		}
		s.startBudgetGuard(session)
		text, err := s.runLoop(session)
		if !errors.Is(err, control.ErrParked) {
			session.setFinalText(text)
		}
		return err
	})
}

// validatePause сверяет сохранённую паузу с историей диалога: возобновление
// закрывает ровно один висящий вызов, и он же объявлен ожидаемым вводом. Проверка
// живёт в агенте, потому что store хранит статус и историю раздельно.
func validatePause(state core.SessionState, history []core.Message) error {
	open := OpenToolCalls(history)
	if len(open) != 1 {
		return fmt.Errorf("session state waits with %d open tool calls, want exactly the pending one", len(open))
	}
	if open[0] != state.PendingCallID {
		return fmt.Errorf("session state waits with open tool call %q, want the pending one %q", open[0], state.PendingCallID)
	}
	return nil
}

// abandonStalePark закрывает рантайм сессии, чью паузу снял другой инстанс: в store
// уже лежит исход, поэтому второй раз он не пишется, а сессия отпускает слот чтобы не
// держать пользователя занятым.
func (s *Engine) abandonStalePark(session *runtimeSession, state core.SessionState) {
	s.deps.Logger.Info("parked session was settled elsewhere", "session_id", session.id, "status", state.Status)
	session.clearPending()
	if event, ok := terminalEvent(state.Status); ok {
		s.tryTransition(session, event)
	} else {
		s.deps.Logger.Error("settled session has an unknown status", "session_id", session.id, "status", state.Status)
	}
	s.dropSlot(session)
	s.release(session)
}

// adopt переносит сохранённое состояние в runtime-сессию: счётчики продолжаются,
// а не начинаются с начала.
func (s *Engine) adopt(session *runtimeSession, state core.SessionState, history, contextMessages []core.Message) {
	session.mu.Lock()
	state.PendingInput = nil
	state.PendingCallID = ""
	session.state = state
	session.history = history
	session.context = contextMessages
	session.budget = budgetFromState(state)
	session.toolCounts = copyCounts(state.ToolCounts)
	if session.toolCounts == nil {
		session.toolCounts = make(map[string]int)
	}
	session.budget.startActive()
	session.mu.Unlock()
}

// closePendingInput закрывает висящий вызов парным результатом: ответами либо
// отказом; свободный текст пользователя уходит отдельным сообщением.
func (s *Engine) closePendingInput(session *runtimeSession, state core.SessionState, reply core.Reply) error {
	if state.PendingInput == nil || state.PendingCallID == "" {
		return nil
	}
	declined := reply.Declined || reply.Text != "" || len(reply.Answers) == 0
	result := core.ToolResult{CallID: state.PendingCallID, Name: control.AskUserName}
	if declined {
		result.Error = prompts.AskUserDeclined()
	} else if encoded, err := json.Marshal(reply); err == nil {
		result.Output = encoded
	}
	if err := s.appendMessage(session, core.Message{
		Role:  core.RoleTool,
		Parts: []core.Part{{Kind: "tool_result", ToolResult: &result}},
	}); err != nil {
		return err
	}
	if declined && reply.Text != "" {
		return s.appendMessage(session, core.Message{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: reply.Text}}})
	}
	return nil
}

// stopParked единственная точка отмены: пауза забирается тем же атомарным
// захватом, что и возобновление. Проигранный захват означает, что паузу уже взял
// в работу loop, поэтому отмена идёт в его контекст, а не в пустоту.
func (s *Engine) stopParked(session *runtimeSession) {
	session.awaitPublication()
	if s.tryTransition(session, evCapture) {
		// отмена не исполняет loop: достаточно счётчиков, история не читается
		state, err := s.deps.Sessions.LoadState(context.Background(), session.id)
		if err != nil {
			s.deps.Logger.Error("load parked session state", "session_id", session.id, "error", err)
		} else {
			s.adopt(session, state, nil, nil)
		}
		s.finalize(session, core.StatusCancelled, nil)
		return
	}
	// паузы уже нет: отмена уходит в контекст владельца, если он ещё исполняет,
	// и отпадает без следа в терминальной фазе
	if s.tryTransition(session, evCancelRequest) {
		session.cancel(nil)
	}
}
