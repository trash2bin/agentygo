package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"market-agent/internal/agent"
	"market-agent/internal/agent/llm"
	nvidiaadapter "market-agent/internal/agent/llm/nvidia"
	openaiadapter "market-agent/internal/agent/llm/openai"
	"market-agent/internal/cache"
	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/parser"
	"market-agent/internal/store"
	"market-agent/prompts"
)

type runtimeConfig struct {
	ExtraTurns         int     `json:"extra_turns"`
	MaxToolParallelism int     `json:"max_tool_parallelism"`
	ToolRatePerSecond  float64 `json:"tool_rate_per_second"`
	ToolRateBurst      int     `json:"tool_rate_burst"`
	ParserRetries      int     `json:"parser_retries"`
	ParserTimeoutMS    int     `json:"parser_timeout_ms"`
	ToolCacheTTLMS     int     `json:"tool_cache_ttl_ms"`
}

type cliSession struct {
	api    agent.Session
	paused atomic.Bool
}

type application struct {
	api          *agent.Service
	userID       string
	marketplaces []string
	outputMu     sync.Mutex
}

func main() {
	demo := os.Getenv("AGENT_DEMO") == "1"
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	app, err := wire(demo, logger)
	if err != nil {
		logger.Error("initialize agent", "error", err)
		os.Exit(1)
	}
	if err := app.run(os.Stdin, os.Stdout); err != nil && !errors.Is(err, context.Canceled) {
		logger.Error("CLI stopped", "error", err)
		os.Exit(1)
	}
}

func wire(demo bool, logger *slog.Logger) (*application, error) {
	registry, err := llm.LoadRegistry("configs/models.json")
	if err != nil {
		return nil, err
	}
	modelIDs := make([]string, 0, len(registry.Models))
	for id := range registry.Models {
		modelIDs = append(modelIDs, id)
	}
	sort.Strings(modelIDs)
	logger.Info("configured models", "models", modelIDs)
	budget, err := store.LoadDefaultBudget("configs/default-plan.json")
	if err != nil {
		return nil, err
	}
	guardData, err := os.ReadFile("configs/guard.json")
	if err != nil {
		return nil, err
	}
	var guardConfig agent.GuardConfig
	if err := json.Unmarshal(guardData, &guardConfig); err != nil {
		return nil, err
	}
	runtimeData, err := os.ReadFile("configs/agent.json")
	if err != nil {
		return nil, err
	}
	var runtime runtimeConfig
	if err := json.Unmarshal(runtimeData, &runtime); err != nil {
		return nil, err
	}
	metrics := meter.NewMemory()
	guard, err := agent.NewPatternGuard(guardConfig, logger, metrics)
	if err != nil {
		return nil, err
	}
	toolCache, err := cache.NewMemory(256)
	if err != nil {
		return nil, err
	}
	parserProvider, err := parser.NewCachedProviderWithRetry(parser.DemoClient{}, toolCache, time.Duration(runtime.ToolCacheTTLMS)*time.Millisecond, runtime.ParserRetries, time.Duration(runtime.ParserTimeoutMS)*time.Millisecond)
	if err != nil {
		return nil, err
	}
	memoryStore := store.NewMemory(budget)
	var modelClient llm.Client
	if demo {
		modelClient, err = llm.NewRouter(registry, map[string]llm.Client{"nvidia": demoLLM(), "polza": demoLLM()}, memoryStore, metrics, logger)
		if err != nil {
			return nil, err
		}
	} else {
		clients := make(map[string]llm.Client)
		nvidiaKey := strings.TrimSpace(os.Getenv("NVIDIA_API_KEY"))
		if nvidiaKey != "" {
			nvidiaBaseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("NVIDIA_BASE_URL")), "/")
			adapter, err := nvidiaadapter.New(nvidiaKey, nvidiaBaseURL)
			if err != nil {
				return nil, err
			}
			clients["nvidia"] = adapter
		}
		polzaKey := strings.TrimSpace(os.Getenv("POLZA_API_KEY"))
		if polzaKey != "" {
			baseURL := strings.TrimRight(strings.TrimSpace(os.Getenv("POLZA_BASE_URL")), "/")
			if baseURL == "" {
				baseURL = "https://polza.ai/api/v1"
			}
			sdkClient := sdk.NewClient(option.WithAPIKey(polzaKey), option.WithBaseURL(baseURL+"/"), option.WithMaxRetries(0))
			adapter, err := openaiadapter.New(&sdkClient)
			if err != nil {
				return nil, err
			}
			clients["polza"] = adapter
		}
		if nvidiaKey == "" {
			return nil, errors.New("NVIDIA_API_KEY is required for the default plan; set AGENT_DEMO=1 to run offline")
		}
		modelClient, err = llm.NewRouter(registry, clients, memoryStore, metrics, logger)
		if err != nil {
			return nil, err
		}
	}
	systemPrompt, err := prompts.System(prompts.SystemInput{})
	if err != nil {
		return nil, err
	}
	wrapUpPrompt, err := prompts.WrapUp(prompts.WrapUpInput{})
	if err != nil {
		return nil, err
	}
	service, err := agent.NewService(agent.Dependencies{
		LLM:          modelClient,
		ToolProvider: parserProvider,
		Sessions:     memoryStore,
		Plans:        memoryStore,
		SessionSink:  memoryStore,
		UsageSink:    memoryStore,
		Guard:        guard,
		Meter:        metrics,
		Logger:       logger,
		Loop:         agent.LoopConfig{ExtraTurns: runtime.ExtraTurns, MaxToolParallelism: runtime.MaxToolParallelism, ToolRatePerSecond: runtime.ToolRatePerSecond, ToolRateBurst: runtime.ToolRateBurst, SystemPrompt: systemPrompt, WrapUpPrompt: wrapUpPrompt},
	})
	if err != nil {
		return nil, err
	}
	if err := service.RegisterFront("cli", agent.FrontCapabilities{Streaming: true, NativeQuestionnaire: false}); err != nil {
		return nil, err
	}
	userID := os.Getenv("AGENT_USER_ID")
	if userID == "" {
		userID = "dev-cli"
	}
	return &application{api: service, userID: userID, marketplaces: envList("MARKETPLACES", []string{"demo-market"})}, nil
}

