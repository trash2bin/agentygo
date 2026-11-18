package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"market-agent/internal/agent/control"
	"market-agent/internal/agent/llm"
	"market-agent/internal/agent/prompts"
	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

type Dependencies struct {
	LLM           llm.Client
	ToolProvider  tools.ToolProvider
	Sessions      store.SessionStore
	Plans         store.PlanResolver
	SessionSink   store.SessionSink
	UsageSink     store.UsageSink
	Conversations store.ConversationStore
	Guard         InputGuard
	Meter         meter.Meter
	Logger        *slog.Logger
	Loop          LoopConfig
}

type LoopConfig struct {
	// ExtraTurns: -1 = unset (default 2), 0 = extra turns disabled
	ExtraTurns         int
	MaxToolParallelism int
	ToolRatePerSecond  float64
	ToolRateBurst      int
	// EventSendTimeoutMillis ограничивает ожидание фронта при отправке события:
	// по истечении событие отбрасывается, а нечитающий фронт не тормозит сессию.
	EventSendTimeoutMillis int
	// ParkingTTLMillis сколько живёт запаркованное состояние; 0 = значение по умолчанию.
	ParkingTTLMillis int64
	// MaxConcurrentSessions задаёт ёмкость приёма: сколько сессий исполняется одновременно;
	// 0 и меньше означает значение по умолчанию.
	MaxConcurrentSessions int
	// StateWriteTimeoutMillis ограничивает долговременную запись конца цикла: она идёт
	// на отвязанном от сессии контексте, но не бесконечно.
	StateWriteTimeoutMillis int
	SystemPrompt            string
	WrapUpPrompt            string
}

// sessionEventBuffer ёмкость канала событий сессии: фронт читает его асинхронно.
const sessionEventBuffer = 256

const defaultConcurrentSessions = 100

// Метрики приёма: занятость, выдачи и отказы по ёмкости.
const (
	metricSessionsActive    = "sessions_active"
	metricSessionsAdmitted  = "sessions_admitted"
	metricAdmissionRejected = "admission_rejected"
)

type Service struct {
	deps      Dependencies
	admission chan struct{}
	mu        sync.Mutex
	fronts    map[string]FrontCapabilities
	sessions  map[string]*runtimeSession
	byUser    map[string]string
}

type runtimeSession struct {
	id             string
	userID         string
	conversationID string
	ctx            context.Context
	cancel         context.CancelCauseFunc
	events         chan core.Event
	frontStalled   atomic.Bool // фронт перестал читать: события дропаются без таймаута
	sendMu         sync.Mutex  // сериализует отправку события и закрытие потока
	eventsClosed   bool        // под sendMu; session.mu под ним не берётся
	mu             sync.Mutex
	phase          sessionPhase  // только через дверь fsm.go
	publication    chan struct{} // исход фиксации паузы: на нём ждут входы
	// pauseAnswered: пауза уже забрана ответом, поэтому повторный ответ получает
	// отдельную ошибку. Фаза этого не помнит, обе сессии в phaseActive.
	pauseAnswered bool
	state         core.SessionState
	history       []core.Message // под mu: append-only контекст прогона
	budget        sessionBudget
	toolCounts    map[string]int
	toolSet       *tools.Registry
	finalText     string
	guard         *budgetGuard
	slot          atomic.Bool // слот приёма занят этой сессией
	finalize      sync.Once
}

