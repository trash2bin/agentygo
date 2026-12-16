package agentengine

import (
	"context"
	"encoding/json"
	"slices"
	"time"

	"github.com/trash2bin/agentygo/core"
)

func (s *Engine) appendMessage(session *runtimeSession, message core.Message) error {
	return s.appendMessageCtx(session.ctx, session, message)
}

func (s *Engine) appendMessageDetached(session *runtimeSession, message core.Message) error {
	ctx, cancel := s.detachedContext()
	defer cancel()
	return s.appendMessageCtx(ctx, session, message)
}

func (s *Engine) appendMessageCtx(ctx context.Context, session *runtimeSession, message core.Message) error {
	// невалидный JSON аргументов ломает следующие запросы провайдеру.
	for i := range message.Parts {
		call := message.Parts[i].ToolCall
		if call != nil && !json.Valid(call.Arguments) {
			call.Arguments = json.RawMessage("{}")
		}
	}
	state := s.stateSnapshot(session)
	if !session.ephemeral {
		if err := s.deps.Sessions.CommitTurn(ctx, state, []core.Message{message}); err != nil {
			return tagStorage(err)
		}
	}
	session.mu.Lock()
	session.history = append(session.history, message)
	session.context = append(session.context, message)
	session.mu.Unlock()
	return nil
}

// stateSnapshot обновляет счётчики под session.mu и растит CommitSeq.
func (s *Engine) stateSnapshot(session *runtimeSession) core.SessionState {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.state.CommitSeq++
	session.state.UpdatedAtUnix = time.Now().Unix()
	turns, toolCalls, toolCounts, usage, activeMillis := session.countersLocked()
	session.state.Turns = turns
	session.state.ToolCalls = toolCalls
	session.state.ToolCounts = toolCounts
	session.state.Usage = usage
	session.state.ActiveMillis = activeMillis
	return session.state
}

func (s *Engine) liveState(session *runtimeSession) core.SessionState {
	session.mu.Lock()
	defer session.mu.Unlock()
	state := session.state
	state.Turns, state.ToolCalls, state.ToolCounts, state.Usage, state.ActiveMillis = session.countersLocked()
	if state.Options != nil {
		options := *state.Options
		state.Options = &options
	}
	return state
}

func (session *runtimeSession) countersLocked() (turns, toolCalls int, toolCounts map[string]int, usage core.Usage, activeMillis int64) {
	turns, toolCalls, usage, activeMillis = session.budget.snapshot()
	return turns, toolCalls, copyCounts(session.toolCounts), usage, activeMillis
}

func (session *runtimeSession) toolCount(name string) int {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.toolCounts[name]
}

func (session *runtimeSession) incToolCount(name string) {
	session.mu.Lock()
	defer session.mu.Unlock()
	session.toolCounts[name]++
}

func cloneHistory(messages []core.Message) []core.Message {
	cloned := make([]core.Message, len(messages))
	copy(cloned, messages)
	return cloned
}

func (session *runtimeSession) historySnapshot() []core.Message {
	session.mu.Lock()
	defer session.mu.Unlock()
	return cloneHistory(session.history)
}

func (session *runtimeSession) modelInput() (string, []core.Message) {
	session.mu.Lock()
	defer session.mu.Unlock()
	return session.state.SystemPrompt, cloneHistory(session.context)
}

func toolCallID(call *core.ToolCall) string {
	if call == nil {
		return ""
	}
	return call.ID
}

func toolName(call *core.ToolCall) string {
	if call == nil {
		return ""
	}
	return call.Name
}

// DanglingCalls возвращает вызовы без парного результата; результат закрывает один вызов FIFO.
func DanglingCalls(history []core.Message) []core.ToolCall {
	var open []core.ToolCall
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolCall != nil {
				open = append(open, *part.ToolCall)
			}
			if part.ToolResult != nil {
				if index := slices.IndexFunc(open, func(call core.ToolCall) bool { return call.ID == part.ToolResult.CallID }); index >= 0 {
					open = append(open[:index], open[index+1:]...)
				}
			}
		}
	}
	return open
}

// OpenToolCalls возвращает идентификаторы висящих вызовов.
func OpenToolCalls(history []core.Message) []string {
	dangling := DanglingCalls(history)
	open := make([]string, 0, len(dangling))
	for _, call := range dangling {
		open = append(open, call.ID)
	}
	return open
}
