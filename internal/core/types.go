package core

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
)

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
	CallLimit   *int            `json:"call_limit,omitempty"`
	// TimeoutMillis переопределяет таймаут исполнения: > 0 предел, < 0 без ограничения,
	// 0 время не объявлено (тул не регистрируется, поставщик может подставить своё).
	TimeoutMillis int `json:"timeout_millis,omitempty"`
	// MaxArgumentsBytes предел аргументов вызова: > 0 предел, ≤ 0 не объявлено и ядро
	// не ограничивает. Значение выбирает поставщик тула: он знает, сколько его
	// исполнению нужно, у ядра такого знания нет.
	MaxArgumentsBytes int `json:"max_arguments_bytes,omitempty"`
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
	EventText     EventKind = "text"
	EventThinking EventKind = "thinking"
	// EventToolArgsDelta фрагмент аргументов: Text несёт фрагмент, ToolCallID/ToolName называет вызов.
	EventToolArgsDelta EventKind = "tool_args_delta"
	EventStatus        EventKind = "status"
	EventToolStarted   EventKind = "tool_started"
	EventToolFinished  EventKind = "tool_finished"
	EventBudget        EventKind = "budget"
	EventInteraction   EventKind = "interaction"
	EventCompleted     EventKind = "completed"
	EventFinalText     EventKind = "final_text"
	EventFailed        EventKind = "failed"
	EventCancelled     EventKind = "cancelled"
	EventSuperseded    EventKind = "superseded"
	EventExpired       EventKind = "expired"
	EventWarning       EventKind = "warning"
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
	Text     string   `json:"text,omitempty"`
	Answers  []Answer `json:"answers,omitempty"`
	Declined bool     `json:"declined,omitempty"`
	Cancel   bool     `json:"cancel,omitempty"`
}

type Answer struct {
	QuestionID string   `json:"question_id"`
	Values     []string `json:"values,omitempty"`
	Text       string   `json:"text,omitempty"`
}

// SessionStatus одно поле на два вопроса: чем сессия занята сейчас и чем кончилась.
// running/waiting/superseded/expired живут в store, терминальная тройка совпадает
// с исходом прогона в результате сессии.
type SessionStatus string

const (
	StatusRunning    SessionStatus = "running"
	StatusWaiting    SessionStatus = "waiting"
	StatusSuperseded SessionStatus = "superseded"
	StatusExpired    SessionStatus = "expired"
	StatusSucceeded  SessionStatus = "succeeded"
	StatusFailed     SessionStatus = "failed"
	StatusCancelled  SessionStatus = "cancelled"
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
	// Error: сбой, завершивший сессию; отказы вызовов тулов живут в истории как результаты
	Error string `json:"error,omitempty"`
}

type Budget struct {
	MaxTurns          int           `json:"max_turns"`
	MaxCostUSD        float64       `json:"max_cost_usd"`
	MaxToolCalls      int           `json:"max_tool_calls"`
	MaxDurationMillis int64         `json:"max_duration_ms"`
	Thinking          ThinkingLevel `json:"thinking"`
	Model             string        `json:"model"`
	ModelFallbacks    []string      `json:"model_fallbacks,omitempty"`
	Pool              string        `json:"pool"`
}

// Conversation единица хранения истории: переживает сессии, принадлежит пользователю.
type Conversation struct {
	ID            string `json:"id"`
	UserID        string `json:"user_id"`
	CreatedAtUnix int64  `json:"created_at_unix"`
	// UpdatedAtUnixMillis двигается при дописывании истории: список диалогов фронт
	// сортирует по последней активности, а секунд не хватает на два сообщения подряд.
	UpdatedAtUnixMillis int64 `json:"updated_at_unix_millis"`
}

type SessionState struct {
	ID             string         `json:"id"`
	UserID         string         `json:"user_id"`
	ConversationID string         `json:"conversation_id"`
	Status         SessionStatus  `json:"status"`
	Budget         Budget         `json:"budget"`
	Turns          int            `json:"turns"`
	ToolCalls      int            `json:"tool_calls"`
	ToolCounts     map[string]int `json:"tool_counts,omitempty"`
	Usage          Usage          `json:"usage"`
	// ActiveMillis накопленное активное время loop; пауза его не расходует.
	ActiveMillis int64        `json:"active_millis"`
	Sources      []string     `json:"sources"`
	PendingInput *Interaction `json:"pending_input,omitempty"`
	// PendingCallID идентификатор висящего tool_call, который закроется результатом при возобновлении.
	PendingCallID string `json:"pending_call_id,omitempty"`
	// ExpiresAtUnixMillis момент, после которого пауза не возобновляется; 0 бессрочно.
	ExpiresAtUnixMillis int64 `json:"expires_at_unix_ms,omitempty"`
	UpdatedAtUnix       int64 `json:"updated_at_unix"`
}

// Validate отсекает состояние, которого не хватает для продолжения: нули вместо
// счётчиков вернули бы сессию в работу с обнулёнными бюджетами. Состояние паузы
// обязано ссылаться на ожидаемый ввод; согласованность с историей (ровно один
// висящий вызов — он же ожидаемый) проверяет агент, у которого есть оба.
func (state SessionState) Validate() error {
	switch {
	case state.ID == "":
		return errors.New("session state has no id")
	case state.UserID == "":
		return errors.New("session state has no user id")
	case state.ConversationID == "":
		return errors.New("session state has no conversation id")
	case state.Status == "":
		return errors.New("session state has no status")
	case state.Budget.Model == "" || state.Budget.MaxTurns < 1:
		return errors.New("session state has an incomplete budget")
	case (state.PendingInput == nil) != (state.PendingCallID == ""):
		return errors.New("session state has inconsistent pending input")
	case state.Status == StatusWaiting && state.PendingInput == nil:
		return errors.New("session state waits for user input without a pending interaction")
	case state.PendingInput != nil && state.PendingCallID != state.PendingInput.ID:
		return fmt.Errorf("session state has pending call %q for interaction %q", state.PendingCallID, state.PendingInput.ID)
	}
	if state.Status != StatusWaiting {
		return nil
	}
	if state.Turns < 1 {
		return fmt.Errorf("session state waits with %d turns, want at least 1", state.Turns)
	}
	return nil
}

// DanglingCalls возвращает вызовы истории без парного результата: каждый
// результат закрывает ровно один вызов с тем же идентификатором (FIFO),
// поэтому дубликат id в истории не закрывает вызовы пачкой.
func DanglingCalls(history []Message) []ToolCall {
	var open []ToolCall
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolCall != nil {
				open = append(open, *part.ToolCall)
			}
			if part.ToolResult != nil {
				if index := slices.IndexFunc(open, func(call ToolCall) bool { return call.ID == part.ToolResult.CallID }); index >= 0 {
					open = append(open[:index], open[index+1:]...)
				}
			}
		}
	}
	return open
}

// OpenToolCalls возвращает идентификаторы висящих вызовов для проверок состояния.
func OpenToolCalls(history []Message) []string {
	dangling := DanglingCalls(history)
	open := make([]string, 0, len(dangling))
	for _, call := range dangling {
		open = append(open, call.ID)
	}
	return open
}
