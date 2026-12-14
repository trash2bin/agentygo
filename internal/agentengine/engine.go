package agentengine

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

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/control"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

// Guard политика входа: движку достаточно одного метода, остальное это дело публичной политики.
type Guard interface {
	Validate(string) error
}

// Deps это зависимости движка. Публичный пакет отображает в них agent.Dependencies.
type Deps struct {
	LLM llm.Client
	// Tools выдаёт провайдера тулов на сессию: адрес сессии входит в контракт провайдера.
	Tools         func(core.SessionRef) tools.ToolProvider
	Sessions      store.SessionStore
	Plans         store.PlanResolver
	SessionSink   store.SessionSink
	UsageSink     store.UsageSink
	Conversations store.ConversationStore
	// Index необязателен: находит сохранённую паузу диалога после рестарта процесса.
	Index  store.SessionIndex
	Guard  Guard
	Meter  meter.Meter
	Logger *slog.Logger
	Loop   LoopConfig
	// Options необязательные настройки сборки; нулевое значение значит поумолчанию.
	Options Options
}

// sessionEventBuffer ёмкость канала событий сессии: фронт читает его асинхронно.
const sessionEventBuffer = 256

const defaultConcurrentSessions = 100

// Метрики приёма: занятость, выдачи и отказы по ёмкости.
const (
	metricSessionsActive          = "sessions_active"
	metricSessionsAdmitted        = "sessions_admitted"
	metricAdmissionRejected       = "admission_rejected"
	metricEventsDiscardedOnRebind = "events_discarded_on_rebind"
)

type Engine struct {
	deps           Deps
	admission      chan struct{}
	mu             sync.Mutex
	stopMu         sync.Mutex // сериализует остановку сессии без исполнителя: вторая запись результата не появляется
	fronts         map[string]struct{}
	sessions       map[string]*runtimeSession
	byConversation map[string]string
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
	history       []core.Message // под mu: сырой append-only лог диалога
	context       []core.Message // под mu: то, что уходит модели; потребитель вправе сжать
	budget        sessionBudget
	toolCounts    map[string]int
	toolSet       *tools.Registry
	// toolProvider и toolSet пишет только горутина, владеющая текущим прогоном, и только
	// до первого чтения: смена владельца идёт через дверь (evCapture), поэтому мьютекс им
	// не нужен. Фабрика зовётся один раз за жизнь сессии в процессе.
	toolProvider tools.ToolProvider
	finalText    string
	ephemeral    bool // пишется до старта горутин, дальше только читается
	guard        *budgetGuard
	slot         atomic.Bool // слот приёма занят этой сессией
	finalize     sync.Once
}

func New(deps Deps) (*Engine, error) {
	if deps.LLM == nil || deps.Tools == nil || deps.Sessions == nil ||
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
	return &Engine{
		deps:           deps,
		admission:      make(chan struct{}, deps.Loop.MaxConcurrentSessions),
		fronts:         make(map[string]struct{}),
		sessions:       make(map[string]*runtimeSession),
		byConversation: make(map[string]string),
	}, nil
}