func (a *application) run(input io.Reader, output io.Writer) error {
	scanner := bufio.NewScanner(input)
	scanner.Buffer(make([]byte, 4096), 1<<20)
	var active *cliSession
	finished := make(chan string, 1)
	print := func(format string, args ...any) {
		a.outputMu.Lock()
		fmt.Fprintf(output, format, args...)
		a.outputMu.Unlock()
	}
	print("Market agent. Enter a request; use :stop, :quit.\n> ")
	for scanner.Scan() {
		line := strings.TrimSpace(scanner.Text())
		select {
		case id := <-finished:
			if active != nil && active.api.ID == id {
				active = nil
			}
		default:
		}
		if line == "" {
			print("> ")
			continue
		}
		if line == ":quit" {
			if active != nil {
				_ = a.api.Stop(context.Background(), active.api.ID)
			}
			return nil
		}
		if active != nil {
			switch {
			case line == ":stop":
				if err := a.api.Stop(context.Background(), active.api.ID); err != nil {
					print("Stop failed: %v\n", err)
				}
			case active.paused.Load():
				if err := a.api.Reply(context.Background(), active.api.ID, coreReply(line)); err != nil {
					print("Reply failed: %v\n", err)
				} else {
					active.paused.Store(false)
				}
			default:
				print("Session %s is still running; use :stop to cancel it.\n", active.api.ID)
			}
			print("> ")
			continue
		}
		session, err := a.api.Start(context.Background(), agent.StartRequest{FrontID: "cli", UserID: a.userID, Text: line, Marketplaces: a.marketplaces})
		if err != nil {
			print("Could not start session: %v\n> ", err)
			continue
		}
		active = &cliSession{api: session}
		print("Session %s started.\n", session.ID)
		go a.printEvents(active, output, finished)
		print("Type :stop to cancel.\n> ")
	}
	if active != nil {
		_ = a.api.Stop(context.Background(), active.api.ID)
	}
	return scanner.Err()
}

