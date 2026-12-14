package agentengine

import (
	"context"
	"fmt"
	"time"
)

func (s *Engine) admit(ctx context.Context, session *runtimeSession) error {
	start := time.Now()
	select {
	case s.admission <- struct{}{}:
		s.takeSlot(session, 0)
		return nil
	default:
	}
	s.deps.Logger.Info("waiting for admission slot",
		"session_id", session.id, "active", len(s.admission))
	select {
	case s.admission <- struct{}{}:
		s.takeSlot(session, time.Since(start))
		return nil
	case <-ctx.Done():
		s.deps.Meter.Add(metricAdmissionRejected, 1)
		s.deps.Logger.Warn("admission rejected",
			"session_id", session.id, "waited", time.Since(start), "error", ctx.Err())
		return fmt.Errorf("%w: %w", ErrAdmissionFull, ctx.Err())
	}
}

func (s *Engine) takeSlot(session *runtimeSession, waited time.Duration) {
	session.slot.Store(true)
	s.deps.Logger.Info("admission slot acquired",
		"session_id", session.id, "waited", waited, "active", len(s.admission))
	s.deps.Meter.Add(metricSessionsActive, 1)
	s.deps.Meter.Add(metricSessionsAdmitted, 1)
}

func (s *Engine) dropSlot(session *runtimeSession) {
	if session.slot.Swap(false) {
		<-s.admission
		s.deps.Logger.Info("admission slot released",
			"session_id", session.id, "active", len(s.admission))
		s.deps.Meter.Add(metricSessionsActive, -1)
	}
}

func (s *Engine) checkFront(frontID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.fronts[frontID]; !ok {
		return fmt.Errorf("front %q is not registered", frontID)
	}
	return nil
}

func (s *Engine) checkConversationFree(conversationID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing := s.sessions[s.byConversation[conversationID]]; existing != nil && existing.currentPhase().busy() {
		return ErrActiveSession
	}
	return nil
}