func (s *Engine) RegisterFront(id string) error {
	if id == "" {
		return errors.New("front id is required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, exists := s.fronts[id]; exists {
		return fmt.Errorf("front %q is already registered", id)
	}
	s.fronts[id] = struct{}{}
	return nil
}

func (s *Engine) Start(ctx context.Context, request StartRequest) (Session, error) {
	if err := s.deps.Guard.Validate(request.Text); err != nil {
		return Session{}, err
	}
	if request.UserID == "" || request.FrontID == "" {
		return Session{}, errors.New("user id and front id are required")
	}
	if request.Ephemeral && request.ConversationID != "" {
		return Session{}, errors.New("ephemeral session cannot continue a conversation")
	}
	if err := s.checkFront(request.FrontID); err != nil {
		return Session{}, err
	}
	conversation, err := s.resolveConversation(ctx, request)
	if err != nil {
		return Session{}, err
	}
	if err := s.checkConversationFree(conversation.id); err != nil {
		return Session{}, err
	}
	runtime, err := newRuntimeSession(request.UserID, conversation.id)
	if err != nil {
		return Session{}, err
	}
	runtime.ephemeral = request.Ephemeral
	// слот берётся после проверок фронта и диалога: отказ по владению не ждёт ёмкость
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
	repair := s.closeDanglingCalls(runtime)
	if err := s.transition(runtime, evStart); err != nil {
		s.discardStart(runtime, nil)
		return Session{}, err
	}
	superseded, err = s.register(runtime)
	if err != nil {
		s.discardStart(runtime, nil)
		return Session{}, err
	}
	storedPause := s.latestStoredPause(ctx, runtime)
	if !request.Ephemeral {
		if err := s.deps.Sessions.CommitTurn(ctx, s.stateSnapshot(runtime), repair); err != nil {
			s.discardStart(runtime, superseded)
			return Session{}, fmt.Errorf("save initial session state: %w", err)
		}
	}
	// пауза замещается последней: до этой точки её не трогает ни один отказ старта
	if superseded != nil {
		status := core.StatusSuperseded
		if superseded.expiryReached() {
			status = core.StatusExpired
		}
		s.settleParked(superseded, status)
	}
	if storedPause != nil {
		s.settleStoredPause(*storedPause, superseded)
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

func (s *Engine) resolveConversation(ctx context.Context, request StartRequest) (conversationPlan, error) {
	if request.ConversationID == "" {
		id, err := newSessionID()
		if err != nil {
			return conversationPlan{}, err
		}
		return conversationPlan{id: id, create: !request.Ephemeral}, nil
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

// takeSlot опирается на инвариант: слот занят, пока сессия исполняется. Парковка
// отпускает его до публикации паузы, поэтому повторно он не берётся.
func (s *Engine) takeSlot(session *runtimeSession, waited time.Duration) {
	session.slot.Store(true)
	s.deps.Logger.Info("admission slot acquired",
		"session_id", session.id, "waited", waited, "active", len(s.admission))
	s.deps.Meter.Add(metricSessionsActive, 1)
	s.deps.Meter.Add(metricSessionsAdmitted, 1)
}

// dropSlot идемпотентен: слот отпускают финализация, парковка и отказ запуска.
func (s *Engine) dropSlot(session *runtimeSession) {
	if session.slot.Swap(false) {
		<-s.admission
		s.deps.Logger.Info("admission slot released",
			"session_id", session.id, "active", len(s.admission))
		s.deps.Meter.Add(metricSessionsActive, -1)
	}
}

// проверяет фронт до резолва диалога: по нему ещё нечего занимать.
func (s *Engine) checkFront(frontID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if _, ok := s.fronts[frontID]; !ok {
		return fmt.Errorf("front %q is not registered", frontID)
	}
	return nil
}

// слот не резервирует: гарантию даёт register.
func (s *Engine) checkConversationFree(conversationID string) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if existing := s.sessions[s.byConversation[conversationID]]; existing != nil && existing.currentPhase().busy() {
		return ErrActiveSession
	}
	return nil
}

// startBudget берёт готовый бюджет запроса, иначе резолвит план пользователя.
func (s *Engine) startBudget(ctx context.Context, userID string, ready *core.Budget) (core.Budget, error) {
	if ready != nil {
		return *ready, nil
	}
	budget, err := s.deps.Plans.ResolveBudget(ctx, userID)
	if err != nil {
		return core.Budget{}, fmt.Errorf("resolve user budget: %w", err)
	}
	return budget, nil
}

// отмена запроса прерывает обнаружение тулов, не дожидаясь ретраев провайдера.
func (s *Engine) prepareStart(ctx context.Context, session *runtimeSession, request StartRequest, conversation conversationPlan) error {
	budget, err := s.startBudget(ctx, session.userID, request.Budget)
	if err != nil {
		return err
	}
	if err := validateBudget(budget); err != nil {
		return err
	}
	var history, contextMessages []core.Message
	if !request.Ephemeral {
		history, contextMessages, err = s.openHistory(ctx, conversation)
		if err != nil {
			return err
		}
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
	session.context = contextMessages
	session.state = core.SessionState{
		ID:             session.id,
		UserID:         session.userID,
		ConversationID: session.conversationID,
		Budget:         budget,
		SystemPrompt:   request.SystemPrompt,
		Sources:        append([]string{}, request.Sources...),
	}
	session.mu.Unlock()
	if err := s.buildTools(ctx, session, request.Sources); err != nil {
		return err
	}
	return s.createConversation(ctx, conversation, session.userID)
}

func (s *Engine) closeDanglingCalls(session *runtimeSession) []core.Message {
	closed := interruptedResults(session.history, "")
	if len(closed) == 0 {
		return nil
	}
	session.history = append(session.history, closed...)
	session.context = append(session.context, closed...)
	s.deps.Logger.Warn("closed dangling tool calls of an interrupted run",
		"conversation_id", session.conversationID, "calls", len(closed))
	return closed
}

// openHistory читает диалог дважды: сырой лог для проверок и контекст для модели.
func (s *Engine) openHistory(ctx context.Context, conversation conversationPlan) ([]core.Message, []core.Message, error) {
	if conversation.create {
		return nil, nil, nil
	}
	history, err := s.deps.Sessions.LoadHistory(ctx, conversation.id)
	if err != nil {
		return nil, nil, fmt.Errorf("load conversation history: %w", err)
	}
	contextMessages, err := s.deps.Sessions.LoadContext(ctx, conversation.id)
	if err != nil {
		return nil, nil, fmt.Errorf("load conversation context: %w", err)
	}
	return history, contextMessages, nil
}

// latestStoredPause ищет сохранённую паузу диалога: в памяти процесса её нет после рестарта.
func (s *Engine) latestStoredPause(ctx context.Context, session *runtimeSession) *core.SessionState {
	if s.deps.Index == nil || session.ephemeral {
		return nil
	}
	state, err := s.deps.Index.LatestSession(ctx, session.conversationID)
	if err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			s.deps.Logger.Error("load stored session of the conversation",
				"conversation_id", session.conversationID, "error", err)
		}
		return nil
	}
	if phaseOfStatus(state.Status) != phasePaused || state.ID == session.id {
		return nil
	}
	return &state
}

// settleStoredPause помечает замещённой сохранённую паузу, которой нет в памяти процесса.
func (s *Engine) settleStoredPause(state core.SessionState, superseded *runtimeSession) {
	if superseded != nil && superseded.id == state.ID {
		return
	}
	status := core.StatusSuperseded
	if expiredAt(state) {
		status = core.StatusExpired
	}
	s.settleDetached(state, status)
}

// createConversation идёт последним шагом подготовки: отказ запуска выше не оставляет
// диалог без сессии.
func (s *Engine) createConversation(ctx context.Context, conversation conversationPlan, userID string) error {
	if !conversation.create {
		return nil
	}
	record := core.Conversation{
		ID: conversation.id, UserID: userID,
		CreatedAtUnix: time.Now().Unix(), UpdatedAtUnixMillis: time.Now().UnixMilli(),
	}
	if err := s.deps.Conversations.CreateConversation(ctx, record); err != nil {
		return fmt.Errorf("create conversation: %w", err)
	}
	return nil
}

// гонку старта с ответом на паузу выигрывает ровно один из них.
func (s *Engine) register(session *runtimeSession) (*runtimeSession, error) {
	// вход, заставший фиксацию паузы, ждёт публикации: иначе запуск решается по
	// состоянию, которое ещё не стало видимым
	if existing, ok := s.conversationSession(session.conversationID); ok {
		existing.awaitPublication()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	// захват под мьютексом сервиса закрывает гонку с одновременным Reply:
	// либо запаркованную сессию замещает новый старт, либо она уже возобновляется.
	var superseded *runtimeSession
	if sessionID := s.byConversation[session.conversationID]; sessionID != "" {
		existing := s.sessions[sessionID]
		if existing == nil {
			delete(s.byConversation, session.conversationID)
		} else if s.tryTransition(existing, evCapture) {
			superseded = existing
		} else {
			return nil, ErrActiveSession
		}
	}
	s.sessions[session.id] = session
	s.byConversation[session.conversationID] = session.id
	return superseded, nil
}

// сохранённая пауза не тронута: settleParked на этом пути не вызывается.
func (s *Engine) discardStart(session, superseded *runtimeSession) {
	session.cancel(nil)
	session.stopGuard()
	s.dropSlot(session)
	s.mu.Lock()
	delete(s.sessions, session.id)
	if s.byConversation[session.conversationID] == session.id {
		if superseded != nil {
			s.byConversation[session.conversationID] = superseded.id
		} else {
			delete(s.byConversation, session.conversationID)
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
func (s *Engine) buildTools(ctx context.Context, session *runtimeSession, sources []string) error {
	provider, err := s.sessionProvider(session)
	if err != nil {
		return err
	}
	definitions, err := provider.Discover(ctx, sources)
	if err != nil {
		return fmt.Errorf("discover marketplace tools: %w", err)
	}
	toolSet := tools.NewRegistry()
	// порядок несущий: control-тул занимает имя раньше тулов провайдера, поэтому
	// одноимённый тул провайдера отбивается проверкой дубликатов в register
	if !s.deps.Options.DisableAskUser && !session.ephemeral {
		if err := control.RegisterAll(toolSet, controlSession{runtime: session}); err != nil {
			return fmt.Errorf("register control tools: %w", err)
		}
	}
	for _, definition := range definitions {
		if err := toolSet.RegisterRemote(definition, provider); err != nil {
			if !s.deps.Options.SkipInvalidProviderTools {
				return fmt.Errorf("register tool %q: %w", definition.Name, err)
			}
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

// sessionProvider выдаёт провайдера тулов сессии: фабрика зовётся один раз за жизнь
// сессии в процессе, поэтому возобновление из паузы переиспользует экземпляр.
func (s *Engine) sessionProvider(session *runtimeSession) (tools.ToolProvider, error) {
	if session.toolProvider != nil {
		return session.toolProvider, nil
	}
	provider := s.deps.Tools(session.ref())
	if provider == nil {
		return nil, errors.New("tool provider factory returned nil")
	}
	session.toolProvider = provider
	return provider, nil
}

// ref адрес сессии в контракте с провайдером тулов.
func (session *runtimeSession) ref() core.SessionRef {
	return core.SessionRef{SessionID: session.id, UserID: session.userID, ConversationID: session.conversationID}
}

// sourcesSnapshot: состояние читается под mu, как и остальные его поля.
func (session *runtimeSession) sourcesSnapshot() []string {
	session.mu.Lock()
	defer session.mu.Unlock()
	return append([]string(nil), session.state.Sources...)
}

func (s *Engine) Reply(ctx context.Context, sessionID string, reply core.Reply) error {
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
func (s *Engine) rejectReply(session *runtimeSession) {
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

func (s *Engine) Stop(ctx context.Context, sessionID string) error {
	session, ok := s.session(sessionID)
	if !ok {
		return s.stopDetached(ctx, sessionID)
	}
	s.stopParked(session)
	return nil
}

func (s *Engine) session(id string) (*runtimeSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[id]
	return session, ok
}

func (s *Engine) conversationSession(conversationID string) (*runtimeSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	session, ok := s.sessions[s.byConversation[conversationID]]
	return session, ok
}

func (s *Engine) release(session *runtimeSession) {
	session.cancel(nil)
	s.mu.Lock()
	delete(s.sessions, session.id)
	if s.byConversation[session.conversationID] == session.id {
		delete(s.byConversation, session.conversationID)
	}
	s.mu.Unlock()
}

// отдаёт состояние сессии: живую сессию этого процесса из памяти,
// остальные из store. Канал не перевязывается, прогон не возобновляется.
func (s *Engine) State(ctx context.Context, sessionID, userID string) (core.SessionState, error) {
	if sessionID == "" || userID == "" {
		return core.SessionState{}, errors.New("session id and user id are required")
	}
	if session, ok := s.session(sessionID); ok {
		if session.userID != userID {
			return core.SessionState{}, ErrSessionOwned
		}
		return s.liveState(session), nil
	}
	state, err := s.deps.Sessions.LoadState(ctx, sessionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return core.SessionState{}, ErrSessionNotFound
		}
		return core.SessionState{}, fmt.Errorf("load session state: %w", err)
	}
	if state.UserID != userID {
		return core.SessionState{}, ErrSessionOwned
	}
	return state, nil
}

// по диалогу в этом процессе идёт loop; пауза активной не считается.
func (s *Engine) Active(conversationID string) bool {
	if conversationID == "" {
		return false
	}
	session, ok := s.conversationSession(conversationID)
	if !ok {
		return false
	}
	switch session.currentPhase() {
	case phaseActive, phasePausing:
		return true
	}
	return false
}

func newSessionID() (string, error) {
	var id [16]byte
	if _, err := rand.Read(id[:]); err != nil {
		return "", err
	}
	return hex.EncodeToString(id[:]), nil
}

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
