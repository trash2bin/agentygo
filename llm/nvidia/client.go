package nvidia

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"slices"
	"strings"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

const defaultBaseURL = "https://integrate.api.nvidia.com/v1"

type Client struct {
	apiKey string
	url    string
	http   *http.Client
}

func New(apiKey, baseURL string) (*Client, error) {
	return newClient(apiKey, baseURL, http.DefaultClient)
}

func newClient(apiKey, baseURL string, httpClient *http.Client) (*Client, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("NVIDIA API key is required")
	}
	if httpClient == nil {
		return nil, errors.New("HTTP client is required")
	}
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = defaultBaseURL
	}
	if !strings.HasSuffix(baseURL, "/chat/completions") {
		baseURL += "/chat/completions"
	}
	return &Client{apiKey: apiKey, url: baseURL, http: httpClient}, nil
}

func (c *Client) Stream(ctx context.Context, request llm.Request, emit func(llm.StreamEvent) error) (llm.Response, error) {
	if emit == nil {
		return llm.Response{}, errors.New("stream callback is required")
	}
	body, err := makeRequest(request)
	if err != nil {
		return llm.Response{}, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, c.url, bytes.NewReader(body))
	if err != nil {
		return llm.Response{}, fmt.Errorf("create NVIDIA request: %w", err)
	}
	req.Header.Set("Authorization", "Bearer "+c.apiKey)
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "text/event-stream")
	resp, err := c.http.Do(req)
	if err != nil {
		return llm.Response{}, fmt.Errorf("NVIDIA request failed: %w", err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		message, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		callErr := fmt.Errorf("NVIDIA API error %d: %s", resp.StatusCode, strings.TrimSpace(string(message)))
		return llm.Response{}, llm.WithProviderWait(callErr, resp.Header.Get("Retry-After"), message)
	}
	return readStream(resp.Body, emit)
}

func makeRequest(request llm.Request) ([]byte, error) {
	messages := make([]chatMessage, 0, len(request.Messages)+1)
	if request.SystemPrompt != "" {
		messages = append(messages, chatMessage{Role: "system", Content: request.SystemPrompt})
	}
	for _, message := range request.Messages {
		var text strings.Builder
		toolCalls := make([]chatToolCall, 0)
		toolResults := make([]chatMessage, 0)
		for _, part := range message.Parts {
			if part.Text != "" {
				text.WriteString(part.Text)
			} else if len(part.Data) > 0 {
				text.WriteString(string(part.Data))
			}
			if part.ToolCall != nil {
				toolCalls = append(toolCalls, chatToolCall{
					ID:       part.ToolCall.ID,
					Type:     "function",
					Function: chatFunctionCall{Name: part.ToolCall.Name, Arguments: string(part.ToolCall.Arguments)},
				})
			}
			if part.ToolResult != nil {
				content := string(part.ToolResult.Output)
				if part.ToolResult.Error != "" {
					content = part.ToolResult.Error
				}
				toolResults = append(toolResults, chatMessage{
					Role: "tool", ToolCallID: part.ToolResult.CallID,
					Name: part.ToolResult.Name, Content: content,
				})
			}
		}
		if message.Role == core.RoleTool {
			messages = append(messages, toolResults...)
			continue
		}
		wireMessage := chatMessage{Role: string(message.Role)}
		if text.Len() > 0 {
			wireMessage.Content = text.String()
		}
		if len(toolCalls) > 0 {
			wireMessage.ToolCalls = toolCalls
		}
		messages = append(messages, wireMessage)
		messages = append(messages, toolResults...)
	}
	if len(messages) == 0 {
		return nil, errors.New("NVIDIA request must contain at least one message")
	}
	wire := chatRequest{
		Model: request.Model, Messages: messages, Stream: true, MaxTokens: maxTokens(request),
		StreamOptions: &streamOptions{IncludeUsage: true},
	}
	if !request.Final {
		for _, definition := range request.Tools {
			if len(definition.InputSchema) == 0 || !json.Valid(definition.InputSchema) {
				return nil, fmt.Errorf("tool %q has invalid input schema", definition.Name)
			}
			var schema any
			if err := json.Unmarshal(definition.InputSchema, &schema); err != nil {
				return nil, fmt.Errorf("decode schema for tool %q: %w", definition.Name, err)
			}
			wire.Tools = append(wire.Tools, chatTool{
				Type:     "function",
				Function: chatFunctionDefinition{Name: definition.Name, Description: definition.Description, Parameters: schema},
			})
		}
	} else {
		wire.ToolChoice = "none"
	}
	if request.ThinkingBudget > 0 {
		budget := request.ThinkingBudget
		wire.ReasoningBudget = &budget
	}
	wire.ReasoningEffort = request.ThinkingEffort
	return json.Marshal(wire)
}

