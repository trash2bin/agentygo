package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"market-agent/internal/agent"
	"market-agent/internal/core"
)

// Сквозной демо-сценарий через wire(): опросник → ответ → тулы → завершение.
// Ловит рассинхрон скриптов провайдеров при фолбэке и обрыв паузы на дубликате call id.
func TestDemoScenarioParksResumesAndCompletes(t *testing.T) {
	t.Setenv("AGENT_DEMO_SCENARIO", "")
	app, err := wire(true, slog.New(slog.NewTextHandler(io.Discard, nil)), filepath.Join("..", "..", "configs"))
	if err != nil {
		t.Fatalf("wire demo: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()
	session, err := app.api.Start(ctx, agent.StartRequest{
		FrontID: "cli", UserID: "demo-test", Text: "find me a product", Sources: []string{"demo-market"},
	})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	interactions := 0
	replies := 0
	for {
		select {
		case event, ok := <-session.Events:
			if !ok {
				t.Fatalf("event stream closed early: interactions=%d replies=%d", interactions, replies)
			}
			switch event.Kind {
			case core.EventFailed:
				t.Fatalf("demo session failed: %s", event.Error)
			case core.EventInteraction:
				interactions++
				if err := app.api.Reply(ctx, session.ID, core.Reply{Text: "a laptop"}); err != nil {
					t.Fatalf("reply %d: %v", replies+1, err)
				}
				replies++
			case core.EventCompleted:
				if event.Result == nil || event.Result.Status != core.StatusSucceeded {
					t.Fatalf("result = %+v, want succeeded", event.Result)
				}
				// демо-скрипт задаёт вопрос один раз: повторный опросник означает,
				// что фолбэк провайдера переиграл скрипт с начала
				if interactions != 1 || replies != 1 {
					t.Fatalf("interactions = %d, replies = %d, want 1/1", interactions, replies)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("demo scenario did not finish: %v", ctx.Err())
		}
	}
}

func TestPrintEventsDoesNotRepeatFinalText(t *testing.T) {
	events := make(chan core.Event, 4)
	session := &cliSession{api: agent.Session{ID: "s1", Events: events}}
	events <- core.Event{Kind: core.EventText, Text: "Hello"}
	events <- core.Event{Kind: core.EventFinalText, Text: "Hello (authoritative final)"}
	events <- core.Event{Kind: core.EventCompleted, Result: &core.SessionResult{Status: core.StatusSucceeded}}
	close(events)
	app := &application{}
	var out bytes.Buffer
	finished := make(chan string, 1)
	app.printEvents(session, &out, finished)
	if id := <-finished; id != "s1" {
		t.Fatalf("finished id = %q", id)
	}
	got := out.String()
	if !strings.Contains(got, "Hello") {
		t.Fatalf("streamed text missing from output: %q", got)
	}
	if !strings.Contains(got, "[completed]") {
		t.Fatalf("completed flag missing from output: %q", got)
	}
	if strings.Contains(got, "authoritative") {
		t.Fatalf("final_text duplicated the stream: %q", got)
	}
}

// Два прогона одного диалога через wire(): история продолжается, а системная
// инструкция остаётся одна.
func TestDemoContinuesConversationAcrossRuns(t *testing.T) {
	t.Setenv("AGENT_DEMO_SCENARIO", "")
	app, err := wire(true, slog.New(slog.NewTextHandler(io.Discard, nil)), filepath.Join("..", "..", "configs"))
	if err != nil {
		t.Fatalf("wire demo: %v", err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	first, err := app.api.Start(ctx, agent.StartRequest{
		FrontID: "cli", UserID: "demo-continuation", Text: "find me a product", Sources: []string{"demo-market"},
	})
	if err != nil {
		t.Fatalf("first start: %v", err)
	}
	runDemoSession(t, ctx, app, first, 1)
	second, err := app.api.Start(ctx, agent.StartRequest{
		FrontID: "cli", UserID: "demo-continuation", Text: "now something else",
		ConversationID: first.ConversationID, Sources: []string{"demo-market"},
	})
	if err != nil {
		t.Fatalf("second start: %v", err)
	}
	if second.ConversationID != first.ConversationID {
		t.Fatalf("conversation = %q, want the same conversation %q", second.ConversationID, first.ConversationID)
	}
	runDemoSession(t, ctx, app, second, 1)

	history, err := app.sessions.LoadHistory(ctx, second.ConversationID)
	if err != nil {
		t.Fatalf("history: %v", err)
	}
	systems := 0
	userTexts := make([]string, 0, 2)
	for _, message := range history {
		if message.Role == core.RoleSystem {
			systems++
		}
		if message.Role == core.RoleUser {
			for _, part := range message.Parts {
				if part.Kind == "text" {
					userTexts = append(userTexts, part.Text)
				}
			}
		}
	}
	// Демо-запуск системного промпта не задаёт: ядро своего текста модели не навязывает.
	// Инвариант «одно системное сообщение на диалог» проверяется в internal/agent.
	if systems != 0 {
		t.Errorf("system messages = %d, want none", systems)
	}
	joined := strings.Join(userTexts, " | ")
	if len(userTexts) != 4 || !strings.Contains(joined, "find me a product") || !strings.Contains(joined, "now something else") {
		t.Errorf("user texts = %v, want the prompts and replies of both runs in one history", userTexts)
	}
}

func runDemoSession(t *testing.T, ctx context.Context, app *application, session agent.Session, wantInteractions int) {
	t.Helper()
	interactions := 0
	for {
		select {
		case event, ok := <-session.Events:
			if !ok {
				t.Fatalf("event stream closed early: interactions=%d", interactions)
			}
			switch event.Kind {
			case core.EventFailed:
				t.Fatalf("demo session failed: %s", event.Error)
			case core.EventInteraction:
				interactions++
				if err := app.api.Reply(ctx, session.ID, core.Reply{Text: "a laptop"}); err != nil {
					t.Fatalf("reply: %v", err)
				}
			case core.EventCompleted:
				if event.Result == nil || event.Result.Status != core.StatusSucceeded {
					t.Fatalf("result = %+v, want succeeded", event.Result)
				}
				if interactions != wantInteractions {
					t.Fatalf("interactions = %d, want %d", interactions, wantInteractions)
				}
				return
			}
		case <-ctx.Done():
			t.Fatalf("demo session did not finish: %v", ctx.Err())
		}
	}
}

func TestAgentConfigNamesRuntimeLimits(t *testing.T) {
	data, err := os.ReadFile(filepath.Join("..", "..", "configs", "agent.json"))
	if err != nil {
		t.Fatalf("read config: %v", err)
	}
	var runtime runtimeConfig
	if err := json.Unmarshal(data, &runtime); err != nil {
		t.Fatalf("parse config: %v", err)
	}
	if runtime.MaxConcurrent < 1 {
		t.Errorf("max_concurrent_sessions = %d, want a positive capacity", runtime.MaxConcurrent)
	}
}
