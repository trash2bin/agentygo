package main

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"syscall"
	"time"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"market-agent/internal/agent"
	"market-agent/internal/agent/llm"
	nvidiaadapter "market-agent/internal/agent/llm/nvidia"
	openaiadapter "market-agent/internal/agent/llm/openai"
	"market-agent/internal/agent/prompts"
	"market-agent/internal/cache"
	"market-agent/internal/core"
	"market-agent/internal/meter"
	"market-agent/internal/parser"
	"market-agent/internal/store"
	"market-agent/internal/store/filestore"
)

type runtimeConfig struct {
	ExtraTurns         int     `json:"extra_turns"`
	MaxToolParallelism int     `json:"max_tool_parallelism"`
	ToolRatePerSecond  float64 `json:"tool_rate_per_second"`
	ToolRateBurst      int     `json:"tool_rate_burst"`
	MaxConcurrent      int     `json:"max_concurrent_sessions"`
	EventSendTimeoutMS int     `json:"event_send_timeout_ms"`
	ParkingTTLMS       int64   `json:"parking_ttl_ms"`
	ParserRetries      int     `json:"parser_retries"`
	ParserTimeoutMS    int     `json:"parser_timeout_ms"`
	ToolCacheTTLMS     int     `json:"tool_cache_ttl_ms"`
}

type cliSession struct {
	api    agent.Session
	paused atomic.Bool
}

// dataStore всё, что агент ждёт от хранилища: сессии, планы, диалоги и аудит
// обслуживает один store.
type dataStore interface {
	store.SessionStore
	store.PlanResolver
	store.ConversationStore
	store.UsageSink
	store.SessionSink
}

type application struct {
	api      *agent.Service
	data     dataStore
	userID   string
	sources  []string
	outputMu sync.Mutex
	active   atomic.Pointer[cliSession]
}

