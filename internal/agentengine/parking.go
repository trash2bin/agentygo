package agentengine

import (
	"context"
	"errors"
	"maps"
	"sync/atomic"
	"time"

	"github.com/trash2bin/agentygo/core"
)

var afterParkPublish atomic.Pointer[func(*runtimeSession)]

// park объявляет ожидаемый ввод и фиксирует паузу: состояние ожидания появляется
// только здесь, а не в хендлере тула.
func (s *Engine) park(session *runtimeSession, pending core.Interaction) error {
	if session.ephemeral {
		return errors.New("ephemeral session cannot wait for user input")
	}
	// сторож снимается до проверки контекста, чтобы пауза не публиковалась с отменой.
	session.stopGuard()
	if err := session.ctx.Err(); err != nil {
		return err
	}
	// слот отпускается до публикации паузы.
	s.dropSlot(session)
	session.mu.Lock()
	session.budget.stopActive()
	session.state.ExpiresAtUnixMillis = expiresAt(s.deps.Loop.ParkingTTLMillis)
	session.state.PendingInput = &pending
	session.state.PendingCallID = pending.ID
	session.mu.Unlock()
	if err := s.transition(session, evPark); err != nil {
		session.clearPending()
		return err
	}
	publication := session.publicationSignal()
	// store-first: возобновление ищет паузу в store.
	if err := s.persistDetached(session); err != nil {
		s.abortPark(session, publication)
		return err
	}
	turns, _, _, _ := session.budget.snapshot()
	s.deps.Logger.Info("session parked awaiting user reply", "session_id", session.id, "turn", turns)
	// после публикации парк-горутина состояние не трогает.
	s.dropHistory(session)
	if err := s.transition(session, evPublish); err != nil {
		close(publication)
		return err
	}
	close(publication)
	if hook := afterParkPublish.Load(); hook != nil {
		(*hook)(session)
	}
	return nil
}

func (s *Engine) abortPark(session *runtimeSession, publication chan struct{}) {
	session.mu.Lock()
	session.clearPendingLocked()
	session.mu.Unlock()
	if err := s.transition(session, evAbortPark); err != nil {
		s.deps.Logger.Error("abort failed pause", "session_id", session.id, "error", err)
	}
	close(publication)
}

func (s *Engine) dropHistory(session *runtimeSession) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.history = nil
	session.context = nil
}

func expiresAt(ttlMillis int64) int64 {
	if ttlMillis <= 0 {
		return 0
	}
	return time.Now().Add(time.Duration(ttlMillis) * time.Millisecond).UnixMilli()
}

func expiredAt(state core.SessionState) bool {
	return state.ExpiresAtUnixMillis > 0 && time.Now().UnixMilli() > state.ExpiresAtUnixMillis
}

func (session *runtimeSession) expiryReached() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return expiredAt(session.state)
}

func (s *Engine) settleParked(session *runtimeSession, status core.SessionStatus) {
	event, ok := terminalEvent(status)
	if !ok {
		s.deps.Logger.Error("unknown parked outcome", "session_id", session.id, "status", status)
		return
	}
	state, loadErr := s.deps.Sessions.LoadState(context.Background(), session.id)
	if loadErr != nil {
		s.deps.Logger.Error("load parked session state", "session_id", session.id, "error", loadErr)
	} else {
		session.replaceState(state)
	}
	session.clearPending()
	switch err := s.transition(session, event); {
	case err != nil:
		s.deps.Logger.Error("settle parked session", "session_id", session.id, "error", err)
	case loadErr != nil:
		s.deps.Logger.Error("parked session status not saved", "session_id", session.id, "status", status)
	default:
		if err := s.persistDetached(session); err != nil {
			s.deps.Logger.Error("save parked session status", "session_id", session.id, "status", status, "error", err)
		}
	}
	s.deps.Logger.Info("parked session dropped", "session_id", session.id, "status", status)
	if kind := parkedEventKind(status); kind != "" {
		if !s.sendTerminal(session, core.Event{SessionID: session.id, Kind: kind}) {
			s.deps.Logger.Error("terminal event not delivered", "session_id", session.id, "kind", kind)
		}
	}
	s.closeEvents(session)
	s.release(session)
}

func (session *runtimeSession) replaceState(state core.SessionState) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.state = state
}

func parkedEventKind(status core.SessionStatus) core.EventKind {
	switch status {
	case core.StatusSuperseded:
		return core.EventSuperseded
	case core.StatusExpired:
		return core.EventExpired
	default:
		return ""
	}
}

func (s *Engine) closeEvents(session *runtimeSession) {
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return
	}
	session.eventsClosed = true
	close(session.events)
}

func copyCounts(counts map[string]int) map[string]int {
	if len(counts) == 0 {
		return nil
	}
	cloned := make(map[string]int, len(counts))
	maps.Copy(cloned, counts)
	return cloned
}
