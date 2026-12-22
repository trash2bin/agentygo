package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
)

const completedStream = "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1,\"status\":\"completed\",\"model\":\"gpt-6-luna\",\"output\":[],\"usage\":{\"input_tokens\":1,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens\":1,\"output_tokens_details\":{\"reasoning_tokens\":0}}}}\n\n"

const reasoningRegistry = `{
	"models": {
		"effort-model": {"id":"effort-model","provider":"openai","capabilities":{"streaming":true,"thinking_levels":["low","medium"],"thinking":{"effort":{"low":"low","medium":"medium"}}},"pricing":{}},
		"plain-model": {"id":"plain-model","provider":"openai","capabilities":{"streaming":true},"pricing":{}}
	},
	"providers": {"openai": {"name":"openai","retries":1,"timeout_ms":5000}},
	"pools": {"paid": ["openai"]}
}`

func TestReasoningEffortResolvedFromRegistry(t *testing.T) {
	tests := []struct {
		name   string
		model  string
		level  core.ThinkingLevel
		effort string
		misses int
	}{
		{name: "declared effort", model: "effort-model", level: core.ThinkingMedium, effort: "medium"},
		{name: "minimal is not downgraded", model: "effort-model", level: core.ThinkingMinimal, misses: 1},
		{name: "model without thinking", model: "plain-model", level: core.ThinkingHigh, misses: 1},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			var captured map[string]any
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if err := json.NewDecoder(r.Body).Decode(&captured); err != nil {
					t.Error(err)
				}
				w.Header().Set("Content-Type", "text/event-stream")
				_, _ = fmt.Fprint(w, completedStream)
			}))
			defer server.Close()
			sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
			client, err := New(&sdkClient)
			if err != nil {
				t.Fatal(err)
			}
			registry, err := llm.DecodeRegistry(strings.NewReader(reasoningRegistry))
			if err != nil {
				t.Fatal(err)
			}
			metrics := meter.NewMemory()
			router, err := llm.NewRouter(registry, map[string]llm.Client{"openai": client}, store.NewMemory(core.Budget{}), metrics, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, err = router.Stream(context.Background(), llm.Request{
				Model:    test.model,
				Pool:     "paid",
				Thinking: test.level,
				Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}},
			}, func(llm.StreamEvent) error { return nil })
			if err != nil {
				t.Fatal(err)
			}
			if got := metrics.Value("llm_thinking_incompatible"); got != float64(test.misses) {
				t.Fatalf("llm_thinking_incompatible = %v, want %d", got, test.misses)
			}
			reasoning, ok := captured["reasoning"].(map[string]any)
			if test.effort == "" {
				if ok {
					t.Fatalf("reasoning sent without a declared level: %+v", reasoning)
				}
				return
			}
			if !ok || reasoning["effort"] != test.effort {
				t.Fatalf("reasoning = %+v, want effort %q", captured["reasoning"], test.effort)
			}
		})
	}
}

