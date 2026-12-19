package core

import (
	"encoding/json"
	"errors"
	"fmt"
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
	// CallLimit > 0 предел вызовов тула в сессии, ≤ 0 не объявлен.
	CallLimit int `json:"call_limit,omitempty"`
	// TimeoutMillis > 0 предел исполнения, < 0 без ограничения, 0 не объявлен.
	TimeoutMillis int `json:"timeout_millis,omitempty"`
	// MaxArgumentsBytes > 0 предел аргументов вызова, ≤ 0 не объявлен.
	MaxArgumentsBytes int `json:"max_arguments_bytes,omitempty"`
	// Control метка control-тула: исполнение вне квот, учёта usage и гейта частоты.
	Control bool `json:"control,omitempty"`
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
	Currency           string  `json:"currency,omitempty"`
	WaitTimeMillis     int64   `json:"wait_time_ms,omitempty"`
	ResponseTimeMillis int64   `json:"response_time_ms,omitempty"`
}

type EventKind string

// EventKind вид события сессии; фронт переключается по нему, а не по тексту.
const (
	EventText          EventKind = "text"
	EventThinking      EventKind = "thinking"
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
	SessionID   string          `json:"session_id"`
	Kind        EventKind       `json:"kind"`
	Text        string          `json:"text,omitempty"`
	ToolCallID  string          `json:"tool_call_id,omitempty"`
	ToolName    string          `json:"tool_name,omitempty"`
	Output      json.RawMessage `json:"output,omitempty"`
	Interaction *Interaction    `json:"interaction,omitempty"`
	Result      *SessionResult  `json:"result,omitempty"`
	Error       string          `json:"error,omitempty"`
	Failure     ToolFailure     `json:"failure,omitempty"`
	Budget      *BudgetEvent    `json:"budget,omitempty"`
	WarningCode WarningCode     `json:"warning_code,omitempty"`
}

type BudgetEvent struct {
	Resource BudgetResource `json:"resource"`
	Limit    int64          `json:"limit,omitempty"`
	Used     int64          `json:"used,omitempty"`
}

type WarningCode string

const WarningReplyNotWaiting WarningCode = "reply_not_waiting"

// ToolFailure типизированная причина провала вызова тула.
type ToolFailure string

const (
	ToolFailureUnknownTool          ToolFailure = "unknown_tool"
	ToolFailureArgumentsTooLarge    ToolFailure = "arguments_too_large"
	ToolFailureArgumentsInvalidJSON ToolFailure = "arguments_invalid_json"
	ToolFailureSchemaViolation      ToolFailure = "schema_violation"
	ToolFailureCallLimit            ToolFailure = "call_limit"
	ToolFailureBudget               ToolFailure = "budget"
	ToolFailureTimeout              ToolFailure = "timeout"
	ToolFailureCancelled            ToolFailure = "cancelled"
	ToolFailureInterrupted          ToolFailure = "interrupted"
	ToolFailureUnavailable          ToolFailure = "unavailable"
	ToolFailureToolError            ToolFailure = "tool_error"
)

// ToolFailureError несёт типизированную причину отдельно от текста для модели.
type ToolFailureError struct {
	Failure ToolFailure
	Err     error
}

func (e *ToolFailureError) Error() string { return e.Err.Error() }

func (e *ToolFailureError) Unwrap() error { return e.Err }

// FailureOf возвращает причину отказа; неклассифицированная ошибка — tool_error.
func FailureOf(err error) ToolFailure {
	if err == nil {
		return ""
	}
	if typed, ok := errors.AsType[*ToolFailureError](err); ok {
		return typed.Failure
	}
	return ToolFailureToolError
}

// InteractionKind вид интерактивного запроса: фронт выбирает форму показа по нему.
type InteractionKind string

// InteractionKindQuestion опросник: форма запроса описана списками вопросов.
const InteractionKindQuestion InteractionKind = "question"

// Interaction запрос человеку: вид и непрозрачная полезная нагрузка тула приложения,
// у опросника — вопросы свободного текста и выбора двумя списками.
type Interaction struct {
	ID       string             `json:"id,omitempty"`
	Kind     InteractionKind    `json:"kind,omitempty"`
	Title    string             `json:"title,omitempty"`
	Payload  json.RawMessage    `json:"payload,omitempty"`
	FreeText []FreeTextQuestion `json:"free_text,omitempty" jsonschema:"minItems=1"`
	Choices  []ChoiceQuestion   `json:"choices,omitempty" jsonschema:"minItems=1"`
}

type FreeTextQuestion struct {
	ID       string `json:"id" jsonschema:"minLength=1"`
	Title    string `json:"title" jsonschema:"minLength=1"`
	Required bool   `json:"required,omitempty"`
}

type ChoiceQuestion struct {
	ID       string   `json:"id" jsonschema:"minLength=1"`
	Title    string   `json:"title" jsonschema:"minLength=1"`
	Options  []Option `json:"options" jsonschema:"minItems=1"`
	Multiple bool     `json:"multiple,omitempty"`
	Required bool     `json:"required,omitempty"`
}

type Option struct {
	ID    string `json:"id" jsonschema:"minLength=1"`
	Label string `json:"label" jsonschema:"minLength=1"`
}

