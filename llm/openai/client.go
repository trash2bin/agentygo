package openai

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"strings"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"
	"github.com/openai/openai-go/v3/responses"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

type Client struct {
	sdk *sdk.Client
}

func New(client *sdk.Client) (*Client, error) {
	if client == nil {
		return nil, errors.New("OpenAI SDK client is required")
	}
	return &Client{sdk: client}, nil
}

// NewClient builds the SDK client from the API key and base URL; retries stay with the router.
func NewClient(apiKey, baseURL string) (*Client, error) {
	apiKey = strings.TrimSpace(apiKey)
	if apiKey == "" {
		return nil, errors.New("OpenAI API key is required")
	}
	options := []option.RequestOption{option.WithAPIKey(apiKey), option.WithMaxRetries(0)}
	baseURL = strings.TrimSpace(baseURL)
	if baseURL != "" {
		parsed, err := url.Parse(baseURL)
		if err != nil || (parsed.Scheme != "http" && parsed.Scheme != "https") || parsed.Host == "" {
			return nil, errors.New("OpenAI base URL must be an absolute http(s) URL")
		}
		options = append(options, option.WithBaseURL(baseURL))
	}
	sdkClient := sdk.NewClient(options...)
	return New(&sdkClient)
}

func (c *Client) Stream(ctx context.Context, request llm.Request, emit func(llm.StreamEvent) error) (llm.Response, error) {
	body, err := makeRequest(request)
	if err != nil {
		return llm.Response{}, err
	}
	var params responses.ResponseNewParams
	if err := json.Unmarshal(body, &params); err != nil {
		return llm.Response{}, fmt.Errorf("decode OpenAI request: %w", err)
	}
	stream := c.sdk.Responses.NewStreaming(ctx, params)
	var completed, incomplete *responses.Response
	var usage core.Usage
	partial := core.Message{Role: core.RoleAssistant}
	calls := map[int64]*core.ToolCall{}
	var callOrder []int64
	for stream.Next() {
		event := stream.Current()
		switch event.Type {
		case "response.output_text.delta":
			delta := event.AsResponseOutputTextDelta()
			partial.Parts = append(partial.Parts, core.Part{Kind: "text", Text: delta.Delta})
			if err := emit(llm.StreamEvent{Kind: core.EventText, Text: delta.Delta}); err != nil {
				return llm.Response{}, err
			}
		case "response.reasoning_summary_text.delta":
			delta := event.AsResponseReasoningSummaryTextDelta()
			if err := emit(llm.StreamEvent{Kind: core.EventThinking, Text: delta.Delta}); err != nil {
				return llm.Response{}, err
			}
		case "response.reasoning_text.delta":
			delta := event.AsResponseReasoningTextDelta()
			if err := emit(llm.StreamEvent{Kind: core.EventThinking, Text: delta.Delta}); err != nil {
				return llm.Response{}, err
			}
		case "response.output_item.added":
			item := event.AsResponseOutputItemAdded()
			if item.Item.Type == "function_call" {
				call := item.Item.AsFunctionCall()
				calls[item.OutputIndex] = &core.ToolCall{ID: call.CallID, Name: call.Name}
				callOrder = append(callOrder, item.OutputIndex)
			}
		case "response.function_call_arguments.delta":
			delta := event.AsResponseFunctionCallArgumentsDelta()
			call := calls[delta.OutputIndex]
			if call == nil {
				call = &core.ToolCall{}
				calls[delta.OutputIndex] = call
				callOrder = append(callOrder, delta.OutputIndex)
			}
			call.Arguments = append(call.Arguments, delta.Delta...)
			if err := emit(llm.StreamEvent{
				Kind:     core.EventToolArgsDelta,
				Text:     delta.Delta,
				ToolCall: &core.ToolCall{ID: call.ID, Name: call.Name},
			}); err != nil {
				return llm.Response{}, err
			}
		case "response.function_call_arguments.done":
			done := event.AsResponseFunctionCallArgumentsDone()
			if call := calls[done.OutputIndex]; call != nil {
				call.Arguments = json.RawMessage(done.Arguments)
			}
		case "response.completed":
			response := event.AsResponseCompleted().Response
			completed = &response
			usage = usageFrom(response)
		case "response.incomplete":
			response := event.AsResponseIncomplete().Response
			incomplete = &response
			usage = usageFrom(response)
		case "response.failed":
			response := event.AsResponseFailed().Response
			usage = usageFrom(response)
			return llm.Response{Usage: usage, ProviderRequestID: response.ID}, fmt.Errorf("OpenAI response failed: %s", failureMessage(response))
		case "error":
			message := strings.TrimSpace(event.Message)
			if message == "" {
				message = strings.TrimSpace(event.Code)
			}
			return llm.Response{Usage: usage}, fmt.Errorf("OpenAI response failed: %s", message)
		}
	}
	if err := stream.Err(); err != nil {
		var apiErr *sdk.Error
		if errors.As(err, &apiErr) && apiErr.Message != "" {
			var callErr error
			if apiErr.Code != "" {
				callErr = fmt.Errorf("OpenAI API error %d (%s): %s", apiErr.StatusCode, apiErr.Code, apiErr.Message)
			} else {
				callErr = fmt.Errorf("OpenAI API error %d: %s", apiErr.StatusCode, apiErr.Message)
			}
			return llm.Response{Usage: usage}, llm.WithProviderWait(callErr, retryAfterHeader(apiErr), []byte(apiErr.RawJSON()))
		}
		return llm.Response{Usage: usage}, err
	}
	if completed != nil {
		return toResponse(*completed)
	}
	if incomplete != nil {
		reason := strings.TrimSpace(incomplete.IncompleteDetails.Reason)
		if reason == "" {
			reason = "unknown reason"
		}
		return llm.Response{Usage: usage}, fmt.Errorf("OpenAI response incomplete: %s", reason)
	}
	if len(partial.Parts) > 0 || len(callOrder) > 0 {
		for _, index := range callOrder {
			partial.Parts = append(partial.Parts, core.Part{Kind: "tool_call", ToolCall: calls[index]})
		}
		return llm.Response{Message: partial}, nil
	}
	return llm.Response{}, errors.New("OpenAI stream ended without a completed response")
}

