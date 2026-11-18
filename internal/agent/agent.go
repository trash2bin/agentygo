package agent

import (
	"context"

	"market-agent/internal/core"
)

type StartRequest struct {
	FrontID string `json:"front_id"`
	UserID  string `json:"user_id"`
	// ConversationID продолжает существующую историю; пустое значение создаёт диалог.
	ConversationID string `json:"conversation_id,omitempty"`
	// SystemPrompt открывает диалог системным сообщением; пустая строка — сообщения нет.
	// Содержимое не проверяется guard-ом: это не пользовательский ввод.
	SystemPrompt string   `json:"system_prompt,omitempty"`
	Text         string   `json:"text"`
	Sources      []string `json:"sources"`
}

type Session struct {
	ID             string            `json:"id"`
	ConversationID string            `json:"conversation_id"`
	Events         <-chan core.Event `json:"-"`
}

type Agent interface {
	RegisterFront(id string) error
	Start(ctx context.Context, request StartRequest) (Session, error)
	Reply(ctx context.Context, sessionID string, reply core.Reply) error
	Stop(ctx context.Context, sessionID string) error
	GetState(ctx context.Context, sessionID string) (core.SessionState, error)
	GetHistory(ctx context.Context, sessionID string) ([]core.Message, error)
}
