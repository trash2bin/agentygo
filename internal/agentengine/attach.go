// Привязка фронта к сессии, пережившей рестарт процесса: сессия собирается
// из store, канал событий открывается заново. Запаркованная сессия ждёт Reply,
// оборванная в прогоне продолжает работу с сохранённой истории.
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

// Attach отдаёт фронту канал событий сессии. Сессия этого процесса перепривязывается
// к новому каналу, сессия из store собирается заново: забота о переподключении
// клиента остаётся на фронте, ядро восстанавливает только то, что потерял рестарт.
func (s *Engine) Attach(ctx context.Context, sessionID, userID string) (Session, error) {
	if sessionID == "" || userID == "" {
		return Session{}, errors.New("session id and user id are required")
	}
	// владелец сверяется по store, а не по памяти: привязка — точка входа снаружи,
	// и её решение не должно зависеть от того, что случайно живёт в этом процессе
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

// attachParked собирает ожидающую ответа сессию: возобновление закроет висящий
// вызов, если он объявлен ожидаемым вводом, поэтому сверка с историей идёт здесь же.
func (s *Engine) attachParked(ctx context.Context, state core.SessionState) (Session, error) {
	if expiredAt(state) {
		s.settleDetached(state, core.StatusExpired)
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
	// старый висящий вызов не должен мешать возобновлению: закрывается до проверки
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
	if err := s.registerShell(session); err != nil {
		// оболочка не опубликована: её контекст никто больше не отменит
		session.cancel(nil)
		return Session{}, err
	}
	// вопрос был отправлен прежнему каналу: новый фронт иначе не узнает, что ответа ждут
	interaction := *state.PendingInput
	if err := s.emit(session, core.Event{Kind: core.EventInteraction, Interaction: &interaction}); err != nil {
		s.release(session)
		return Session{}, err
	}
	return Session{ID: session.id, ConversationID: session.conversationID, Events: session.events}, nil
}

// attachInterrupted продолжает прогон, которого лишился рестарт: счётчики
// и история берутся из store, исполнение начинается в новой горутине.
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
		// оборванный вызов тула закрывается как прерванный, а не переисполняется:
		// неизвестно, случился ли его побочный эффект, и повторять его вслепую нельзя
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

// closeInterruptedCalls дописывает прерванные вызовы: продолжать прогон с висящим
// вызовом нельзя, провайдер требует результат на каждый tool_call.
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

// finishedAnswer: прогон успел получить ответ, но не успел финализироваться.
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

// detachedShell собирает оболочку сессии по сохранённому статусу: транзиентная
// фаза выводится из статуса, поэтому входы проверяются той же таблицей переходов.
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

// вводит восстановленную сессию в карты сервиса: занятость
// ключуется диалогом и проверяется как при запуске.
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

// rebindEvents отдаёт канал новому фронту и закрывает прежний: старый потребитель
// видит конец потока, а не тишину. Накопленный буфер не переносится и теряется
// наблюдаемо: метрикой и записью в лог.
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

// redeliverInteraction повторяет висящий опросник новому каналу живой паузы:
// привязка не отличается от рестарта процесса, а идемпотентность по Interaction.ID
// держит фронт.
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

// interruptedResults: по сообщению на каждый вызов без результата, кроме
// keepCallID — ожидаемый паузой вызов ремонтом не закрывается; пусто — закрыть все.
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
