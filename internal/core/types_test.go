package core

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestInteractionEventRoundTripPreservesFields(t *testing.T) {
	want := Event{
		SessionID:   "session-1",
		Kind:        EventInteraction,
		Interaction: &Interaction{ID: "interaction-1", Title: "Choose", Questions: []Question{{ID: "q1", Kind: QuestionSingleChoice, Title: "Color?", Required: true, Options: []Option{{ID: "red", Label: "Red"}}}}},
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got Event
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.SessionID != want.SessionID || got.Interaction.Questions[0].Options[0].Label != "Red" {
		t.Fatalf("round trip = %+v", got)
	}
}

// waitingState полное состояние паузы: ровно один висящий вызов, он же
// ожидаемый ввод, и один отработанный турн. История живёт в отдельном хранилище,
// поэтому состояние её не содержит.
func waitingState() SessionState {
	return SessionState{
		ID: "s1", UserID: "u1", ConversationID: "c1", Status: StatusWaiting,
		Budget:        Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
		Turns:         1,
		PendingInput:  &Interaction{ID: "ask-1", Questions: []Question{{ID: "q", Kind: QuestionText, Title: "Question?"}}},
		PendingCallID: "ask-1",
	}
}

func TestSessionStateValidateRejectsInconsistentState(t *testing.T) {
	consistent := waitingState()
	if err := consistent.Validate(); err != nil {
		t.Fatalf("consistent waiting state rejected: %v", err)
	}

	missingInput := consistent
	missingInput.PendingInput = nil
	missingInput.PendingCallID = ""
	if err := missingInput.Validate(); err == nil {
		t.Error("waiting state without a pending interaction was accepted")
	}

	foreignCall := consistent
	foreignCall.PendingCallID = "ask-2"
	if err := foreignCall.Validate(); err == nil {
		t.Error("pending call id diverging from the interaction id was accepted")
	}
}

// Дубликат идентификатора вызова в истории: результат закрывает ровно один
// вызов, и новый вызов с тем же id остаётся открытым.
func TestDanglingCallsClosesOneCallPerResult(t *testing.T) {
	history := []Message{
		{Role: RoleAssistant, Parts: []Part{{Kind: "tool_call", ToolCall: &ToolCall{ID: "ask-1", Name: "ask_user"}}}},
		{Role: RoleTool, Parts: []Part{{Kind: "tool_result", ToolResult: &ToolResult{CallID: "ask-1"}}}},
		{Role: RoleAssistant, Parts: []Part{{Kind: "tool_call", ToolCall: &ToolCall{ID: "ask-1", Name: "ask_user", Arguments: json.RawMessage(`{}`)}}}},
	}
	open := OpenToolCalls(history)
	if len(open) != 1 || open[0] != "ask-1" {
		t.Fatalf("open calls = %v, want the second call with the reused id", open)
	}
}

func TestSessionStateValidateRejectsIncompletePause(t *testing.T) {
	tests := []struct {
		name     string
		mutate   func(*SessionState)
		wantText string
	}{
		{
			name:     "pending call differs from the interaction",
			mutate:   func(state *SessionState) { state.PendingCallID = "ask-2" },
			wantText: "pending call",
		},
		{
			name:     "no finished turns",
			mutate:   func(state *SessionState) { state.Turns = 0 },
			wantText: "0 turns",
		},
	}
	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			state := waitingState()
			test.mutate(&state)
			err := state.Validate()
			if err == nil {
				t.Fatalf("incomplete pause state was accepted: %+v", state)
			}
			if !strings.Contains(err.Error(), test.wantText) {
				t.Errorf("error = %q, want it to point at %q", err, test.wantText)
			}
		})
	}
}
