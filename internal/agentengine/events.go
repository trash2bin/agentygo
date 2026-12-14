package agentengine

import (
	"errors"
	"time"

	"github.com/trash2bin/agentygo/core"
)

var errEventStreamClosed = errors.New("session event stream is closed")

func (s *Engine) emit(session *runtimeSession, event core.Event) error {
	event.SessionID = session.id
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return errEventStreamClosed
	}
	// свободный буфер принимает событие и после отмены сессии.
	// свободный буфер принимает событие и после отмены сессии.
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

// dropEvent единственная точка метрики events_dropped.
func (s *Engine) dropEvent(session *runtimeSession, event core.Event) {
	s.deps.Meter.Add("events_dropped", 1)
	s.deps.Logger.Warn("session event dropped: front is not reading", "session_id", session.id, "kind", event.Kind)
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
