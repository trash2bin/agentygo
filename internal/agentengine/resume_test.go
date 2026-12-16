package agentengine

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/control"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store"
)

type resumeClient struct {
	mu       sync.Mutex
	first    core.Message
	resumed  chan struct{}
	once     sync.Once
	requests []llm.Request
}

func newResumeClient() *resumeClient {
	return &resumeClient{first: askUserCall("ask-1"), resumed: make(chan struct{})}
}

func (c *resumeClient) Stream(ctx context.Context, request llm.Request, _ func(llm.StreamEvent) error) (llm.Response, error) {
	if err := ctx.Err(); err != nil {
		return llm.Response{}, err
	}
	c.mu.Lock()
	c.requests = append(c.requests, request)
	count := len(c.requests)
	c.mu.Unlock()
	if count == 1 {
		return llm.Response{Message: c.first}, nil
	}
	c.once.Do(func() { close(c.resumed) })
	<-ctx.Done()
	return llm.Response{}, ctx.Err()
}

func parkedResuming(t *testing.T, client *resumeClient, storage *store.Memory) (*Engine, Session) {
	t.Helper()
	service := newStoreService(t, storage, client)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-resume", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, "u-contract-resume", core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	select {
	case <-client.resumed:
	case <-time.After(5 * time.Second):
		t.Fatal("resumed loop did not reach the second model call")
	}
	return service, session
}

// Форма истории после возобновления: каждый вызов закрыт ровно один раз, результаты
// идут непрерывно за assistant-сообщением.
func TestHistoryShapeAfterResume(t *testing.T) {
	first := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"laptop"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: control.AskUserName, Arguments: json.RawMessage(questionArgs)}},
	}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: first},
		{Message: answerMessage("Listed the cheapest options.")},
	}}
	service, storage := newParkedService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-shape", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), session.ID, "u-contract-shape", core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	history := historyOf(t, storage, session.ID)
	assertHistoryShape(t, history)
	var parkedResult, searchResult bool
	for _, message := range history {
		for _, part := range message.Parts {
			if part.ToolResult == nil {
				continue
			}
			switch part.ToolResult.CallID {
			case "ask-1":
				parkedResult = true
			case "t-1":
				searchResult = true
			}
		}
	}
	if !parkedResult || !searchResult {
		t.Errorf("resumed history closes parked=%v search=%v, want both calls", parkedResult, searchResult)
	}
}

type parkedStore struct {
	*store.Memory
	mu     sync.Mutex
	parked []core.SessionState
}

func (s *parkedStore) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if state.Status == core.StatusWaiting {
		s.mu.Lock()
		s.parked = append(s.parked, state)
		s.mu.Unlock()
	}
	return s.Memory.CommitTurn(ctx, state, messages)
}

func (s *parkedStore) firstParked(t *testing.T) core.SessionState {
	t.Helper()
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.parked) == 0 {
		t.Fatal("no waiting state was written to the store")
	}
	return s.parked[0]
}

// Быстрый ответ на смешанном турне: пауза фиксируется после результатов турна
// и до выдачи опросника, поэтому возобновление видит весь турн.
func TestFastReplyOnMixedTurnKeepsWholeTurn(t *testing.T) {
	first := core.Message{Role: core.RoleAssistant, Parts: []core.Part{
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "t-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"laptop"}`)}},
		{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: control.AskUserName, Arguments: json.RawMessage(questionArgs)}},
	}}
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: first},
		{Message: answerMessage("Listed the cheapest options.")},
	}}
	storage := &parkedStore{Memory: testMemoryStore()}
	service := newStoreService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-contract-fast-reply", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}

	interaction := readKind(t, session.Events, core.EventInteraction)
	if interaction.Interaction == nil || interaction.Interaction.ID != "ask-1" {
		t.Fatalf("interaction = %+v, want the parked call id", interaction.Interaction)
	}
	parked := storage.firstParked(t)
	parkedHistory := historyOf(t, storage, parked.ID)
	if count := resultCount(parkedHistory, "t-1"); count != 1 {
		t.Fatalf("parked state closes t-1 %d times, want exactly once: %+v", count, parkedHistory)
	}
	if open := OpenToolCalls(parkedHistory); len(open) != 1 || open[0] != parked.PendingCallID {
		t.Fatalf("parked history leaves open %v, want exactly the pending call %q: %+v", open, parked.PendingCallID, parkedHistory)
	}

	if err := service.Reply(context.Background(), session.ID, "u-contract-fast-reply", core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	history := historyOf(t, storage, session.ID)
	assertHistoryShape(t, history)
	for _, callID := range []string{"t-1", "ask-1"} {
		if count := resultCount(history, callID); count != 1 {
			t.Errorf("history closes %s %d times, want exactly once: %+v", callID, count, history)
		}
	}
	if !strings.Contains(historyText(history), "Listed the cheapest options.") {
		t.Errorf("resumed loop did not continue: %+v", history)
	}
	if len(model.Requests) != 2 {
		t.Fatalf("model calls = %d, want 2: the session must resume once", len(model.Requests))
	}
	resumed := model.Requests[1].Messages
	if count := resultCount(resumed, "t-1"); count != 1 {
		t.Errorf("resumed request carries t-1 result %d times, want exactly once: %+v", count, resumed)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != core.StatusSucceeded {
		t.Errorf("final status = %q, want %q", state.Status, core.StatusSucceeded)
	}
}
