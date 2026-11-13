package agent

import (
	"context"

	"market-agent/internal/core"
)

type FrontCapabilities struct {
	Streaming           bool `json:"streaming"`
	NativeQuestionnaire bool `json:"native_questionnaire"`
}

type StartRequest struct {
	FrontID      string   `json:"front_id"`
	UserID       string   `json:"user_id"`
	Text         string   `json:"text"`
	Marketplaces []string `json:"marketplaces"`
}

type Session struct {
	ID     string            `json:"id"`
	Events <-chan core.Event `json:"-"`
}

type Agent interface {
	RegisterFront(id string, capabilities FrontCapabilities) error
	Start(ctx context.Context, request StartRequest) (Session, error)
	Reply(ctx context.Context, sessionID string, reply core.Reply) error
	Stop(ctx context.Context, sessionID string) error
	GetState(ctx context.Context, sessionID string) (core.SessionState, error)
	GetHistory(ctx context.Context, sessionID string) ([]core.Message, error)
}
