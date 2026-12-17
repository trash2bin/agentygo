package store

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/trash2bin/agentygo/core"
)

func TestResolveBudgetUsesDefaultForUnknownUser(t *testing.T) {
	defaultBudget := core.Budget{MaxTurns: 4, MaxToolCalls: 7, MaxDurationMillis: 1000, Model: "gpt-6-luna", ModelFallbacks: []string{"gpt-6.1-terra"}, Pool: "paid"}
	storage := NewMemory(defaultBudget)
	got, err := storage.ResolveBudget(context.Background(), "unknown")
	if err != nil {
		t.Fatal(err)
	}
	if got.Model != defaultBudget.Model || got.MaxTurns != defaultBudget.MaxTurns {
		t.Fatalf("resolved budget = %+v, want %+v", got, defaultBudget)
	}
	got.ModelFallbacks[0] = "changed"
	again, _ := storage.ResolveBudget(context.Background(), "unknown")
	if again.ModelFallbacks[0] != "gpt-6.1-terra" || again.Pool != "paid" {
		t.Fatal("returned budget mutated stored default")
	}
}

func TestLoadDefaultBudgetRejectsIncompleteConfig(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	if err := os.WriteFile(path, []byte(`{"max_turns":1}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDefaultBudget(path); err == nil {
		t.Fatal("incomplete budget was accepted")
	}
}

// Неположительные ресурсы означают «без лимита»: конфиг принимает их как есть.
func TestLoadDefaultBudgetAcceptsUnlimitedResources(t *testing.T) {
	path := filepath.Join(t.TempDir(), "plan.json")
	body := `{"max_turns":3,"model":"fake","pool":"free","max_cost_usd":0,"max_duration_ms":60000,"max_tool_calls":0}`
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	budget, err := LoadDefaultBudget(path)
	if err != nil {
		t.Fatalf("unlimited resources were rejected: %v", err)
	}
	if budget.MaxTurns != 3 || budget.MaxDurationMillis != 60000 || budget.MaxToolCalls != 0 {
		t.Fatalf("budget = %+v, want the unlimited sentinels preserved", budget)
	}
}

func TestLoadDefaultBudgetPreservesFallbackOrder(t *testing.T) {
	budget, err := LoadDefaultBudget("testdata/default-plan.json")
	if err != nil {
		t.Fatal(err)
	}
	if len(budget.ModelFallbacks) != 2 || budget.ModelFallbacks[0] != "nvidia/nemotron-3.5-lightning-30b-a3b" || budget.ModelFallbacks[1] != "openai/gpt-6-luna" {
		t.Fatalf("model fallbacks = %v", budget.ModelFallbacks)
	}
	if budget.Pool != "free" {
		t.Fatalf("budget pool = %q, want free", budget.Pool)
	}
}

func resumeState() core.SessionState {
	return core.SessionState{
		ID:             "s1",
		UserID:         "u1",
		ConversationID: "c1",
		Status:         core.StatusWaiting,
		Budget:         core.Budget{MaxTurns: 5, MaxToolCalls: 10, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
		Turns:          2,
		ToolCalls:      3,
		ToolCounts:     map[string]int{"search_market": 3},
		Usage:          core.Usage{InputTokens: 7, OutputTokens: 5, CostUSD: 0.25},
		ActiveMillis:   1234,
		Sources:        []string{"demo"},
		PendingInput:   &core.Interaction{ID: "ask-1", FreeText: []core.FreeTextQuestion{{ID: "q", Title: "Question?"}}},
		PendingCallID:  "ask-1",
		SystemPrompt:   "PERSONA",
		UpdatedAtUnix:  42,
	}
}

// Список диалогов упорядочен по последней активности: дописывание истории
// двигает диалог наверх, чужие диалоги в список не попадают.
func TestListConversationsOrderedByLastActivity(t *testing.T) {
	memory := NewMemory(core.Budget{})
	ctx := context.Background()
	old := core.Conversation{ID: "c-old", UserID: "u1", CreatedAtUnix: 100, UpdatedAtUnixMillis: 100_000}
	fresh := core.Conversation{ID: "c-fresh", UserID: "u1", CreatedAtUnix: 200, UpdatedAtUnixMillis: 200_000}
	foreign := core.Conversation{ID: "c-foreign", UserID: "u2", CreatedAtUnix: 300, UpdatedAtUnixMillis: 300_000}
	for _, conversation := range []core.Conversation{old, fresh, foreign} {
		if err := memory.CreateConversation(ctx, conversation); err != nil {
			t.Fatalf("create conversation: %v", err)
		}
	}
	listed, err := memory.ListConversations(ctx, "u1")
	if err != nil {
		t.Fatalf("list conversations: %v", err)
	}
	if len(listed) != 2 || listed[0].ID != "c-fresh" || listed[1].ID != "c-old" {
		t.Fatalf("listed = %+v, want the fresh conversation first and no foreign one", listed)
	}
	time.Sleep(3 * time.Millisecond)
	activity := core.SessionState{
		ID: "s1", UserID: "u1", ConversationID: old.ID, Status: core.StatusRunning,
		Budget: core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"},
	}
	messages := []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}}
	if err := memory.CommitTurn(ctx, activity, messages); err != nil {
		t.Fatalf("commit turn: %v", err)
	}
	reloaded, err := memory.LoadConversation(ctx, old.ID)
	if err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if reloaded.UpdatedAtUnixMillis <= fresh.UpdatedAtUnixMillis {
		t.Fatalf("updated at = %d, want a bump after appending history (fresh = %d)",
			reloaded.UpdatedAtUnixMillis, fresh.UpdatedAtUnixMillis)
	}
	listed, err = memory.ListConversations(ctx, "u1")
	if err != nil {
		t.Fatalf("list conversations after append: %v", err)
	}
	if listed[0].ID != "c-old" {
		t.Fatalf("listed = %+v, want the active conversation first", listed)
	}
}

func TestStateRoundTripKeepsResumeFields(t *testing.T) {
	storage := NewMemory(core.Budget{MaxTurns: 1, MaxDurationMillis: 1, Model: "fake", Pool: "free"})
	want := resumeState()
	if err := storage.CommitTurn(context.Background(), want, nil); err != nil {
		t.Fatal(err)
	}
	got, err := storage.LoadState(context.Background(), want.ID)
	if err != nil {
		t.Fatal(err)
	}
	if got.Turns != want.Turns || got.ToolCalls != want.ToolCalls || got.ActiveMillis != want.ActiveMillis {
		t.Fatalf("counters lost: %+v", got)
	}
	if got.ToolCounts["search_market"] != 3 {
		t.Fatalf("tool counts lost: %+v", got.ToolCounts)
	}
	if got.Usage != want.Usage {
		t.Fatalf("usage lost: %+v", got.Usage)
	}
	if len(got.Sources) != 1 || got.Sources[0] != "demo" {
		t.Fatalf("sources lost: %+v", got.Sources)
	}
	if got.PendingCallID != want.PendingCallID || got.PendingInput == nil {
		t.Fatalf("pending call lost: %+v", got)
	}
	if got.SystemPrompt != want.SystemPrompt {
		t.Fatalf("system prompt lost: %q, want %q", got.SystemPrompt, want.SystemPrompt)
	}

	got.ToolCounts["search_market"] = 99
	got.Sources[0] = "changed"
	again, err := storage.LoadState(context.Background(), want.ID)
	if err != nil {
		t.Fatal(err)
	}
	if again.ToolCounts["search_market"] != 3 || again.Sources[0] != "demo" {
		t.Fatalf("stored state was mutated through the returned copy: %+v", again)
	}
}

func TestMemoryReadsLatestSessionAndUsage(t *testing.T) {
	storage := NewMemory(core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"})
	ctx := context.Background()
	first := resumeState()
	first.UpdatedAtUnix = 10
	second := resumeState()
	second.ID = "s2"
	second.UpdatedAtUnix = 20
	for _, state := range []core.SessionState{first, second} {
		if err := storage.CommitTurn(ctx, state, nil); err != nil {
			t.Fatalf("commit state: %v", err)
		}
	}
	latest, err := storage.LatestSession(ctx, "c1")
	if err != nil || latest.ID != "s2" {
		t.Fatalf("latest session = %+v, %v", latest, err)
	}
	if _, err := storage.LatestSession(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("latest of an unknown dialog = %v, want ErrNotFound", err)
	}
	for _, record := range []UsageRecord{
		{SessionID: "s1", Usage: core.Usage{InputTokens: 3}},
		{SessionID: "s2", Usage: core.Usage{InputTokens: 5}},
		{SessionID: "s1", Usage: core.Usage{InputTokens: 7}},
	} {
		if err := storage.AppendUsage(ctx, record); err != nil {
			t.Fatalf("append usage: %v", err)
		}
	}
	records, err := storage.LoadUsage(ctx, "s1")
	if err != nil || len(records) != 2 || records[0].Usage.InputTokens != 3 || records[1].Usage.InputTokens != 7 {
		t.Fatalf("usage of s1 = %+v, %v", records, err)
	}
}

// Фиксация с номером не больше сохранённого — повтор или отставший снимок — не
// применяется целиком: ни состояние, ни сообщения, ни время активности диалога.
// Кейсы «повтор» и «отставший снимок» продублированы с теми же именами в
// store/filestore/store_test.go: расхождение трактовки видно сразу.
func TestCommitSequenceRejectsRepeatAndStaleSnapshot(t *testing.T) {
	storage := NewMemory(core.Budget{})
	ctx := context.Background()
	if err := storage.CreateConversation(ctx, core.Conversation{ID: "c1", UserID: "u1"}); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	state := resumeState()
	state.CommitSeq = 2
	message := core.Message{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}
	if err := storage.CommitTurn(ctx, state, []core.Message{message}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	committed, err := storage.LoadConversation(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load conversation: %v", err)
	}

	if err := storage.CommitTurn(ctx, state, []core.Message{message}); err != nil {
		t.Fatalf("repeat commit = %v, want a silent no-op", err)
	}
	history, err := storage.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("history after the repeat = %d messages, want the single original", len(history))
	}

	stale := state
	stale.CommitSeq = 1
	stale.Turns = 1
	stale.ToolCounts = map[string]int{"search_market": 1}
	if err := storage.CommitTurn(ctx, stale, nil); err != nil {
		t.Fatalf("stale commit = %v, want a silent no-op", err)
	}
	loaded, err := storage.LoadState(ctx, state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Turns != state.Turns || loaded.ToolCounts["search_market"] != 3 || loaded.CommitSeq != state.CommitSeq {
		t.Fatalf("state after the stale snapshot = %+v, want the committed one", loaded)
	}
	history, err = storage.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 1 || history[0].Parts[0].Text != "hi" {
		t.Fatalf("history after the stale snapshot = %+v, want the committed one", history)
	}
	reloaded, err := storage.LoadConversation(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if reloaded.UpdatedAtUnixMillis != committed.UpdatedAtUnixMillis {
		t.Fatalf("conversation activity moved to %d by a rejected commit, want %d",
			reloaded.UpdatedAtUnixMillis, committed.UpdatedAtUnixMillis)
	}
}

// Сохранённого состояния ещё нет: применяется первая же фиксация, даже если
// она пришла с нулевым номером — так выглядит снимок из хранилища без поля. Она
// же заводит запись состояния: сообщение не может оказаться без неё.
func TestCommitSequenceAppliesFirstCommit(t *testing.T) {
	storage := NewMemory(core.Budget{})
	state := resumeState()
	if err := storage.CommitTurn(context.Background(), state, []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}}); err != nil {
		t.Fatalf("first commit: %v", err)
	}
	loaded, err := storage.LoadState(context.Background(), state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Turns != state.Turns || loaded.CommitSeq != state.CommitSeq {
		t.Fatalf("state after the first commit = %+v, want the committed one", loaded)
	}
	history, err := storage.LoadHistory(context.Background(), state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 1 || history[0].Parts[0].Text != "hi" {
		t.Fatalf("history after the first commit = %+v, want the single message", history)
	}
}

type memoryWithFailure struct {
	*Memory
	failNext bool
}

func (m *memoryWithFailure) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if m.failNext {
		m.failNext = false
		return errors.New("injected write failure")
	}
	return m.Memory.CommitTurn(ctx, state, messages)
}

// Неудачная фиксация сжигает номер: следующая приходит с большим и применяется.
func TestCommitSequenceAppliesAfterAFailedCommit(t *testing.T) {
	storage := &memoryWithFailure{Memory: NewMemory(core.Budget{})}
	ctx := context.Background()
	state := resumeState()
	state.CommitSeq = 1
	if err := storage.CommitTurn(ctx, state, []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "hi"}}}}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	lost := state
	lost.CommitSeq = 2
	lost.Turns = 3
	storage.failNext = true
	if err := storage.CommitTurn(ctx, lost, []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "lost"}}}}); err == nil {
		t.Fatal("commit marked as failing succeeded")
	}
	advanced := lost
	advanced.CommitSeq = 3
	advanced.Turns = 4
	if err := storage.CommitTurn(ctx, advanced, []core.Message{{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "second"}}}}); err != nil {
		t.Fatalf("commit after the gap: %v", err)
	}
	loaded, err := storage.LoadState(ctx, state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Turns != advanced.Turns || loaded.CommitSeq != advanced.CommitSeq {
		t.Fatalf("state after the gap = %+v, want %+v", loaded, advanced)
	}
	history, err := storage.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 2 || history[1].Parts[0].Text != "second" {
		t.Fatalf("history = %+v, want the failed commit absent and the next one appended", history)
	}
}

func TestLoadStateRejectsIncompleteState(t *testing.T) {
	storage := NewMemory(core.Budget{MaxTurns: 1, MaxDurationMillis: 1, Model: "fake", Pool: "free"})
	storage.states["broken"] = core.SessionState{ID: "broken", UserID: "u1", Status: "running"}
	if _, err := storage.LoadState(context.Background(), "broken"); err == nil {
		t.Fatal("state without a budget was loaded: resumption would start from zero counters")
	}
}

// Запись результата и usage не требует состояния сессии и диалога: эфемерная
// сессия оставляет только их.
func TestResultAndUsageDoNotNeedSessionState(t *testing.T) {
	storage := NewMemory(core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"})
	ctx := context.Background()
	if err := storage.AppendSession(ctx, SessionRecord{ID: "s1", UserID: "u1", Result: core.SessionResult{Status: core.StatusSucceeded}}); err != nil {
		t.Fatalf("append result: %v", err)
	}
	if err := storage.AppendUsage(ctx, UsageRecord{SessionID: "s1", Model: "fake", Usage: core.Usage{InputTokens: 4}}); err != nil {
		t.Fatalf("append usage: %v", err)
	}
	records := storage.SessionRecords()
	if len(records) != 1 || records[0].ID != "s1" || records[0].Result.Status != core.StatusSucceeded {
		t.Fatalf("session records = %+v", records)
	}
	usage, err := storage.LoadUsage(ctx, "s1")
	if err != nil || len(usage) != 1 || usage[0].Usage.InputTokens != 4 {
		t.Fatalf("usage of s1 = %+v, %v", usage, err)
	}
	if _, err := storage.LoadState(ctx, "s1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("state of a session without state = %v, want ErrNotFound", err)
	}
}

// Контекст модели по умолчанию совпадает с историей; чтение неизвестного диалога пусто.
func TestLoadContextReturnsHistory(t *testing.T) {
	storage := NewMemory(core.Budget{MaxTurns: 5, MaxDurationMillis: 1000, Model: "fake", Pool: "free"})
	ctx := context.Background()
	state := resumeState()
	state.Status = core.StatusRunning
	state.PendingInput = nil
	state.PendingCallID = ""
	messages := []core.Message{
		{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: "find a laptop"}}},
		{Role: core.RoleAssistant, Parts: []core.Part{{Kind: "text", Text: "looking"}}},
	}
	if err := storage.CommitTurn(ctx, state, messages); err != nil {
		t.Fatalf("commit: %v", err)
	}
	history, err := storage.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	contextMessages, err := storage.LoadContext(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load context: %v", err)
	}
	if len(contextMessages) != len(history) || len(contextMessages) != 2 {
		t.Fatalf("context = %+v, history = %+v, want the same two messages", contextMessages, history)
	}
	empty, err := storage.LoadContext(ctx, "missing")
	if err != nil || len(empty) != 0 {
		t.Fatalf("context of an unknown dialogue = %+v, %v, want empty", empty, err)
	}
}

// Снимок состояния с ожидающим вводом не разделяет полезную нагрузку с сохранённым
// состоянием: правка прочитанного запроса не меняет store.
func TestLoadStateClonesPendingKindAndPayload(t *testing.T) {
	memory := NewMemory(core.Budget{})
	ctx := context.Background()
	state := resumeState()
	payload := json.RawMessage(`{"plan":"restart nginx"}`)
	state.PendingInput = &core.Interaction{ID: "ask-1", Kind: "approval", Title: "Approve", Payload: payload}
	if err := memory.CommitTurn(ctx, state, nil); err != nil {
		t.Fatalf("commit state: %v", err)
	}
	loaded, err := memory.LoadState(ctx, state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.PendingInput.Kind != "approval" || string(loaded.PendingInput.Payload) != string(payload) {
		t.Fatalf("loaded pending input = %+v, want kind and payload", loaded.PendingInput)
	}
	loaded.PendingInput.Kind = "tampered"
	loaded.PendingInput.Payload[0] = '['
	again, err := memory.LoadState(ctx, state.ID)
	if err != nil {
		t.Fatalf("load state again: %v", err)
	}
	if again.PendingInput.Kind != "approval" || string(again.PendingInput.Payload) != string(payload) {
		t.Fatalf("stored pending input changed through the snapshot: %+v", again.PendingInput)
	}
}

func TestLoadStateClonesOptions(t *testing.T) {
	memory := NewMemory(core.Budget{})
	ctx := context.Background()
	state := resumeState()
	state.Options = &core.Options{DisableAskUser: true}
	if err := memory.CommitTurn(ctx, state, nil); err != nil {
		t.Fatalf("commit state: %v", err)
	}
	loaded, err := memory.LoadState(ctx, state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Options == nil || !loaded.Options.DisableAskUser {
		t.Fatalf("loaded options = %+v, want the stored group", loaded.Options)
	}
	loaded.Options.DisableAskUser = false
	again, err := memory.LoadState(ctx, state.ID)
	if err != nil {
		t.Fatalf("load state again: %v", err)
	}
	if again.Options == nil || !again.Options.DisableAskUser {
		t.Fatalf("stored options changed through the snapshot: %+v", again.Options)
	}
}

func TestLoadDefaultBudgetAcceptsAnyPoolNameAndRejectsEmpty(t *testing.T) {
	dir := t.TempDir()
	body := `{"max_turns":3,"model":"fake","pool":"smart","max_duration_ms":60000}`
	okPath := filepath.Join(dir, "ok.json")
	if err := os.WriteFile(okPath, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	budget, err := LoadDefaultBudget(okPath)
	if err != nil || budget.Pool != "smart" {
		t.Fatalf("budget=%+v err=%v, want an arbitrary non-empty pool name", budget, err)
	}
	badPath := filepath.Join(dir, "bad.json")
	if err := os.WriteFile(badPath, []byte(`{"max_turns":3,"model":"fake","pool":"","max_duration_ms":60000}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := LoadDefaultBudget(badPath); err == nil {
		t.Fatal("empty pool was accepted")
	}
}
