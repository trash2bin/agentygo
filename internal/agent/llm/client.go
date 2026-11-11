package llm

import (
	"context"

	"market-agent/internal/core"
)

type Request struct {
	SessionID      string             `json:"session_id,omitempty"`
	Turn           int                `json:"turn,omitempty"`
	Model          string             `json:"model"`
	ModelFallbacks []string           `json:"model_fallbacks,omitempty"`
	ProviderChain  []string           `json:"provider_chain,omitempty"`
	Messages       []core.Message     `json:"messages"`
	Tools          []core.ToolDef     `json:"tools,omitempty"`
	Thinking       core.ThinkingLevel `json:"thinking,omitempty"`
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
