// Возобновление запаркованной сессии: захват ожидания, закрытие висящего
// tool_call и продолжение loop с сохранённых счётчиков в новой горутине.
package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"time"

	"market-agent/internal/agent/control"
	"market-agent/internal/agent/prompts"
	"market-agent/internal/core"
)

// captureParked забирает запаркованную сессию в работу под мьютексом: вход,
// заставший фиксацию паузы, сначала ждёт её публикации.
func (s *Service) captureParked(session *runtimeSession) error {
	session.awaitPublication()
	if !s.tryTransition(session, evCapture) {
		if session.answerTaken() {
			return ErrReplyAlreadySubmitted
		}
		return ErrSessionNotWaiting
	}
	if session.expiryReached() {
		s.settleParked(session, core.StateExpired)
		return ErrSessionExpired
	}
	return nil
}

// replyDetached — Reply на сессию без живого канала (рестарт процесса или иной инстанс).
// Срок жизни проверяется по сохранённому состоянию, поэтому пауза не висит вечно:
// отмена фиксирует терминальный статус, истечение — истечение, живая пауза — ErrSessionDetached.
func (s *Service) replyDetached(ctx context.Context, sessionID string, reply core.Reply) error {
	state, err := s.detachedState(ctx, sessionID)
	if err != nil {
		if reply.Cancel && errors.Is(err, ErrSessionDetached) {
			s.settleDetached(state, core.StateCancelled)
			return nil
		}
		return err
	}
	return ErrSessionDetached
}

// detachedState — состояние паузы, за которой нет runtime: единственный
// источник срока жизни в этом случае — store.
func (s *Service) detachedState(ctx context.Context, sessionID string) (core.SessionState, error) {
	state, err := s.deps.Sessions.LoadState(ctx, sessionID)
	if err != nil || state.Status != string(core.StateWaiting) {
		return core.SessionState{}, ErrSessionNotFound
	}
	if expiredAt(state) {
		s.settleDetached(state, core.StateExpired)
		return state, ErrSessionExpired
	}
	return state, ErrSessionDetached
}

// settleDetached фиксирует терминальный статус сессии, к которой не подключён фронт:
// исполнителя нет, поэтому переход проверяется по сохранённому статусу.
func (s *Service) settleDetached(state core.SessionState, status core.SessionStateStatus) {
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

func (s *Service) resume(session *runtimeSession, reply core.Reply) {
	s.execute(session, func() error {
		state, err := s.deps.Sessions.LoadState(session.ctx, session.id)
		if err != nil {
			return fmt.Errorf("load parked session state: %w", err)
		}
		if err := state.Validate(); err != nil {
			return fmt.Errorf("parked session state is incomplete: %w", err)
		}
		s.adopt(session, state)
		if err := s.transition(session, evResume); err != nil {
			return err
		}
		if err := s.buildTools(session.ctx, session, state.Marketplaces); err != nil {
			return err
		}
		if err := s.closePendingInput(session, state, reply); err != nil {
			return err
		}
		text, err := s.runLoop(session)
		if !errors.Is(err, control.ErrParked) {
			session.setFinalText(text)
		}
		return err
	})
}

// adopt переносит сохранённое состояние в runtime-сессию: счётчики продолжаются,
// а не начинаются с начала.
func (s *Service) adopt(session *runtimeSession, state core.SessionState) {
	session.mu.Lock()
	state.PendingInput = nil
	state.PendingCallID = ""
	session.state = state
	session.budget = state.Budget
	session.turns = state.Turns
	session.toolCalls = state.ToolCalls
	session.toolCounts = copyCounts(state.ToolCounts)
	if session.toolCounts == nil {
		session.toolCounts = make(map[string]int)
	}
	session.usage = state.Usage
	session.activeMillis = state.ActiveMillis
	session.activeSince = time.Time{}
	session.startActive()
	session.mu.Unlock()
}

// closePendingInput закрывает висящий вызов парным результатом: ответами либо
// отказом; свободный текст пользователя уходит отдельным сообщением.
func (s *Service) closePendingInput(session *runtimeSession, state core.SessionState, reply core.Reply) error {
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

// stopParked — единственная точка отмены: пауза забирается тем же атомарным
// захватом, что и возобновление. Проигранный захват означает, что паузу уже взял
// в работу loop, поэтому отмена идёт в его контекст, а не в пустоту.
func (s *Service) stopParked(session *runtimeSession) {
	session.awaitPublication()
	if s.tryTransition(session, evCapture) {
		state, err := s.deps.Sessions.LoadState(context.Background(), session.id)
		if err != nil {
			s.deps.Logger.Error("load parked session state", "session_id", session.id, "error", err)
		} else {
			s.adopt(session, state)
		}
		s.finalize(session, core.SessionCancelled, nil)
		return
	}
	// паузы уже нет: отмена уходит в контекст владельца, если он ещё исполняет,
	// и отпадает без следа в терминальной фазе
	if s.tryTransition(session, evCancelRequest) {
		session.cancel()
	}
}
