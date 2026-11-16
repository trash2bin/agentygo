package agent

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"time"

	"market-agent/internal/agent/control"
	"market-agent/internal/agent/llm"
	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/store"
)

type Dependencies struct {
	LLM          llm.Client
	ToolProvider tools.ToolProvider
	Sessions     store.SessionStore
	Plans        store.PlanResolver
	SessionSink  store.SessionSink
	UsageSink    store.UsageSink
	Guard        InputGuard
	Meter        meter.Meter
	Logger       *slog.Logger
	Loop         LoopConfig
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
	// ParkingTTLMillis — сколько живёт запаркованное состояние; 0 = значение по умолчанию.
	ParkingTTLMillis int64
	// StateWriteTimeoutMillis ограничивает долговременную запись конца цикла: она идёт
	// на отвязанном от сессии контексте, но не бесконечно.
	StateWriteTimeoutMillis int
	SystemPrompt            string
	WrapUpPrompt            string
}

// sessionEventBuffer — ёмкость канала событий сессии: фронт читает его асинхронно.
const sessionEventBuffer = 256

type Service struct {
	deps     Dependencies
	mu       sync.Mutex
	fronts   map[string]FrontCapabilities
	sessions map[string]*runtimeSession
	byUser   map[string]string
}

type runtimeSession struct {
	id           string
	userID       string
	ctx          context.Context
	cancel       context.CancelFunc
	events       chan core.Event
	frontStalled atomic.Bool // фронт перестал читать: события дропаются без таймаута
	sendMu       sync.Mutex  // сериализует отправку события и закрытие потока
	eventsClosed bool        // под sendMu; session.mu под ним не берётся
	mu           sync.Mutex
	phase        sessionPhase  // только через дверь fsm.go
	publication  chan struct{} // исход фиксации паузы: на нём ждут входы
	// pauseAnswered: пауза уже забрана ответом, поэтому повторный ответ получает
	// отдельную ошибку. Фаза этого не помнит, обе сессии в phaseActive.
	pauseAnswered bool
	state         core.SessionState
	budget        core.Budget
	usage         core.Usage
	turns         int
	toolCalls     int
	toolCounts    map[string]int
	activeMillis  int64
	activeSince   time.Time
	toolSet       *tools.Registry
	finalText     string
	finalize      sync.Once
}

func NewService(deps Dependencies) (*Service, error) {
	if deps.LLM == nil || deps.ToolProvider == nil || deps.Sessions == nil ||
		deps.Plans == nil || deps.SessionSink == nil || deps.UsageSink == nil || deps.Guard == nil {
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
	return &Service{
		deps:     deps,
		fronts:   make(map[string]FrontCapabilities),
		sessions: make(map[string]*runtimeSession),
		byUser:   make(map[string]string),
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
	runtime, err := newRuntimeSession(request.UserID)
	if err != nil {
		return Session{}, err
	}
	if err := s.prepareStart(ctx, runtime, request); err != nil {
		s.discardStart(runtime, nil)
		return Session{}, err
	}
	if err := s.transition(runtime, evStart); err != nil {
		s.discardStart(runtime, nil)
		return Session{}, err
	}
	superseded, err := s.register(runtime)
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
		status := core.StateSuperseded
		if superseded.expiryReached() {
			status = core.StateExpired
		}
		s.settleParked(superseded, status)
	}
	runtime.mu.Lock()
	runtime.startActive()
	runtime.mu.Unlock()
	go s.run(runtime, request.Text)
	return Session{ID: runtime.id, Events: runtime.events}, nil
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
func (s *Service) prepareStart(ctx context.Context, session *runtimeSession, request StartRequest) error {
	budget, err := s.deps.Plans.ResolveBudget(ctx, session.userID)
	if err != nil {
		return fmt.Errorf("resolve user budget: %w", err)
	}
	if budget.MaxTurns < 1 || budget.Model == "" {
		return errors.New("resolved budget is incomplete")
	}
	s.deps.Logger.Info("session budget resolved",
		"session_id", session.id, "user_id", session.userID,
		"model", budget.Model, "pool", budget.Pool, "thinking", budget.Thinking,
		"max_turns", budget.MaxTurns, "max_cost_usd", budget.MaxCostUSD,
		"max_tool_calls", budget.MaxToolCalls, "max_duration_ms", budget.MaxDurationMillis)
	session.budget = budget
	session.state = core.SessionState{
		ID:           session.id,
		UserID:       session.userID,
		Budget:       budget,
		Marketplaces: append([]string{}, request.Marketplaces...),
	}
	return s.buildTools(ctx, session, request.Marketplaces)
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
	session.cancel()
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
func newRuntimeSession(userID string) (*runtimeSession, error) {
	id, err := newSessionID()
	if err != nil {
		return nil, err
	}
	sessionCtx, cancel := context.WithCancel(context.Background())
	return &runtimeSession{
		id:         id,
		userID:     userID,
		ctx:        sessionCtx,
		cancel:     cancel,
		events:     make(chan core.Event, sessionEventBuffer),
		toolCounts: make(map[string]int),
		state:      core.SessionState{ID: id, UserID: userID},
	}, nil
}

// buildTools собирает набор тулов сессии: control-тулы плюс тулы маркетплейсов
// из сохранённого списка — возобновление собирает тот же набор, что и старт.
func (s *Service) buildTools(ctx context.Context, session *runtimeSession, marketplaces []string) error {
	definitions, err := s.deps.ToolProvider.Discover(ctx, marketplaces)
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
		payload, err := json.Marshal(reply)
		if err != nil {
			return err
		}
		if err := s.deps.Guard.Validate(string(payload)); err != nil {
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

// GetHistory — история из стора; отсутствие сессии проверяется отдельно:
// история несуществующей сессии неотличима от пустой.
func (s *Service) GetHistory(ctx context.Context, sessionID string) ([]core.Message, error) {
	if _, err := s.GetState(ctx, sessionID); err != nil {
		return nil, err
	}
	history, err := s.deps.Sessions.LoadHistory(ctx, sessionID)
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
	session.cancel()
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
)

var _ Agent = (*Service)(nil)