func TestResponsesStreamingTranslatesTextAndUsage(t *testing.T) {
	var gotRequest map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodPost || r.URL.Path != "/v1/responses" {
			t.Errorf("request %s %s", r.Method, r.URL.Path)
		}
		if err := json.NewDecoder(r.Body).Decode(&gotRequest); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Hello\",\"sequence_number\":1,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0,\"logprobs\":[]}\n\n")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":2,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1,\"status\":\"completed\",\"model\":\"gpt-6-luna\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"status\":\"completed\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Hello\",\"annotations\":[]}]}],\"usage\":{\"input_tokens\":100,\"input_tokens_details\":{\"cached_tokens\":20,\"cache_write_tokens\":0,\"cache_write_tokens_details\":{}},\"output_tokens\":10,\"output_tokens_details\":{\"reasoning_tokens\":4},\"total_tokens\":110}}}\n\n")
	}))
	defer server.Close()
	sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
	client, err := New(&sdkClient)
	if err != nil {
		t.Fatal(err)
	}
	var chunks []llm.StreamEvent
	response, err := client.Stream(context.Background(), llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
		Final:    true,
	}, func(event llm.StreamEvent) error {
		chunks = append(chunks, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(chunks) != 1 || chunks[0].Kind != core.EventText || chunks[0].Text != "Hello" {
		t.Fatalf("stream chunks = %+v", chunks)
	}
	if response.ProviderRequestID != "resp_1" || response.Usage.CacheReadTokens != 20 || response.Usage.ReasoningTokens != 4 {
		t.Fatalf("response = %+v", response)
	}
	if gotRequest["tool_choice"] != "none" || gotRequest["store"] != false {
		t.Fatalf("request did not disable tools/storage: %+v", gotRequest)
	}
	input := gotRequest["input"].([]any)
	if input[0].(map[string]any)["type"] != "message" {
		t.Fatalf("input message type missing: %+v", input[0])
	}
	if gotRequest["tools"] == nil || len(gotRequest["tools"].([]any)) != 0 {
		t.Fatalf("final request tools = %#v", gotRequest["tools"])
	}
	if _, ok := gotRequest["reasoning"]; ok {
		t.Fatalf("reasoning sent without a resolved effort: %+v", gotRequest)
	}
}

func TestResponsesStreamsReasoningAsThinking(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.reasoning_text.delta\ndata: {\"type\":\"response.reasoning_text.delta\",\"delta\":\"We need\",\"sequence_number\":1,\"item_id\":\"rs_1\",\"output_index\":0,\"content_index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: response.reasoning_summary_text.delta\ndata: {\"type\":\"response.reasoning_summary_text.delta\",\"delta\":\" to check\",\"sequence_number\":2,\"item_id\":\"rs_1\",\"output_index\":0,\"summary_index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"pong\",\"sequence_number\":3,\"item_id\":\"msg_1\",\"output_index\":1,\"content_index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":4,\"response\":{\"id\":\"resp_4\",\"object\":\"response\",\"created_at\":1,\"status\":\"completed\",\"model\":\"gpt-6-luna\",\"output\":[],\"usage\":{\"input_tokens\":10,\"output_tokens\":5}}}\n\n")
	}))
	defer server.Close()
	sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
	client, err := New(&sdkClient)
	if err != nil {
		t.Fatal(err)
	}
	var chunks []llm.StreamEvent
	if _, err := client.Stream(context.Background(), llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "ping"}}}},
	}, func(event llm.StreamEvent) error {
		chunks = append(chunks, event)
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []llm.StreamEvent{
		{Kind: core.EventThinking, Text: "We need"},
		{Kind: core.EventThinking, Text: " to check"},
		{Kind: core.EventText, Text: "pong"},
	}
	if !reflect.DeepEqual(chunks, want) {
		t.Fatalf("stream chunks = %+v, want %+v", chunks, want)
	}
}

func TestResponsesStreamsFunctionCallArgumentDeltas(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.output_item.added\ndata: {\"type\":\"response.output_item.added\",\"output_index\":0,\"sequence_number\":1,\"item\":{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"in_progress\",\"call_id\":\"call_1\",\"name\":\"search\",\"arguments\":\"\"}}\n\n")
		_, _ = fmt.Fprint(w, "event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":0,\"sequence_number\":2,\"delta\":\"{\\\"query\\\":\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.function_call_arguments.delta\ndata: {\"type\":\"response.function_call_arguments.delta\",\"item_id\":\"fc_1\",\"output_index\":0,\"sequence_number\":3,\"delta\":\"\\\"laptop\\\"}\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.function_call_arguments.done\ndata: {\"type\":\"response.function_call_arguments.done\",\"item_id\":\"fc_1\",\"output_index\":0,\"sequence_number\":4,\"arguments\":\"{\\\"query\\\":\\\"laptop\\\"}\"}\n\n")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":5,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1,\"status\":\"completed\",\"model\":\"gpt-6-luna\",\"output\":[{\"id\":\"fc_1\",\"type\":\"function_call\",\"status\":\"completed\",\"call_id\":\"call_1\",\"name\":\"search\",\"arguments\":\"{\\\"query\\\":\\\"laptop\\\"}\"}],\"usage\":{\"input_tokens\":10,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens\":5,\"output_tokens_details\":{\"reasoning_tokens\":2},\"total_tokens\":15}}}\n\n")
	}))
	defer server.Close()
	sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
	client, err := New(&sdkClient)
	if err != nil {
		t.Fatal(err)
	}
	var events []llm.StreamEvent
	response, err := client.Stream(context.Background(), llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}}},
		Tools:    []core.ToolDef{{Name: "search", InputSchema: json.RawMessage(`{"type":"object"}`)}},
	}, func(event llm.StreamEvent) error {
		events = append(events, event)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	var argEvents []llm.StreamEvent
	for _, event := range events {
		if event.Kind == core.EventStatus {
			t.Fatalf("adapter emitted a status event: %+v", event)
		}
		if event.Kind == core.EventToolArgsDelta {
			argEvents = append(argEvents, event)
		}
	}
	if len(argEvents) != 2 || argEvents[0].Text != `{"query":` || argEvents[1].Text != `"laptop"}` {
		t.Fatalf("argument fragment events = %+v, want two fragments", events)
	}
	for _, event := range argEvents {
		if event.ToolCall == nil || event.ToolCall.ID != "call_1" || event.ToolCall.Name != "search" {
			t.Fatalf("fragment tool call = %+v", event.ToolCall)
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

func TestResponsesIncompleteReturnsErrorWithReason(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Partial answer\",\"sequence_number\":1,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: response.incomplete\ndata: {\"type\":\"response.incomplete\",\"sequence_number\":2,\"response\":{\"id\":\"resp_2\",\"object\":\"response\",\"created_at\":1,\"status\":\"incomplete\",\"incomplete_details\":{\"reason\":\"max_output_tokens\"},\"model\":\"gpt-6-luna\",\"output\":[{\"id\":\"msg_1\",\"type\":\"message\",\"status\":\"incomplete\",\"role\":\"assistant\",\"content\":[{\"type\":\"output_text\",\"text\":\"Partial answer\",\"annotations\":[]}]}],\"usage\":{\"input_tokens\":10,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens\":5,\"output_tokens_details\":{\"reasoning_tokens\":0},\"total_tokens\":15}}}\n\n")
	}))
	defer server.Close()
	sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
	client, err := New(&sdkClient)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Stream(context.Background(), llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "max_output_tokens") {
		t.Fatalf("incomplete response error = %v, want reason surfaced", err)
	}
	if len(response.Message.Parts) != 0 {
		t.Fatalf("incomplete response returned success with parts: %+v", response.Message)
	}
	if response.Usage.InputTokens != 10 || response.Usage.OutputTokens != 5 {
		t.Fatalf("incomplete response usage = %+v, want the tokens the provider charged", response.Usage)
	}
}

func TestResponsesFailedEventReturnsSpentUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Partial\",\"sequence_number\":1,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: response.failed\ndata: {\"type\":\"response.failed\",\"sequence_number\":2,\"response\":{\"id\":\"resp_3\",\"object\":\"response\",\"created_at\":1,\"status\":\"failed\",\"error\":{\"code\":\"server_error\",\"message\":\"model crashed\"},\"model\":\"gpt-6-luna\",\"output\":[],\"usage\":{\"input_tokens\":30,\"input_tokens_details\":{\"cached_tokens\":4},\"output_tokens\":12,\"output_tokens_details\":{\"reasoning_tokens\":2}}}}\n\n")
	}))
	defer server.Close()
	sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
	client, err := New(&sdkClient)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Stream(context.Background(), llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "model crashed") {
		t.Fatalf("failed response error = %v, want the provider message", err)
	}
	want := core.Usage{InputTokens: 30, OutputTokens: 12, ReasoningTokens: 2, CacheReadTokens: 4}
	if response.Usage != want {
		t.Fatalf("usage with failure = %+v, want spent %+v", response.Usage, want)
	}
	if response.ProviderRequestID != "resp_3" {
		t.Fatalf("provider request id on failure = %q, want resp_3", response.ProviderRequestID)
	}
}

func TestResponsesStreamErrorBeforeTerminalEventHasNoUsage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.output_text.delta\ndata: {\"type\":\"response.output_text.delta\",\"delta\":\"Partial\",\"sequence_number\":1,\"item_id\":\"msg_1\",\"output_index\":0,\"content_index\":0}\n\n")
		_, _ = fmt.Fprint(w, "event: error\ndata: {\"type\":\"error\",\"code\":\"server_error\",\"message\":\"upstream failed\",\"param\":null,\"sequence_number\":2}\n\n")
	}))
	defer server.Close()
	sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
	client, err := New(&sdkClient)
	if err != nil {
		t.Fatal(err)
	}
	response, err := client.Stream(context.Background(), llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "upstream failed") {
		t.Fatalf("stream error = %v, want the provider message", err)
	}
	if response.Usage != (core.Usage{}) {
		t.Fatalf("usage before the terminal event = %+v, want zeroes", response.Usage)
	}
}

