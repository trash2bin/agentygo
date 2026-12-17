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

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

// Guard политика входа.
type Guard interface {
	Validate(string) error
}

// Deps зависимости движка.
type Deps struct {
	LLM           llm.Client
	Tools         func(core.SessionRef) tools.ToolProvider
	Sessions      store.SessionStore
	Plans         store.PlanResolver
	SessionSink   store.SessionSink
	UsageSink     store.UsageSink
	Conversations store.ConversationStore
	Index         store.SessionIndex
	Guard         Guard
	Meter         meter.Meter
	Logger        *slog.Logger
	Loop          LoopConfig
	Options       Options
}

const sessionEventBuffer = 256

const defaultConcurrentSessions = 100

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
	// phase меняется только через дверь fsm.go.
	phase         sessionPhase
	publication   chan struct{} // исход фиксации паузы: на нём ждут входы
	pauseAnswered bool
	state         core.SessionState
	history       []core.Message // под mu: сырой append-only лог диалога
	context       []core.Message // под mu: то, что уходит модели; потребитель вправе сжать
	budget        *sessionBudget // подмена только под mu и до старта loop
	toolCounts    map[string]int
	toolSet       *tools.Registry
	toolProvider  tools.ToolProvider
	finalText     string
	ephemeral     bool // пишется до старта горутин, дальше только читается
	guard         *budgetGuard
	slot          atomic.Bool // слот приёма занят этой сессией
	finalize      sync.Once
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

func (s *Engine) Reply(ctx context.Context, sessionID, userID string, reply core.Reply) error {
	if sessionID == "" || userID == "" {
		return errors.New("session id and user id are required")
	}
	session, ok := s.session(sessionID)
	if !ok {
		return s.replyDetached(ctx, sessionID, userID, reply)
	}
	if session.userID != userID {
		return ErrSessionOwned
	}
	if err := s.validateReplyInput(reply); err != nil {
		return err
	}
	if reply.Cancel {
		s.stopParked(session)
		return nil
	}
	// пауза захватывается до приёма: слот берёт только победитель гонки.
	if err := s.captureParked(session); err != nil {
		if errors.Is(err, ErrSessionNotWaiting) {
			s.rejectReply(session)
		}
		return err
	}
	session.mu.Lock()
	pending := session.state.PendingInput
	session.mu.Unlock()
	normalized, err := validateReply(pending, reply)
	if err != nil {
		s.tryTransition(session, evUncapture)
		return err
	}
	if err := s.admit(ctx, session); err != nil {
		s.tryTransition(session, evUncapture)
		return err
	}
	go s.resume(session, normalized)
	return nil
}

// проверяет ввод владельца сессии, поэтому идёт после сверки владельца.
func (s *Engine) validateReplyInput(reply core.Reply) error {
	if err := validateReplyShape(reply); err != nil {
		return err
	}
	if reply.Cancel {
		return nil
	}
	return s.deps.Guard.Validate(strings.Join(replyTexts(reply), "\n"))
}

func (s *Engine) rejectReply(session *runtimeSession) {
	session.sendMu.Lock()
	defer session.sendMu.Unlock()
	if session.eventsClosed {
		return
	}
	select {
	case session.events <- core.Event{
		SessionID: session.id, Kind: core.EventWarning,
		Text: "Session is not waiting for a reply.", WarningCode: core.WarningReplyNotWaiting,
	}:
	default:
	}
}

func (s *Engine) Stop(ctx context.Context, sessionID, userID string) error {
	if sessionID == "" || userID == "" {
		return errors.New("session id and user id are required")
	}
	session, ok := s.session(sessionID)
	if !ok {
		return s.stopDetached(ctx, sessionID, userID)
	}
	if session.userID != userID {
		return ErrSessionOwned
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

// State читает живую сессию из памяти, остальные из store.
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

// Active сообщает, исполняется ли диалог владельца в этом процессе; пауза не активна.
func (s *Engine) Active(conversationID, userID string) bool {
	if conversationID == "" || userID == "" {
		return false
	}
	session, ok := s.conversationSession(conversationID)
	if !ok || session.userID != userID {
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

func replyTexts(reply core.Reply) []string {
	texts := make([]string, 0, 2+len(reply.Answers))
	if reply.Text != "" {
		texts = append(texts, reply.Text)
	}
	if len(reply.Payload) > 0 {
		texts = append(texts, string(reply.Payload))
	}
	for _, answer := range reply.Answers {
		texts = append(texts, answer.Values...)
		if answer.Text != "" {
			texts = append(texts, answer.Text)
		}
	}
	return texts
}