// maxTokens leaves room for the declared reasoning budget plus completion content,
// otherwise the budget is spent against truncated tool-call JSON.
func maxTokens(request llm.Request) int {
	const (
		completionAllowance = 4096
		minimumMaxTokens    = 2048
	)
	if total := request.ThinkingBudget + completionAllowance; total > minimumMaxTokens {
		return total
	}
	return minimumMaxTokens
}

type chatRequest struct {
	Model           string         `json:"model"`
	Messages        []chatMessage  `json:"messages"`
	Stream          bool           `json:"stream"`
	MaxTokens       int            `json:"max_tokens"`
	StreamOptions   *streamOptions `json:"stream_options,omitempty"`
	Tools           []chatTool     `json:"tools,omitempty"`
	ToolChoice      string         `json:"tool_choice,omitempty"`
	ReasoningBudget *int           `json:"reasoning_budget,omitempty"`
	ReasoningEffort string         `json:"reasoning_effort,omitempty"`
}

type streamOptions struct {
	IncludeUsage bool `json:"include_usage"`
}

type chatMessage struct {
	Role       string         `json:"role"`
	Content    any            `json:"content,omitempty"`
	Name       string         `json:"name,omitempty"`
	ToolCallID string         `json:"tool_call_id,omitempty"`
	ToolCalls  []chatToolCall `json:"tool_calls,omitempty"`
}

type chatTool struct {
	Type     string                 `json:"type"`
	Function chatFunctionDefinition `json:"function"`
}

type chatFunctionDefinition struct {
	Name        string `json:"name"`
	Description string `json:"description,omitempty"`
	Parameters  any    `json:"parameters"`
}

type chatToolCall struct {
	ID       string           `json:"id,omitempty"`
	Type     string           `json:"type,omitempty"`
	Function chatFunctionCall `json:"function"`
}

type chatFunctionCall struct {
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
}

type streamChunk struct {
	ID      string         `json:"id"`
	Choices []streamChoice `json:"choices"`
	Usage   *streamUsage   `json:"usage"`
	Error   any            `json:"error"`
}

type streamChoice struct {
	Delta        streamDelta `json:"delta"`
	FinishReason string      `json:"finish_reason"`
}

type streamDelta struct {
	Content   string          `json:"content"`
	Reasoning string          `json:"reasoning_content"`
	ToolCalls []toolCallDelta `json:"tool_calls"`
}

type toolCallDelta struct {
	Index    int              `json:"index"`
	ID       string           `json:"id"`
	Function chatFunctionCall `json:"function"`
}

type streamUsage struct {
	PromptTokens     int64 `json:"prompt_tokens"`
	CompletionTokens int64 `json:"completion_tokens"`
	PromptDetails    struct {
		CachedTokens     int64 `json:"cached_tokens"`
		CacheWriteTokens int64 `json:"cache_write_tokens"`
	} `json:"prompt_tokens_details"`
	CompletionDetails struct {
		ReasoningTokens int64 `json:"reasoning_tokens"`
	} `json:"completion_tokens_details"`
}