func TestDataPartIncludedInRequestInput(t *testing.T) {
	var gotRequest map[string]any
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := json.NewDecoder(r.Body).Decode(&gotRequest); err != nil {
			t.Error(err)
		}
		w.Header().Set("Content-Type", "text/event-stream")
		_, _ = fmt.Fprint(w, "event: response.completed\ndata: {\"type\":\"response.completed\",\"sequence_number\":1,\"response\":{\"id\":\"resp_1\",\"object\":\"response\",\"created_at\":1,\"status\":\"completed\",\"model\":\"gpt-6-luna\",\"output\":[],\"usage\":{\"input_tokens\":1,\"input_tokens_details\":{\"cached_tokens\":0},\"output_tokens\":0,\"output_tokens_details\":{\"reasoning_tokens\":0}}}}\n\n")
	}))
	defer server.Close()
	sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
	client, err := New(&sdkClient)
	if err != nil {
		t.Fatal(err)
	}
	payload := `{"answers":[{"question_id":"q1","values":["red"]}]}`
	_, err = client.Stream(context.Background(), llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "data", Data: json.RawMessage(payload)}}}},
		Final:    true,
	}, func(llm.StreamEvent) error { return nil })
	if err != nil {
		t.Fatal(err)
	}
	input, _ := gotRequest["input"].([]any)
	for _, raw := range input {
		item, _ := raw.(map[string]any)
		if fmt.Sprint(item["content"]) == payload {
			return
		}
	}
	t.Fatalf("data part dropped from wire request: %#v", input)
}