type Reply struct {
	// Text свободный ответ на единственный вопрос без выбора либо сообщение пользователя при отказе.
	Text string `json:"text,omitempty"`
	// Answers ответы на вопросы опросника; единственный исход для выбора и нескольких вопросов.
	Answers []Answer `json:"answers,omitempty"`
	// Payload ответ тулу приложения в форме этого тула: ядро его не толкует.
	Payload json.RawMessage `json:"payload,omitempty"`
	// Declined единственный признак отказа; Text при нём читается как сообщение пользователя.
	Declined bool `json:"declined,omitempty"`
	// Cancel отмена сессии; несовместим с остальными исходами.
	Cancel bool `json:"cancel,omitempty"`
}

type Answer struct {
	QuestionID string   `json:"question_id"`
	Values     []string `json:"values,omitempty"`
	Text       string   `json:"text,omitempty"`
}

// SessionStatus чем сессия занята сейчас или чем кончилась.
type SessionStatus string

func (status SessionStatus) Known() bool {
	switch status {
	case StatusRunning, StatusWaiting, StatusSuperseded, StatusExpired,
		StatusSucceeded, StatusFailed, StatusCancelled:
		return true
	}
	return false
}

func (status SessionStatus) Live() bool {
	return status == StatusRunning || status == StatusWaiting
}

func (status SessionStatus) Terminal() bool {
	return status.Known() && !status.Live()
}

const (
	StatusRunning    SessionStatus = "running"
	StatusWaiting    SessionStatus = "waiting"
	StatusSuperseded SessionStatus = "superseded"
	StatusExpired    SessionStatus = "expired"
	StatusSucceeded  SessionStatus = "succeeded"
	StatusFailed     SessionStatus = "failed"
	StatusCancelled  SessionStatus = "cancelled"
)

// типизированная причина остановки сессии.
type StopReason string

const (
	StopReasonCompleted     StopReason = "completed"
	StopReasonBudget        StopReason = "budget"
	StopReasonCancelled     StopReason = "cancelled"
	StopReasonLLMError      StopReason = "llm_error"
	StopReasonStorageError  StopReason = "storage_error"
	StopReasonInternalError StopReason = "internal_error"
)

func (reason StopReason) Known() bool {
	switch reason {
	case StopReasonCompleted, StopReasonBudget, StopReasonCancelled,
		StopReasonLLMError, StopReasonStorageError, StopReasonInternalError:
		return true
	}
	return false
}

type SessionResult struct {
	Status           SessionStatus  `json:"status"`
	Reason           StopReason     `json:"reason,omitempty"`
	BudgetResource   BudgetResource `json:"budget_resource,omitempty"`
	Turns            int            `json:"turns"`
	CostUSD          float64        `json:"cost_usd"`
	Currency         string         `json:"currency,omitempty"`
	ToolCalls        int            `json:"tool_calls"`
	InputTokens      int64          `json:"input_tokens"`
	OutputTokens     int64          `json:"output_tokens"`
	ReasoningTokens  int64          `json:"reasoning_tokens"`
	CacheReadTokens  int64          `json:"cache_read_tokens"`
	CacheWriteTokens int64          `json:"cache_write_tokens"`
	Error            string         `json:"error,omitempty"`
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
	ID                  string `json:"id"`
	UserID              string `json:"user_id"`
	CreatedAtUnix       int64  `json:"created_at_unix"`
	UpdatedAtUnixMillis int64  `json:"updated_at_unix_millis"`
}

type SessionState struct {
	ID             string        `json:"id"`
	UserID         string        `json:"user_id"`
	ConversationID string        `json:"conversation_id"`
	Status         SessionStatus `json:"status"`
	Budget         Budget        `json:"budget"`
	// SystemPrompt инструкция прогона: в историю не пишется, переживает паузу.
	SystemPrompt string `json:"system_prompt,omitempty"`
	// Options снимок эффективной группы выключателей сессии; nil означает группу сборки.
	Options    *Options       `json:"options,omitempty"`
	Turns      int            `json:"turns"`
	ToolCalls  int            `json:"tool_calls"`
	ToolCounts map[string]int `json:"tool_counts,omitempty"`
	Usage      Usage          `json:"usage"`
	// ActiveMillis накопленное активное время loop; пауза его не расходует.
	ActiveMillis  int64        `json:"active_millis"`
	Sources       []string     `json:"sources"`
	PendingInput  *Interaction `json:"pending_input,omitempty"`
	PendingCallID string       `json:"pending_call_id,omitempty"`
	// ExpiresAtUnixMillis после этого момента пауза не возобновляется; 0 бессрочно.
	ExpiresAtUnixMillis int64 `json:"expires_at_unix_ms,omitempty"`
	UpdatedAtUnix       int64 `json:"updated_at_unix"`
	// CommitSeq растёт на единицу с каждой фиксацией; store применяет только больший номер.
	CommitSeq int64 `json:"commit_seq"`
}

// Validate проверяет обязательные поля состояния, нужные для продолжения.
func (state SessionState) Validate() error {
	switch {
	case state.ID == "":
		return errors.New("session state has no id")
	case state.UserID == "":
		return errors.New("session state has no user id")
	case state.ConversationID == "":
		return errors.New("session state has no conversation id")
	case !state.Status.Known():
		return fmt.Errorf("session state has an unknown status %q", state.Status)
	case state.Budget.Model == "" || state.Budget.Pool == "" || state.Budget.MaxTurns < 1:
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
