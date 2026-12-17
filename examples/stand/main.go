// Command stand — интерактивный стенд ядра: фронт с командами вместо жёсткого
// сценария, живая модель и общий in-memory store, по которому видно поведение
// контрактов v0.1.5.
//
//	LLM_API_KEY=... LLM_BASE_URL=https://polza.ai/api/v1 go run ./examples/stand -model deepseek/deepseek-v4.1-flash-1214
//	OPENAI_API_KEY=... go run ./examples/stand
package main

import (
	"bufio"
	"context"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"os"
	"strings"
	"sync"
	"time"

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

type config struct {
	modelsPath   string
	baseURL      string
	modelID      string
	pool         string
	userID       string
	systemPrompt string
	skipInvalid  bool
	invalidTool  bool
	eventTimeout int
	parkingTTL   time.Duration
}

type knownSession struct {
	conversation string
	ephemeral    bool
}

// env это «процесс» стенда: store переживает рестарт, всё остальное собирается заново.
type env struct {
	cfg      config
	mem      *store.Memory
	registry llm.Registry
	client   llm.Client
	logger   *slog.Logger
}

func main() {
	cfg := config{}
	flag.StringVar(&cfg.modelsPath, "models", "examples/basic/models.json", "path to the model registry")
	flag.StringVar(&cfg.baseURL, "base-url", os.Getenv("LLM_BASE_URL"), "provider base URL, defaults to LLM_BASE_URL then the adapter default")
	flag.StringVar(&cfg.modelID, "model", envOr("LLM_MODEL", "gpt-6-luna"), "model id from the registry")
	flag.StringVar(&cfg.pool, "pool", "paid", "provider pool name from the registry pools")
	flag.StringVar(&cfg.userID, "user", "demo", "user id the budget is resolved for")
	flag.StringVar(&cfg.systemPrompt, "system",
		"You are a terse demo assistant. Use the supplied tools when they help.",
		"system prompt sent separately from history; empty disables it")
	flag.BoolVar(&cfg.skipInvalid, "skip-invalid", false, "skip invalid provider tools instead of refusing the start")
	flag.BoolVar(&cfg.invalidTool, "invalid-tool", false, "add a broken provider tool to show the start refusal")
	flag.IntVar(&cfg.eventTimeout, "event-timeout", 500, "milliseconds a front send waits before an event is dropped")
	flag.DurationVar(&cfg.parkingTTL, "parking-ttl", 30*time.Minute, "how long a parked session waits for a reply")
	flag.Parse()

	run, err := newEnv(cfg)
	if err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
	if err := run.repl(); err != nil {
		fmt.Fprintln(os.Stderr, "error:", err)
		os.Exit(1)
	}
}

func apiKey() string {
	if key := os.Getenv("LLM_API_KEY"); key != "" {
		return key
	}
	return os.Getenv("OPENAI_API_KEY")
}

func envOr(name, fallback string) string {
	if value := os.Getenv(name); value != "" {
		return value
	}
	return fallback
}

func newEnv(cfg config) (*env, error) {
	logger := slog.New(slog.NewTextHandler(os.Stderr, &slog.HandlerOptions{Level: slog.LevelWarn}))
	mem := store.NewMemory(core.Budget{
		Model: cfg.modelID, Pool: cfg.pool,
		MaxTurns: 10, MaxToolCalls: 10, MaxDurationMillis: 5 * 60 * 1000,
	})
	registry, err := llm.LoadRegistry(cfg.modelsPath)
	if err != nil {
		return nil, fmt.Errorf("load registry: %w", err)
	}
	options := []option.RequestOption{option.WithAPIKey(apiKey())}
	if cfg.baseURL != "" {
		options = append(options, option.WithBaseURL(cfg.baseURL))
	}
	sdkClient := sdk.NewClient(options...)
	client, err := openai.New(&sdkClient)
	if err != nil {
		return nil, fmt.Errorf("openai client: %w", err)
	}
	return &env{cfg: cfg, mem: mem, registry: registry, client: client, logger: logger}, nil
}

// newProcess собирает сервис и метрики процесса: рестарт стенда зовёт его заново
// над тем же store, как перезапуск бинарника.
func (e *env) newProcess() (*agent.Service, *meter.Memory, error) {
	metrics := meter.NewMemory()
	router, err := llm.NewRouter(e.registry, map[string]llm.Client{
		"openai": e.client, "polza": e.client,
	}, e.mem, metrics, e.logger)
	if err != nil {
		return nil, nil, fmt.Errorf("router: %w", err)
	}
	cfg := e.cfg
	service, err := agent.NewService(agent.Dependencies{
		LLM: router, Tools: func(core.SessionRef) tools.ToolProvider {
			return demoTools(cfg, e.logger)
		},
		Sessions: e.mem, Plans: e.mem, SessionSink: e.mem, UsageSink: e.mem, Conversations: e.mem,
		Index: e.mem, Guard: agent.NilGuard{}, Meter: metrics, Logger: e.logger,
		Options: agent.Options{SkipInvalidProviderTools: cfg.skipInvalid},
		Loop: core.LoopConfig{
			EventSendTimeoutMillis: cfg.eventTimeout,
			ParkingTTLMillis:       cfg.parkingTTL.Milliseconds(),
		},
	})
	if err != nil {
		return nil, nil, fmt.Errorf("service: %w", err)
	}
	if err := service.RegisterFront("cli"); err != nil {
		return nil, nil, fmt.Errorf("register front: %w", err)
	}
	return service, metrics, nil
}

type stand struct {
	ctx     context.Context
	env     *env
	service *agent.Service
	metrics *meter.Memory
	out     io.Writer
	in      *bufio.Reader

	printMu  sync.Mutex
	mu       sync.Mutex
	known    map[string]knownSession
	pending  map[string]*core.Interaction
	watch    chan struct{}
	attached string
}

func (e *env) repl() error {
	service, metrics, err := e.newProcess()
	if err != nil {
		return err
	}
	st := &stand{
		ctx: context.Background(), env: e, service: service, metrics: metrics,
		out: os.Stdout, in: bufio.NewReader(os.Stdin),
		known: make(map[string]knownSession), pending: make(map[string]*core.Interaction),
	}
	_, _ = fmt.Fprintln(st.out, "agentygo stand: type <text> to start a session, /help for commands, /quit to exit")
	for {
		_, _ = fmt.Fprint(st.out, "> ")
		line, err := st.in.ReadString('\n')
		if err != nil {
			if err == io.EOF {
				st.stopWatching()
				return nil
			}
			return err
		}
		line = strings.TrimSpace(line)
		if line == "" {
			continue
		}
		if !strings.HasPrefix(line, "/") {
			st.startSession("", line, false)
			continue
		}
		fields := strings.Fields(line)
		if quit := st.command(fields[0], strings.TrimSpace(strings.TrimPrefix(line, fields[0]))); quit {
			st.stopWatching()
			return nil
		}
	}
}

func (s *stand) printf(format string, args ...any) {
	s.printMu.Lock()
	defer s.printMu.Unlock()
	_, _ = fmt.Fprintf(s.out, format, args...)
}

func (s *stand) remember(id, conversation string, ephemeral bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.known[id] = knownSession{conversation: conversation, ephemeral: ephemeral}
}

func (s *stand) knownSession(id string) (knownSession, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	info, ok := s.known[id]
	return info, ok
}

func (s *stand) setPending(id string, interaction *core.Interaction) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if interaction == nil {
		delete(s.pending, id)
		return
	}
	s.pending[id] = interaction
}

func (s *stand) pendingFor(id string) *core.Interaction {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.pending[id]
}

func (s *stand) attachedID() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.attached
}

// attachWatch начинает читать поток сессии; прежний наблюдатель гасится: у сессии
// один канал, а стенд показывает одну привязку за раз.
func (s *stand) attachWatch(session agent.Session) {
	s.mu.Lock()
	if s.watch != nil {
		close(s.watch)
	}
	stop := make(chan struct{})
	s.watch = stop
	s.attached = session.ID
	s.mu.Unlock()
	go s.drain(session, stop)
}

func (s *stand) stopWatching() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.watch != nil {
		close(s.watch)
		s.watch = nil
	}
	id := s.attached
	s.attached = ""
	return id
}