func main() {
	configDir := flag.String("config", "configs", "directory with agent configuration files")
	flag.Parse()
	demo := os.Getenv("AGENT_DEMO") == "1"
	logger := slog.New(slog.NewTextHandler(os.Stderr, nil))
	app, err := wire(demo, logger, *configDir)
	if err != nil {
		logger.Error("initialize agent", "error", err)
		os.Exit(1)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	runErr := make(chan error, 1)
	go func() { runErr <- app.run(os.Stdin, os.Stdout) }()
	select {
	case <-ctx.Done():
		logger.Info("signal received, stopping")
		app.shutdown()
		_ = os.Stdin.Close()
		select {
		case <-runErr:
		case <-time.After(3 * time.Second):
		}
	case err := <-runErr:
		if err != nil && !errors.Is(err, context.Canceled) {
			logger.Error("CLI stopped", "error", err)
			os.Exit(1)
		}
	}
}

func wire(demo bool, logger *slog.Logger, configDir string) (*application, error) {
	registry, err := llm.LoadRegistry(filepath.Join(configDir, "models.json"))
	if err != nil {
		return nil, err
	}
	modelIDs := make([]string, 0, len(registry.Models))
	for id := range registry.Models {
		modelIDs = append(modelIDs, id)
	}
	sort.Strings(modelIDs)
	logger.Info("configured models", "models", modelIDs)
	budget, err := store.LoadDefaultBudget(filepath.Join(configDir, "default-plan.json"))
	if err != nil {
		return nil, err
	}
	guardData, err := os.ReadFile(filepath.Join(configDir, "guard.json"))
	if err != nil {
		return nil, err
	}
	var guardConfig agent.GuardConfig
	if err := json.Unmarshal(guardData, &guardConfig); err != nil {
		return nil, err
	}
	runtimeData, err := os.ReadFile(filepath.Join(configDir, "agent.json"))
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
	parserProvider, err := parser.NewCachedProviderWithRetry(
		parser.DemoClient{},
		toolCache,
		time.Duration(runtime.ToolCacheTTLMS)*time.Millisecond,
		runtime.ParserRetries,
		time.Duration(runtime.ParserTimeoutMS)*time.Millisecond,
	)
	if err != nil {
		return nil, err
	}
	data, err := openStore(budget, logger)
	if err != nil {
		return nil, err
	}
	var modelClient llm.Client
	if demo {
		// демо сквозное: один скрипт на всех провайдеров и без rate limit,
		// фолбэк не переигрывает сценарий с начала и не упирается в лимит
		scripted := demoLLM()
		for name, provider := range registry.Providers {
			provider.RatePerSecond = 0
			registry.Providers[name] = provider
		}
		modelClient, err = llm.NewRouter(registry, map[string]llm.Client{"nvidia": scripted, "polza": scripted}, data, metrics, logger)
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
		modelClient, err = llm.NewRouter(registry, clients, data, metrics, logger)
		if err != nil {
			return nil, err
		}
	}
	wrapUpPrompt := prompts.WrapUp()
	service, err := agent.NewService(agent.Dependencies{
		LLM:           modelClient,
		ToolProvider:  parserProvider,
		Sessions:      data,
		Plans:         data,
		SessionSink:   data,
		UsageSink:     data,
		Conversations: data,
		Guard:         guard,
		Meter:         metrics,
		Logger:        logger,
		Loop: agent.LoopConfig{
			ExtraTurns:             runtime.ExtraTurns,
			MaxToolParallelism:     runtime.MaxToolParallelism,
			ToolRatePerSecond:      runtime.ToolRatePerSecond,
			ToolRateBurst:          runtime.ToolRateBurst,
			MaxConcurrentSessions:  runtime.MaxConcurrent,
			EventSendTimeoutMillis: runtime.EventSendTimeoutMS,
			ParkingTTLMillis:       runtime.ParkingTTLMS,
			WrapUpPrompt:           wrapUpPrompt,
		},
	})
	if err != nil {
		return nil, err
	}
	if err := service.RegisterFront("cli"); err != nil {
		return nil, err
	}
	userID := os.Getenv("AGENT_USER_ID")
	if userID == "" {
		userID = "dev-cli"
	}
	return &application{
		api:     service,
		data:    data,
		userID:  userID,
		sources: envList("AGENT_SOURCES", []string{"demo-market"}),
	}, nil
}

// openStore выбирает хранилище: каталог в AGENT_STORE_DIR включает файловое,
// поэтому сессии и диалоги переживают перезапуск процесса.
func openStore(budget core.Budget, logger *slog.Logger) (dataStore, error) {
	root := strings.TrimSpace(os.Getenv("AGENT_STORE_DIR"))
	if root == "" {
		return store.NewMemory(budget), nil
	}
	storage, err := filestore.Open(filestore.Config{Root: root, DefaultBudget: budget})
	if err != nil {
		return nil, fmt.Errorf("open file store: %w", err)
	}
	logger.Info("sessions are stored on disk", "root", root)
	return storage, nil
}

const maxLineBytes = 1 << 20

func (a *application) run(input io.Reader, output io.Writer) error {
	reader := bufio.NewReader(input)
	var active *cliSession
	setActive := func(session *cliSession) {
		active = session
		a.active.Store(session)
	}
	finished := make(chan string, 1)
	print := func(format string, args ...any) {
		a.outputMu.Lock()
		_, _ = fmt.Fprintf(output, format, args...)
		a.outputMu.Unlock()
	}
	print("Market agent. Enter a request; use :stop, :quit.\n> ")
	for {
		scanner := bufio.NewScanner(reader)
		scanner.Buffer(make([]byte, 4096), maxLineBytes)
		for scanner.Scan() {
			line := strings.TrimSpace(scanner.Text())
			select {
			case id := <-finished:
				if active != nil && active.api.ID == id {
					setActive(nil)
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
			session, err := a.api.Start(context.Background(), agent.StartRequest{
				FrontID: "cli",
				UserID:  a.userID,
				Text:    line,
				Sources: a.sources,
			})
			if err != nil {
				print("Could not start session: %v\n> ", err)
				continue
			}
			setActive(&cliSession{api: session})
			print("Session %s started.\n", session.ID)
			go a.printEvents(active, output, finished)
			print("Type :stop to cancel.\n> ")
		}
		if err := scanner.Err(); err != nil {
			if errors.Is(err, bufio.ErrTooLong) {
				print("Input line too long (limit %d bytes); line ignored.\n> ", maxLineBytes)
				if err := discardRestOfLine(reader); err != nil {
					return err
				}
				continue
			}
			if active != nil {
				_ = a.api.Stop(context.Background(), active.api.ID)
			}
			return err
		}
		if active != nil {
			_ = a.api.Stop(context.Background(), active.api.ID)
		}
		return nil
	}
}

// shutdown best-effort stops the active session on signal; Stop only cancels
// the session context, so a short timeout bounds the wait.
func (a *application) shutdown() {
	session := a.active.Load()
	if session == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	_ = a.api.Stop(ctx, session.api.ID)
}

// discardRestOfLine drops the remainder of an oversized line so reading can
// resume at the next line; EOF ends input gracefully.
func discardRestOfLine(r *bufio.Reader) error {
	for {
		b, err := r.ReadByte()
		if err != nil {
			if errors.Is(err, io.EOF) {
				return nil
			}
			return err
		}
		if b == '\n' {
			return nil
		}
	}
}

// completedFormat формат итоговой строки турна: разложен рядом с константами, потому что целиком не влезает в строку.
const completedFormat = "\n[completed] status=%s turns=%d cost=$%.6f tools=%d input_tokens=%d" +
	" output_tokens=%d reasoning_tokens=%d cache_read_tokens=%d cache_write_tokens=%d\n"

func (a *application) printEvents(session *cliSession, output io.Writer, finished chan<- string) {
	defer func() { finished <- session.api.ID }()
	for event := range session.api.Events {
		a.outputMu.Lock()
		switch event.Kind {
		case core.EventText:
			_, _ = fmt.Fprint(output, event.Text)
		case core.EventThinking:
			_, _ = fmt.Fprintf(output, "\n[thinking] %s\n", event.Text)
		case core.EventStatus, core.EventWarning, core.EventBudget:
			_, _ = fmt.Fprintf(output, "\n[%s] %s\n", event.Kind, event.Text)
		case core.EventToolStarted:
			_, _ = fmt.Fprintf(output, "\n[tool started] %s\n", event.ToolName)
		case core.EventToolFinished:
			_, _ = fmt.Fprintf(output, "[tool finished] %s\n", event.ToolName)
		case core.EventInteraction:
			a.printInteraction(output, event.Interaction)
			session.paused.Store(true)
		case core.EventCompleted:
			_, _ = fmt.Fprintf(output, completedFormat,
				event.Result.Status, event.Result.Turns, event.Result.CostUSD, event.Result.ToolCalls,
				event.Result.InputTokens, event.Result.OutputTokens, event.Result.ReasoningTokens,
				event.Result.CacheReadTokens, event.Result.CacheWriteTokens)
		case core.EventFailed:
			_, _ = fmt.Fprintf(output, "\n[failed] %s\n", event.Error)
		case core.EventCancelled:
			_, _ = fmt.Fprintln(output, "\n[cancelled]")
		case core.EventSuperseded, core.EventExpired:
			_, _ = fmt.Fprintf(output, "\n[%s]\n", event.Kind)
		}
		a.outputMu.Unlock()
	}
}

func (a *application) printInteraction(output io.Writer, interaction *core.Interaction) {
	_, _ = fmt.Fprintf(output, "\n%s\n", interaction.Title)
	for i, question := range interaction.Questions {
		_, _ = fmt.Fprintf(output, "%d. %s\n", i+1, question.Title)
		for _, option := range question.Options {
			_, _ = fmt.Fprintf(output, "  - %s: %s\n", option.ID, option.Label)
		}
	}
	_, _ = fmt.Fprintln(output, "Type your reply and press Enter.")
}

func toolCallMessage(id, name, arguments string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{
		Kind:     "tool_call",
		ToolCall: &core.ToolCall{ID: id, Name: name, Arguments: json.RawMessage(arguments)},
	}}}
}

func textMessage(text string) core.Message {
	return core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: text}}}
}

