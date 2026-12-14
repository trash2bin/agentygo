package nvidia

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

func TestStreamTranslatesDeltasToolCallsAndUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/chat/completions" {
			t.Errorf("request = %s %s", r.Method, r.URL.Path)
		}
		if r.Header.Get("Authorization") != "Bearer test-key" {
			t.Errorf("authorization header missing")
		}
		var input chatRequest
		if err := json.NewDecoder(r.Body).Decode(&input); err != nil {
			t.Errorf("decode request: %v", err)
		}
		if !input.Stream || input.StreamOptions == nil || !input.StreamOptions.IncludeUsage {
			t.Errorf("stream usage not requested: %+v", input)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"check\"}}]}\n\n")
		writeChunk := func(chunk streamChunk) {
			data, err := json.Marshal(chunk)
			if err != nil {
				t.Errorf("marshal chunk: %v", err)
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
		writeChunk(streamChunk{ID: "req-1", Choices: []streamChoice{{Delta: streamDelta{Content: "hello", ToolCalls: []toolCallDelta{{Index: 0, ID: "call-1", Function: chatFunctionCall{Name: "search", Arguments: `{"q":"`}}}}}}})
		writeChunk(streamChunk{Choices: []streamChoice{{Delta: streamDelta{ToolCalls: []toolCallDelta{{Index: 0, Function: chatFunctionCall{Arguments: `x"}`}}}}}}})
		_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":8,\"prompt_tokens_details\":{\"cached_tokens\":3},\"completion_tokens_details\":{\"reasoning_tokens\":5}}}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := newClient("test-key", server.URL+"/v1", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var events []llm.StreamEvent
	response, err := client.Stream(context.Background(), llm.Request{
		Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "find x"}}}},
	}, func(event llm.StreamEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if response.ProviderRequestID != "req-1" || response.Usage.InputTokens != 12 || response.Usage.OutputTokens != 8 || response.Usage.ReasoningTokens != 5 || response.Usage.CacheReadTokens != 3 {
		t.Fatalf("response metadata = %+v", response)
	}
	wantKinds := []core.EventKind{core.EventThinking, core.EventText, core.EventToolArgsDelta, core.EventToolArgsDelta}
	if len(events) != len(wantKinds) {
		t.Fatalf("events = %+v, want kinds %v", events, wantKinds)
	}
	for i, kind := range wantKinds {
		if events[i].Kind != kind {
			t.Fatalf("event %d kind = %q, want %q", i, events[i].Kind, kind)
		}
	}
	if events[0].Text != "check" || events[1].Text != "hello" {
		t.Fatalf("text events = %+v", events[:2])
	}
	if events[2].Text != `{"q":"` || events[3].Text != `x"}` {
		t.Fatalf("argument fragments = %+v", events[2:])
	}
	if len(response.Message.Parts) != 2 || response.Message.Parts[0].Text != "hello" {
		t.Fatalf("message = %+v", response.Message)
	}
	call := response.Message.Parts[1].ToolCall
	if call == nil || call.ID != "call-1" || call.Name != "search" || string(call.Arguments) != `{"q":"x"}` {
		t.Fatalf("tool call = %+v", call)
	}
}