func NewService(deps Dependencies) (*Service, error) {
	if deps.LLM == nil || deps.ToolProvider == nil || deps.Sessions == nil ||
		deps.Plans == nil || deps.SessionSink == nil || deps.UsageSink == nil ||
		deps.Conversations == nil || deps.Guard == nil {
		return nil, errors.New("agent dependencies are incomplete")
	}
	if deps.Meter == nil {
		deps.Meter = meter.Noop{}
	}
	if deps.Logger == nil {
		deps.Logger = slog.Default()
	}
	if deps.Loop.ExtraTurns < -1 {
		return nil, errors.New("extra turns must be -1 (unset) or non-negative")
	}
	if deps.Loop.ExtraTurns == -1 {
		deps.Loop.ExtraTurns = 2
	}
	if deps.Loop.MaxToolParallelism < 1 {
		deps.Loop.MaxToolParallelism = 4
	}
	if deps.Loop.ToolRatePerSecond <= 0 {
		deps.Loop.ToolRatePerSecond = 5
	}
	if deps.Loop.ToolRateBurst < 1 {
		deps.Loop.ToolRateBurst = 1
	}
	if deps.Loop.EventSendTimeoutMillis < 1 {
		deps.Loop.EventSendTimeoutMillis = 1000
	}
	if deps.Loop.ParkingTTLMillis < 1 {
		deps.Loop.ParkingTTLMillis = 24 * 60 * 60 * 1000
	}
	if deps.Loop.StateWriteTimeoutMillis < 1 {
		deps.Loop.StateWriteTimeoutMillis = 5000
	}
	if deps.Loop.MaxConcurrentSessions < 1 {
		deps.Loop.MaxConcurrentSessions = defaultConcurrentSessions
	}
	return &Service{
		deps:      deps,
		admission: make(chan struct{}, deps.Loop.MaxConcurrentSessions),
		fronts:    make(map[string]FrontCapabilities),
		sessions:  make(map[string]*runtimeSession),
		byUser:    make(map[string]string),
	}, nil
}

func (s *Service) RegisterFront(id string, capabilities FrontCapabilities) error {
	if id == "" {
		return errors.New("front id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.fronts[id]; exists {
		return fmt.Errorf("front %q is already registered", id)
	}
	s.fronts[id] = capabilities
	return nil
}

func (s *Service) Start(ctx context.Context, request StartRequest) (Session, error) {
	if err := s.deps.Guard.Validate(request.Text); err != nil {
		return Session{}, err
	}
	if request.UserID == "" || request.FrontID == "" {
		return Session{}, errors.New("user id and front id are required")
	}
	if err := s.checkStartable(request); err != nil {
		return Session{}, err
	}
	conversation, err := s.resolveConversation(ctx, request)
	if err != nil {
		return Session{}, err
	}
	runtime, err := newRuntimeSession(request.UserID, conversation.id)
	if err != nil {
		return Session{}, err
	}
	// слот берётся после проверок пользователя и диалога: отказ по владению не ждёт ёмкость
	if err := s.admit(ctx, runtime); err != nil {
		return Session{}, err
	}
	var superseded *runtimeSession
	// слот уже взят: паника в подготовке обязана отпустить ёмкость так же, как отказ,
	// иначе recover внешнего слоя оставил бы её занятой
	defer func() {
		if recovered := recover(); recovered != nil {
			s.discardStart(runtime, superseded)
			panic(recovered)
		}
	}()
	if err := s.prepareStart(ctx, runtime, request, conversation); err != nil {
		s.discardStart(runtime, nil)
		return Session{}, err
	}
	if err := s.transition(runtime, evStart); err != nil {
		s.discardStart(runtime, nil)
		return Session{}, err
	}
	superseded, err = s.register(runtime)
	if err != nil {
		s.discardStart(runtime, nil)
		return Session{}, err
	}
	if err := s.deps.Sessions.SaveState(ctx, runtime.state); err != nil {
		s.discardStart(runtime, superseded)
		return Session{}, fmt.Errorf("save initial session state: %w", err)
	}
	// пауза замещается последней: до этой точки её не трогает ни один отказ старта
	if superseded != nil {
		status := core.StatusSuperseded
		if superseded.expiryReached() {
			status = core.StatusExpired
		}
		s.settleParked(superseded, status)
	}
	runtime.mu.Lock()
	runtime.budget.startActive()
	runtime.mu.Unlock()
	s.startBudgetGuard(runtime)
	go s.run(runtime, request.Text)
	return Session{ID: runtime.id, ConversationID: runtime.conversationID, Events: runtime.events}, nil
}

// conversationPlan: новый диалог создаётся только при успешной подготовке,
// поэтому отказ старта не оставляет пустых диалогов.
type conversationPlan struct {
	id     string
	create bool
}

func (s *Service) resolveConversation(ctx context.Context, request StartRequest) (conversationPlan, error) {
	if request.ConversationID == "" {
		id, err := newSessionID()
		if err != nil {
			return conversationPlan{}, err
		}
		return conversationPlan{id: id, create: true}, nil
	}
	conversation, err := s.deps.Conversations.LoadConversation(ctx, request.ConversationID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return conversationPlan{}, ErrConversationNotFound
		}
		return conversationPlan{}, fmt.Errorf("load conversation: %w", err)
	}
	if conversation.UserID != request.UserID {
		return conversationPlan{}, ErrConversationOwned
	}
	return conversationPlan{id: conversation.ID}, nil
}

