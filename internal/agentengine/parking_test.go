package agentengine

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/tools"
)

type approvalInput struct {
	Summary string `json:"summary"`
}

const approvalPayload = `{"plan":"restart nginx"}`

func approvalProvider(t *testing.T, handler func(context.Context, string, approvalInput) (struct{}, error)) tools.ToolProvider {
	t.Helper()
	registry := tools.NewRegistry()
	if err := tools.Register(registry, tools.Typed[approvalInput, struct{}]{
		Name: "request_approval", Description: "Approve a plan", Control: true, Handler: handler,
	}); err != nil {
		t.Fatal(err)
	}
	return tools.NewProvider(registry)
}

func parkApproval(t *testing.T) tools.ToolProvider {
	t.Helper()
	return approvalProvider(t, func(_ context.Context, _ string, in approvalInput) (struct{}, error) {
		return struct{}{}, tools.Park(core.Interaction{
			ID: "declared-id", Kind: "approval", Title: in.Summary, Payload: json.RawMessage(approvalPayload),
		})
	})
}

func TestApplicationControlToolParksAndResumes(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("request_approval", "call-1", `{"summary":"Restart nginx"}`)},
		{Message: answerMessage("restarted")},
	}}
	service := newServiceWithProvider(t, model, parkApproval(t), storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-ops", Text: "restart nginx"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	event := readKind(t, session.Events, core.EventInteraction)
	if event.Interaction == nil || event.Interaction.Kind != "approval" {
		t.Fatalf("interaction event = %+v, want the approval kind", event.Interaction)
	}
	if event.Interaction.ID != "call-1" {
		t.Fatalf("interaction id = %q, want the call id assigned by the runtime", event.Interaction.ID)
	}
	if string(event.Interaction.Payload) != approvalPayload || event.Interaction.Title != "Restart nginx" {
		t.Fatalf("interaction = %+v, want the declared title and payload", event.Interaction)
	}
	state := startParkedState(t, storage, session.ID)
	if state.PendingInput.Kind != "approval" || string(state.PendingInput.Payload) != approvalPayload {
		t.Fatalf("stored pending input = %+v, want kind and payload", state.PendingInput)
	}
	if err := service.Reply(context.Background(), session.ID, "u-ops", core.Reply{Payload: json.RawMessage(`{"approved":true}`)}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	if terminal := readTerminal(t, session.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want completed", terminal.Kind)
	}
	closing := toolResultFor(historyOf(t, storage, session.ID), "call-1")
	if closing == nil || closing.Name != "request_approval" {
		t.Fatalf("closing result = %+v, want the call name from history", closing)
	}
	if closing.Error != "" || string(closing.Output) != `{"approved":true}` {
		t.Fatalf("closing result = %+v, want the reply payload as is", closing)
	}
}

func TestProviderControlToolSkipsRateLimit(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("request_approval", "call-1", `{"summary":"Restart nginx"}`)},
	}}
	loop := LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2, ToolRatePerSecond: 0.001, ToolRateBurst: 1}
	service := newServiceWithProvider(t, model, parkApproval(t), storage, loop)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-rate", Text: "restart nginx"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	if executes := len(storage.SessionRecords()); executes != 0 {
		t.Fatalf("parked session wrote results: %d", executes)
	}
}

func TestEphemeralSessionRejectsControlProviderTool(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := newServiceWithProvider(t, model, parkApproval(t), storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	_, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-ephemeral", Text: "hi", Ephemeral: true})
	if err == nil || !strings.Contains(err.Error(), "request_approval") {
		t.Fatalf("ephemeral start with a control tool = %v, want a start rejection naming the tool", err)
	}
	skipping := newServiceWithOptions(t, model, parkApproval(t), storage, Options{SkipInvalidProviderTools: true})
	if err := skipping.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := skipping.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-ephemeral", Text: "hi", Ephemeral: true})
	if err != nil {
		t.Fatalf("start with skip switch: %v", err)
	}
	collectUntilCompleted(t, session.Events)
	assertToolNotOffered(t, model.Requests, "request_approval")
}

func TestDeclaredInputWithFailingHandlerDoesNotPark(t *testing.T) {
	storage := testMemoryStore()
	provider := approvalProvider(t, func(context.Context, string, approvalInput) (struct{}, error) {
		_ = tools.Park(core.Interaction{Kind: "approval", Title: "Approve"})
		return struct{}{}, errors.New("approval tool failed")
	})
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("request_approval", "call-1", `{"summary":"Restart nginx"}`)},
		{Message: answerMessage("cannot approve")},
	}}
	service := newServiceWithProvider(t, model, provider, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-fail", Text: "restart nginx"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if terminal := readTerminal(t, session.Events); terminal.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want the loop to continue", terminal.Kind)
	}
	closing := toolResultFor(historyOf(t, storage, session.ID), "call-1")
	if closing == nil || closing.Error != "approval tool failed" {
		t.Fatalf("tool result = %+v, want the handler failure", closing)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusSucceeded || state.PendingInput != nil || state.PendingCallID != "" {
		t.Fatalf("state after failed handler = %+v, want no pending input", state)
	}
}

func TestFailedPauseCommitLeavesNoPendingInput(t *testing.T) {
	storage := &failWaitingStore{Memory: testMemoryStore()}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}}
	service := newServiceWithProvider(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-commit", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	if terminal := readTerminal(t, session.Events); terminal.Kind != core.EventFailed {
		t.Fatalf("terminal event = %q, want failed", terminal.Kind)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status == core.StatusWaiting || state.PendingInput != nil || state.PendingCallID != "" {
		t.Fatalf("state after failed pause commit = %+v, want no pending input", state)
	}
}

func TestAttachParkedKeepsApplicationRequest(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: toolMessage("request_approval", "call-1", `{"summary":"Restart nginx"}`)},
	}}
	service := newServiceWithProvider(t, model, parkApproval(t), storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2})
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-attach", Text: "restart nginx"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("approved")}}})
	attached, err := restarted.Attach(context.Background(), session.ID, "u-attach")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	event := readKind(t, attached.Events, core.EventInteraction)
	if event.Interaction == nil || event.Interaction.Kind != "approval" || string(event.Interaction.Payload) != approvalPayload {
		t.Fatalf("attached interaction = %+v, want the stored kind and payload", event.Interaction)
	}
	if err := restarted.Reply(context.Background(), session.ID, "u-attach", core.Reply{Payload: json.RawMessage(`{"approved":true}`)}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, attached.Events, core.EventCompleted)
	closing := toolResultFor(historyOf(t, storage, session.ID), "call-1")
	if closing == nil || closing.Name != "request_approval" || string(closing.Output) != `{"approved":true}` {
		t.Fatalf("closing result = %+v, want the call name and payload", closing)
	}
}

func TestGuardRejectsReplyPayloadBeforeCapture(t *testing.T) {
	storage := testMemoryStore()
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	guard := blockGuard{markers: []string{"rm -rf"}}
	service := newServiceWithGuard(t, model, &fakeProvider{}, storage, LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2}, guard)
	if err := service.RegisterFront("cli"); err != nil {
		t.Fatal(err)
	}
	parked := startParked(t, service, "u-guard-payload")
	before := startParkedState(t, storage, parked.ID)
	err := service.Reply(context.Background(), parked.ID, "u-guard-payload", core.Reply{Payload: json.RawMessage(`{"plan":"rm -rf /"}`)})
	if !errors.Is(err, errInputBlocked) {
		t.Fatalf("reply payload error = %v, want the guard rejection", err)
	}
	assertParkedUntouched(t, storage, parked, before)
}