func demoLLM() llm.Client {
	if os.Getenv("AGENT_DEMO_SCENARIO") == "no_tools" {
		const text = "Demo reply: the request was handled without tools."
		return &llm.ScriptedClient{
			Responses: []llm.Response{{Message: core.Message{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: text}}}}},
			Events:    [][]llm.StreamEvent{{{Kind: core.EventText, Text: text}}},
		}
	}
	ask := func(id string) llm.Response {
		return llm.Response{Message: toolCallMessage(id, "ask_user", `{"title":"Clarification","questions":[`+
			`{"id":"category","kind":"text","title":"Which product are you looking for?","required":true}]}`)}
	}
	search := func(id, query string) llm.Response {
		return llm.Response{Message: toolCallMessage(id, "search_market", `{"query":"`+query+`"}`)}
	}
	const firstText = "The demo catalog returned a sample listing for 42 USD."
	const secondText = "The demo catalog returned another sample listing for 42 USD."
	// сценарий на два прогона одного диалога: повторный запуск продолжает историю
	return &llm.ScriptedClient{
		Responses: []llm.Response{
			ask("ask-1"), search("search-1", "demo product"),
			{Message: textMessage(firstText)},
			ask("ask-2"), search("search-2", "second demo product"),
			{Message: textMessage(secondText)},
		},
		Events: [][]llm.StreamEvent{
			{},
			{},
			{{Kind: core.EventText, Text: firstText}},
			{},
			{},
			{{Kind: core.EventText, Text: secondText}},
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