// admit занимает слот приёма: ожидание ограничено контекстом запроса, отказ отличается
// от занятости пользователя отдельной ошибкой. Парные записи «занят/освобождён» с id
// сессии показывают, кто удерживает ёмкость при подозрении на утечку.
func (s *Service) admit(ctx context.Context, session *runtimeSession) error {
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

// takeSlot опирается на инвариант: слот занят, пока сессия исполняется. Парковка
// отпускает его до публикации паузы, поэтому повторно он не берётся.
func (s *Service) takeSlot(session *runtimeSession, waited time.Duration) {
	session.slot.Store(true)
	s.deps.Logger.Info("admission slot acquired",
		"session_id", session.id, "waited", waited, "active", len(s.admission))
	s.deps.Meter.Add(metricSessionsActive, 1)
	s.deps.Meter.Add(metricSessionsAdmitted, 1)
}

// dropSlot идемпотентен: слот отпускают финализация, парковка и отказ запуска.
func (s *Service) dropSlot(session *runtimeSession) {
	if session.slot.Swap(false) {
		<-s.admission
		s.deps.Logger.Info("admission slot released",
			"session_id", session.id, "active", len(s.admission))
		s.deps.Meter.Add(metricSessionsActive, -1)
	}
}

// слот не резервирует: гарантию даёт register.
func (s *Service) checkStartable(request StartRequest) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.fronts[request.FrontID]; !ok {
		return fmt.Errorf("front %q is not registered", request.FrontID)
	}
	if existing := s.sessions[s.byUser[request.UserID]]; existing != nil && existing.currentPhase().busy() {
		return ErrActiveSession
	}
	return nil
}

// отмена запроса прерывает обнаружение тулов, не дожидаясь ретраев провайдера.
func (s *Service) prepareStart(ctx context.Context, session *runtimeSession, request StartRequest, conversation conversationPlan) error {
	budget, err := s.deps.Plans.ResolveBudget(ctx, session.userID)
	if err != nil {
		return fmt.Errorf("resolve user budget: %w", err)
	}
	if err := validateBudget(budget); err != nil {
		return err
	}
	history, err := s.openHistory(ctx, conversation)
	if err != nil {
		return err
	}
	history, err = s.closeDanglingCalls(ctx, session.conversationID, history)
	if err != nil {
		return err
	}
	s.deps.Logger.Info("session budget resolved",
		"session_id", session.id, "user_id", session.userID, "conversation_id", session.conversationID,
		"model", budget.Model, "pool", budget.Pool, "thinking", budget.Thinking,
		"max_turns", budget.MaxTurns, "max_cost_usd", budget.MaxCostUSD,
		"max_tool_calls", budget.MaxToolCalls, "max_duration_ms", budget.MaxDurationMillis)
	session.budget = newSessionBudget(budget)
	// под mu, как и договорено полем: сессия ещё не в map, но правило одно для всех
	session.mu.Lock()
	session.history = history
	session.state = core.SessionState{
		ID:             session.id,
		UserID:         session.userID,
		ConversationID: session.conversationID,
		Budget:         budget,
		Sources:        append([]string{}, request.Sources...),
	}
	session.mu.Unlock()
	if err := s.buildTools(ctx, session, request.Sources); err != nil {
		return err
	}
	return s.createConversation(ctx, conversation, session.userID)
}

// closeDanglingCalls закрывает вызовы прерванного прогона: провайдер не принимает
// assistant-сообщение с tool_calls без парных результатов. История только дописывается.
func (s *Service) closeDanglingCalls(ctx context.Context, conversationID string, history []core.Message) ([]core.Message, error) {
	dangling := core.DanglingCalls(history)
	if len(dangling) == 0 {
		return history, nil
	}
	closed := make([]core.Message, 0, len(dangling))
	for _, call := range dangling {
		closed = append(closed, core.Message{
			Role: core.RoleTool,
			Parts: []core.Part{{Kind: "tool_result", ToolResult: &core.ToolResult{
				CallID: call.ID, Name: call.Name, Error: prompts.ToolCallInterrupted(),
			}}},
		})
	}
	if err := s.deps.Sessions.AppendHistory(ctx, conversationID, closed); err != nil {
		return nil, fmt.Errorf("close dangling tool calls: %w", err)
	}
	s.deps.Logger.Warn("closed dangling tool calls of an interrupted run",
		"conversation_id", conversationID, "calls", len(closed))
	return append(history, closed...), nil
}

