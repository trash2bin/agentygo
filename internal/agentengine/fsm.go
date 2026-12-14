// Машина состояний жизненного цикла сессии: таблица переходов и единственная
// дверь смены фазы. Статус сессии вне этого файла не пишется.
package agentengine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/meter"
)

// sessionPhase живёт только в памяти: в store уходит статус, поэтому транзиентная
// фаза не путается с сохранённой при реанимации.
type sessionPhase uint8

const (
	phaseNone     sessionPhase = iota // сессия ещё не запущена
	phaseActive                       // loop владеет состоянием
	phasePausing                      // пауза фиксируется, входам ещё не видна
	phasePaused                       // пауза опубликована
	phaseCaptured                     // паузу забрали: возобновление или отмена
	phaseDone                         // финализирована
)

var phaseNames = [...]string{"none", "active", "pausing", "paused", "captured", "done"}

func (phase sessionPhase) String() string {
	if int(phase) < len(phaseNames) {
		return phaseNames[phase]
	}
	return "unknown"
}

// busy: в этих фазах сессия держит пользователя, запуск второй отклоняется.
func (phase sessionPhase) busy() bool {
	return phase == phaseActive || phase == phaseCaptured
}

// sessionEvent: терминальные события несут исход в статус store.
type sessionEvent uint8

const (
	evStart sessionEvent = iota + 1
	evPark
	evPublish
	evAbortPark
	evCapture
	evUncapture
	evResume
	evSucceed
	evFail
	evCancel
	evCancelRequest
	evSupersede
	evExpire
)

var eventNames = [...]string{
	"start", "park", "publish", "abort-park", "capture", "uncapture",
	"resume", "succeed", "fail", "cancel", "cancel-request", "supersede", "expire",
}

func (event sessionEvent) String() string {
	if index := int(event) - 1; index >= 0 && index < len(eventNames) {
		return eventNames[index]
	}
	return "unknown"
}

type transitionKey struct {
	from  sessionPhase
	event sessionEvent
}

type transition struct {
	to     sessionPhase
	status core.SessionStatus // пусто значит не меняется
}

// transitions: новое состояние сессии вносится строкой сюда, а не правкой точек
// записи по пакету. Эффекты привязаны к классу перехода: метрика в двери, запись
// в persistDetached, пробуждение входов в публикации паузы, события в хендлерах.
var transitions = buildTransitions()

func buildTransitions() map[transitionKey]transition {
	table := map[transitionKey]transition{
		{phaseNone, evStart}:         {to: phaseActive, status: core.StatusRunning},
		{phaseActive, evPark}:        {to: phasePausing, status: core.StatusWaiting},
		{phasePausing, evPublish}:    {to: phasePaused},
		{phasePausing, evAbortPark}:  {to: phaseActive, status: core.StatusRunning},
		{phasePaused, evCapture}:     {to: phaseCaptured},
		{phaseCaptured, evUncapture}: {to: phasePaused},
		{phaseCaptured, evResume}:    {to: phaseActive, status: core.StatusRunning},
		// отмена применяется к контексту владельца, пока он жив: паузы нет, но
		// исполнение есть. В терминальной фазе отмена отпадает без следа.
		{phaseActive, evCancelRequest}:   {to: phaseActive},
		{phaseCaptured, evCancelRequest}: {to: phaseCaptured},
		// исходы работы: успех и падение только у живого loop
		{phaseActive, evSucceed}: {to: phaseDone, status: core.StatusSucceeded},
		{phaseActive, evFail}:    {to: phaseDone, status: core.StatusFailed},
		{phasePausing, evFail}:   {to: phaseDone, status: core.StatusFailed},
		// провал после захвата паузы: возобновление не началось, ожидание не остаётся
		{phaseCaptured, evFail}: {to: phaseDone, status: core.StatusFailed},
		// отмена доходит до паузы и до захваченной паузы
		{phaseActive, evCancel}:   {to: phaseDone, status: core.StatusCancelled},
		{phasePausing, evCancel}:  {to: phaseDone, status: core.StatusCancelled},
		{phasePaused, evCancel}:   {to: phaseDone, status: core.StatusCancelled},
		{phaseCaptured, evCancel}: {to: phaseDone, status: core.StatusCancelled},
		// пауза, которую нельзя возобновить: замещение и истечение срока
		{phasePaused, evSupersede}:   {to: phaseDone, status: core.StatusSuperseded},
		{phaseCaptured, evSupersede}: {to: phaseDone, status: core.StatusSuperseded},
		{phasePaused, evExpire}:      {to: phaseDone, status: core.StatusExpired},
		{phaseCaptured, evExpire}:    {to: phaseDone, status: core.StatusExpired},
	}
	return table
}

// terminalEvent: один терминальный статус, одно событие двери.
func terminalEvent(status core.SessionStatus) (sessionEvent, bool) {
	switch status {
	case core.StatusSuperseded:
		return evSupersede, true
	case core.StatusExpired:
		return evExpire, true
	case core.StatusCancelled:
		return evCancel, true
	case core.StatusSucceeded:
		return evSucceed, true
	case core.StatusFailed:
		return evFail, true
	}
	return 0, false
}

