// Парковка сессии на интерактивном туле: состояние фиксируется в store,
// горутина loop завершается, shell с каналом событий и мьютексом остаётся.
package agent

import (
	"context"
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
	session.state.ExpiresAtUnixMillis = expiresAt(s.deps.Loop.ParkingTTLMillis)
	session.mu.Unlock()
	if err := s.transition(session, evPark); err != nil {
		return err
	}
	publication := session.publicationSignal()
	// store-first: возобновление читает состояние и должно найти в нём паузу
	if err := s.persistDetached(session); err != nil {
		s.abortPark(session, publication)
		return err
	}
	s.deps.Logger.Info("session parked awaiting user reply", "session_id", session.id, "turn", session.turns)
	// инвариант: после публикации паузы парк-горутина не трогает состояние,
	// всё сохранённое к этому моменту окончательно.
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

// abortPark снимает несостоявшуюся паузу и будит входы: они увидят живую сессию,
// которая сейчас завершится ошибкой фиксации.
func (s *Service) abortPark(session *runtimeSession, publication chan struct{}) {
	session.mu.Lock()
	session.state.ExpiresAtUnixMillis = 0
	session.mu.Unlock()
	if err := s.transition(session, evAbortPark); err != nil {
		s.deps.Logger.Error("abort failed pause", "session_id", session.id, "error", err)
	}
	close(publication)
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
	event, ok := terminalEvent(status)
	if !ok {
		s.deps.Logger.Error("unknown parked outcome", "session_id", session.id, "status", status)
		return
	}
	// состояние паузы авторитетно в store: runtime отпустил историю при парковке,
	// поэтому обратно пишется только прочитанное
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
		// без авторитетного состояния запись затёрла бы сохранённую историю пустой
		s.deps.Logger.Error("parked session status not saved", "session_id", session.id, "status", status)
	default:
		if err := s.persistDetached(session); err != nil {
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

// replaceState: у запаркованной сессии нет исполнителя, её состояние из store.
func (session *runtimeSession) replaceState(state core.SessionState) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.state = state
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
