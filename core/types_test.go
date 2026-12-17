package core

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
)

func TestInteractionEventRoundTripPreservesFields(t *testing.T) {
	want := Event{
		SessionID:   "session-1",
		Kind:        EventInteraction,
		Interaction: &Interaction{ID: "interaction-1", Title: "Choose", Choices: []ChoiceQuestion{{ID: "q1", Title: "Color?", Required: true, Options: []Option{{ID: "red", Label: "Red"}}}}},
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got Event
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.SessionID != want.SessionID || got.Interaction.Choices[0].Options[0].Label != "Red" {
		t.Fatalf("round trip = %+v", got)
	}
}

func waitingState() SessionState {
	return SessionState{
		ID: "s1", UserID: "u1", ConversationID: "c1", Status: StatusWaiting,
		Budget:        Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
		Turns:         1,
		PendingInput:  &Interaction{ID: "ask-1", FreeText: []FreeTextQuestion{{ID: "q", Title: "Question?"}}},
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

func TestSessionStatusClassification(t *testing.T) {
	tests := []struct {
		status   SessionStatus
		known    bool
		live     bool
		terminal bool
	}{
		{status: StatusRunning, known: true, live: true},
		{status: StatusWaiting, known: true, live: true},
		{status: StatusSuperseded, known: true, terminal: true},
		{status: StatusExpired, known: true, terminal: true},
		{status: StatusSucceeded, known: true, terminal: true},
		{status: StatusFailed, known: true, terminal: true},
		{status: StatusCancelled, known: true, terminal: true},
		{status: "paused", terminal: false},
		{status: "", terminal: false},
	}
	for _, test := range tests {
		t.Run(string(test.status), func(t *testing.T) {
			if got := test.status.Known(); got != test.known {
				t.Errorf("Known() = %v, want %v", got, test.known)
			}
			if got := test.status.Live(); got != test.live {
				t.Errorf("Live() = %v, want %v", got, test.live)
			}
			if got := test.status.Terminal(); got != test.terminal {
				t.Errorf("Terminal() = %v, want %v", got, test.terminal)
			}
		})
	}
}

func TestSessionStateValidateRejectsUnknownStatus(t *testing.T) {
	state := waitingState()
	state.Status = "paused"
	if err := state.Validate(); err == nil || !strings.Contains(err.Error(), "unknown status") {
		t.Fatalf("unknown status accepted: %v", err)
	}
}

func TestSessionStateSerializationKeepsSystemPrompt(t *testing.T) {
	state := waitingState()
	state.SystemPrompt = "PERSONA"
	data, err := json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var got SessionState
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.SystemPrompt != "PERSONA" {
		t.Fatalf("system prompt after round trip = %q, want %q", got.SystemPrompt, "PERSONA")
	}
	bare, err := json.Marshal(waitingState())
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(bare), "system_prompt") {
		t.Fatalf("empty system prompt reached the wire: %s", bare)
	}
}

func TestEventOutputRoundTripKeepsRawOutput(t *testing.T) {
	data, err := json.Marshal(Event{Kind: EventToolFinished, ToolCallID: "c1", ToolName: "count_words", Output: json.RawMessage(`{"words":2}`)})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"output":{"words":2}`) {
		t.Fatalf("tool_finished without output: %s", data)
	}
	var got Event
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if string(got.Output) != `{"words":2}` {
		t.Fatalf("output round trip = %s", got.Output)
	}
	empty, err := json.Marshal(Event{Kind: EventToolFinished, ToolCallID: "c1"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), "output") {
		t.Fatalf("empty output is not omitted: %s", empty)
	}
}

type stubProvider struct{}

func (stubProvider) Discover(context.Context, []string) ([]ToolDef, error) {
	return nil, nil
}

func (stubProvider) Execute(context.Context, string, json.RawMessage) (json.RawMessage, error) {
	return nil, nil
}

func TestStartRequestJSONDoesNotCarryProvider(t *testing.T) {
	data, err := json.Marshal(StartRequest{FrontID: "cli", UserID: "u1", Text: "hi", Tools: stubProvider{}})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "tool") {
		t.Fatalf("start request JSON leaks the provider field: %s", data)
	}
}

func TestStopReasonKnown(t *testing.T) {
	for _, reason := range []StopReason{
		StopReasonCompleted, StopReasonBudget, StopReasonCancelled,
		StopReasonLLMError, StopReasonStorageError, StopReasonInternalError,
	} {
		if !reason.Known() {
			t.Errorf("reason %q is not known", reason)
		}
	}
	for _, reason := range []StopReason{"", "mystery", "COMPLETED"} {
		if reason.Known() {
			t.Errorf("reason %q is known", reason)
		}
	}
}

// Запись результата без причины читается пустой причиной: поле аддитивно.
func TestSessionResultWithoutReasonReadsAsUnclassified(t *testing.T) {
	legacy := `{"status":"cancelled","turns":2,"cost_usd":0.25,"tool_calls":1,"input_tokens":10,` +
		`"output_tokens":5,"reasoning_tokens":0,"cache_read_tokens":0,"cache_write_tokens":0}`
	var result SessionResult
	if err := json.Unmarshal([]byte(legacy), &result); err != nil {
		t.Fatalf("decode legacy result: %v", err)
	}
	if result.Status != StatusCancelled || result.Reason != "" || result.Reason.Known() || result.BudgetResource != "" {
		t.Fatalf("legacy result = %+v, want an empty unclassified reason", result)
	}
	data, err := json.Marshal(SessionResult{Status: StatusFailed, Reason: StopReasonBudget, BudgetResource: ResourceTurns})
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"reason":"budget"`, `"budget_resource":"turns"`} {
		if !strings.Contains(string(data), want) {
			t.Fatalf("result JSON %s misses %s", data, want)
		}
	}
	empty, err := json.Marshal(SessionResult{Status: StatusSucceeded})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(empty), `"reason":`) || strings.Contains(string(empty), `"budget_resource":`) {
		t.Fatalf("empty reason is not omitted: %s", empty)
	}
}

