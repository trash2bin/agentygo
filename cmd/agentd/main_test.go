package main

import (
	"bytes"
	"context"
	"io"
	"log/slog"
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
		FrontID: "cli", UserID: "demo-test", Text: "find me a product", Marketplaces: []string{"demo-market"},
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
				if event.Result == nil || event.Result.Status != core.SessionSucceeded {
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
	events <- core.Event{Kind: core.EventCompleted, Result: &core.SessionResult{Status: core.SessionSucceeded}}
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