func (s *Service) openHistory(ctx context.Context, conversation conversationPlan) ([]core.Message, error) {
	if conversation.create {
		return nil, nil
	}
	history, err := s.deps.Sessions.LoadHistory(ctx, conversation.id)
	if err != nil {
		return nil, fmt.Errorf("load conversation history: %w", err)
	}
	return history, nil
}

// createConversation идёт последним шагом подготовки: отказ запуска выше не оставляет
// диалог без сессии.
func (s *Service) createConversation(ctx context.Context, conversation conversationPlan, userID string) error {
	if !conversation.create {
		return nil
	}
	if err := s.deps.Conversations.CreateConversation(ctx, core.Conversation{ID: conversation.id, UserID: userID}); err != nil {
		return fmt.Errorf("create conversation: %w", err)
	}
	return nil
}

// гонку старта с ответом на паузу выигрывает ровно один из них.
func (s *Service) register(session *runtimeSession) (*runtimeSession, error) {
	// вход, заставший фиксацию паузы, ждёт публикации: иначе запуск решается по
	// состоянию, которое ещё не стало видимым
	if existing, ok := s.userSession(session.userID); ok {
		existing.awaitPublication()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// захват под мьютексом сервиса закрывает гонку с одновременным Reply:
	// либо запаркованную сессию замещает новый старт, либо она уже возобновляется.
	var superseded *runtimeSession
	if sessionID := s.byUser[session.userID]; sessionID != "" {
		existing := s.sessions[sessionID]
		if existing == nil {
			delete(s.byUser, session.userID)
		} else if s.tryTransition(existing, evCapture) {
			superseded = existing
		} else {
			return nil, ErrActiveSession
		}
	}
	s.sessions[session.id] = session
	s.byUser[session.userID] = session.id
	return superseded, nil
}

// сохранённая пауза не тронута: settleParked на этом пути не вызывается.
func (s *Service) discardStart(session, superseded *runtimeSession) {
	session.cancel(nil)
	session.stopGuard()
	s.dropSlot(session)
	s.mu.Lock()
	delete(s.sessions, session.id)
	if s.byUser[session.userID] == session.id {
		if superseded != nil {
			s.byUser[session.userID] = superseded.id
		} else {
			delete(s.byUser, session.userID)
		}
	}
	s.mu.Unlock()
	if superseded != nil {
		s.tryTransition(superseded, evUncapture)
	}
	s.closeEvents(session)
}

// читателей у ещё не опубликованной сессии нет, поэтому подготовка пишет
// в объект без блокировок.
func newRuntimeSession(userID, conversationID string) (*runtimeSession, error) {
	id, err := newSessionID()
	if err != nil {
		return nil, err
	}
	sessionCtx, cancel := context.WithCancelCause(context.Background())
	return &runtimeSession{
		id:             id,
		userID:         userID,
		conversationID: conversationID,
		ctx:            sessionCtx,
		cancel:         cancel,
		events:         make(chan core.Event, sessionEventBuffer),
		toolCounts:     make(map[string]int),
		state:          core.SessionState{ID: id, UserID: userID, ConversationID: conversationID},
	}, nil
}

// buildTools собирает набор тулов сессии: control-тулы плюс тулы маркетплейсов
// из сохранённого списка, возобновление собирает тот же набор, что и старт.
func (s *Service) buildTools(ctx context.Context, session *runtimeSession, sources []string) error {
	definitions, err := s.deps.ToolProvider.Discover(ctx, sources)
	if err != nil {
		return fmt.Errorf("discover marketplace tools: %w", err)
	}
	toolSet := tools.NewRegistry()
	if err := control.RegisterAll(toolSet, controlSession{runtime: session}); err != nil {
		return fmt.Errorf("register control tools: %w", err)
	}
	for _, definition := range definitions {
		if err := toolSet.RegisterRemote(definition, s.deps.ToolProvider); err != nil {
			s.deps.Logger.Error("register parser tool", "session_id", session.id, "tool", definition.Name, "error", err)
			continue
		}
		if err := toolSet.SetRateLimit(definition.Name, s.deps.Loop.ToolRatePerSecond, s.deps.Loop.ToolRateBurst); err != nil {
			return err
		}
	}
	session.toolSet = toolSet
	return nil
}

func (s *Service) Reply(ctx context.Context, sessionID string, reply core.Reply) error {
	if !reply.Cancel {
		// проверяется текст пользователя, а не его сериализация, и целиком: ответ на
		// опросник — один ввод, поэтому лимит объёма считается по всем полям сразу
		if err := s.deps.Guard.Validate(strings.Join(replyTexts(reply), "\n")); err != nil {
			return err
		}
	}
	session, ok := s.session(sessionID)
	if !ok {
		return s.replyDetached(ctx, sessionID, reply)
	}
	if reply.Cancel {
		s.stopParked(session)
		return nil
	}
	// пауза захватывается до приёма: слот берёт только победитель гонки, второй ответ
	// и ответ исполняющейся сессии ёмкость не трогают
	if err := s.captureParked(session); err != nil {
		if errors.Is(err, ErrSessionNotWaiting) {
			s.rejectReply(session)
		}
		return err
	}
	session.mu.Lock()
	pending := session.state.PendingInput
	session.mu.Unlock()
	if err := validateReply(pending, reply); err != nil {
		s.tryTransition(session, evUncapture)
		return err
	}
	if err := s.admit(ctx, session); err != nil {
		s.tryTransition(session, evUncapture)
		return err
	}
	go s.resume(session, reply)
	return nil
}

// rejectReply сообщает фронту, что идущая сессия не ждёт ответа.
func (s *Service) rejectReply(session *runtimeSession) {
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return
	}
	select {
	case session.events <- core.Event{SessionID: session.id, Kind: core.EventWarning, Text: "Session is not waiting for a reply."}:
	default:
	}
}

