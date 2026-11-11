package llm

import (
	"context"
	"errors"
	"sync"
)

type ScriptedClient struct {
	mu        sync.Mutex
	Responses []Response
	Events    [][]StreamEvent
	Requests  []Request
	position  int
}

func (c *ScriptedClient) Stream(ctx context.Context, request Request, emit func(StreamEvent) error) (Response, error) {
	if err := ctx.Err(); err != nil {
		return Response{}, err
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.position >= len(c.Responses) {
		return Response{}, errors.New("scripted LLM has no response remaining")
	}
	index := c.position
	c.position++
	c.Requests = append(c.Requests, request)
	events := []StreamEvent(nil)
	if index < len(c.Events) {
		events = append(events, c.Events[index]...)
	}
	response := c.Responses[index]
	for _, event := range events {
		if err := emit(event); err != nil {
			return Response{}, err
		}
		if err := ctx.Err(); err != nil {
			return Response{}, err
		}
	}
	return response, nil
}

var _ Client = (*ScriptedClient)(nil)
