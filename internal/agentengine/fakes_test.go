package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
)

type passGuard struct{}

func (passGuard) Validate(string) error { return nil }

type limitGuard struct{ runes int }

func (g limitGuard) Validate(input string) error {
	if len([]rune(input)) > g.runes {
		return errInputTooLarge
	}
	return nil
}

var errInputTooLarge = errors.New("input too large")

type blockGuard struct{ markers []string }

func (g blockGuard) Validate(input string) error {
	for _, marker := range g.markers {
		if strings.Contains(input, marker) {
			return errInputBlocked
		}
	}
	return nil
}

var errInputBlocked = errors.New("input blocked")

type fakeProvider struct {
	executes     atomic.Int32
	defs         []core.ToolDef
	failDiscover int
	mu           sync.Mutex
	discovered   []string
	delay        time.Duration
}

func (p *fakeProvider) Discover(_ context.Context, sources []string) ([]core.ToolDef, error) {
	p.mu.Lock()
	p.discovered = append([]string(nil), sources...)
	p.mu.Unlock()
	if p.failDiscover > 0 {
		p.failDiscover--
		return nil, errors.New("parser unavailable")
	}
	if p.defs != nil {
		return p.defs, nil
	}
	return []core.ToolDef{{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 30_000,
	}}, nil
}

func (p *fakeProvider) Execute(ctx context.Context, _ string, _ json.RawMessage) (json.RawMessage, error) {
	p.executes.Add(1)
	if p.delay > 0 {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(p.delay):
		}
	}
	return json.RawMessage(`{"listings":[{"price":42}]}`), nil
}

type testStore interface {
	store.PlanResolver
	store.SessionStore
	store.SessionSink
	store.UsageSink
	store.ConversationStore
}

type failWaitingStore struct {
	*store.Memory
}

func (s *failWaitingStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if state.Status == core.StatusWaiting {
		return errors.New("save waiting state failed")
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

type cancelledContextStore struct {
	*store.Memory
}

func (s *cancelledContextStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

type failingToolResultStore struct {
	*store.Memory
}

func (s *failingToolResultStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.ToolResult != nil {
				return errors.New("append tool results failed")
			}
		}
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

type failReplyResultAppendStore struct {
	*store.Memory
}

func (s *failReplyResultAppendStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	for _, message := range messages {
		for _, part := range message.Parts {
			if part.ToolResult != nil && part.ToolResult.Name == "ask_user" {
				return errors.New("append reply result failed")
			}
		}
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

type failNextSaveStore struct {
	*store.Memory
	failNext atomic.Bool
}

func (s *failNextSaveStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if s.failNext.Swap(false) {
		return errors.New("save state failed")
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

type blockingClient struct {
	once    sync.Once
	started chan struct{}
}

func (c *blockingClient) Stream(ctx context.Context, _ llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

type scriptedErrClient struct {
	err     error
	started chan struct{}
	proceed chan struct{}
	once    sync.Once
}

func (c *scriptedErrClient) Stream(context.Context, llm.Request, func(llm.StreamEvent) error) (llm.Response, error) {
	c.once.Do(func() { close(c.started) })
	<-c.proceed
	return llm.Response{}, c.err
}

type testToolProvider struct{}

func (testToolProvider) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return []core.ToolDef{{
		Name:          "search_market",
		Description:   "Search",
		InputSchema:   json.RawMessage(`{"type":"object","properties":{"query":{"type":"string"}},"required":["query"],"additionalProperties":false}`),
		TimeoutMillis: 30_000,
	}}, nil
}

func (testToolProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return json.RawMessage(`{"listings":[]}`), nil
}

type logSink struct {
	mu  sync.Mutex
	out strings.Builder
}

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.Write(p)
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.out.String()
}