func TestInteractionEventRoundTripKeepsKindAndPayload(t *testing.T) {
	payload := json.RawMessage(`{"plan":"restart nginx"}`)
	want := Event{
		SessionID: "session-1", Kind: EventInteraction,
		Interaction: &Interaction{ID: "call-1", Kind: "approval", Title: "Approve", Payload: payload},
	}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got Event
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if got.Interaction == nil || got.Interaction.Kind != "approval" || string(got.Interaction.Payload) != string(payload) {
		t.Fatalf("round trip interaction = %+v", got.Interaction)
	}
}

func TestInteractionWithoutKindAndPayloadOmitsFields(t *testing.T) {
	interaction, err := json.Marshal(Interaction{ID: "call-1", Title: "Question"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(interaction), `"kind"`) || strings.Contains(string(interaction), `"payload"`) {
		t.Fatalf("empty kind and payload are serialized: %s", interaction)
	}
	reply, err := json.Marshal(Reply{Declined: true})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(reply), `"payload"`) {
		t.Fatalf("empty payload is serialized: %s", reply)
	}
}

func TestReplyRoundTripKeepsPayload(t *testing.T) {
	want := Reply{Payload: json.RawMessage(`{"approved":true}`)}
	data, err := json.Marshal(want)
	if err != nil {
		t.Fatal(err)
	}
	var got Reply
	if err := json.Unmarshal(data, &got); err != nil {
		t.Fatal(err)
	}
	if string(got.Payload) != string(want.Payload) {
		t.Fatalf("round trip payload = %s", got.Payload)
	}
}

func TestToolDefControlMarkIsSerializedOnlyWhenSet(t *testing.T) {
	plain, err := json.Marshal(ToolDef{Name: "search"})
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(plain), `"control"`) {
		t.Fatalf("plain tool is marked control: %s", plain)
	}
	control, err := json.Marshal(ToolDef{Name: "request_approval", Control: true})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(control), `"control":true`) {
		t.Fatalf("control mark is lost: %s", control)
	}
	var decoded ToolDef
	if err := json.Unmarshal(control, &decoded); err != nil {
		t.Fatal(err)
	}
	if !decoded.Control {
		t.Fatalf("decoded tool lost the control mark: %+v", decoded)
	}
}

