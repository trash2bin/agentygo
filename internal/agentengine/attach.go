package agentengine

import (
	"context"
	"errors"
	"fmt"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/control"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/store"
)

// Attach отдаёт канал событий: живая сессия перепривязывается, из store собирается заново.
func (s *Engine) Attach(ctx context.Context, sessionID, userID string) (Session, error) {
	if sessionID == "" || userID == "" {
		return Session{}, errors.New("session id and user id are required")
	}
	state, err := s.deps.Sessions.LoadState(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return Session{}, ErrSessionNotFound
		}
		return Session{}, fmt.Errorf("load session state: %w", err)
	}
	if state.UserID != userID {
		return Session{}, ErrSessionOwned
	}
	if session, ok := s.session(sessionID); ok {
		events := s.rebindEvents(session)
		if err := s.redeliverInteraction(session); err != nil {
			return Session{}, err
		}
		return Session{ID: session.id, ConversationID: session.conversationID, Events: events}, nil
	}
	switch phaseOfStatus(state.Status) {
	case phaseActive:
		return s.attachInterrupted(ctx, state)
	case phasePaused:
		return s.attachParked(ctx, state)
	}
	return Session{}, ErrSessionFinished
}

func (s *Engine) attachParked(ctx context.Context, state core.SessionState) (Session, error) {
	if expiredAt(state) {
		_ = s.settleDetached(state, core.StatusExpired)
		return Session{}, ErrSessionExpired
	}
	if err := state.Validate(); err != nil {
		return Session{}, fmt.Errorf("parked session state is incomplete: %w", err)
	}
	history, err := s.deps.Sessions.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		return Session{}, fmt.Errorf("load parked conversation history: %w", err)
	}
	contextMessages, err := s.deps.Sessions.LoadContext(ctx, state.ConversationID)
	if err != nil {
		return Session{}, fmt.Errorf("load parked conversation context: %w", err)
	}
	repairs := interruptedResults(history, state.PendingCallID)
	repaired := append(append([]core.Message{}, history...), repairs...)
	if err := validatePause(state, repaired); err != nil {
		return Session{}, fmt.Errorf("parked session state is incomplete: %w", err)
	}
	session, err := detachedShell(state)
	if err != nil {
		return Session{}, err
	}
	session.mu.Lock()
	session.state = state
	session.history = history
	session.context = contextMessages
	session.budget = budgetFromState(state)
	session.toolCounts = copyCounts(state.ToolCounts)
	session.mu.Unlock()
	for _, message := range repairs {
		if err := s.appendMessage(session, message); err != nil {
			session.cancel(nil)
			return Session{}, err
		}
	}
	s.dropHistory(session)
	if err := s.registerShell(session); err != nil {
		session.cancel(nil)
		return Session{}, err
	}
	interaction := *state.PendingInput
	if err := s.emit(session, core.Event{Kind: core.EventInteraction, Interaction: &interaction}); err != nil {
		s.release(session)
		return Session{}, err
	}
	return Session{ID: session.id, ConversationID: session.conversationID, Events: session.events}, nil
}

func (s *Engine) attachInterrupted(ctx context.Context, state core.SessionState) (Session, error) {
	if err := validateBudget(state.Budget); err != nil {
		return Session{}, fmt.Errorf("session budget is incomplete: %w", err)
	}
	history, err := s.deps.Sessions.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		return Session{}, fmt.Errorf("load interrupted conversation history: %w", err)
	}
	contextMessages, err := s.deps.Sessions.LoadContext(ctx, state.ConversationID)
	if err != nil {
		return Session{}, fmt.Errorf("load interrupted conversation context: %w", err)
	}
	session, err := detachedShell(state)
	if err != nil {
		return Session{}, err
	}
	if err := s.admit(ctx, session); err != nil {
		session.cancel(nil)
		return Session{}, err
	}
	s.adopt(session, state, history, contextMessages)
	if err := s.registerShell(session); err != nil {
		s.dropSlot(session)
		session.cancel(nil)
		return Session{}, err
	}
	go s.resumeInterrupted(session)
	return Session{ID: session.id, ConversationID: session.conversationID, Events: session.events}, nil
}

