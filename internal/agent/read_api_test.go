// Контракт read-методов: состояние и история читаются из стора по идентификатору
// сессии — для работающей, запаркованной и пережившей рестарт, без живого канала.
package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/core"
)

func TestGetStateSnapshotOfRunningSession(t *testing.T) {
	storage := parkingMemory()
	client := &blockingClient{started: make(chan struct{})}
	service := parkingServiceOver(t, storage, client)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-read-running", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	defer func() {
		if err := service.Stop(context.Background(), session.ID); err != nil {
			t.Errorf("stop: %v", err)
		}
		contractDrain(t, session.Events)
	}()

	select {
	case <-client.started:
	case <-time.After(5 * time.Second):
		t.Fatal("the loop did not reach the model")
	}
	ready := parkingAwait(5*time.Second, func() bool {
		history, err := service.GetHistory(context.Background(), session.ID)
		return err == nil && strings.Contains(contractHistoryText(history), "find a laptop")
	})
	if !ready {
		t.Fatal("history of the running session is not readable")
	}

	state, err := service.GetState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	if state.Status != string(core.StateRunning) {
		t.Errorf("status of the running session = %q, want %q", state.Status, core.StateRunning)
	}
	if state.PendingInput != nil {
		t.Errorf("running session reported a pending interaction: %+v", state.PendingInput)
	}
	if state.ID != session.ID || state.UserID != "u-read-running" {
		t.Errorf("state identity = %q/%q, want the session identity", state.ID, state.UserID)
	}
}

func TestGetStateSnapshotAfterFinalization(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAnswer("listed the options")}}}
	service, _ := parkingService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-read-final", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	contractDrain(t, session.Events)

	state, err := service.GetState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	if state.Status != string(core.SessionSucceeded) || state.PendingInput != nil {
		t.Fatalf("state = %q pending %v, want the succeeded outcome", state.Status, state.PendingInput)
	}
	history, err := service.GetHistory(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("get history: %v", err)
	}
	text := contractHistoryText(history)
	if !strings.Contains(text, "find a laptop") || !strings.Contains(text, "listed the options") {
		t.Errorf("history misses the request or the answer: %+v", history)
	}
}

func TestReadMethodsRejectUnknownSession(t *testing.T) {
	service, _ := parkingService(t, &llm.ScriptedClient{})
	if _, err := service.GetState(context.Background(), "missing"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("get state of an unknown session = %v, want ErrSessionNotFound", err)
	}
	if _, err := service.GetHistory(context.Background(), "missing"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("get history of an unknown session = %v, want ErrSessionNotFound", err)
	}
}

func TestGetStateOfParkedSessionWithoutStream(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: parkingAskUser("ask-1")}}}
	service, storage := parkingService(t, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-read-parked", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	parkingWaitParked(t, storage, session.ID, 5*time.Second)

	state, err := service.GetState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	if state.Status != string(core.StateWaiting) {
		t.Fatalf("parked status = %q, want %q", state.Status, core.StateWaiting)
	}
	if state.PendingInput == nil || state.PendingInput.ID != "ask-1" || len(state.PendingInput.Questions) != 1 {
		t.Fatalf("pending interaction = %+v, want the undelivered questionnaire", state.PendingInput)
	}
	history, err := service.GetHistory(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("get history: %v", err)
	}
	if !strings.Contains(contractHistoryText(history), "find a laptop") {
		t.Errorf("parked history misses the request: %+v", history)
	}
	if err := service.Stop(context.Background(), session.ID); err != nil {
		t.Fatalf("stop: %v", err)
	}
	contractDrain(t, session.Events)
}

func TestReadMethodsReadStoreWithoutRuntime(t *testing.T) {
	storage := parkingMemory()
	state := contractWaitingState()
	state.ID = "s-restarted"
	if err := storage.SaveState(context.Background(), state); err != nil {
		t.Fatalf("save state: %v", err)
	}
	if err := storage.AppendHistory(context.Background(), state.ID, state.History); err != nil {
		t.Fatalf("append history: %v", err)
	}
	restarted := parkingServiceOver(t, storage, &llm.ScriptedClient{})

	loaded, err := restarted.GetState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("get state: %v", err)
	}
	if loaded.Status != string(core.StateWaiting) || loaded.PendingInput == nil || loaded.PendingInput.ID != "ask-1" {
		t.Fatalf("state of the restarted session = %q pending %+v, want the stored pause", loaded.Status, loaded.PendingInput)
	}
	history, err := restarted.GetHistory(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("get history: %v", err)
	}
	if len(history) != len(state.History) || !strings.Contains(contractHistoryText(history), "find a laptop") {
		t.Errorf("history of the restarted session = %+v, want the stored one", history)
	}
}
