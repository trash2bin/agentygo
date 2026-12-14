package agent

import (
	"context"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/agentengine"
)

// Service реализация Agent: контракт снаружи, машинерия внутри.
type Service struct {
	engine *agentengine.Engine
}

func NewService(deps Dependencies) (*Service, error) {
	engine, err := agentengine.New(engineDeps(deps))
	if err != nil {
		return nil, err
	}
	return &Service{engine: engine}, nil
}

func engineDeps(deps Dependencies) agentengine.Deps {
	return agentengine.Deps{
		LLM:           deps.LLM,
		Tools:         deps.Tools,
		Sessions:      deps.Sessions,
		Plans:         deps.Plans,
		SessionSink:   deps.SessionSink,
		UsageSink:     deps.UsageSink,
		Conversations: deps.Conversations,
		Index:         deps.Index,
		Guard:         deps.Guard,
		Meter:         deps.Meter,
		Logger:        deps.Logger,
		Loop:          deps.Loop,
		Options:       deps.Options,
	}
}

func (s *Service) RegisterFront(id string) error {
	return s.engine.RegisterFront(id)
}

func (s *Service) Start(ctx context.Context, request StartRequest) (Session, error) {
	return s.engine.Start(ctx, request)
}

// Attach отдаёт фронту канал событий: живая сессия перепривязывается, сессия из store собирается заново.
// Переподключение клиента остаётся заботой фронта.
func (s *Service) Attach(ctx context.Context, sessionID, userID string) (Session, error) {
	return s.engine.Attach(ctx, sessionID, userID)
}

func (s *Service) Reply(ctx context.Context, sessionID string, reply core.Reply) error {
	return s.engine.Reply(ctx, sessionID, reply)
}

func (s *Service) Stop(ctx context.Context, sessionID string) error {
	return s.engine.Stop(ctx, sessionID)
}

// State читает состояние сессии: живую из памяти ядра, иначе снимок из store.
func (s *Service) State(ctx context.Context, sessionID, userID string) (core.SessionState, error) {
	return s.engine.State(ctx, sessionID, userID)
}

// Active сообщает, идёт ли по диалогу loop в этом процессе.
func (s *Service) Active(conversationID string) bool {
	return s.engine.Active(conversationID)
}

var _ Agent = (*Service)(nil)
