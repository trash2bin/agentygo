package llm

import (
	"context"

	"github.com/trash2bin/agentygo/core"
)

type Request struct {
	// SessionID: прогон, которому принадлежит вызов; ConversationID: диалог,
	// чья история уходит провайдеру и к кому прилипает цель.
	SessionID      string   `json:"session_id,omitempty"`
	ConversationID string   `json:"conversation_id,omitempty"`
	Turn           int      `json:"turn,omitempty"`
	Model          string   `json:"model"`
	ModelFallbacks []string `json:"model_fallbacks,omitempty"`
	Pool           string   `json:"pool,omitempty"`
	// SystemPrompt инструкция на прогон, отдельно от истории сообщений.
	SystemPrompt string         `json:"system_prompt,omitempty"`
	Messages     []core.Message `json:"messages"`
	Tools        []core.ToolDef `json:"tools,omitempty"`
	// Thinking: намерение из бюджета сессии; разрешённый параметр кладёт роутер.
	Thinking       core.ThinkingLevel `json:"thinking,omitempty"`
	ThinkingBudget int                `json:"thinking_budget,omitempty"`
	ThinkingEffort string             `json:"thinking_effort,omitempty"`
	Final          bool               `json:"final,omitempty"`
}

type StreamEvent struct {
	Kind     core.EventKind `json:"kind"`
	Text     string         `json:"text,omitempty"`
	ToolCall *core.ToolCall `json:"tool_call,omitempty"`
}

type Response struct {
	Message           core.Message `json:"message"`
	Usage             core.Usage   `json:"usage"`
	ProviderRequestID string       `json:"provider_request_id,omitempty"`
}

type Client interface {
	Stream(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error)
}
