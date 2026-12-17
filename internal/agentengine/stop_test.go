package agentengine

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
)

func TestParkedSessionWithoutProcessIsDetached(t *testing.T) {
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-detached", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Reply(context.Background(), session.ID, "u-park-detached", core.Reply{Text: "computers"}); !errors.Is(err, ErrSessionDetached) {
		t.Fatalf("reply without attached front = %v, want ErrSessionDetached", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusWaiting || state.PendingInput == nil {
		t.Errorf("detached pause = status %q pending %v, want untouched waiting with pending input", state.Status, state.PendingInput)
	}
}

func TestParkedSessionExpiresWithoutProcess(t *testing.T) {
	const ttl = 40 * time.Millisecond
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	service.deps.Loop.ParkingTTLMillis = ttl.Milliseconds()
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-expiry-restart", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	time.Sleep(3 * ttl)
	if err := restarted.Reply(context.Background(), session.ID, "u-park-expiry-restart", core.Reply{Text: "computers"}); !errors.Is(err, ErrSessionExpired) {
		t.Errorf("reply after expiry without attached front = %v, want ErrSessionExpired", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusExpired {
		t.Errorf("expired status = %q, want %q", state.Status, core.StatusExpired)
	}
	if state.PendingInput != nil || state.ExpiresAtUnixMillis != 0 {
		t.Errorf("expired detached pause keeps state: pending=%v expires=%d", state.PendingInput, state.ExpiresAtUnixMillis)
	}
}

func TestParkedSessionStopWithoutProcessCancels(t *testing.T) {
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-stop-restart", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Stop(context.Background(), session.ID, "u-park-stop-restart"); err != nil {
		t.Fatalf("stop without attached front: %v", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusCancelled {
		t.Errorf("stopped detached pause = status %q, want %q", state.Status, core.StatusCancelled)
	}
	if state.PendingInput != nil {
		t.Errorf("cancelled detached pause keeps pending input: %+v", state.PendingInput)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.StatusCancelled {
		t.Fatalf("session records = %+v, want one cancelled record", records)
	}
	if records[0].Result.Reason != core.StopReasonCancelled {
		t.Fatalf("detached stop reason = %q, want cancelled", records[0].Result.Reason)
	}
	if err := restarted.Stop(context.Background(), session.ID, "u-park-stop-restart"); !errors.Is(err, ErrSessionFinished) {
		t.Errorf("repeated stop without process = %v, want ErrSessionFinished", err)
	}
	if records := storage.SessionRecords(); len(records) != 1 {
		t.Errorf("repeated stop wrote %d records, want the single one", len(records))
	}
}

// Отмена уже возобновлённой сессии завершает её как cancelled, а не failed:
// захват паузы отменой проигран, но loop продолжает работу, и отмена идёт в него.
func TestStopAfterResumeStartCancelsLoop(t *testing.T) {
	client := newResumeClient()
	storage := testMemoryStore()
	service, session := parkedResuming(t, client, storage)
	if err := service.Stop(context.Background(), session.ID, "u-contract-resume"); err != nil {
		t.Fatalf("stop a resumed session: %v", err)
	}

	kinds := drainKinds(t, session.Events)
	for _, kind := range kinds {
		if kind == core.EventFailed {
			t.Fatalf("cancel of a resumed session closed the stream as failed: %v", kinds)
		}
	}
	if len(kinds) == 0 || kinds[len(kinds)-1] != core.EventCancelled {
		t.Fatalf("stream kinds = %v, want the cancelled kind as the last event before the close", kinds)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load final state: %v", err)
	}
	if state.Status != core.StatusCancelled {
		t.Errorf("stored status = %q, want %q", state.Status, core.StatusCancelled)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.StatusCancelled {
		t.Errorf("session result records = %+v, want one cancelled record", records)
	}
}

// Отмена, проигравшая захват, не возвращает успех молча: сессия обязана
// дойти до терминального состояния, а не остаться в ожидании или за работой.
func TestStopLosingCaptureReachesTerminalState(t *testing.T) {
	storage := testMemoryStore()
	service, session := parkedResuming(t, newResumeClient(), storage)
	if err := service.Stop(context.Background(), session.ID, "u-contract-resume"); err != nil {
		t.Fatalf("stop a resumed session: %v", err)
	}

	terminal := awaitCondition(5*time.Second, func() bool {
		state, err := storage.LoadState(context.Background(), session.ID)
		if err != nil {
			return false
		}
		return state.Status != core.StatusWaiting && state.Status != core.StatusRunning
	})
	if !terminal {
		state, _ := storage.LoadState(context.Background(), session.ID)
		t.Fatalf("cancellation returned success while the session stayed %q", state.Status)
	}
	drainKinds(t, session.Events)
}

// Серия одновременных Reply и Stop: сессия всегда доходит до терминального
// состояния, пауза не остаётся висеть, второй ответ отклоняется.
func TestConcurrentReplyAndStopTerminatesSession(t *testing.T) {
	const iterations = 100
	for i := range iterations {
		client := newResumeClient()
		storage := testMemoryStore()
		service := newStoreService(t, storage, client)
		userID := fmt.Sprintf("u-contract-race-%d", i)
		session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: userID, Text: "find a laptop"})
		if err != nil {
			t.Fatalf("iteration %d: start: %v", i, err)
		}
		readKind(t, session.Events, core.EventInteraction)
		go func() {
			for range session.Events {
			}
		}()

		replies := make(chan error, 2)
		stop := make(chan error, 1)
		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				<-start
				replies <- service.Reply(context.Background(), session.ID, userID, core.Reply{Answers: []core.Answer{{QuestionID: "category", Text: "computers"}}})
			})
		}
		wg.Go(func() {
			<-client.resumed
			stop <- service.Stop(context.Background(), session.ID, userID)
		})
		close(start)
		wg.Wait()
		close(replies)
		close(stop)

		if err := <-stop; err != nil {
			t.Fatalf("iteration %d: stop: %v", i, err)
		}
		accepted := 0
		for err := range replies {
			switch {
			case err == nil:
				accepted++
			case errors.Is(err, ErrReplyAlreadySubmitted):
			case errors.Is(err, ErrSessionNotFound):
			default:
				t.Fatalf("iteration %d: reply error = %v, want a rejection", i, err)
			}
		}
		if accepted != 1 {
			t.Fatalf("iteration %d: %d replies were accepted, want exactly one", i, accepted)
		}

		terminal := awaitCondition(5*time.Second, func() bool {
			state, err := storage.LoadState(context.Background(), session.ID)
			if err != nil || state.Status == core.StatusWaiting || state.Status == core.StatusRunning {
				return false
			}
			return len(storage.SessionRecords()) == 1
		})
		if !terminal {
			state, _ := storage.LoadState(context.Background(), session.ID)
			t.Fatalf("iteration %d: session stayed %q with %d result records after a concurrent reply and stop",
				i, state.Status, len(storage.SessionRecords()))
		}
		state, err := storage.LoadState(context.Background(), session.ID)
		if err != nil {
			t.Fatalf("iteration %d: load state: %v", i, err)
		}
		if state.Status != core.StatusCancelled {
			t.Errorf("iteration %d: status = %q, want %q", i, state.Status, core.StatusCancelled)
		}
		records := storage.SessionRecords()
		if len(records) != 1 {
			t.Fatalf("iteration %d: session result records = %d, want 1", i, len(records))
		}
	}
}

func TestServiceStopCancelsAnActiveModelCall(t *testing.T) {
	provider := &fakeProvider{}
	client := &blockingClient{started: make(chan struct{})}
	service := newTestService(t, client, provider, testMemoryStore())
	_ = service.RegisterFront("cli")
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u6", Text: "hello"})
	if err != nil {
		t.Fatal(err)
	}
	select {
	case <-client.started:
	case <-time.After(time.Second):
		t.Fatal("model call did not start")
	}
	if err := service.Stop(context.Background(), session.ID, "u6"); err != nil {
		t.Fatal(err)
	}
	readKind(t, session.Events, core.EventCancelled)
}

func TestStopClosesOrphanedRunningSession(t *testing.T) {
	storage := testMemoryStore()
	state := core.SessionState{
		ID: "s-orphan", UserID: "u-orphan-run", ConversationID: "c-orphan-run",
		Status: core.StatusRunning, Turns: 3, ToolCalls: 2, ToolCounts: map[string]int{"search_market": 2},
		Usage: core.Usage{
			InputTokens: 100, OutputTokens: 40, ReasoningTokens: 7,
			CacheReadTokens: 5, CacheWriteTokens: 3, CostUSD: 0.25,
		},
		Budget:    core.Budget{Model: "m", Pool: "free", MaxTurns: 5, MaxDurationMillis: 60_000},
		CommitSeq: 4,
	}
	seedStoredPause(t, storage, state, nil)
	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Stop(context.Background(), state.ID, "u-orphan-run"); err != nil {
		t.Fatalf("stop an orphaned running session: %v", err)
	}

	loaded, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Status != core.StatusCancelled {
		t.Errorf("stopped orphan status = %q, want %q", loaded.Status, core.StatusCancelled)
	}
	if loaded.PendingInput != nil || loaded.PendingCallID != "" {
		t.Errorf("stopped orphan keeps pending input: %+v", loaded.PendingInput)
	}
	if loaded.Turns != state.Turns || loaded.ToolCalls != state.ToolCalls || loaded.Usage != state.Usage {
		t.Errorf("stopped orphan counters = turns %d calls %d usage %+v, want the stored ones", loaded.Turns, loaded.ToolCalls, loaded.Usage)
	}
	records := storage.SessionRecords()
	if len(records) != 1 {
		t.Fatalf("session records = %d, want one cancelled record", len(records))
	}
	result := records[0].Result
	if result.Status != core.StatusCancelled || result.Turns != state.Turns || result.ToolCalls != state.ToolCalls {
		t.Errorf("result = %+v, want a cancelled outcome with the stored counters", result)
	}
	if result.CostUSD != state.Usage.CostUSD || result.InputTokens != state.Usage.InputTokens || result.OutputTokens != state.Usage.OutputTokens {
		t.Errorf("result usage = %+v, want the stored usage", result)
	}

	if err := restarted.Stop(context.Background(), state.ID, "u-orphan-run"); !errors.Is(err, ErrSessionFinished) {
		t.Errorf("repeated stop = %v, want ErrSessionFinished", err)
	}
	if records := storage.SessionRecords(); len(records) != 1 {
		t.Errorf("repeated stop wrote %d records, want the single one", len(records))
	}
}

func TestStopRejectsTerminalSession(t *testing.T) {
	storage := testMemoryStore()
	state := core.SessionState{
		ID: "s-finished", UserID: "u-finished", ConversationID: "c-finished",
		Status: core.StatusSucceeded, Turns: 1,
		Budget: core.Budget{Model: "m", Pool: "free", MaxTurns: 2, MaxDurationMillis: 60_000},
	}
	seedStoredPause(t, storage, state, nil)
	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Stop(context.Background(), state.ID, "u-finished"); !errors.Is(err, ErrSessionFinished) {
		t.Fatalf("stop a finished session = %v, want ErrSessionFinished", err)
	}
	loaded, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Status != core.StatusSucceeded {
		t.Errorf("finished session status = %q, want it untouched", loaded.Status)
	}
	if records := storage.SessionRecords(); len(records) != 0 {
		t.Errorf("stop of a finished session wrote records: %+v", records)
	}
	if err := restarted.Stop(context.Background(), "s-missing", "u-finished"); !errors.Is(err, ErrSessionNotFound) {
		t.Errorf("stop of a missing session = %v, want ErrSessionNotFound", err)
	}
}

func TestDetachedReplyCancelWritesResult(t *testing.T) {
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-cancel-reply", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	if err := restarted.Reply(context.Background(), session.ID, "u-park-cancel-reply", core.Reply{Cancel: true}); err != nil {
		t.Fatalf("cancel detached pause by reply: %v", err)
	}
	state, err := storage.LoadState(context.Background(), session.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if state.Status != core.StatusCancelled || state.PendingInput != nil {
		t.Errorf("cancelled detached pause = status %q pending %+v, want cancelled without pending", state.Status, state.PendingInput)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].Result.Status != core.StatusCancelled {
		t.Fatalf("session records = %+v, want one cancelled record", records)
	}
	if records[0].Result.Reason != core.StopReasonCancelled {
		t.Fatalf("detached stop reason = %q, want cancelled", records[0].Result.Reason)
	}
}

func TestConcurrentDetachedCancelWritesOneResult(t *testing.T) {
	service, storage := newParkedService(t, &llm.ScriptedClient{Responses: []llm.Response{{Message: askUserCall("ask-1")}}})
	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-park-cancel-race", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	waitParked(t, storage, session.ID, 2*time.Second)

	restarted := newStoreService(t, storage, &llm.ScriptedClient{})
	errs := make(chan error, 2)
	var wg sync.WaitGroup
	wg.Add(2)
	go func() {
		defer wg.Done()
		errs <- restarted.Reply(context.Background(), session.ID, "u-park-cancel-race", core.Reply{Cancel: true})
	}()
	go func() {
		defer wg.Done()
		errs <- restarted.Stop(context.Background(), session.ID, "u-park-cancel-race")
	}()
	wg.Wait()
	close(errs)
	succeeded := 0
	for err := range errs {
		switch {
		case err == nil:
			succeeded++
		case errors.Is(err, ErrSessionFinished), errors.Is(err, ErrSessionNotFound):
		default:
			t.Errorf("concurrent cancel error = %v, want nil or a finished-session error", err)
		}
	}
	if succeeded != 1 {
		t.Errorf("successful cancels = %d, want 1", succeeded)
	}
	if records := storage.SessionRecords(); len(records) != 1 {
		t.Fatalf("session records = %d (%+v), want exactly one", len(records), records)
	}
}
