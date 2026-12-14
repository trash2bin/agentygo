package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"sort"
	"sync"
	"time"

	"github.com/trash2bin/agentygo/core"
)

type UsageRecord struct {
	At                time.Time  `json:"at"`
	SessionID         string     `json:"session_id"`
	Turn              int        `json:"turn"`
	Attempt           int        `json:"attempt"`
	Provider          string     `json:"provider"`
	Model             string     `json:"model"`
	ProviderRequestID string     `json:"provider_request_id,omitempty"`
	Usage             core.Usage `json:"usage"`
	Error             string     `json:"error,omitempty"`
}

type ToolUsageRecord struct {
	At         time.Time `json:"at"`
	SessionID  string    `json:"session_id"`
	ToolName   string    `json:"tool_name"`
	DurationMS int64     `json:"duration_ms"`
	Succeeded  bool      `json:"succeeded"`
	CostUSD    float64   `json:"cost_usd"`
}

type SessionRecord struct {
	At     time.Time          `json:"at"`
	ID     string             `json:"id"`
	UserID string             `json:"user_id"`
	Result core.SessionResult `json:"result"`
}

type UsageSink interface {
	AppendUsage(context.Context, UsageRecord) error
	AppendToolUsage(context.Context, ToolUsageRecord) error
}

// отдаёт записи попыток одной сессии в порядке их появления.
// Живой счётчик фронта читает их отсюда, не зная формата хранилища.
type UsageReader interface {
	LoadUsage(context.Context, string) ([]UsageRecord, error)
}

type SessionSink interface {
	AppendSession(context.Context, SessionRecord) error
}

// SessionStore — единственная дверь записи: состояние сессии и дописанные
// сообщения фиксируются атомарно. Отдельной записи состояния без сообщений нет:
// старт, пауза и финализация идут той же дверью с пустым списком.
//
// Фиксация применяется только если `CommitSeq` больше сохранённого: равный номер
// — повтор той же фиксации, меньший — отставший снимок. В обоих случаях не
// пишется ни состояние, ни сообщения, а возвращается успех: повтор не должен
// выглядеть ошибкой, иначе вызывающий будет повторять его бесконечно.
type SessionStore interface {
	CommitTurn(context.Context, core.SessionState, []core.Message) error
	LoadState(context.Context, string) (core.SessionState, error)
	// LoadHistory сырой append-only лог диалога: по нему идут проверки и ремонт.
	LoadHistory(context.Context, string) ([]core.Message, error)
	// LoadContext то, что уходит модели: потребитель вправе отдать сжатый контекст.
	LoadContext(context.Context, string) ([]core.Message, error)
}

// находит последнюю сессию диалога: фронт привязывается к ней по
// идентификатору диалога, который человек помнит лучше идентификатора сессии.
type SessionIndex interface {
	LatestSession(context.Context, string) (core.SessionState, error)
}

type PlanResolver interface {
	ResolveBudget(context.Context, string) (core.Budget, error)
}

// ConversationStore адресует историю: диалог переживает сессии.
type ConversationStore interface {
	CreateConversation(context.Context, core.Conversation) error
	LoadConversation(context.Context, string) (core.Conversation, error)
	// ListConversations отдаёт диалоги пользователя по последней активности.
	ListConversations(context.Context, string) ([]core.Conversation, error)
}

type Memory struct {
	mu            sync.RWMutex
	budgets       map[string]core.Budget
	conversations map[string]core.Conversation
	states        map[string]core.SessionState
	history       map[string][]core.Message
	usage         []UsageRecord
	toolUsage     []ToolUsageRecord
	sessions      []SessionRecord
	DefaultBudget core.Budget
}

func NewMemory(defaultBudget core.Budget) *Memory {
	return &Memory{
		budgets:       make(map[string]core.Budget),
		conversations: make(map[string]core.Conversation),
		states:        make(map[string]core.SessionState),
		history:       make(map[string][]core.Message),
		DefaultBudget: cloneBudget(defaultBudget),
	}
}

