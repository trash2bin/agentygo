package store

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"sync"
	"time"

	"market-agent/internal/core"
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

type SessionSink interface {
	AppendSession(context.Context, SessionRecord) error
}

type SessionStore interface {
	SaveState(context.Context, core.SessionState) error
	LoadState(context.Context, string) (core.SessionState, error)
	AppendHistory(context.Context, string, []core.Message) error
	LoadHistory(context.Context, string) ([]core.Message, error)
}

type PlanResolver interface {
	ResolveBudget(context.Context, string) (core.Budget, error)
}

type Memory struct {
	mu            sync.RWMutex
	budgets       map[string]core.Budget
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
		states:        make(map[string]core.SessionState),
		history:       make(map[string][]core.Message),
		DefaultBudget: cloneBudget(defaultBudget),
	}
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

func (m *Memory) SaveState(_ context.Context, state core.SessionState) error {
	if err := state.Validate(); err != nil {
		return err
	}
	state = cloneState(state)
	m.mu.Lock()
	defer m.mu.Unlock()
	m.states[state.ID] = state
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

func (m *Memory) AppendHistory(_ context.Context, sessionID string, messages []core.Message) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.history[sessionID] = append(m.history[sessionID], cloneMessages(messages)...)
	return nil
}

func (m *Memory) LoadHistory(_ context.Context, sessionID string) ([]core.Message, error) {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return cloneMessages(m.history[sessionID]), nil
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

var (
	_ UsageSink    = (*Memory)(nil)
	_ SessionSink  = (*Memory)(nil)
	_ SessionStore = (*Memory)(nil)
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
	if budget.MaxTurns < 1 || budget.MaxToolCalls < 0 || budget.MaxCostUSD < 0 || budget.MaxDurationMillis < 1 || budget.Model == "" || len(budget.ProviderChain) == 0 {
		return core.Budget{}, errors.New("default budget is incomplete")
	}
	return budget, nil
}

func cloneState(state core.SessionState) core.SessionState {
	state.History = cloneMessages(state.History)
	state.Budget = cloneBudget(state.Budget)
	state.Marketplaces = append([]string{}, state.Marketplaces...)
	if state.ToolCounts != nil {
		counts := make(map[string]int, len(state.ToolCounts))
		for name, count := range state.ToolCounts {
			counts[name] = count
		}
		state.ToolCounts = counts
	}
	if state.PendingInput != nil {
		pending := *state.PendingInput
		pending.Questions = append([]core.Question(nil), pending.Questions...)
		for i := range pending.Questions {
			pending.Questions[i].Options = append([]core.Option(nil), pending.Questions[i].Options...)
		}
		state.PendingInput = &pending
	}
	return state
}

func cloneBudget(budget core.Budget) core.Budget {
	budget.ProviderChain = append([]string(nil), budget.ProviderChain...)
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
