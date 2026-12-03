// Пауза переживает рестарт процесса: состояние и история лежат на диске, и
// возобновление поднимает сессию поверх нового исполнителя.
package agentengine

import (
	"context"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/store/filestore"
)

func openStandStore(t *testing.T, root string) *filestore.Store {
	t.Helper()
	budget := core.Budget{
		MaxTurns: 5, MaxCostUSD: 1, MaxToolCalls: 10, MaxDurationMillis: 60_000,
		Thinking: core.ThinkingMedium, Model: "fake", Pool: "free",
	}
	storage, err := filestore.Open(filestore.Config{Root: root, DefaultBudget: budget})
	if err != nil {
		t.Fatalf("open file store: %v", err)
	}
	return storage
}

func standLoop() LoopConfig {
	return LoopConfig{
		ExtraTurns: 2, MaxToolParallelism: 2,
		ParkingTTLMillis: 3_600_000, StateWriteTimeoutMillis: 1_000, EventSendTimeoutMillis: 1_000,
	}
}

func TestParkedSessionSurvivesServiceRestart(t *testing.T) {
	ctx := context.Background()
	root := t.TempDir()
	storage := openStandStore(t, root)
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: toolMessage("ask_user", "q-1", questionArgs)}}}
	service := newServiceWithProvider(t, model, testToolProvider{}, storage, standLoop())
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(ctx, StartRequest{FrontID: "cli", UserID: "u-restart", Text: "pick a category"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	parked, err := storage.LoadState(ctx, session.ID)
	if err != nil {
		t.Fatalf("load parked state: %v", err)
	}

	// рестарт процесса: другой инстанс хранилища на том же каталоге и новый сервис
	restarted := openStandStore(t, root)
	resumedModel := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("laptops it is")}}}
	second := newServiceWithProvider(t, resumedModel, testToolProvider{}, restarted, standLoop())
	attached, err := second.Attach(ctx, session.ID, "u-restart")
	if err != nil {
		t.Fatalf("attach after restart: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	reply := core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "laptops"}}}
	if err := second.Reply(ctx, session.ID, reply); err != nil {
		t.Fatalf("reply after restart: %v", err)
	}
	if terminal := readTerminal(t, attached.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the resumed turn completed", terminal.Kind)
	}

	history := historyOf(t, restarted, session.ID)
	assertToolCallsHaveResults(t, history)
	loaded, err := restarted.LoadState(ctx, session.ID)
	if err != nil {
		t.Fatalf("load state after resume: %v", err)
	}
	if loaded.Status != core.StatusSucceeded {
		t.Fatalf("status after resume = %q, want %q", loaded.Status, core.StatusSucceeded)
	}
	if loaded.Turns <= parked.Turns {
		t.Fatalf("turns after resume = %d, want them continued past %d", loaded.Turns, parked.Turns)
	}
	last := history[len(history)-1]
	if last.Role != core.RoleAssistant || last.Parts[0].Text != "laptops it is" {
		t.Fatalf("last message = %+v, want the resumed turn's answer", last)
	}
}
