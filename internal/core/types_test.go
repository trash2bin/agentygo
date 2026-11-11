package core

import (
	"encoding/json"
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