func (s *Service) Stop(ctx context.Context, sessionID string) error {
	session, ok := s.session(sessionID)
	if !ok {
		return s.replyDetached(ctx, sessionID, core.Reply{Cancel: true})
	}
	s.stopParked(session)
	return nil
}

func (s *Service) GetState(ctx context.Context, sessionID string) (core.SessionState, error) {
	state, err := s.deps.Sessions.LoadState(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return core.SessionState{}, ErrSessionNotFound
		}
		return core.SessionState{}, err
	}
	return state, nil
}

// GetHistory читает историю диалога, к которому относится сессия; отсутствие сессии
// проверяется отдельно: история несуществующей сессии неотличима от пустой.
func (s *Service) GetHistory(ctx context.Context, sessionID string) ([]core.Message, error) {
	state, err := s.GetState(ctx, sessionID)
	if err != nil {
		return nil, err
	}
	history, err := s.deps.Sessions.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		return nil, err
	}
	return history, nil
}

func (s *Service) session(id string) (*runtimeSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[id]
	return session, ok
}

func (s *Service) userSession(userID string) (*runtimeSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[s.byUser[userID]]
	return session, ok
}

func (s *Service) release(session *runtimeSession) {
	session.cancel(nil)
	s.mu.Lock()
	delete(s.sessions, session.id)
	if s.byUser[session.userID] == session.id {
		delete(s.byUser, session.userID)
	}
	s.mu.Unlock()
}

func newSessionID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

var (
	ErrActiveSession         = errors.New("user already has an active session")
	ErrSessionNotFound       = errors.New("session not found")
	ErrSessionNotWaiting     = errors.New("session is not waiting for a reply")
	ErrReplyAlreadySubmitted = errors.New("reply already submitted")
	ErrSessionDetached       = errors.New("session is parked without an attached front: no event stream is available")
	ErrSessionExpired        = errors.New("parked session expired")
	ErrConversationNotFound  = errors.New("conversation not found")
	ErrConversationOwned     = store.ErrConversationOwned
	ErrAdmissionFull         = errors.New("session admission capacity is exhausted")
)

var _ Agent = (*Service)(nil)

// replyTexts исходные тексты ответа: свободный текст и значения ответов на
// опросник. Guard проверяет их вместе — так он видит то, что вводил человек, а не
// экранированную сериализацию.
func replyTexts(reply core.Reply) []string {
	texts := make([]string, 0, 1+len(reply.Answers))
	if reply.Text != "" {
		texts = append(texts, reply.Text)
	}
	for _, answer := range reply.Answers {
		texts = append(texts, answer.Values...)
		if answer.Text != "" {
			texts = append(texts, answer.Text)
		}
	}
	return texts
}
