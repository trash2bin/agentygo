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
	// CallLimit лимит вызовов тула в сессии: > 0 предел, ≤ 0 не объявлен и действует лимит турнов сессии.
	CallLimit int `json:"call_limit,omitempty"`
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
	// EventToolFinished закрывает вызов: успех без Failure, провал несёт Failure и Error.
	EventToolFinished EventKind = "tool_finished"
	EventBudget       EventKind = "budget"
	EventInteraction  EventKind = "interaction"
	EventCompleted    EventKind = "completed"
	EventFinalText    EventKind = "final_text"
	EventFailed       EventKind = "failed"
	EventCancelled    EventKind = "cancelled"
	EventSuperseded   EventKind = "superseded"
	EventExpired      EventKind = "expired"
	// EventWarning предупреждение о входе, не принятом ядром (отклонённый Reply); провал вызова этот вид не несёт.
	EventWarning EventKind = "warning"
)

type Event struct {
	SessionID string    `json:"session_id"`
	Kind      EventKind `json:"kind"`
	// Text текст для отображения пользователю; фронт его не разбирает.
	Text        string         `json:"text,omitempty"`
	ToolCallID  string         `json:"tool_call_id,omitempty"`
	ToolName    string         `json:"tool_name,omitempty"`
	Interaction *Interaction   `json:"interaction,omitempty"`
	Result      *SessionResult `json:"result,omitempty"`
	// Error диагностика провала; текст для модели сюда не попадает.
	Error string `json:"error,omitempty"`
	// Failure типизированная причина провала вызова тула.
	Failure ToolFailure `json:"failure,omitempty"`
}

// типизированная причина провала вызова тула: фронт различает исходы
// по значению перечисления, а не разбором текста ошибки. tool_error — всё, что
// вернул хендлер тула: классифицировать его причину ядру нечем.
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

// ToolFailureError несёт типизированную причину рядом с текстом для модели: Error()
// остаётся диагностикой результата вызова и в событие полем Text не попадает.
type ToolFailureError struct {
	Failure ToolFailure
	Err     error
}

func (e *ToolFailureError) Error() string { return e.Err.Error() }

func (e *ToolFailureError) Unwrap() error { return e.Err }

// достаёт причину, привязанную к ошибке; ошибка, которую ядро не классифицировало, отказ хендлера тула.
func FailureOf(err error) ToolFailure {
	if err == nil {
		return ""
	}
	if typed, ok := errors.AsType[*ToolFailureError](err); ok {
		return typed.Failure
	}
	return ToolFailureToolError
}

// Interaction — опросник, который фронт показывает пользователю: вопросы
// свободного текста и вопросы с выбором идут двумя списками, поэтому вид
// вопроса — это принадлежность к списку, а не поле-дискриминатор.
type Interaction struct {
	ID       string             `json:"id,omitempty"`
	Title    string             `json:"title,omitempty"`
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

// сообщает, что статус из объявленного перечня.
func (status SessionStatus) Known() bool {
	switch status {
	case StatusRunning, StatusWaiting, StatusSuperseded, StatusExpired,
		StatusSucceeded, StatusFailed, StatusCancelled:
		return true
	}
	return false
}

// сессия ещё может продолжиться — исполняется или ждёт ввода.
func (status SessionStatus) Live() bool {
	return status == StatusRunning || status == StatusWaiting
}

// сессия завершилась и не возобновляется.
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
	ID             string        `json:"id"`
	UserID         string        `json:"user_id"`
	ConversationID string        `json:"conversation_id"`
	Status         SessionStatus `json:"status"`
	Budget         Budget        `json:"budget"`
	// SystemPrompt инструкция прогона: в историю не пишется, переживает паузу и рестарт.
	SystemPrompt string         `json:"system_prompt,omitempty"`
	Turns        int            `json:"turns"`
	ToolCalls    int            `json:"tool_calls"`
	ToolCounts   map[string]int `json:"tool_counts,omitempty"`
	Usage        Usage          `json:"usage"`
	// ActiveMillis накопленное активное время loop; пауза его не расходует.
	ActiveMillis int64        `json:"active_millis"`
	Sources      []string     `json:"sources"`
	PendingInput *Interaction `json:"pending_input,omitempty"`
	// PendingCallID идентификатор висящего tool_call, который закроется результатом при возобновлении.
	PendingCallID string `json:"pending_call_id,omitempty"`
	// ExpiresAtUnixMillis момент, после которого пауза не возобновляется; 0 бессрочно.
	ExpiresAtUnixMillis int64 `json:"expires_at_unix_ms,omitempty"`
	UpdatedAtUnix       int64 `json:"updated_at_unix"`
	// CommitSeq номер записи состояния: растёт на единицу с каждой фиксацией и
	// продолжается с прочитанного из store значения. Store применяет только номер
	// больше сохранённого — так отличаются повтор и отставший снимок. 0 у состояния,
	// записанного до появления поля.
	CommitSeq int64 `json:"commit_seq"`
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
	case !state.Status.Known():
		return fmt.Errorf("session state has an unknown status %q", state.Status)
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
