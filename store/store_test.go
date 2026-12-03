package store

import (
	"context"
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
		PendingInput:   &core.Interaction{ID: "ask-1", Questions: []core.Question{{ID: "q", Kind: core.QuestionText, Title: "Question?"}}},
		PendingCallID:  "ask-1",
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

func TestLoadStateRejectsIncompleteState(t *testing.T) {
	storage := NewMemory(core.Budget{MaxTurns: 1, MaxDurationMillis: 1, Model: "fake", Pool: "free"})
	storage.states["broken"] = core.SessionState{ID: "broken", UserID: "u1", Status: "running"}
	if _, err := storage.LoadState(context.Background(), "broken"); err == nil {
		t.Fatal("state without a budget was loaded: resumption would start from zero counters")
	}
}
