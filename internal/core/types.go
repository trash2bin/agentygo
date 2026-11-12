package core

import "encoding/json"

type Role string

const (
	RoleSystem    Role = "system"
	RoleUser      Role = "user"
	RoleAssistant Role = "assistant"
	RoleTool      Role = "tool"
)

type ThinkingLevel string

const (
	ThinkingMinimal ThinkingLevel = "minimal"
	ThinkingLow     ThinkingLevel = "low"
	ThinkingMedium  ThinkingLevel = "medium"
	ThinkingHigh    ThinkingLevel = "high"
	ThinkingMax     ThinkingLevel = "max"
)

type Message struct {
	Role  Role   `json:"role"`
	Parts []Part `json:"parts"`
}

type Part struct {
	Kind       string          `json:"kind"`
	Text       string          `json:"text,omitempty"`
	ToolCall   *ToolCall       `json:"tool_call,omitempty"`
	ToolResult *ToolResult     `json:"tool_result,omitempty"`
	Data       json.RawMessage `json:"data,omitempty"`
}

type ToolCall struct {
	ID        string          `json:"id"`
	Name      string          `json:"name"`
	Arguments json.RawMessage `json:"arguments"`
}

type ToolResult struct {
	CallID string          `json:"call_id"`
	Name   string          `json:"name"`
	Output json.RawMessage `json:"output,omitempty"`
	Error  string          `json:"error,omitempty"`
}

type ToolDef struct {
	Name        string          `json:"name"`
	Description string          `json:"description"`
	InputSchema json.RawMessage `json:"input_schema"`
	Metadata    json.RawMessage `json:"metadata,omitempty"`
	CallLimit   *int            `json:"call_limit,omitempty"`
}

type Usage struct {
	Provider           string  `json:"provider,omitempty"`
	Model              string  `json:"model,omitempty"`
	InputTokens        int64   `json:"input_tokens,omitempty"`
	OutputTokens       int64   `json:"output_tokens,omitempty"`
	ReasoningTokens    int64   `json:"reasoning_tokens,omitempty"`
	CacheReadTokens    int64   `json:"cache_read_tokens,omitempty"`
	CacheWriteTokens   int64   `json:"cache_write_tokens,omitempty"`
	CostUSD            float64 `json:"cost_usd,omitempty"`
	WaitTimeMillis     int64   `json:"wait_time_ms,omitempty"`
	ResponseTimeMillis int64   `json:"response_time_ms,omitempty"`
}

type EventKind string

const (
	EventText         EventKind = "text"
	EventThinking     EventKind = "thinking"
	EventStatus       EventKind = "status"
	EventToolStarted  EventKind = "tool_started"
	EventToolFinished EventKind = "tool_finished"
	EventBudget       EventKind = "budget"
	EventInteraction  EventKind = "interaction"
	EventCompleted    EventKind = "completed"
	EventFinalText    EventKind = "final_text"
	EventFailed       EventKind = "failed"
	EventCancelled    EventKind = "cancelled"
	EventWarning      EventKind = "warning"
)

type Event struct {
	SessionID   string         `json:"session_id"`
	Kind        EventKind      `json:"kind"`
	Text        string         `json:"text,omitempty"`
	ToolCallID  string         `json:"tool_call_id,omitempty"`
	ToolName    string         `json:"tool_name,omitempty"`
	Interaction *Interaction   `json:"interaction,omitempty"`
	Result      *SessionResult `json:"result,omitempty"`
	Error       string         `json:"error,omitempty"`
}

type QuestionKind string

const (
	QuestionSingleChoice QuestionKind = "single_choice"
	QuestionMultiChoice  QuestionKind = "multi_choice"
	QuestionText         QuestionKind = "text"
)

type Interaction struct {
	ID        string     `json:"id,omitempty"`
	Title     string     `json:"title,omitempty"`
	Questions []Question `json:"questions" jsonschema:"minItems=1"`
}

type Question struct {
	ID       string       `json:"id" jsonschema:"minLength=1"`
	Kind     QuestionKind `json:"kind" jsonschema:"enum=single_choice,enum=multi_choice,enum=text"`
	Title    string       `json:"title" jsonschema:"minLength=1"`
	Options  []Option     `json:"options,omitempty"`
	Required bool         `json:"required,omitempty"`
}

type Option struct {
	ID    string `json:"id" jsonschema:"minLength=1"`
	Label string `json:"label" jsonschema:"minLength=1"`
}

type Reply struct {
	Text    string   `json:"text,omitempty"`
	Answers []Answer `json:"answers,omitempty"`
	Cancel  bool     `json:"cancel,omitempty"`
}

type Answer struct {
	QuestionID string   `json:"question_id"`
	Values     []string `json:"values,omitempty"`
	Text       string   `json:"text,omitempty"`
}

type SessionStatus string

const (
	SessionSucceeded SessionStatus = "succeeded"
	SessionFailed    SessionStatus = "failed"
	SessionCancelled SessionStatus = "cancelled"
)

type SessionResult struct {
	Status           SessionStatus `json:"status"`
	Turns            int           `json:"turns"`
	CostUSD          float64       `json:"cost_usd"`
	ToolCalls        int           `json:"tool_calls"`
	InputTokens      int64         `json:"input_tokens"`
	OutputTokens     int64         `json:"output_tokens"`
	ReasoningTokens  int64         `json:"reasoning_tokens"`
	CacheReadTokens  int64         `json:"cache_read_tokens"`
	CacheWriteTokens int64         `json:"cache_write_tokens"`
}

type Budget struct {
	MaxTurns          int           `json:"max_turns"`
	MaxCostUSD        float64       `json:"max_cost_usd"`
	MaxToolCalls      int           `json:"max_tool_calls"`
	MaxDurationMillis int64         `json:"max_duration_ms"`
	Thinking          ThinkingLevel `json:"thinking"`
	Model             string        `json:"model"`
	ModelFallbacks    []string      `json:"model_fallbacks,omitempty"`
	ProviderChain     []string      `json:"provider_chain"`
}

type SessionState struct {
	ID            string       `json:"id"`
	UserID        string       `json:"user_id"`
	Status        string       `json:"status"`
	History       []Message    `json:"history"`
	Budget        Budget       `json:"budget"`
	PendingInput  *Interaction `json:"pending_input,omitempty"`
	UpdatedAtUnix int64        `json:"updated_at_unix"`
}
