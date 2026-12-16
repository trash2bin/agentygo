// Command basic wires the kernel to one provider and runs a single conversation.
//
//	OPENAI_API_KEY=... go run ./examples/basic "why is the sky blue?"
//
// The registry, base URL and model id are flags: point them at any registry in the
// format described by llm.Registry. NVIDIA NIM is a different adapter and a
// different provider key, but the same wiring.
package main

import (
	"bufio"
	"context"
	"errors"
	"flag"
	"fmt"
	"log/slog"
	"os"
	"strings"

	sdk "github.com/openai/openai-go/v3"
	"github.com/openai/openai-go/v3/option"

	"github.com/trash2bin/agentygo/agent"
	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/llm/openai"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

func main() {
	modelsPath := flag.String("models", "examples/basic/models.json", "path to the model registry")
	baseURL := flag.String("base-url", "", "provider base URL, empty for the default")
	modelID := flag.String("model", "gpt-6-luna", "model id from the registry")
	pool := flag.String("pool", "paid", "provider pool: free or paid")
	userID := flag.String("user", "demo", "user id the budget is resolved for")
	noAsk := flag.Bool("no-ask", false, "assemble the service without the ask_user control tool")
	flag.Parse()

	text := strings.TrimSpace(strings.Join(flag.Args(), " "))
	if text == "" {
		fmt.Fprintln(os.Stderr, `usage: basic "your question"`)
		os.Exit(2)
	}
	if err := run(*modelsPath, *baseURL, *modelID, *pool, *userID, *noAsk, text); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func run(modelsPath, baseURL, modelID, pool, userID string, noAsk bool, text string) error {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	mem := store.NewMemory(core.Budget{
		Model: modelID, Pool: pool,
		MaxTurns: 10, MaxToolCalls: 10, MaxDurationMillis: 5 * 60 * 1000,
	})

	registry, err := llm.LoadRegistry(modelsPath)
	if err != nil {
		return fmt.Errorf("load registry: %w", err)
	}
	options := []option.RequestOption{option.WithAPIKey(os.Getenv("OPENAI_API_KEY"))}
	if baseURL != "" {
		options = append(options, option.WithBaseURL(baseURL))
	}
	sdkClient := sdk.NewClient(options...)
	client, err := openai.New(&sdkClient)
	if err != nil {
		return fmt.Errorf("openai client: %w", err)
	}
	metrics := meter.NewMemory()
	// ключи карты — имена провайдеров из реестра, а не имена адаптеров:
	// модель openai/gpt-6-luna в реестре принадлежит провайдеру polza
	router, err := llm.NewRouter(registry, map[string]llm.Client{"openai": client}, mem, metrics, logger)
	if err != nil {
		return fmt.Errorf("router: %w", err)
	}

	service, err := agent.NewService(agent.Dependencies{
		LLM: router, Tools: func(ref core.SessionRef) tools.ToolProvider { return demoTools(ref, logger) },
		Sessions: mem, Plans: mem, SessionSink: mem, UsageSink: mem, Conversations: mem,
		Guard: agent.NilGuard{}, Meter: metrics, Logger: logger,
		Options: agent.Options{DisableAskUser: noAsk},
	})
	if err != nil {
		return fmt.Errorf("service: %w", err)
	}
	if err := service.RegisterFront("cli"); err != nil {
		return fmt.Errorf("register front: %w", err)
	}

	session, err := service.Start(ctx, agent.StartRequest{FrontID: "cli", UserID: userID, Text: text})
	if err != nil {
		return fmt.Errorf("start: %w", err)
	}
	return follow(ctx, service, session, userID)
}

// follow prints the typed events and answers ask_user from stdin.
func follow(ctx context.Context, service *agent.Service, session agent.Session, userID string) error {
	stdin := bufio.NewReader(os.Stdin)
	streamed := false
	for event := range session.Events {
		switch event.Kind {
		case core.EventText, core.EventThinking:
			fmt.Print(event.Text)
			streamed = true
		case core.EventToolStarted:
			fmt.Printf("\n[tool] %s\n", event.ToolName)
		case core.EventToolFinished:
			if event.Failure != "" {
				fmt.Printf("\n[tool] %s failed: %s\n", event.ToolName, event.Failure)
			}
		case core.EventInteraction:
			if err := answer(ctx, service, session, userID, event, stdin); err != nil {
				return err
			}
		case core.EventFinalText:
			if !streamed {
				fmt.Printf("\n%s\n", event.Text)
			}
			fmt.Println()
		case core.EventFailed:
			return errors.New(event.Error)
		case core.EventCancelled, core.EventSuperseded, core.EventExpired:
			return fmt.Errorf("session %s", event.Kind)
		}
	}
	return nil
}

func answer(ctx context.Context, service *agent.Service, session agent.Session, userID string,
	event core.Event, stdin *bufio.Reader,
) error {
	interaction := event.Interaction
	reply := core.Reply{}
	for _, question := range interaction.FreeText {
		fmt.Printf("\n%s\n", question.Title)
		line, err := stdin.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read answer: %w", err)
		}
		reply.Answers = append(reply.Answers, core.Answer{
			QuestionID: question.ID,
			Text:       strings.TrimSpace(line),
		})
	}
	for _, question := range interaction.Choices {
		fmt.Printf("\n%s\n", question.Title)
		for _, option := range question.Options {
			fmt.Printf("  %s) %s\n", option.ID, option.Label)
		}
		line, err := stdin.ReadString('\n')
		if err != nil {
			return fmt.Errorf("read answer: %w", err)
		}
		reply.Answers = append(reply.Answers, core.Answer{
			QuestionID: question.ID,
			Values:     []string{strings.TrimSpace(line)},
		})
	}
	return service.Reply(ctx, session.ID, userID, reply)
}

// demoTools собирает набор реестром типизированных тулов, как это делает приложение:
// реестр живёт столько же, сколько сессия, а адаптер отдаёт его движку провайдером.
type wordCountInput struct {
	Text string `json:"text" jsonschema:"minLength=1"`
}

type wordCountOutput struct {
	Words int `json:"words"`
}

func demoTools(ref core.SessionRef, logger *slog.Logger) tools.ToolProvider {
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
		logger.Error("register demo tool", "session_id", ref.SessionID, "error", err)
	}
	return tools.NewProvider(registry)
}
