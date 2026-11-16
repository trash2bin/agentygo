package parser

import (
	"context"
	"encoding/json"
	"errors"

	"market-agent/internal/core"
)

type DemoClient struct{}

func (DemoClient) Discover(_ context.Context, _ []string) ([]core.ToolDef, error) {
	return []core.ToolDef{{
		Name:        "search_market",
		Description: "Search marketplace listings for a product query.",
		InputSchema: json.RawMessage(`{"type":"object","properties":{"query":{"type":"string","minLength":1}},` +
			`"required":["query"],"additionalProperties":false}`),
	}}, nil
}

func (DemoClient) Execute(_ context.Context, name string, arguments json.RawMessage) (json.RawMessage, error) {
	if name != "search_market" {
		return nil, ErrUnknownTool
	}
	var request struct {
		Query string `json:"query"`
	}
	if err := json.Unmarshal(arguments, &request); err != nil {
		return nil, err
	}
	return json.Marshal(map[string]any{
		"query": request.Query,
		"listings": []map[string]any{
			{"marketplace": "demo-market", "title": "Sample listing", "price": 42.0, "currency": "USD"},
		},
	})
}

var ErrUnknownTool = errors.New("unknown demo tool")

var _ Client = DemoClient{}