func TestMakeRequestMapsToolsHistoryAndFinalTurn(t *testing.T) {
	request := llm.Request{
		Model: "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages: []core.Message{
			{Role: core.RoleSystem, Parts: []core.Part{{Text: "system"}}},
			{Role: core.RoleAssistant, Parts: []core.Part{{ToolCall: &core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"id":1}`)}}}},
			{Role: core.RoleTool, Parts: []core.Part{{ToolResult: &core.ToolResult{CallID: "c1", Name: "lookup", Output: json.RawMessage(`{"ok":true}`)}}}},
		},
		Tools: []core.ToolDef{{Name: "lookup", Description: "find a record", InputSchema: json.RawMessage(`{"type":"object"}`), CallLimit: 2}},
	}
	body, err := makeRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	var got chatRequest
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.ReasoningBudget != nil || got.ReasoningEffort != "" {
		t.Fatalf("thinking parameter sent without a resolved value: %+v", got)
	}
	if len(got.Messages) != 3 || got.Messages[1].ToolCalls[0].Function.Name != "lookup" || got.Messages[2].ToolCallID != "c1" || got.Messages[2].Content != `{"ok":true}` {
		t.Fatalf("messages = %+v", got.Messages)
	}
	if len(got.Tools) != 1 || got.Tools[0].Function.Name != "lookup" {
		t.Fatalf("tools = %+v", got.Tools)
	}
	request.Final = true
	body, err = makeRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	got = chatRequest{}
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.ToolChoice != "none" || len(got.Tools) != 0 {
		t.Fatalf("final tool settings = choice %q, tools %+v", got.ToolChoice, got.Tools)
	}
}

// thinkingRegistry — реестр для wire-тестов разрешения thinking: объявленный
// бюджет, объявленное усилие и модель без thinking вообще.
const thinkingRegistry = `{
	"models": {
		"budget-model": {"id":"budget-model","provider":"nvidia","capabilities":{"streaming":true,"thinking_levels":["low","medium"],"thinking":{"budget":{"low":2048,"medium":4096}}},"pricing":{}},
		"effort-model": {"id":"effort-model","provider":"nvidia","capabilities":{"streaming":true,"thinking_levels":["low","medium"],"thinking":{"effort":{"low":"low","medium":"medium"}}},"pricing":{}},
		"plain-model": {"id":"plain-model","provider":"nvidia","capabilities":{"streaming":true},"pricing":{}}
	},
	"providers": {"nvidia": {"name":"nvidia","pool":"free","retries":1,"timeout_ms":5000}}
}`

func newThinkingRouter(t *testing.T, client llm.Client, metrics meter.Meter) *llm.Router {
	t.Helper()
	registry, err := llm.DecodeRegistry(strings.NewReader(thinkingRegistry))
	if err != nil {
		t.Fatal(err)
	}
	router, err := llm.NewRouter(registry, map[string]llm.Client{"nvidia": client}, store.NewMemory(core.Budget{}), metrics, nil)
	if err != nil {
		t.Fatal(err)
	}
	return router
}

func TestThinkingParameterResolvedFromRegistry(t *testing.T) {
	tests := []struct {
		name   string
		model  string
		level  core.ThinkingLevel
		budget float64
		effort string
		misses int
	}{
		{name: "declared budget", model: "budget-model", level: core.ThinkingMedium, budget: 4096},
		{name: "declared effort", model: "effort-model", level: core.ThinkingMedium, effort: "medium"},
		{name: "model without thinking", model: "plain-model", level: core.ThinkingHigh, misses: 1},
		{name: "undeclared level", model: "budget-model", level: core.ThinkingHigh, misses: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var captured map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
					t.Errorf("decode request: %v", err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
				_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
			}))
			defer server.Close()
			client, err := newClient("test-key", server.URL+"/v1", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			metrics := meter.NewMemory()
			router := newThinkingRouter(t, client, metrics)
			_, err = router.Stream(context.Background(), llm.Request{
				Model:    test.model,
				Pool:     "free",
				Thinking: test.level,
				Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}},
			}, func(llm.StreamEvent) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if got := metrics.Value("llm_thinking_incompatible"); got != float64(test.misses) {
				t.Fatalf("llm_thinking_incompatible = %v, want %d", got, test.misses)
			}
			budget, hasBudget := captured["reasoning_budget"]
			effort, hasEffort := captured["reasoning_effort"]
			switch {
			case test.effort != "":
				if hasBudget || effort != test.effort {
					t.Fatalf("reasoning parameter = budget %v, effort %v; want effort %q", budget, effort, test.effort)
				}
			case test.budget != 0:
				if hasEffort || budget != test.budget {
					t.Fatalf("reasoning parameter = budget %v, effort %v; want budget %v", budget, effort, test.budget)
				}
				if maxTokens, _ := captured["max_tokens"].(float64); maxTokens < test.budget+2048 {
					t.Fatalf("max_tokens %v cannot fit reasoning budget %v plus completion", maxTokens, test.budget)
				}
			default:
				if hasBudget || hasEffort {
					t.Fatalf("thinking parameter sent without a declared level: budget %v, effort %v", budget, effort)
				}
			}
		})
	}
}

func TestStreamEmitsToolArgumentFragments(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		writeChunk := func(chunk streamChunk) {
			data, err := json.Marshal(chunk)
			if err != nil {
				t.Errorf("marshal chunk: %v", err)
			}
			_, _ = fmt.Fprintf(w, "data: %s\n\n", data)
		}
		writeChunk(streamChunk{ID: "req-1", Choices: []streamChoice{{Delta: streamDelta{ToolCalls: []toolCallDelta{{Index: 0, ID: "call-1", Function: chatFunctionCall{Name: "search", Arguments: `{"query":`}}}}}}})
		writeChunk(streamChunk{Choices: []streamChoice{{Delta: streamDelta{ToolCalls: []toolCallDelta{{Index: 0, Function: chatFunctionCall{Arguments: `"laptop"}`}}}}}}})
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := newClient("test-key", server.URL+"/v1", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var fragments []llm.StreamEvent
	response, err := client.Stream(context.Background(), llm.Request{
		Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}}},
	}, func(event llm.StreamEvent) error {
		if event.Kind == core.EventStatus {
			t.Fatalf("adapter emitted a status event: %+v", event)
		}
		if event.Kind == core.EventToolArgsDelta {
			fragments = append(fragments, event)
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(fragments) != 2 || fragments[0].Text != `{"query":` || fragments[1].Text != `"laptop"}` {
		t.Fatalf("argument fragments = %+v", fragments)
	}
	for _, fragment := range fragments {
		if fragment.ToolCall == nil || fragment.ToolCall.ID != "call-1" || fragment.ToolCall.Name != "search" {
			t.Fatalf("fragment tool call = %+v", fragment.ToolCall)
		}
	}
	var call *core.ToolCall
	for _, part := range response.Message.Parts {
		if part.ToolCall != nil {
			call = part.ToolCall
		}
	}
	if call == nil || string(call.Arguments) != `{"query":"laptop"}` {
		t.Fatalf("assembled tool call = %+v", call)
	}
}

func TestStreamRejectsTruncatedFinishReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"content\":\"partial\"},\"finish_reason\":\"length\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := newClient("test-key", server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Stream(context.Background(), llm.Request{
		Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "length") {
		t.Fatalf("truncated stream error = %v, want finish_reason length surfaced", err)
	}
}

func TestStreamReturnsSpentUsageWithFailure(t *testing.T) {
	tests := []struct {
		name  string
		tail  []string
		match string
	}{
		{
			name:  "truncated finish reason",
			tail:  []string{`data: {"choices":[{"delta":{"content":"partial"},"finish_reason":"length"}]}`, "data: [DONE]"},
			match: "finish_reason=length",
		},
		{
			name:  "stream error after usage",
			tail:  []string{`data: {"choices":[{"delta":{"content":"partial"}}]}`, `data: {"error":{"message":"upstream crashed"}}`},
			match: "upstream crashed",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"think\"}}]}\n\n")
				_, _ = fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":8,\"prompt_tokens_details\":{\"cached_tokens\":3},\"completion_tokens_details\":{\"reasoning_tokens\":5}}}\n\n")
				for _, line := range test.tail {
					_, _ = fmt.Fprintf(w, "%s\n\n", line)
				}
			}))
			defer server.Close()
			client, err := newClient("test-key", server.URL+"/v1", server.Client())
			if err != nil {
				t.Fatal(err)
			}
			response, err := client.Stream(context.Background(), llm.Request{
				Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
				Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}},
			}, func(llm.StreamEvent) error { return nil })
			if err == nil || !strings.Contains(err.Error(), test.match) {
				t.Fatalf("stream error = %v, want %q", err, test.match)
			}
			want := core.Usage{InputTokens: 12, OutputTokens: 8, ReasoningTokens: 5, CacheReadTokens: 3}
			if response.Usage != want {
				t.Fatalf("usage with error = %+v, want spent %+v", response.Usage, want)
			}
			if response.ProviderRequestID != "req-1" {
				t.Fatalf("provider request id = %q, want req-1", response.ProviderRequestID)
			}
		})
	}
}

func TestDataPartIncludedInWireRequest(t *testing.T) {
	var captured chatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		_, _ = fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := newClient("test-key", server.URL+"/v1", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"answers":[{"question_id":"q1","values":["red"]}]}`
	_, err = client.Stream(context.Background(), llm.Request{
		Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "data", Data: json.RawMessage(payload)}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if len(captured.Messages) != 1 || !strings.Contains(fmt.Sprint(captured.Messages[0].Content), "question_id") {
		t.Fatalf("data part dropped from wire request: %+v", captured.Messages)
	}
}

func TestAPIErrorIncludesStatusAndMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		http.Error(w, `{"error":{"message":"rate limit exceeded"}}`, http.StatusTooManyRequests)
	}))
	defer server.Close()
	client, err := newClient("test-key", server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Stream(context.Background(), llm.Request{
		Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "hello"}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "429") || !strings.Contains(err.Error(), "rate limit exceeded") {
		t.Fatalf("error = %v", err)
	}
}

func TestStreamHonorsContextCancellation(t *testing.T) {
	started := make(chan struct{})
	stop := make(chan struct{})
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		close(started)
		<-stop
	}))
	defer server.Close()
	client, err := newClient("test-key", server.URL, server.Client())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan error, 1)
	go func() {
		_, err := client.Stream(ctx, llm.Request{
			Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
			Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "hello"}}}},
		}, func(llm.StreamEvent) error { return nil })
		result <- err
	}()
	<-started
	cancel()
	select {
	case err := <-result:
		if err == nil {
			t.Fatal("cancelled request returned without an error")
		}
	case <-time.After(time.Second):
		close(stop)
		t.Fatal("request did not stop after cancellation")
	}
	close(stop)
}

