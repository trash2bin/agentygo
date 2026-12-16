package agentengine

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/control"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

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
	if err := s.admit(ctx, runtime); err != nil {
		return Session{}, err
	}
	var superseded *runtimeSession
	// паника в подготовке обязана отпустить слот, как и отказ.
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
	// пауза замещается последней: до этой точки её не трогает ни один отказ старта.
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

// отмена запроса прерывает обнаружение тулов.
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
	session.mu.Lock()
	session.budget = newSessionBudget(budget)
	session.history = history
	session.context = contextMessages
	session.state = core.SessionState{
		ID:             session.id,
		UserID:         session.userID,
		ConversationID: session.conversationID,
		Budget:         budget,
		SystemPrompt:   request.SystemPrompt,
		Options:        effectiveOptions(s.deps.Options, request.Options),
		Sources:        append([]string{}, request.Sources...),
	}
	session.mu.Unlock()
	// провайдер из запроса сильнее фабрики и живёт в сессии до её конца.
	if request.Tools != nil {
		session.toolProvider = request.Tools
	}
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

func (s *Engine) settleStoredPause(state core.SessionState, superseded *runtimeSession) {
	if superseded != nil && superseded.id == state.ID {
		return
	}
	status := core.StatusSuperseded
	if expiredAt(state) {
		status = core.StatusExpired
	}
	_ = s.settleDetached(state, status)
}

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

func (s *Engine) register(session *runtimeSession) (*runtimeSession, error) {
	if existing, ok := s.conversationSession(session.conversationID); ok {
		existing.awaitPublication()
	}
	s.mu.Lock()
	defer s.mu.Unlock()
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

func (s *Engine) buildTools(ctx context.Context, session *runtimeSession, sources []string) error {
	provider, err := s.sessionProvider(session)
	if err != nil {
		return err
	}
	// отмена запроса прерывает обнаружение тулов.
	definitions, err := provider.Discover(ctx, sources)
	if err != nil {
		return fmt.Errorf("discover marketplace tools: %w", err)
	}
	toolSet := tools.NewRegistry()
	options := s.optionsOf(session)
	// control-тул регистрируется раньше тулов провайдера и занимает имя.
	if !options.DisableAskUser && !session.ephemeral {
		if err := control.RegisterAll(toolSet); err != nil {
			return fmt.Errorf("register control tools: %w", err)
		}
	}
	for _, definition := range definitions {
		if err := s.addProviderTool(toolSet, session, provider, definition); err != nil {
			if !options.SkipInvalidProviderTools {
				return fmt.Errorf("register tool %q: %w", definition.Name, err)
			}
			s.deps.Logger.Error("register provider tool", "session_id", session.id, "tool", definition.Name, "error", err)
		}
	}
	session.toolSet = toolSet
	return nil
}

// control-описание провайдера не получает гейт частоты и не входит в эфемерную
// сессию: там парковка невозможна по построению.
func (s *Engine) addProviderTool(
	toolSet *tools.Registry, session *runtimeSession, provider tools.ToolProvider, definition core.ToolDef,
) error {
	if session.ephemeral && definition.Control {
		return errors.New("control tool is not allowed in an ephemeral session")
	}
	if err := toolSet.RegisterRemote(definition, provider); err != nil {
		return err
	}
	if definition.Control {
		return nil
	}
	return toolSet.SetRateLimit(definition.Name, s.deps.Loop.ToolRatePerSecond, s.deps.Loop.ToolRateBurst)
}

// effectiveOptions берёт группу запроса копией, а без неё — копию группы сборки.
func effectiveOptions(build core.Options, request *core.Options) *core.Options {
	group := build
	if request != nil {
		group = *request
	}
	return &group
}

// optionsOf отдаёт группу сессии, а для состояния без снимка — группу сборки.
func (s *Engine) optionsOf(session *runtimeSession) core.Options {
	session.mu.Lock()
	defer session.mu.Unlock()
	if session.state.Options != nil {
		return *session.state.Options
	}
	return s.deps.Options
}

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

func (session *runtimeSession) ref() core.SessionRef {
	return core.SessionRef{SessionID: session.id, UserID: session.userID, ConversationID: session.conversationID}
}

func (session *runtimeSession) sourcesSnapshot() []string {
	session.mu.Lock()
	defer session.mu.Unlock()
	return append([]string(nil), session.state.Sources...)
}