func readStream(body io.Reader, emit func(llm.StreamEvent) error) (llm.Response, error) {
	scanner := bufio.NewScanner(body)
	scanner.Buffer(make([]byte, 4096), 4<<20)
	response := llm.Response{Message: core.Message{Role: core.RoleAssistant}}
	toolCalls := map[int]*core.ToolCall{}
	var toolIndexes []int
	seenChunk := false
	finishReason := ""
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		if !strings.HasPrefix(line, "data:") {
			continue
		}
		data := strings.TrimSpace(strings.TrimPrefix(line, "data:"))
		if data == "[DONE]" {
			break
		}
		var chunk streamChunk
		if err := json.Unmarshal([]byte(data), &chunk); err != nil {
			return streamFailure(response, fmt.Errorf("decode NVIDIA stream chunk: %w", err))
		}
		seenChunk = true
		if chunk.Error != nil {
			return streamFailure(response, fmt.Errorf("NVIDIA stream error: %s", errorMessage(chunk.Error)))
		}
		if chunk.ID != "" {
			response.ProviderRequestID = chunk.ID
		}
		if chunk.Usage != nil {
			response.Usage.InputTokens = chunk.Usage.PromptTokens
			response.Usage.OutputTokens = chunk.Usage.CompletionTokens
			response.Usage.ReasoningTokens = chunk.Usage.CompletionDetails.ReasoningTokens
			response.Usage.CacheReadTokens = chunk.Usage.PromptDetails.CachedTokens
			response.Usage.CacheWriteTokens = chunk.Usage.PromptDetails.CacheWriteTokens
		}
		if len(chunk.Choices) == 0 {
			continue
		}
		if reason := chunk.Choices[0].FinishReason; reason != "" {
			finishReason = reason
		}
		delta := chunk.Choices[0].Delta
		if delta.Reasoning != "" {
			if err := emit(llm.StreamEvent{Kind: core.EventThinking, Text: delta.Reasoning}); err != nil {
				return llm.Response{}, err
			}
		}
		if delta.Content != "" {
			response.Message.Parts = append(response.Message.Parts, core.Part{Kind: "text", Text: delta.Content})
			if err := emit(llm.StreamEvent{Kind: core.EventText, Text: delta.Content}); err != nil {
				return llm.Response{}, err
			}
		}
		for _, call := range delta.ToolCalls {
			current, ok := toolCalls[call.Index]
			if !ok {
				current = &core.ToolCall{}
				toolCalls[call.Index] = current
				toolIndexes = append(toolIndexes, call.Index)
			}
			if call.ID != "" {
				current.ID = call.ID
			}
			if call.Function.Name != "" {
				current.Name += call.Function.Name
			}
			if call.Function.Arguments != "" {
				current.Arguments = append(current.Arguments, call.Function.Arguments...)
				fragment := llm.StreamEvent{
					Kind:     core.EventToolArgsDelta,
					Text:     call.Function.Arguments,
					ToolCall: &core.ToolCall{ID: current.ID, Name: current.Name},
				}
				if err := emit(fragment); err != nil {
					return llm.Response{}, err
				}
			}
		}
	}
	if err := scanner.Err(); err != nil {
		return streamFailure(response, fmt.Errorf("read NVIDIA stream: %w", err))
	}
	if !seenChunk {
		return llm.Response{}, errors.New("NVIDIA stream ended without a response")
	}
	if finishReason != "" && finishReason != "stop" && finishReason != "tool_calls" {
		return streamFailure(response, fmt.Errorf("NVIDIA stream truncated: finish_reason=%s", finishReason))
	}
	slices.Sort(toolIndexes)
	for _, index := range toolIndexes {
		response.Message.Parts = append(response.Message.Parts, core.Part{Kind: "tool_call", ToolCall: toolCalls[index]})
	}
	return response, nil
}

// streamFailure отдаёт накопленный usage вместе с ошибкой: провайдер начислил
// токены по факту генерации, а не по факту успешного финала.
func streamFailure(response llm.Response, err error) (llm.Response, error) {
	return llm.Response{Usage: response.Usage, ProviderRequestID: response.ProviderRequestID}, err
}

func errorMessage(value any) string {
	if object, ok := value.(map[string]any); ok {
		if message, ok := object["message"].(string); ok {
			return message
		}
	}
	return fmt.Sprint(value)
}

var _ llm.Client = (*Client)(nil)
