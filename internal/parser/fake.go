package parser

import (
	"context"
	"encoding/json"

	"market-agent/internal/core"
)

type EmptyClient struct{}

func (EmptyClient) Discover(context.Context, []string) ([]core.ToolDef, error) {
	return nil, nil
}

func (EmptyClient) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

var _ Client = EmptyClient{}
