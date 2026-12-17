// Набор тулов стенда: типизированный тул с лимитом вызовов, тул с доменной ошибкой
// и, по желанию, заведомо сломанный тул провайдера для проверки отказа старта.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/tools"
)

type wordCountInput struct {
	Text string `json:"text" jsonschema:"minLength=1"`
}

type wordCountOutput struct {
	Words int `json:"words"`
}

type divideInput struct {
	A int `json:"a"`
	B int `json:"b"`
}

type divideOutput struct {
	Result int `json:"result"`
}

func demoTools(cfg config, logger *slog.Logger) tools.ToolProvider {
	registry := tools.NewRegistry()
	err := tools.Register(registry, tools.Typed[wordCountInput, wordCountOutput]{
		Name:          "count_words",
		Description:   "Count words in the text.",
		TimeoutMillis: 5_000,
		CallLimit:     3,
		Handler: func(_ context.Context, _ string, in wordCountInput) (wordCountOutput, error) {
			return wordCountOutput{Words: len(strings.Fields(in.Text))}, nil
		},
	})
	if err != nil {
		logger.Error("register count_words", "error", err)
	}
	err = tools.Register(registry, tools.Typed[divideInput, divideOutput]{
		Name:          "divide",
		Description:   "Divide two integers. Fails when b is zero.",
		TimeoutMillis: 5_000,
		CallLimit:     5,
		Handler: func(_ context.Context, _ string, in divideInput) (divideOutput, error) {
			if in.B == 0 {
				return divideOutput{}, errors.New("division by zero")
			}
			return divideOutput{Result: in.A / in.B}, nil
		},
	})
	if err != nil {
		logger.Error("register divide", "error", err)
	}
	provider := tools.NewProvider(registry)
	if !cfg.invalidTool {
		return provider
	}
	return brokenToolProvider{inner: provider}
}

// brokenToolProvider добавляет к набору тул с битой схемой: старт сессии без
// SkipInvalidProviderTools отклоняется, с ним — тул пропускается с записью в лог.
type brokenToolProvider struct {
	inner tools.ToolProvider
}

func (p brokenToolProvider) Discover(ctx context.Context, sources []string) ([]core.ToolDef, error) {
	defs, err := p.inner.Discover(ctx, sources)
	if err != nil {
		return nil, err
	}
	return append(defs, core.ToolDef{
		Name:          "broken_tool",
		Description:   "A tool with a broken input schema.",
		InputSchema:   json.RawMessage(`{"type":"object",`),
		TimeoutMillis: 1_000,
	}), nil
}

func (p brokenToolProvider) Execute(ctx context.Context, name string, args json.RawMessage) (json.RawMessage, error) {
	if name == "broken_tool" {
		return nil, fmt.Errorf("broken_tool cannot execute")
	}
	return p.inner.Execute(ctx, name, args)
}
