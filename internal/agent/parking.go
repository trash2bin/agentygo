// Парковка сессии на интерактивном туле: состояние фиксируется в store,
// горутина loop завершается, shell с каналом событий и мьютексом остаётся.
package agent

import (
	"sync/atomic"
	"time"

	"market-agent/internal/core"
)

// afterParkPublish — тестовый шов сразу после публикации паузы; в бою не установлен.
var afterParkPublish atomic.Pointer[func(*runtimeSession)]

func (s *Service) park(session *runtimeSession) error {
	if err := session.ctx.Err(); err != nil {
		return err
	}
	session.mu.Lock()
	session.stopActive()
	session.state.Status = string(core.StateWaiting)
	session.state.ExpiresAtUnixMillis = expiresAt(s.deps.Loop.ParkingTTLMillis)
	session.mu.Unlock()
	if err := s.saveState(session); err != nil {
		return err
	}
	s.deps.Logger.Info("session parked awaiting user reply", "session_id", session.id, "turn", session.turns)
	// инвариант: после публикации паузы парк-горутина не обращается к состоянию —
	// всё, что хранится к моменту parked = true, окончательно.
	s.dropHistory(session)
	session.mu.Lock()
	session.parked.Store(true)
	session.mu.Unlock()
	if hook := afterParkPublish.Load(); hook != nil {
		(*hook)(session)
	}
	return nil
}

// dropHistory освобождает историю из памяти: на паузе её хранит store.
func (s *Service) dropHistory(session *runtimeSession) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.state.History = nil
}

// expiresAt — момент истечения паузы, 0 при бессрочном хранении: срок живёт
// в состоянии, а не в памяти, поэтому переживает рестарт процесса.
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

// settleParked переводит запаркованную сессию в терминальный для неё статус:
// истёкшая и замещённая больше не возобновляются, ожидаемый ввод сбрасывается.
func (s *Service) settleParked(session *runtimeSession, status core.SessionStateStatus) {
	state, err := s.deps.Sessions.LoadState(session.ctx, session.id)
	if err != nil {
		s.deps.Logger.Error("load parked session state", "session_id", session.id, "error", err)
	} else {
		state.Status = string(status)
		state.PendingInput = nil
		state.PendingCallID = ""
		state.ExpiresAtUnixMillis = 0
		state.UpdatedAtUnix = time.Now().Unix()
		if err := s.deps.Sessions.SaveState(session.ctx, state); err != nil {
			s.deps.Logger.Error("save parked session status", "session_id", session.id, "status", status, "error", err)
		}
	}
	s.deps.Logger.Info("parked session dropped", "session_id", session.id, "status", status)
	// пауза, которую нельзя возобновить, сообщает причину до конца потока
	if kind := parkedEventKind(status); kind != "" {
		if !s.sendTerminal(session, core.Event{SessionID: session.id, Kind: kind}) {
			s.deps.Logger.Error("terminal event not delivered", "session_id", session.id, "kind", kind)
		}
	}
	s.closeEvents(session)
	s.release(session)
}

// parkedEventKind — вид события исхода паузы: фронт переключается по виду, а не по прозе.
func parkedEventKind(status core.SessionStateStatus) core.EventKind {
	switch status {
	case core.StateSuperseded:
		return core.EventSuperseded
	case core.StateExpired:
		return core.EventExpired
	default:
		return ""
	}
}

func (s *Service) closeEvents(session *runtimeSession) {
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return
	}
	session.eventsClosed = true
	close(session.events)
}

// capture забирает ожидание под мьютексом: только одно возобновление может
// захватить запаркованную сессию.
func (session *runtimeSession) capture() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	if !session.parked.Load() {
		return false
	}
	session.parked.Store(false)
	session.waiting = false
	session.resumed = true
	return true
}

func (session *runtimeSession) uncapture() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.parked.Store(true)
	session.waiting = true
	session.resumed = false
}

// startActive/stopActive — только под session.mu: пауза не накапливает активное время.
func (session *runtimeSession) startActive() {
	if session.activeSince.IsZero() {
		session.activeSince = time.Now()
	}
}

func (session *runtimeSession) stopActive() {
	if !session.activeSince.IsZero() {
		session.activeMillis += time.Since(session.activeSince).Milliseconds()
		session.activeSince = time.Time{}
	}
}

// activeDuration — накопленное активное время плюс текущий отрезок работы.
func (session *runtimeSession) activeDuration() time.Duration {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.activeTime()
}

func (session *runtimeSession) activeTime() time.Duration {
	total := time.Duration(session.activeMillis) * time.Millisecond
	if !session.activeSince.IsZero() {
		total += time.Since(session.activeSince)
	}
	return total
}

func copyCounts(counts map[string]int) map[string]int {
	if len(counts) == 0 {
		return nil
	}
	cloned := make(map[string]int, len(counts))
	for name, count := range counts {
		cloned[name] = count
	}
	return cloned
}