// TestAPIErrorCarriesTheStatedWait: ожидание из заголовка и тела ответа доходит
// до роутера через ошибку клиента, заголовок важнее тела.
func TestAPIErrorCarriesTheStatedWait(t *testing.T) {
	tests := map[string]struct {
		header string
		body   string
		want   time.Duration
	}{
		"header wins over body": {header: "90", body: `{"error":{"retry_after":30}}`, want: 90 * time.Second},
		"body only":             {body: `{"error":{"retry_after":30}}`, want: 30 * time.Second},
		"nothing stated":        {body: `{"error":{"message":"rate limit exceeded"}}`},
		"unreadable header":     {header: "soon", want: 0},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if test.header != "" {
					w.Header().Set("Retry-After", test.header)
				}
				http.Error(w, test.body, http.StatusTooManyRequests)
			}))
			defer server.Close()
			client, err := newClient("test-key", server.URL, server.Client())
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Stream(context.Background(), llm.Request{
				Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
				Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "hello"}}}},
			}, func(llm.StreamEvent) error { return nil })
			if err == nil {
				t.Fatal("call must fail")
			}
			wait, reported := statedWait(err)
			if wait != test.want || reported != (test.want > 0) {
				t.Fatalf("stated wait = %v reported = %v, want %v", wait, reported, test.want)
			}
		})
	}
}