// CreateConversation идемпотентен для того же владельца: повторный создатель
// диалога не получает ошибку, а чужой идентификатор не захватывает.
func (m *Memory) CreateConversation(_ context.Context, conversation core.Conversation) error {
	if conversation.ID == "" || conversation.UserID == "" {
		return errors.New("conversation id and user id are required")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	existing, ok := m.conversations[conversation.ID]
	if ok && existing.UserID != conversation.UserID {
		return ErrConversationOwned
	}
	if !ok {
		if conversation.CreatedAtUnix == 0 {
			conversation.CreatedAtUnix = time.Now().Unix()
		}
		if conversation.UpdatedAtUnixMillis == 0 {
			conversation.UpdatedAtUnixMillis = conversation.CreatedAtUnix * 1000
		}
		m.conversations[conversation.ID] = conversation
	}
	return nil
}

func (m *Memory) ListConversations(_ context.Context, userID string) ([]core.Conversation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	listed := make([]core.Conversation, 0, len(m.conversations))
	for _, conversation := range m.conversations {
		if conversation.UserID == userID {
			listed = append(listed, conversation)
		}
	}
	sort.Slice(listed, func(i, j int) bool {
		if listed[i].UpdatedAtUnixMillis != listed[j].UpdatedAtUnixMillis {
			return listed[i].UpdatedAtUnixMillis > listed[j].UpdatedAtUnixMillis
		}
		return listed[i].ID < listed[j].ID
	})
	return listed, nil
}

func (m *Memory) LoadConversation(_ context.Context, conversationID string) (core.Conversation, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	conversation, ok := m.conversations[conversationID]
	if !ok {
		return core.Conversation{}, ErrNotFound
	}
	return conversation, nil
}

func (m *Memory) SetBudget(userID string, budget core.Budget) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.budgets[userID] = cloneBudget(budget)
}

func (m *Memory) ResolveBudget(_ context.Context, userID string) (core.Budget, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	budget, ok := m.budgets[userID]
	if !ok {
		budget = m.DefaultBudget
	}
	return cloneBudget(budget), nil
}

// CommitTurn применяет состояние и сообщения под одной блокировкой: читатель
// видит либо предыдущую фиксацию целиком, либо новую. Фиксация с номером не
// больше сохранённого — повтор или отставший снимок — не применяется целиком.
func (m *Memory) CommitTurn(_ context.Context, state core.SessionState, messages []core.Message) error {
	if err := state.Validate(); err != nil {
		return err
	}
	state = cloneState(state)
	messages = cloneMessages(messages)
	m.mu.Lock()
	defer m.mu.Unlock()
	if stored, ok := m.states[state.ID]; ok && state.CommitSeq <= stored.CommitSeq {
		return nil
	}
	m.states[state.ID] = state
	if len(messages) > 0 {
		m.history[state.ConversationID] = append(m.history[state.ConversationID], messages...)
		if conversation, ok := m.conversations[state.ConversationID]; ok {
			conversation.UpdatedAtUnixMillis = time.Now().UnixMilli()
			m.conversations[conversation.ID] = conversation
		}
	}
	return nil
}

func (m *Memory) LoadState(_ context.Context, sessionID string) (core.SessionState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	state, ok := m.states[sessionID]
	if !ok {
		return core.SessionState{}, ErrNotFound
	}
	state = cloneState(state)
	if err := state.Validate(); err != nil {
		return core.SessionState{}, fmt.Errorf("session state %q is not resumable: %w", sessionID, err)
	}
	return state, nil
}

func (m *Memory) LoadHistory(_ context.Context, conversationID string) ([]core.Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneMessages(m.history[conversationID]), nil
}

// LoadContext отдаёт то же, что история: сжатие контекста — дело потребителя.
func (m *Memory) LoadContext(ctx context.Context, conversationID string) ([]core.Message, error) {
	return m.LoadHistory(ctx, conversationID)
}

func (m *Memory) LatestSession(_ context.Context, conversationID string) (core.SessionState, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	var latest core.SessionState
	found := false
	for _, state := range m.states {
		if state.ConversationID != conversationID {
			continue
		}
		if found && state.UpdatedAtUnix <= latest.UpdatedAtUnix {
			continue
		}
		latest, found = state, true
	}
	if !found {
		return core.SessionState{}, ErrNotFound
	}
	return cloneState(latest), nil
}