func TestOptionsJSONKeepsOnlyEnabledSwitches(t *testing.T) {
	empty, err := json.Marshal(Options{})
	if err != nil {
		t.Fatal(err)
	}
	if string(empty) != "{}" {
		t.Fatalf("zero options = %s, want an empty object", empty)
	}
	data, err := json.Marshal(Options{DisableAskUser: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"disable_ask_user":true}` {
		t.Fatalf("options with a switch = %s", data)
	}
	data, err = json.Marshal(Options{SkipInvalidProviderTools: true})
	if err != nil {
		t.Fatal(err)
	}
	if string(data) != `{"skip_invalid_provider_tools":true}` {
		t.Fatalf("options with the skip switch = %s", data)
	}
	var decoded Options
	if err := json.Unmarshal([]byte(`{"disable_ask_user":true,"skip_invalid_provider_tools":true}`), &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded != (Options{DisableAskUser: true, SkipInvalidProviderTools: true}) {
		t.Fatalf("decoded options = %+v", decoded)
	}
}

func TestStartRequestAndStateCarrySessionOptions(t *testing.T) {
	request := StartRequest{FrontID: "cli", UserID: "u1", Text: "hi"}
	data, err := json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "options") {
		t.Fatalf("start request without options writes the field: %s", data)
	}
	request.Options = &Options{DisableAskUser: true}
	data, err = json.Marshal(request)
	if err != nil {
		t.Fatal(err)
	}
	var decodedRequest StartRequest
	if err := json.Unmarshal(data, &decodedRequest); err != nil {
		t.Fatal(err)
	}
	if decodedRequest.Options == nil || !decodedRequest.Options.DisableAskUser || decodedRequest.Options.SkipInvalidProviderTools {
		t.Fatalf("decoded request options = %+v", decodedRequest.Options)
	}

	state := SessionState{ID: "s1", Options: &Options{}}
	data, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"options":{}`) {
		t.Fatalf("state with an explicit empty group = %s", data)
	}
	state = SessionState{ID: "s1"}
	data, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(data), "options") {
		t.Fatalf("state without a group writes the field: %s", data)
	}
	state = SessionState{ID: "s1", Options: &Options{SkipInvalidProviderTools: true}}
	data, err = json.Marshal(state)
	if err != nil {
		t.Fatal(err)
	}
	var decodedState SessionState
	if err := json.Unmarshal(data, &decodedState); err != nil {
		t.Fatal(err)
	}
	if decodedState.Options == nil || !decodedState.Options.SkipInvalidProviderTools || decodedState.Options.DisableAskUser {
		t.Fatalf("decoded state options = %+v", decodedState.Options)
	}
	var legacy SessionState
	if err := json.Unmarshal([]byte(`{"id":"s1","status":"waiting"}`), &legacy); err != nil {
		t.Fatal(err)
	}
	if legacy.Options != nil {
		t.Fatalf("state without options decoded as %+v", legacy.Options)
	}
}

func TestTypedEventFieldsJSONShape(t *testing.T) {
	data, err := json.Marshal(Event{
		SessionID: "s1", Kind: EventBudget, Text: "Turn limit is almost exhausted.",
		Budget: &BudgetEvent{Resource: ResourceTurns, Limit: 5, Used: 5},
	})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(data), `"budget":{"resource":"turns","limit":5,"used":5}`) {
		t.Fatalf("budget event JSON = %s", data)
	}
	warning, err := json.Marshal(Event{SessionID: "s1", Kind: EventWarning, WarningCode: WarningReplyNotWaiting})
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(warning), `"warning_code":"reply_not_waiting"`) {
		t.Fatalf("warning event JSON = %s", warning)
	}
	var plain Event
	if err := json.Unmarshal([]byte(`{"session_id":"s1","kind":"status"}`), &plain); err != nil {
		t.Fatal(err)
	}
	if plain.Budget != nil || plain.WarningCode != "" {
		t.Fatalf("empty typed fields decoded: %+v", plain)
	}
}

func TestReplyJSONShapeIsStable(t *testing.T) {
	data, err := json.Marshal(Reply{
		Text: "my answer", Answers: []Answer{{QuestionID: "q1", Values: []string{"red"}}},
		Payload: json.RawMessage(`{"ok":true}`), Declined: true, Cancel: true,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, fragment := range []string{`"text":"my answer"`, `"answers":[{"question_id":"q1","values":["red"]}]`, `"payload":{"ok":true}`, `"declined":true`, `"cancel":true`} {
		if !strings.Contains(string(data), fragment) {
			t.Fatalf("reply JSON %s misses %s", data, fragment)
		}
	}
	var decoded Reply
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatal(err)
	}
	if decoded.Text != "my answer" || !decoded.Declined || !decoded.Cancel || string(decoded.Payload) != `{"ok":true}` {
		t.Fatalf("reply round trip = %+v", decoded)
	}
}
