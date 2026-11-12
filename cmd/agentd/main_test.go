package main

import (
	"bytes"
	"strings"
	"testing"

	"market-agent/internal/agent"
	"market-agent/internal/core"
)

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