func (m *Memory) LoadUsage(_ context.Context, sessionID string) ([]UsageRecord, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	records := make([]UsageRecord, 0, len(m.usage))
	for _, record := range m.usage {
		if record.SessionID == sessionID {
			records = append(records, record)
		}
	}
	return records, nil
}

func (m *Memory) AppendUsage(_ context.Context, record UsageRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if record.At.IsZero() {
		record.At = time.Now()
	}
	m.usage = append(m.usage, record)
	return nil
}

func (m *Memory) AppendToolUsage(_ context.Context, record ToolUsageRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if record.At.IsZero() {
		record.At = time.Now()
	}
	m.toolUsage = append(m.toolUsage, record)
	return nil
}

func (m *Memory) AppendSession(_ context.Context, record SessionRecord) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	if record.At.IsZero() {
		record.At = time.Now()
	}
	m.sessions = append(m.sessions, record)
	return nil
}

func (m *Memory) UsageRecords() []UsageRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]UsageRecord(nil), m.usage...)
}

func (m *Memory) ToolUsageRecords() []ToolUsageRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]ToolUsageRecord(nil), m.toolUsage...)
}

func (m *Memory) SessionRecords() []SessionRecord {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return append([]SessionRecord(nil), m.sessions...)
}

var ErrNotFound = errors.New("store record not found")

var ErrConversationOwned = errors.New("conversation belongs to another user")

var (
	_ UsageSink    = (*Memory)(nil)
	_ UsageReader  = (*Memory)(nil)
	_ SessionSink  = (*Memory)(nil)
	_ SessionStore = (*Memory)(nil)
	_ SessionIndex = (*Memory)(nil)
	_ PlanResolver = (*Memory)(nil)
)

func LoadDefaultBudget(path string) (core.Budget, error) {
	data, err := os.ReadFile(path)
	if err != nil {
		return core.Budget{}, err
	}
	var budget core.Budget
	if err := json.Unmarshal(data, &budget); err != nil {
		return core.Budget{}, err
	}
	// неположительные стоимость и вызовы означают «без лимита»; обязательны турны,
	// время и модель, пул только free или paid
	if budget.MaxTurns < 1 || budget.MaxDurationMillis < 1 ||
		budget.Model == "" || budget.Pool != "free" && budget.Pool != "paid" {
		return core.Budget{}, errors.New("default budget is incomplete")
	}
	return budget, nil
}

func cloneState(state core.SessionState) core.SessionState {
	state.Budget = cloneBudget(state.Budget)
	state.Sources = append([]string{}, state.Sources...)
	if state.ToolCounts != nil {
		counts := make(map[string]int, len(state.ToolCounts))
		maps.Copy(counts, state.ToolCounts)
		state.ToolCounts = counts
	}
	if state.PendingInput != nil {
		pending := *state.PendingInput
		pending.FreeText = append([]core.FreeTextQuestion(nil), pending.FreeText...)
		pending.Choices = append([]core.ChoiceQuestion(nil), pending.Choices...)
		for i := range pending.Choices {
			pending.Choices[i].Options = append([]core.Option(nil), pending.Choices[i].Options...)
		}
		state.PendingInput = &pending
	}
	return state
}

func cloneBudget(budget core.Budget) core.Budget {
	budget.ModelFallbacks = append([]string(nil), budget.ModelFallbacks...)
	return budget
}

func cloneMessages(messages []core.Message) []core.Message {
	if messages == nil {
		return nil
	}
	cloned := make([]core.Message, len(messages))
	for i, message := range messages {
		cloned[i] = message
		cloned[i].Parts = append([]core.Part(nil), message.Parts...)
		for j, part := range cloned[i].Parts {
			if part.Data != nil {
				cloned[i].Parts[j].Data = append([]byte(nil), part.Data...)
			}
			if part.ToolCall != nil {
				call := *part.ToolCall
				call.Arguments = append([]byte(nil), call.Arguments...)
				cloned[i].Parts[j].ToolCall = &call
			}
			if part.ToolResult != nil {
				result := *part.ToolResult
				result.Output = append([]byte(nil), result.Output...)
				cloned[i].Parts[j].ToolResult = &result
			}
		}
	}
	return cloned
}
