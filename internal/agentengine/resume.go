package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/store"
)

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

func (s *Engine) replyDetached(ctx context.Context, sessionID, userID string, reply core.Reply) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	state, err := s.deps.Sessions.LoadState(ctx, sessionID)
	if err != nil {
		return ErrSessionNotFound
	}
	if state.UserID != userID {
		return ErrSessionOwned
	}
	if err := s.validateReplyInput(reply); err != nil {
		return err
	}
	state, err = s.classifyDetached(state)
	if err != nil {
		if reply.Cancel && errors.Is(err, ErrSessionDetached) {
			return s.cancelDetached(state)
		}
		return err
	}
	return ErrSessionDetached
}

func (s *Engine) stopDetached(ctx context.Context, sessionID, userID string) error {
	s.stopMu.Lock()
	defer s.stopMu.Unlock()
	state, err := s.deps.Sessions.LoadState(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return ErrSessionNotFound
		}
		return fmt.Errorf("load session state: %w", err)
	}
	if state.UserID != userID {
		return ErrSessionOwned
	}
	if !state.Status.Live() {
		return ErrSessionFinished
	}
	if expiredAt(state) {
		_ = s.settleDetached(state, core.StatusExpired)
		return ErrSessionExpired
	}
	return s.cancelDetached(state)
}

func (s *Engine) cancelDetached(state core.SessionState) error {
	if err := s.settleDetached(state, core.StatusCancelled); err != nil {
		return err
	}
	s.recordDetachedResult(state)
	return nil
}

func (s *Engine) recordDetachedResult(state core.SessionState) {
	result := core.SessionResult{
		Status:           core.StatusCancelled,
		Reason:           core.StopReasonCancelled,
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

func (s *Engine) classifyDetached(state core.SessionState) (core.SessionState, error) {
	switch {
	case state.Status == core.StatusExpired:
		return state, ErrSessionExpired
	case phaseOfStatus(state.Status) == phasePaused:
	default:
		return core.SessionState{}, ErrSessionNotFound
	}
	if expiredAt(state) {
		_ = s.settleDetached(state, core.StatusExpired)
		return state, ErrSessionExpired
	}
	return state, ErrSessionDetached
}

func (s *Engine) settleDetached(state core.SessionState, status core.SessionStatus) error {
	event, ok := terminalEvent(status)
	if !ok {
		s.deps.Logger.Error("unknown detached outcome", "session_id", state.ID, "status", status)
		return fmt.Errorf("unknown detached outcome %q", status)
	}
	session := detachedSession(state)
	session.clearPending()
	if err := s.transition(session, event); err != nil {
		s.deps.Logger.Error("settle detached session", "session_id", state.ID, "status", status, "error", err)
		return err
	}
	if err := s.persistDetached(session); err != nil {
		s.deps.Logger.Error("save detached session status", "session_id", state.ID, "status", status, "error", err)
		return err
	}
	return nil
}

func (s *Engine) resume(session *runtimeSession, reply core.Reply) {
	state, stateErr := s.deps.Sessions.LoadState(session.ctx, session.id)
	if stateErr == nil && phaseOfStatus(state.Status) != phasePaused {
		s.abandonStalePark(session, state)
		return
	}
	s.execute(session, func() error {
		if stateErr != nil {
			return tagStorage(fmt.Errorf("load parked session state: %w", stateErr))
		}
		if err := state.Validate(); err != nil {
			return fmt.Errorf("parked session state is incomplete: %w", err)
		}
		history, err := s.deps.Sessions.LoadHistory(session.ctx, state.ConversationID)
		if err != nil {
			return tagStorage(fmt.Errorf("load parked conversation history: %w", err))
		}
		contextMessages, err := s.deps.Sessions.LoadContext(session.ctx, state.ConversationID)
		if err != nil {
			return tagStorage(fmt.Errorf("load parked conversation context: %w", err))
		}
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
		if !errors.Is(err, errParked) {
			session.setFinalText(text)
		}
		return err
	})
}

// validatePause сверяет сохранённую паузу с историей: ровно один висящий вызов.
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

func (s *Engine) closePendingInput(session *runtimeSession, state core.SessionState, reply core.Reply) error {
	if state.PendingInput == nil || state.PendingCallID == "" {
		return nil
	}
	name := pendingCallName(session.historySnapshot(), state.PendingCallID)
	if name == "" {
		return fmt.Errorf("pending tool call %q is missing from history", state.PendingCallID)
	}
	declined := reply.Declined || reply.Text != "" || len(reply.Answers) == 0 && len(reply.Payload) == 0
	result := core.ToolResult{CallID: state.PendingCallID, Name: name}
	switch {
	case declined:
		result.Error = prompts.AskUserDeclined()
	case len(reply.Payload) > 0:
		result.Output = reply.Payload
	default:
		if encoded, err := json.Marshal(reply); err == nil {
			result.Output = encoded
		}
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

func pendingCallName(history []core.Message, callID string) string {
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolCall != nil && part.ToolCall.ID == callID {
				return part.ToolCall.Name
			}
		}
	}
	return ""
}

func (s *Engine) stopParked(session *runtimeSession) {
	session.awaitPublication()
	if s.tryTransition(session, evCapture) {
		state, err := s.deps.Sessions.LoadState(context.Background(), session.id)
		if err != nil {
			s.deps.Logger.Error("load parked session state", "session_id", session.id, "error", err)
		} else {
			s.adopt(session, state, nil, nil)
		}
		s.finalize(session, core.StatusCancelled, nil)
		return
	}
	if s.tryTransition(session, evCancelRequest) {
		session.cancel(nil)
	}
}