func retryAfterHeader(apiErr *sdk.Error) string {
	if apiErr.Response == nil {
		return ""
	}
	return apiErr.Response.Header.Get("Retry-After")
}

func makeRequest(request llm.Request) ([]byte, error) {
	input := make([]any, 0, len(request.Messages))
	for _, message := range request.Messages {
		for _, part := range message.Parts {
			content := part.Text
			if content == "" && len(part.Data) > 0 {
				content = string(part.Data)
			}
			if content != "" {
				input = append(input, map[string]any{"type": "message", "role": string(message.Role), "content": content})
			}
			if part.ToolCall != nil {
				input = append(input, map[string]any{
					"type":      "function_call",
					"call_id":   part.ToolCall.ID,
					"name":      part.ToolCall.Name,
					"arguments": string(part.ToolCall.Arguments),
				})
			}
			if part.ToolResult != nil {
				output := string(part.ToolResult.Output)
				if part.ToolResult.Error != "" {
					output = part.ToolResult.Error
				}
				input = append(input, map[string]any{
					"type":    "function_call_output",
					"call_id": part.ToolResult.CallID,
					"output":  output,
				})
			}
		}
	}
	tools := make([]any, 0, len(request.Tools))
	if !request.Final {
		for _, definition := range request.Tools {
			if len(definition.InputSchema) == 0 || !json.Valid(definition.InputSchema) {
				return nil, fmt.Errorf("tool %q has invalid input schema", definition.Name)
			}
			var parameters any
			if err := json.Unmarshal(definition.InputSchema, &parameters); err != nil {
				return nil, fmt.Errorf("decode schema for tool %q: %w", definition.Name, err)
			}
			tools = append(tools, map[string]any{
				"type":        "function",
				"name":        definition.Name,
				"description": definition.Description,
				"parameters":  parameters,
				"strict":      false,
			})
		}
	}
	wire := map[string]any{
		"model": request.Model,
		"input": input,
		"tools": tools,
		"store": false,
	}
	if request.SystemPrompt != "" {
		wire["instructions"] = request.SystemPrompt
	}
	if request.Final {
		wire["tool_choice"] = "none"
	}
	if request.ThinkingEffort != "" {
		wire["reasoning"] = map[string]string{"effort": request.ThinkingEffort, "summary": "auto"}
	}
	return json.Marshal(wire)
}

func toResponse(response responses.Response) (llm.Response, error) {
	message := core.Message{Role: core.RoleAssistant}
	for _, output := range response.Output {
		switch output.Type {
		case "message":
			item := output.AsMessage()
			for _, content := range item.Content {
				if content.Type == "output_text" {
					message.Parts = append(message.Parts, core.Part{Kind: "text", Text: content.AsOutputText().Text})
				}
			}
		case "function_call":
			call := output.AsFunctionCall()
			message.Parts = append(message.Parts, core.Part{Kind: "tool_call", ToolCall: &core.ToolCall{
				ID:        call.CallID,
				Name:      call.Name,
				Arguments: json.RawMessage(call.Arguments),
			}})
		}
	}
	usage := usageFrom(response)
	return llm.Response{Message: message, Usage: usage, ProviderRequestID: response.ID}, nil
}

func usageFrom(response responses.Response) core.Usage {
	return core.Usage{
		InputTokens:      response.Usage.InputTokens,
		OutputTokens:     response.Usage.OutputTokens,
		ReasoningTokens:  response.Usage.OutputTokensDetails.ReasoningTokens,
		CacheReadTokens:  response.Usage.InputTokensDetails.CachedTokens,
		CacheWriteTokens: response.Usage.InputTokensDetails.CacheWriteTokens,
	}
}

func failureMessage(response responses.Response) string {
	for _, part := range []string{response.Error.Message, string(response.Error.Code)} {
		if message := strings.TrimSpace(part); message != "" {
			return message
		}
	}
	return "unknown reason"
}

var _ llm.Client = (*Client)(nil)