// finalEvent: исход loop в событие двери.
func finalEvent(status core.SessionStatus) sessionEvent {
	switch status {
	case core.StatusFailed:
		return evFail
	case core.StatusCancelled:
		return evCancel
	}
	return evSucceed
}

// errIllegalTransition: переход вне таблицы это баг, а не исход сессии.
var errIllegalTransition = errors.New("illegal session transition")

// transition: под session.mu сверка с таблицей и подмена состояния. Запись,
// события и пробуждение входов делает вызывающий после возврата, под локом их
// держать нельзя.
func (s *Engine) transition(session *runtimeSession, event sessionEvent) error {
	from, next, ok := session.swapPhase(event)
	if !ok {
		s.deps.Logger.Error("illegal session transition",
			"session_id", session.id, "from", from.String(), "event", event.String())
		return fmt.Errorf("%w: %s --%s-->", errIllegalTransition, from, event)
	}
	s.countTransition(from, next.to)
	return nil
}

// tryTransition: нелегальность ожидаема (захват уже занятой паузы), поэтому отказ
// без ошибки и лога.
func (s *Engine) tryTransition(session *runtimeSession, event sessionEvent) bool {
	from, next, ok := session.swapPhase(event)
	if ok {
		s.countTransition(from, next.to)
	}
	return ok
}

func (session *runtimeSession) swapPhase(event sessionEvent) (sessionPhase, transition, bool) {
	session.mu.Lock()
	defer session.mu.Unlock()
	from := session.phase
	next, ok := transitions[transitionKey{from: from, event: event}]
	if !ok {
		return from, transition{}, false
	}
	session.phase = next.to
	if next.status != "" {
		session.state.Status = next.status
	}
	switch event {
	case evPark:
		// сигнал публикации заводится под тем же локом, что и фаза pausing: увидев
		// фиксацию, вход обязан увидеть и сигнал, на котором ждёт
		session.publication = make(chan struct{})
	case evCapture:
		session.pauseAnswered = true
	case evUncapture:
		session.pauseAnswered = false
	}
	return from, next, true
}

func (session *runtimeSession) currentPhase() sessionPhase {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.phase
}

func (session *runtimeSession) answerTaken() bool {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.pauseAnswered
}

// countTransition не может заблокировать переход: доставка метрики не наша.
func (s *Engine) countTransition(from sessionPhase, to sessionPhase) {
	s.deps.Meter.AddLabels("session_transition", 1,
		meter.Label{Key: "from", Value: from.String()},
		meter.Label{Key: "to", Value: to.String()})
}

// detachedSession: у сессии без исполнителя фаза выводится из статуса, чтобы
// снятие паузы проверялось той же таблицей.
func detachedSession(state core.SessionState) *runtimeSession {
	return &runtimeSession{
		id: state.ID, userID: state.UserID, conversationID: state.ConversationID,
		state: state, phase: phaseOfStatus(state.Status),
		budget: budgetFromState(state), toolCounts: copyCounts(state.ToolCounts),
	}
}

func phaseOfStatus(status core.SessionStatus) sessionPhase {
	switch {
	case status == core.StatusRunning:
		return phaseActive
	case status == core.StatusWaiting:
		return phasePaused
	case status.Terminal():
		return phaseDone
	}
	return phaseNone
}

// контекст отвязан от сессии, чтобы отмена не оборвала запись
// уже случившегося исхода. Эфемерная сессия состояния в store не пишет.
func (s *Engine) persistDetached(session *runtimeSession) error {
	if session.ephemeral {
		return nil
	}
	state := s.stateSnapshot(session)
	ctx, cancel := s.detachedContext()
	defer cancel()
	return s.deps.Sessions.CommitTurn(ctx, state, nil)
}

// detachedContext: запись, фиксирующая уже произошедший исход. Контекст сессии её
// не прерывает, а лимит не даёт зависшему store держать финализацию.
func (s *Engine) detachedContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(
		context.Background(), time.Duration(s.deps.Loop.StateWriteTimeoutMillis)*time.Millisecond)
}

// clearPending снимает ожидание ввода: терминальное состояние его не содержит.
func (session *runtimeSession) clearPending() {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.state.PendingInput = nil
	session.state.PendingCallID = ""
	session.state.ExpiresAtUnixMillis = 0
	session.state.UpdatedAtUnix = time.Now().Unix()
}

// awaitPublication: вход, заставший фиксацию паузы, ждёт её исхода и действует по
// опубликованному состоянию. Сбой фиксации будит так же, как успех.
func (session *runtimeSession) awaitPublication() {
	session.mu.Lock()
	phase, publication := session.phase, session.publication
	session.mu.Unlock()
	if phase != phasePausing || publication == nil {
		return
	}
	<-publication
}

func (session *runtimeSession) publicationSignal() chan struct{} {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.publication
}