func (a *application) printEvents(session *cliSession, output io.Writer, finished chan<- string) {
	defer func() { finished <- session.api.ID }()
	for event := range session.api.Events {
		a.outputMu.Lock()
		switch event.Kind {
		case core.EventText:
			fmt.Fprint(output, event.Text)
		case core.EventThinking:
			fmt.Fprintf(output, "\n[thinking] %s\n", event.Text)
		case core.EventStatus, core.EventWarning, core.EventBudget:
			fmt.Fprintf(output, "\n[%s] %s\n", event.Kind, event.Text)
		case core.EventToolStarted:
			fmt.Fprintf(output, "\n[tool started] %s\n", event.ToolName)
		case core.EventToolFinished:
			fmt.Fprintf(output, "[tool finished] %s\n", event.ToolName)
		case core.EventInteraction:
			a.printInteraction(output, event.Interaction)
			session.paused.Store(true)
		case core.EventCompleted:
			fmt.Fprintf(output, "\n[completed] status=%s turns=%d cost=$%.6f tools=%d input_tokens=%d output_tokens=%d reasoning_tokens=%d cache_read_tokens=%d cache_write_tokens=%d\n", event.Result.Status, event.Result.Turns, event.Result.CostUSD, event.Result.ToolCalls, event.Result.InputTokens, event.Result.OutputTokens, event.Result.ReasoningTokens, event.Result.CacheReadTokens, event.Result.CacheWriteTokens)
		case core.EventFailed:
			fmt.Fprintf(output, "\n[failed] %s\n", event.Error)
		case core.EventCancelled:
			fmt.Fprintln(output, "\n[cancelled]")
		}
		a.outputMu.Unlock()
	}
}

func (a *application) printInteraction(output io.Writer, interaction *core.Interaction) {
	fmt.Fprintf(output, "\n%s\n", interaction.Title)
	for i, question := range interaction.Questions {
		fmt.Fprintf(output, "%d. %s\n", i+1, question.Title)
		for _, option := range question.Options {
			fmt.Fprintf(output, "  - %s: %s\n", option.ID, option.Label)
		}
	}
	fmt.Fprintln(output, "Type your reply and press Enter.")
}

func demoLLM() llm.Client {
	if os.Getenv("AGENT_DEMO_SCENARIO") == "no_tools" {
		const text = "Демо-ответ: запрос обработан без инструментов."
		return &llm.ScriptedClient{
			Responses: []llm.Response{{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: text}}}}},
			Events:    [][]llm.StreamEvent{{{Kind: core.EventText, Text: text}}},
		}
	}
	return &llm.ScriptedClient{
		Responses: []llm.Response{
			{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{"title":"Уточнение","questions":[{"id":"category","kind":"text","title":"Какой товар ищем?","required":true}]}`)}}}}},
			{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "tool_call", ToolCall: &core.ToolCall{ID: "search-1", Name: "search_market", Arguments: json.RawMessage(`{"query":"demo product"}`)}}}}},
			{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "В демо-каталоге найден пример объявления за 42 USD."}}}},
		},
		Events: [][]llm.StreamEvent{
			{},
			{},
			{{Kind: core.EventText, Text: "В демо-каталоге найден пример объявления за 42 USD."}},
		},
	}
}

func coreReply(text string) core.Reply { return core.Reply{Text: text} }

func envList(name string, fallback []string) []string {
	value := strings.TrimSpace(os.Getenv(name))
	if value == "" {
		return fallback
	}
	parts := strings.Split(value, ",")
	result := make([]string, 0, len(parts))
	for _, part := range parts {
		if part = strings.TrimSpace(part); part != "" {
			result = append(result, part)
		}
	}
	return result
}