// statedWait ожидание, которое ошибка клиента назвала роутеру.
func statedWait(err error) (time.Duration, bool) {
	var reported interface{ ProviderWait() time.Duration }
	if !errors.As(err, &reported) {
		return 0, false
	}
	return reported.ProviderWait(), true
}

// Системный промпт уходит первым системным сообщением, история остаётся как есть.
func TestSystemPromptOpensChatMessages(t *testing.T) {
	body, err := makeRequest(llm.Request{
		Model:        "nvidia/nemotron-3.5-lightning-30b-a3b",
		SystemPrompt: "PERSONA",
		Messages: []core.Message{
			{Role: core.RoleSystem, Parts: []core.Part{{Kind: "text", Text: "legacy system"}}},
			{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got chatRequest
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if len(got.Messages) != 3 || got.Messages[0].Role != "system" || got.Messages[0].Content != "PERSONA" {
		t.Fatalf("messages = %+v, want the prompt as the first system message", got.Messages)
	}
	if got.Messages[1].Role != "system" || got.Messages[1].Content != "legacy system" || got.Messages[2].Role != "user" {
		t.Fatalf("history was rewritten around the prompt: %+v", got.Messages)
	}

	empty, err := makeRequest(llm.Request{
		Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var bare chatRequest
	if err := json.Unmarshal(empty, &bare); err != nil {
		t.Fatal(err)
	}
	if len(bare.Messages) != 1 || bare.Messages[0].Role != "user" {
		t.Fatalf("empty prompt added a message: %+v", bare.Messages)
	}
}
