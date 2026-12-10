// Номер фиксации: ядро двигает его на каждой записи состояния и продолжает с
// прочитанного из store значения, чтобы store мог отличить повтор от новой записи.
package agentengine

import (
	"context"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

func commitNumbers(states []core.SessionState) []int64 {
	numbers := make([]int64, 0, len(states))
	for _, state := range states {
		numbers = append(numbers, state.CommitSeq)
	}
	return numbers
}

func assertContiguousFrom(t *testing.T, states []core.SessionState, first int64) {
	t.Helper()
	for i, state := range states {
		if want := first + int64(i); state.CommitSeq != want {
			t.Fatalf("commit %d carried seq %d, want %d: %v", i, state.CommitSeq, want, commitNumbers(states))
		}
	}
}

func TestCommitSequenceGrowsByOnePerWrite(t *testing.T) {
	storage := &countingStore{Memory: testMemoryStore()}
	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("done")}}}
	service := newStoreService(t, storage, model)
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-seq", Text: "hello"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventCompleted)

	saved := storage.savedStates()
	if len(saved) < 3 {
		t.Fatalf("commits = %d, want at least the start, the user message and the answer", len(saved))
	}
	assertContiguousFrom(t, saved, 1)
	// записанные попытки ещё ничего не значит: store мог отвергнуть их все
	loaded, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if last := saved[len(saved)-1].CommitSeq; loaded.CommitSeq != last {
		t.Fatalf("stored seq = %d, want the last committed %d: commits were rejected", loaded.CommitSeq, last)
	}
}

func TestCommitSequenceContinuesFromStoredState(t *testing.T) {
	storage := &countingStore{Memory: testMemoryStore()}
	state := storedParkedState()
	state.CommitSeq = 41
	commitState(t, storage, state, storedParkedHistory())

	model := &llm.ScriptedClient{Responses: []llm.Response{{Message: answerMessage("restored")}}}
	service := newStoreService(t, storage, model)
	attached, err := service.Attach(context.Background(), state.ID, "u1")
	if err != nil {
		t.Fatalf("attach: %v", err)
	}
	readKind(t, attached.Events, core.EventInteraction)
	if err := service.Reply(context.Background(), attached.ID, core.Reply{Answers: []core.Answer{{QuestionID: "q", Text: "any"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, attached.Events, core.EventCompleted)

	after := storage.savedStates()[1:]
	if len(after) == 0 {
		t.Fatal("attached session committed nothing")
	}
	assertContiguousFrom(t, after, 42)
}

func TestCommitSequenceMovesOnMessageLessCommits(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: askUserCall("ask-1")},
		{Message: answerMessage("done")},
	}}
	storage := &countingStore{Memory: testMemoryStore()}
	service := newStoreService(t, storage, model)
	parked := startParked(t, service, "u-seq-park")

	saved := storage.savedStates()
	pause := saved[len(saved)-1]
	if pause.Status != core.StatusWaiting || pause.PendingInput == nil {
		t.Fatalf("last commit before the reply = %+v, want the pause", pause)
	}
	if previous := saved[len(saved)-2]; pause.CommitSeq <= previous.CommitSeq {
		t.Fatalf("pause commit seq %d is not after %d: %v", pause.CommitSeq, previous.CommitSeq, commitNumbers(saved))
	}

	if err := service.Reply(context.Background(), parked.ID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "any"}}}); err != nil {
		t.Fatalf("reply: %v", err)
	}
	readKind(t, parked.Events, core.EventCompleted)
	final := storage.savedStates()
	last := final[len(final)-1]
	if last.Status != core.StatusSucceeded || last.CommitSeq <= pause.CommitSeq {
		t.Fatalf("final commit = %+v, want a seq after the pause %d", last, pause.CommitSeq)
	}
}
