package core

import (
	"context"
	"encoding/json"
)

// ToolProvider источник тулов сессии: описания и исполнение вызова.
type ToolProvider interface {
	Discover(context.Context, []string) ([]ToolDef, error)
	Execute(context.Context, string, json.RawMessage) (json.RawMessage, error)
}

// StartRequest открывает сессию.
type StartRequest struct {
	FrontID string `json:"front_id"`
	UserID  string `json:"user_id"`
	// ConversationID продолжает историю диалога; пусто создаёт новый диалог.
	ConversationID string `json:"conversation_id,omitempty"`
	// SystemPrompt инструкция прогона отдельно от истории, в историю не пишется.
	SystemPrompt string   `json:"system_prompt,omitempty"`
	Text         string   `json:"text"`
	Sources      []string `json:"sources"`
	// Budget готовый бюджет сессии; nil означает план пользователя.
	Budget *Budget `json:"budget,omitempty"`
	// Ephemeral сессия без диалога, истории и состояния; только с пустым ConversationID.
	Ephemeral bool `json:"ephemeral,omitempty"`
	// Options выключатели поведения этой сессии; nil означает группу сборки сервиса.
	Options *Options `json:"options,omitempty"`
	// Tools провайдер тулов запуска; nil означает провайдера от фабрики зависимостей.
	Tools ToolProvider `json:"-"`
}

// SessionRef адрес сессии, в которой исполняется вызов тула.
type SessionRef struct {
	SessionID      string `json:"session_id"`
	UserID         string `json:"user_id"`
	ConversationID string `json:"conversation_id"`
}

// Session ручка фронта на исполняющуюся сессию.
type Session struct {
	ID             string       `json:"id"`
	ConversationID string       `json:"conversation_id"`
	Events         <-chan Event `json:"-"`
}
