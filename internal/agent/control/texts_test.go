package control

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"market-agent/internal/core"
	"market-agent/prompts"
)

// requireEnglish — модель читает tool_result как есть: кириллица здесь регрессия контракта.
func requireEnglish(t *testing.T, text string) {
	t.Helper()
	if text == "" {
		t.Fatal("text is empty")
	}
	for _, r := range text {
		if r >= 0x400 && r <= 0x4FF {
			t.Fatalf("text contains Cyrillic: %q", text)
		}
	}
}

func TestAskUserDescriptionIsEnglishFromPrompts(t *testing.T) {
	want, err := prompts.AskUserDescription(prompts.AskUserDescriptionInput{})
	if err != nil {
		t.Fatalf("render description: %v", err)
	}
	definition, ok := newControlRegistry(t, &fakeSession{}).Definition("ask_user")
	if !ok {
		t.Fatal("ask_user is not registered")
	}
	requireEnglish(t, definition.Description)
	if definition.Description != want {
		t.Fatalf("description is not taken from prompts:\ngot=%q\nwant=%q", definition.Description, want)
	}
}

func TestAskUserErrorResultsAreEnglishFromPrompts(t *testing.T) {
	cause := errors.New("cause")
	cases := []struct {
		name    string
		session *fakeSession
		render  func() (string, error)
	}{
		{
			name:    "BeginWait",
			session: &fakeSession{beginErr: cause},
			render:  func() (string, error) { return prompts.ControlErrSaveWait(prompts.ControlErrSaveWaitInput{}) },
		},
		{
			name:    "Deliver",
			session: &fakeSession{deliverErr: cause},
			render:  func() (string, error) { return prompts.ControlErrDeliver(prompts.ControlErrDeliverInput{}) },
		},
		{
			name:    "WaitReply",
			session: &fakeSession{waitErr: cause},
			render:  func() (string, error) { return prompts.ControlErrWaitCancelled(prompts.ControlErrWaitCancelledInput{}) },
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			prefix, err := tc.render()
			if err != nil {
				t.Fatalf("render prompt: %v", err)
			}
			result, err := newControlRegistry(t, tc.session).Execute(context.Background(), core.ToolCall{
				ID:        "ask-1",
				Name:      "ask_user",
				Arguments: json.RawMessage(`{"questions":[{"id":"q","kind":"text","title":"Question?"}]}`),
			})
			if err == nil {
				t.Fatal("handler error is not reported")
			}
			if !errors.Is(err, cause) {
				t.Fatalf("cause is not wrapped: %v", err)
			}
			requireEnglish(t, result.Error)
			want := prefix + ": " + cause.Error()
			if result.Error != want {
				t.Fatalf("error result is not taken from prompts:\ngot=%q\nwant=%q", result.Error, want)
			}
			if err.Error() != want {
				t.Fatalf("returned error and tool result diverge:\ngot=%q\nwant=%q", err, want)
			}
		})
	}
}
