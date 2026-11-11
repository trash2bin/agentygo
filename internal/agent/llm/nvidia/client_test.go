package nvidia

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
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
		fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"reasoning_content\":\"check\"}}]}\n\n")
		writeChunk := func(chunk streamChunk) {
			data, err := json.Marshal(chunk)
			if err != nil {
				t.Errorf("marshal chunk: %v", err)
			}
			fmt.Fprintf(w, "data: %s\n\n", data)
		}
		writeChunk(streamChunk{ID: "req-1", Choices: []streamChoice{{Delta: streamDelta{Content: "hello", ToolCalls: []toolCallDelta{{Index: 0, ID: "call-1", Function: chatFunctionCall{Name: "search", Arguments: `{"q":"`}}}}}}})
		writeChunk(streamChunk{Choices: []streamChoice{{Delta: streamDelta{ToolCalls: []toolCallDelta{{Index: 0, Function: chatFunctionCall{Arguments: `x"}`}}}}}}})
		fmt.Fprint(w, "data: {\"choices\":[],\"usage\":{\"prompt_tokens\":12,\"completion_tokens\":8,\"prompt_tokens_details\":{\"cached_tokens\":3},\"completion_tokens_details\":{\"reasoning_tokens\":5}}}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := newClient("test-key", server.URL+"/v1", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	var events []llm.StreamEvent
	response, err := client.Stream(context.Background(), llm.Request{
		Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
		Thinking: core.ThinkingLow,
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
	if len(events) != 2 || events[0].Kind != core.EventThinking || events[0].Text != "check" || events[1].Kind != core.EventText || events[1].Text != "hello" {
		t.Fatalf("events = %+v", events)
	}
	if len(response.Message.Parts) != 2 || response.Message.Parts[0].Text != "hello" {
		t.Fatalf("message = %+v", response.Message)
	}
	call := response.Message.Parts[1].ToolCall
	if call == nil || call.ID != "call-1" || call.Name != "search" || string(call.Arguments) != `{"q":"x"}` {
		t.Fatalf("tool call = %+v", call)
	}
}

func TestMakeRequestMapsToolsHistoryAndReasoning(t *testing.T) {
	callLimit := 2
	request := llm.Request{
		Model: "nvidia/nemotron-3.5-lightning-30b-a3b", Thinking: core.ThinkingHigh,
		Messages: []core.Message{
			{Role: core.RoleSystem, Parts: []core.Part{{Text: "system"}}},
			{Role: core.RoleAssistant, Parts: []core.Part{{ToolCall: &core.ToolCall{ID: "c1", Name: "lookup", Arguments: json.RawMessage(`{"id":1}`)}}}},
			{Role: core.RoleTool, Parts: []core.Part{{ToolResult: &core.ToolResult{CallID: "c1", Name: "lookup", Output: json.RawMessage(`{"ok":true}`)}}}},
		},
		Tools: []core.ToolDef{{Name: "lookup", Description: "find a record", InputSchema: json.RawMessage(`{"type":"object"}`), CallLimit: &callLimit}},
	}
	body, err := makeRequest(request)
	if err != nil {
		t.Fatal(err)
	}
	var got chatRequest
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.ReasoningBudget == nil || *got.ReasoningBudget != 8192 || got.ReasoningEffort != "" {
		t.Fatalf("reasoning settings = %+v", got)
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

func TestSuperVLUsesReasoningEffort(t *testing.T) {
	body, err := makeRequest(llm.Request{
		Model: "nvidia/nemotron-3.5-super-vl-120b-a12b", Thinking: core.ThinkingMedium,
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "hello"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var got chatRequest
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	if got.ReasoningEffort != "low" || got.ReasoningBudget != nil {
		t.Fatalf("reasoning settings = %+v", got)
	}
}

func TestMaxTokensCoversReasoningBudget(t *testing.T) {
	var captured chatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
	}))
	defer server.Close()
	client, err := newClient("test-key", server.URL+"/v1", server.Client())
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Stream(context.Background(), llm.Request{
		Model:    "nvidia/nemotron-3.5-lightning-30b-a3b",
		Thinking: core.ThinkingHigh,
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	if captured.ReasoningBudget == nil || *captured.ReasoningBudget != 8192 {
		t.Fatalf("reasoning budget = %+v", captured.ReasoningBudget)
	}
	if captured.MaxTokens < *captured.ReasoningBudget+2048 {
		t.Fatalf("max_tokens %d cannot fit reasoning budget %d plus completion", captured.MaxTokens, *captured.ReasoningBudget)
	}
}

func TestStreamRejectsTruncatedFinishReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"content\":\"partial\"},\"finish_reason\":\"length\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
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

func TestDataPartIncludedInWireRequest(t *testing.T) {
	var captured chatRequest
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
			t.Errorf("decode request: %v", err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		fmt.Fprint(w, "data: {\"id\":\"req-1\",\"choices\":[{\"delta\":{\"content\":\"ok\"},\"finish_reason\":\"stop\"}]}\n\n")
		fmt.Fprint(w, "data: [DONE]\n\n")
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