func (s *Engine) resumeInterrupted(session *runtimeSession) {
	s.execute(session, func() error {
		if err := s.buildTools(session.ctx, session, session.sourcesSnapshot()); err != nil {
			return err
		}
		if err := s.closeInterruptedCalls(session); err != nil {
			return err
		}
		if text, finished := finishedAnswer(session); finished {
			session.setFinalText(text)
			return nil
		}
		s.startBudgetGuard(session)
		text, err := s.runLoop(session)
		if !errors.Is(err, control.ErrParked) {
			session.setFinalText(text)
		}
		return err
	})
}

func (s *Engine) closeInterruptedCalls(session *runtimeSession) error {
	messages := interruptedResults(session.historySnapshot(), "")
	if len(messages) == 0 {
		return nil
	}
	for _, message := range messages {
		if err := s.appendMessage(session, message); err != nil {
			return err
		}
	}
	s.deps.Logger.Warn("closed dangling tool calls of an interrupted run",
		"session_id", session.id, "calls", len(messages))
	return nil
}

func finishedAnswer(session *runtimeSession) (string, bool) {
	history := session.historySnapshot()
	if len(history) == 0 {
		return "", false
	}
	last := history[len(history)-1]
	if last.Role != core.RoleAssistant || len(toolCalls(last)) != 0 {
		return "", false
	}
	text := messageText(last)
	return text, text != ""
}

func detachedShell(state core.SessionState) (*runtimeSession, error) {
	if state.ID == "" || state.ConversationID == "" {
		return nil, errors.New("session state is incomplete")
	}
	sessionCtx, cancel := context.WithCancelCause(context.Background())
	return &runtimeSession{
		id:             state.ID,
		userID:         state.UserID,
		conversationID: state.ConversationID,
		ctx:            sessionCtx,
		cancel:         cancel,
		events:         make(chan core.Event, sessionEventBuffer),
		toolCounts:     make(map[string]int),
		phase:          phaseOfStatus(state.Status),
	}, nil
}

func (s *Engine) registerShell(session *runtimeSession) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if sessionID := s.byConversation[session.conversationID]; sessionID != "" {
		if s.sessions[sessionID] != nil {
			return ErrActiveSession
		}
		delete(s.byConversation, session.conversationID)
	}
	if _, exists := s.sessions[session.id]; exists {
		return ErrActiveSession
	}
	s.sessions[session.id] = session
	s.byConversation[session.conversationID] = session.id
	return nil
}

// rebindEvents закрывает прежний канал и считает потерянный буфер.
func (s *Engine) rebindEvents(session *runtimeSession) <-chan core.Event {
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return session.events
	}
	previous := session.events
	discarded := len(previous)
	session.events = make(chan core.Event, sessionEventBuffer)
	session.frontStalled.Store(false)
	close(previous)
	if discarded > 0 {
		s.deps.Meter.Add(metricEventsDiscardedOnRebind, float64(discarded))
		s.deps.Logger.Warn("session events discarded on channel rebind",
			"session_id", session.id, "discarded", discarded)
	}
	return session.events
}

func (s *Engine) redeliverInteraction(session *runtimeSession) error {
	session.awaitPublication()
	session.mu.Lock()
	phase := session.phase
	var interaction *core.Interaction
	if phase == phasePaused && session.state.PendingInput != nil {
		pending := *session.state.PendingInput
		interaction = &pending
	}
	session.mu.Unlock()
	if interaction == nil {
		return nil
	}
	return s.emit(session, core.Event{Kind: core.EventInteraction, Interaction: interaction})
}

func interruptedResults(history []core.Message, keepCallID string) []core.Message {
	dangling := DanglingCalls(history)
	closed := make([]core.Message, 0, len(dangling))
	for _, call := range dangling {
		if call.ID == keepCallID {
			continue
		}
		closed = append(closed, core.Message{
			Role: core.RoleTool,
			Parts: []core.Part{{Kind: "tool_result", ToolResult: &core.ToolResult{
				CallID: call.ID, Name: call.Name, Error: prompts.ToolCallInterrupted(),
			}}},
		})
	}
	return closed
}