func TestResponsesAPIErrorIncludesProviderMessage(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = fmt.Fprint(w, `{"error":{"message":"unsupported parameter reasoning.effort","type":"invalid_request_error","param":"reasoning.effort","code":"unsupported_parameter"}}`)
	}))
	defer server.Close()
	sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"))
	client, err := New(&sdkClient)
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Stream(context.Background(), llm.Request{
		Model:    "xiaomi/mimo-v2.6-flash",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err == nil || !strings.Contains(err.Error(), "unsupported parameter reasoning.effort") {
		t.Fatalf("error = %v", err)
	}
}

func TestToolCallImmediatelyFollowedByOutputInInput(t *testing.T) {
	body, err := makeRequest(llm.Request{
		Model: "gpt-6-luna",
		Messages: []core.Message{
			{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
			{Role: core.RoleAssistant, Parts: []core.Part{{ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{"questions":[{"id":"q","kind":"text","title":"?"}]}`)}}}},
			{Role: core.RoleTool, Parts: []core.Part{{ToolResult: &core.ToolResult{CallID: "ask-1", Name: "ask_user", Output: json.RawMessage(`{"text":"computers"}`)}}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Input []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if len(wire.Input) != 3 {
		t.Fatalf("input items = %d, want 3: %+v", len(wire.Input), wire.Input)
	}
	call := wire.Input[1]
	output := wire.Input[2]
	if call["type"] != "function_call" || call["call_id"] != "ask-1" {
		t.Fatalf("call item = %+v", call)
	}
	if output["type"] != "function_call_output" || output["call_id"] != "ask-1" {
		t.Fatalf("output item = %+v", output)
	}
	if fmt.Sprint(output["output"]) != `{"text":"computers"}` {
		t.Fatalf("reply not carried by output: %+v", output)
	}
	for i, item := range wire.Input {
		if i == 2 {
			continue
		}
		if fmt.Sprint(item["content"]) == `{"text":"computers"}` {
			t.Fatalf("reply duplicated at input item %d: %+v", i, item)
		}
	}
}

// TestAPIErrorCarriesTheStatedWait: ожидание из ответа SDK — заголовок важнее
// поля в теле — доходит до роутера через ошибку клиента.
func TestAPIErrorCarriesTheStatedWait(t *testing.T) {
	tests := map[string]struct {
		header string
		body   string
		want   time.Duration
	}{
		"header wins over body": {header: "90", body: `{"error":{"message":"rate limit exceeded","code":"rate_limit","retry_after":30}}`, want: 90 * time.Second},
		"body only":             {body: `{"error":{"message":"rate limit exceeded","code":"rate_limit","retry_after":30}}`, want: 30 * time.Second},
		"nothing stated":        {body: `{"error":{"message":"rate limit exceeded","code":"rate_limit"}}`},
		"unreadable header":     {header: "soon"},
	}
	for name, test := range tests {
		t.Run(name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if test.header != "" {
					w.Header().Set("Retry-After", test.header)
				}
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusTooManyRequests)
				_, _ = fmt.Fprint(w, test.body)
			}))
			defer server.Close()
			sdkClient := sdk.NewClient(option.WithAPIKey("test-key"), option.WithBaseURL(server.URL+"/v1"), option.WithMaxRetries(0))
			client, err := New(&sdkClient)
			if err != nil {
				t.Fatal(err)
			}
			_, err = client.Stream(context.Background(), llm.Request{
				Model:    "gpt-6-luna",
				Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Text: "hello"}}}},
			}, func(llm.StreamEvent) error { return nil })
			if err == nil {
				t.Fatal("call must fail")
			}
			var reported interface{ ProviderWait() time.Duration }
			if !errors.As(err, &reported) {
				if test.want != 0 {
					t.Fatalf("error %v carries no stated wait, want %v", err, test.want)
				}
				return
			}
			if wait := reported.ProviderWait(); wait != test.want {
				t.Fatalf("stated wait = %v, want %v", wait, test.want)
			}
		})
	}
}

// Системный промпт уходит инструкцией запроса, а не сообщением истории.
func TestSystemPromptTravelsAsInstructions(t *testing.T) {
	body, err := makeRequest(llm.Request{
		Model:        "gpt-6-luna",
		SystemPrompt: "PERSONA",
		Messages: []core.Message{
			{Role: core.RoleSystem, Parts: []core.Part{{Kind: "text", Text: "legacy system"}}},
			{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}},
		},
	})
	if err != nil {
		t.Fatal(err)
	}
	var wire struct {
		Instructions string           `json:"instructions"`
		Input        []map[string]any `json:"input"`
	}
	if err := json.Unmarshal(body, &wire); err != nil {
		t.Fatal(err)
	}
	if wire.Instructions != "PERSONA" {
		t.Fatalf("instructions = %q, want %q", wire.Instructions, "PERSONA")
	}
	if len(wire.Input) != 2 || wire.Input[0]["role"] != "system" || wire.Input[0]["content"] != "legacy system" {
		t.Fatalf("legacy system message was not kept as history: %+v", wire.Input)
	}

	empty, err := makeRequest(llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
	})
	if err != nil {
		t.Fatal(err)
	}
	var bare map[string]any
	if err := json.Unmarshal(empty, &bare); err != nil {
		t.Fatal(err)
	}
	if _, ok := bare["instructions"]; ok {
		t.Fatalf("empty prompt was sent as instructions: %s", empty)
	}
}

func TestNewClientValidation(t *testing.T) {
	if _, err := NewClient("", "https://api.example.invalid/v1"); err == nil || !strings.Contains(err.Error(), "API key") {
		t.Fatalf("empty key error = %v", err)
	}
	if _, err := NewClient("key", "api.example.invalid/v1"); err == nil {
		t.Fatal("relative base URL accepted")
	}
	if _, err := NewClient("key", "://user:secret-marker@bad"); err == nil || strings.Contains(err.Error(), "secret-marker") {
		t.Fatalf("malformed base URL error = %v", err)
	}
	if _, err := NewClient("key", ""); err != nil {
		t.Fatalf("default base URL rejected: %v", err)
	}
}

func TestNewClientUsesBaseURLAndDisablesSDKRetries(t *testing.T) {
	var requests atomic.Int32
	var gotPath, gotAuth atomic.Value
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		requests.Add(1)
		gotPath.Store(r.URL.Path)
		gotAuth.Store(r.Header.Get("Authorization"))
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusTooManyRequests)
		_, _ = fmt.Fprint(w, `{"error":{"message":"rate limit","type":"rate_limit_error","code":"rate_limit"}}`)
	}))
	defer server.Close()
	client, err := NewClient("test-key", server.URL+"/v1")
	if err != nil {
		t.Fatal(err)
	}
	_, err = client.Stream(context.Background(), llm.Request{
		Model:    "gpt-6-luna",
		Messages: []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hello"}}}},
	}, func(llm.StreamEvent) error { return nil })
	if err == nil {
		t.Fatal("HTTP 429 accepted as success")
	}
	if got := requests.Load(); got != 1 {
		t.Fatalf("requests = %d, want 1: SDK retries must stay off", got)
	}
	if path, _ := gotPath.Load().(string); path != "/v1/responses" {
		t.Fatalf("request path = %q, want configured base URL", path)
	}
	if auth, _ := gotAuth.Load().(string); auth != "Bearer test-key" {
		t.Fatalf("authorization header = %q", auth)
	}
}
