package filestore

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/store"
)

func testBudget() core.Budget {
	return core.Budget{MaxTurns: 5, MaxToolCalls: 10, MaxDurationMillis: 60_000, Model: "fake", Pool: "free"}
}

func openStore(t *testing.T, root string) *Store {
	t.Helper()
	storage, err := Open(Config{Root: root, DefaultBudget: testBudget()})
	if err != nil {
		t.Fatalf("open store: %v", err)
	}
	return storage
}

func testState(sessionID, conversationID string) core.SessionState {
	return core.SessionState{
		ID: sessionID, UserID: "u1", ConversationID: conversationID, Status: core.StatusRunning,
		Budget: testBudget(), Turns: 1, CommitSeq: 1,
	}
}

func userMessage(text string) core.Message {
	return core.Message{Role: core.RoleUser, Parts: []core.Part{{Kind: "text", Text: text}}}
}

func TestCommitSurvivesReopen(t *testing.T) {
	root := t.TempDir()
	storage := openStore(t, root)
	state := testState("s1", "c1")
	if err := storage.CommitTurn(context.Background(), state, []core.Message{userMessage("hello")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	reopened := openStore(t, root)
	loaded, err := reopened.LoadState(context.Background(), "s1")
	if err != nil {
		t.Fatalf("load state after reopen: %v", err)
	}
	if loaded.ConversationID != "c1" || loaded.Turns != 1 {
		t.Fatalf("state after reopen = %+v", loaded)
	}
	history, err := reopened.LoadHistory(context.Background(), "c1")
	if err != nil {
		t.Fatalf("load history after reopen: %v", err)
	}
	if len(history) != 1 || history[0].Parts[0].Text != "hello" {
		t.Fatalf("history after reopen = %+v", history)
	}
}

func TestCancelledContextLeavesPreviousCommit(t *testing.T) {
	storage := openStore(t, t.TempDir())
	state := testState("s1", "c1")
	if err := storage.CommitTurn(context.Background(), state, []core.Message{userMessage("first")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if err := storage.CommitTurn(ctx, state, []core.Message{userMessage("second")}); err == nil {
		t.Fatal("commit with a cancelled context succeeded")
	}
	history, err := storage.LoadHistory(context.Background(), "c1")
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 1 || history[0].Parts[0].Text != "first" {
		t.Fatalf("history = %+v, want the previous commit untouched", history)
	}
}

// Сбой по требованию не оставляет ни новых сообщений, ни нового состояния.
func TestFailedCommitKeepsPreviousVersion(t *testing.T) {
	storage := openStore(t, t.TempDir())
	state := testState("s1", "c1")
	if err := storage.CommitTurn(context.Background(), state, []core.Message{userMessage("first")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	advanced := state
	advanced.Turns = 2
	advanced.CommitSeq = 2
	storage.failNextCommit()
	if err := storage.CommitTurn(context.Background(), advanced, []core.Message{userMessage("second")}); err == nil {
		t.Fatal("commit marked as failing succeeded")
	}
	loaded, err := storage.LoadState(context.Background(), "s1")
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Turns != 1 {
		t.Fatalf("turns after a failed commit = %d, want the previous version", loaded.Turns)
	}
	history, err := storage.LoadHistory(context.Background(), "c1")
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("history = %+v, want no message from the failed commit", history)
	}
	if err := storage.CommitTurn(context.Background(), advanced, []core.Message{userMessage("second")}); err != nil {
		t.Fatalf("commit after the failure: %v", err)
	}
	history, err = storage.LoadHistory(context.Background(), "c1")
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 2 {
		t.Fatalf("history = %+v, want the retry appended once", history)
	}
	entries, err := os.ReadDir(filepath.Join(storage.root, "conversations"))
	if err != nil {
		t.Fatalf("read dialogs dir: %v", err)
	}
	for _, entry := range entries {
		if filepath.Ext(entry.Name()) == ".tmp" {
			t.Fatalf("temporary file %s left behind", entry.Name())
		}
	}
}

func TestConversationActivityAndListing(t *testing.T) {
	storage := openStore(t, t.TempDir())
	ctx := context.Background()
	for _, conversation := range []core.Conversation{
		{ID: "c-old", UserID: "u1", CreatedAtUnix: 100, UpdatedAtUnixMillis: 100_000},
		{ID: "c-fresh", UserID: "u1", CreatedAtUnix: 200, UpdatedAtUnixMillis: 200_000},
		{ID: "c-foreign", UserID: "u2", CreatedAtUnix: 300, UpdatedAtUnixMillis: 300_000},
	} {
		if err := storage.CreateConversation(ctx, conversation); err != nil {
			t.Fatalf("create conversation: %v", err)
		}
	}
	listed, err := storage.ListConversations(ctx, "u1")
	if err != nil {
		t.Fatalf("list: %v", err)
	}
	if len(listed) != 2 || listed[0].ID != "c-fresh" {
		t.Fatalf("listed = %+v, want the fresh conversation first and no foreign one", listed)
	}
	if err := storage.CommitTurn(ctx, testState("s1", "c-old"), []core.Message{userMessage("hi")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	listed, err = storage.ListConversations(ctx, "u1")
	if err != nil {
		t.Fatalf("list after commit: %v", err)
	}
	if listed[0].ID != "c-old" {
		t.Fatalf("listed = %+v, want the active conversation first", listed)
	}
	if err := storage.CreateConversation(ctx, core.Conversation{ID: "c-old", UserID: "u2"}); !errors.Is(err, store.ErrConversationOwned) {
		t.Fatalf("foreign owner = %v, want ErrConversationOwned", err)
	}
}

func TestBudgetsAndUsageSurviveReopen(t *testing.T) {
	root := t.TempDir()
	storage := openStore(t, root)
	ctx := context.Background()
	own := testBudget()
	own.MaxTurns = 42
	if err := storage.SetBudget("u-paid", own); err != nil {
		t.Fatalf("set budget: %v", err)
	}
	if err := storage.AppendUsage(ctx, store.UsageRecord{SessionID: "s1", Model: "fake"}); err != nil {
		t.Fatalf("append usage: %v", err)
	}
	if err := storage.AppendToolUsage(ctx, store.ToolUsageRecord{SessionID: "s1", ToolName: "bash"}); err != nil {
		t.Fatalf("append tool usage: %v", err)
	}
	if err := storage.AppendSession(ctx, store.SessionRecord{ID: "s1"}); err != nil {
		t.Fatalf("append session: %v", err)
	}
	reopened := openStore(t, root)
	budget, err := reopened.ResolveBudget(ctx, "u-paid")
	if err != nil {
		t.Fatalf("resolve budget: %v", err)
	}
	if budget.MaxTurns != 42 {
		t.Fatalf("budget after reopen = %+v, want the stored plan", budget)
	}
	fallback, err := reopened.ResolveBudget(ctx, "u-unknown")
	if err != nil {
		t.Fatalf("resolve default budget: %v", err)
	}
	if fallback.MaxTurns != testBudget().MaxTurns {
		t.Fatalf("default budget = %+v", fallback)
	}
	for _, name := range []string{"usage.jsonl", "tool_usage.jsonl", "sessions.jsonl"} {
		data, err := os.ReadFile(filepath.Join(root, name))
		if err != nil {
			t.Fatalf("read %s: %v", name, err)
		}
		if len(data) == 0 || data[len(data)-1] != '\n' {
			t.Fatalf("%s = %q, want one terminated record", name, data)
		}
	}
}

func TestUnknownSessionAndConversation(t *testing.T) {
	storage := openStore(t, t.TempDir())
	ctx := context.Background()
	if _, err := storage.LoadState(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("load unknown session state = %v, want ErrNotFound", err)
	}
	history, err := storage.LoadHistory(ctx, "missing")
	if err != nil || history != nil {
		t.Fatalf("history of an unknown dialog = %+v, %v", history, err)
	}
	if _, err := storage.LoadConversation(ctx, "missing"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("load unknown conversation = %v, want ErrNotFound", err)
	}
}

func TestUsageReaderFiltersBySessionAndSkipsTornLine(t *testing.T) {
	root := t.TempDir()
	storage := openStore(t, root)
	ctx := context.Background()
	if records, err := storage.LoadUsage(ctx, "s1"); err != nil || len(records) != 0 {
		t.Fatalf("usage before any record = %+v, %v", records, err)
	}
	for i, tokens := range []int64{10, 20} {
		record := store.UsageRecord{SessionID: "s1", Usage: core.Usage{InputTokens: tokens}}
		if i == 1 {
			record.SessionID = "s2"
		}
		if err := storage.AppendUsage(ctx, record); err != nil {
			t.Fatalf("append usage: %v", err)
		}
	}
	file, err := os.OpenFile(filepath.Join(root, "usage.jsonl"), os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		t.Fatalf("open journal: %v", err)
	}
	if _, err := file.WriteString(`{"session_id":"s1","usage":{"input_tokens":9`); err != nil {
		t.Fatalf("append torn line: %v", err)
	}
	_ = file.Close()
	records, err := storage.LoadUsage(ctx, "s1")
	if err != nil {
		t.Fatalf("load usage: %v", err)
	}
	if len(records) != 1 || records[0].Usage.InputTokens != 10 {
		t.Fatalf("usage of s1 = %+v, want the single complete record", records)
	}
	other, err := storage.LoadUsage(ctx, "s2")
	if err != nil || len(other) != 1 || other[0].Usage.InputTokens != 20 {
		t.Fatalf("usage of s2 = %+v, %v", other, err)
	}
}

func TestCorruptedDialogIsReported(t *testing.T) {
	root := t.TempDir()
	storage := openStore(t, root)
	if err := os.WriteFile(filepath.Join(root, "conversations", "c-broken.json"), []byte("{"), 0o644); err != nil {
		t.Fatalf("write broken dialog: %v", err)
	}
	if _, err := storage.LoadHistory(context.Background(), "c-broken"); err == nil {
		t.Fatal("corrupted dialog read as empty history")
	}
}

// Фиксация с номером не больше сохранённого — повтор или отставший снимок — не
// применяется целиком: ни состояние, ни сообщения, ни время активности диалога,
// ни сам файл. Кейсы «повтор» и «отставший снимок» продублированы с теми же
// именами в store/store_test.go: расхождение трактовки видно сразу. Переживание
// рестарта у Memory проверить нечем, поэтому этот кейс только здесь.
func TestCommitSequenceRejectsRepeatAndStaleSnapshot(t *testing.T) {
	root := t.TempDir()
	storage := openStore(t, root)
	ctx := context.Background()
	if err := storage.CreateConversation(ctx, core.Conversation{ID: "c1", UserID: "u1"}); err != nil {
		t.Fatalf("create conversation: %v", err)
	}
	state := testState("s1", "c1")
	state.CommitSeq = 2
	if err := storage.CommitTurn(ctx, state, []core.Message{userMessage("hi")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	path := filepath.Join(root, "conversations", "c1.json")
	committed, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read dialog: %v", err)
	}
	before, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat dialog: %v", err)
	}
	activityBefore, err := storage.LoadConversation(ctx, "c1")
	if err != nil {
		t.Fatalf("load conversation: %v", err)
	}

	if err := storage.CommitTurn(ctx, state, []core.Message{userMessage("hi")}); err != nil {
		t.Fatalf("repeat commit = %v, want a silent no-op", err)
	}
	stale := state
	stale.CommitSeq = 1
	stale.Turns = 0
	if err := storage.CommitTurn(ctx, stale, nil); err != nil {
		t.Fatalf("stale commit = %v, want a silent no-op", err)
	}

	loaded, err := storage.LoadState(ctx, state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.Turns != state.Turns || loaded.CommitSeq != state.CommitSeq {
		t.Fatalf("state after the rejected commits = %+v, want the committed one", loaded)
	}
	history, err := storage.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 1 || history[0].Parts[0].Text != "hi" {
		t.Fatalf("history after the rejected commits = %+v, want the committed one", history)
	}
	activityAfter, err := storage.LoadConversation(ctx, "c1")
	if err != nil {
		t.Fatalf("load conversation: %v", err)
	}
	if activityAfter.UpdatedAtUnixMillis != activityBefore.UpdatedAtUnixMillis {
		t.Fatalf("conversation activity moved to %d by a rejected commit, want %d",
			activityAfter.UpdatedAtUnixMillis, activityBefore.UpdatedAtUnixMillis)
	}
	after, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("read dialog: %v", err)
	}
	if string(after) != string(committed) {
		t.Fatal("rejected commit rewrote the dialog file")
	}
	current, err := os.Stat(path)
	if err != nil {
		t.Fatalf("stat dialog: %v", err)
	}
	if !os.SameFile(before, current) || !current.ModTime().Equal(before.ModTime()) {
		t.Fatal("rejected commit replaced the dialog file")
	}
}

// Сохранённого состояния ещё нет: применяется первая же фиксация, даже если
// она пришла с нулевым номером — так выглядит снимок из хранилища без поля. Она
// же заводит запись состояния: сообщение не может оказаться без неё.
func TestCommitSequenceAppliesFirstCommit(t *testing.T) {
	storage := openStore(t, t.TempDir())
	state := testState("s1", "c1")
	state.CommitSeq = 0
	if err := storage.CommitTurn(context.Background(), state, []core.Message{userMessage("hi")}); err != nil {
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

// Повтор фиксации после рестарта процесса: новый Store на том же каталоге читает
// сохранённое состояние, и повтор с тем же номером не даёт второй копии.
func TestCommitSequenceSurvivesReopenAndRejectsRepeat(t *testing.T) {
	root := t.TempDir()
	ctx := context.Background()
	storage := openStore(t, root)
	state := testState("s1", "c1")
	if err := storage.CommitTurn(ctx, state, []core.Message{userMessage("hi")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	reopened := openStore(t, root)
	if err := reopened.CommitTurn(ctx, state, []core.Message{userMessage("hi")}); err != nil {
		t.Fatalf("repeat after reopen = %v, want a silent no-op", err)
	}
	history, err := reopened.LoadHistory(ctx, state.ConversationID)
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	if len(history) != 1 {
		t.Fatalf("history after the repeat = %+v, want the single original", history)
	}
	loaded, err := reopened.LoadState(ctx, state.ID)
	if err != nil {
		t.Fatalf("load state: %v", err)
	}
	if loaded.CommitSeq != state.CommitSeq {
		t.Fatalf("seq after the repeat = %d, want %d", loaded.CommitSeq, state.CommitSeq)
	}
}

// Неудачная фиксация сжигает номер: следующая приходит с большим и применяется,
// хотя между ними номера нет.
func TestCommitSequenceAppliesAfterAFailedCommit(t *testing.T) {
	storage := openStore(t, t.TempDir())
	ctx := context.Background()
	state := testState("s1", "c1")
	if err := storage.CommitTurn(ctx, state, []core.Message{userMessage("first")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	lost := state
	lost.Turns = 2
	lost.CommitSeq = 2
	storage.failNextCommit()
	if err := storage.CommitTurn(ctx, lost, []core.Message{userMessage("lost")}); err == nil {
		t.Fatal("commit marked as failing succeeded")
	}
	advanced := lost
	advanced.Turns = 3
	advanced.CommitSeq = 3
	if err := storage.CommitTurn(ctx, advanced, []core.Message{userMessage("second")}); err != nil {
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

// Запись результата и usage переживает рестарт без состояния сессии и диалога.
func TestResultAndUsageDoNotNeedSessionState(t *testing.T) {
	root := t.TempDir()
	storage := openStore(t, root)
	ctx := context.Background()
	if err := storage.AppendSession(ctx, store.SessionRecord{
		ID: "s-ephemeral", UserID: "u1", Result: core.SessionResult{Status: core.StatusSucceeded},
	}); err != nil {
		t.Fatalf("append result: %v", err)
	}
	if err := storage.AppendUsage(ctx, store.UsageRecord{
		SessionID: "s-ephemeral", Model: "fake", Usage: core.Usage{InputTokens: 6},
	}); err != nil {
		t.Fatalf("append usage: %v", err)
	}
	reopened := openStore(t, root)
	usage, err := reopened.LoadUsage(ctx, "s-ephemeral")
	if err != nil || len(usage) != 1 || usage[0].Usage.InputTokens != 6 {
		t.Fatalf("usage after reopen = %+v, %v", usage, err)
	}
	if _, err := reopened.LoadState(ctx, "s-ephemeral"); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("state of a session without state = %v, want ErrNotFound", err)
	}
	data, err := os.ReadFile(filepath.Join(root, "sessions.jsonl"))
	if err != nil {
		t.Fatalf("read sessions.jsonl: %v", err)
	}
	if !strings.Contains(string(data), "s-ephemeral") {
		t.Fatalf("sessions.jsonl misses the result record: %s", data)
	}
}

// Контекст модели переживает реопен и по умолчанию совпадает с историей;
// системный промпт хранится в состоянии.
func TestContextAndSystemPromptSurviveReopen(t *testing.T) {
	root := t.TempDir()
	storage := openStore(t, root)
	ctx := context.Background()
	state := testState("s1", "c1")
	state.SystemPrompt = "PERSONA"
	if err := storage.CommitTurn(ctx, state, []core.Message{userMessage("hello")}); err != nil {
		t.Fatalf("commit: %v", err)
	}
	reopened := openStore(t, root)
	loaded, err := reopened.LoadState(ctx, "s1")
	if err != nil {
		t.Fatalf("load state after reopen: %v", err)
	}
	if loaded.SystemPrompt != "PERSONA" {
		t.Fatalf("system prompt after reopen = %q, want %q", loaded.SystemPrompt, "PERSONA")
	}
	history, err := reopened.LoadHistory(ctx, "c1")
	if err != nil {
		t.Fatalf("load history: %v", err)
	}
	contextMessages, err := reopened.LoadContext(ctx, "c1")
	if err != nil {
		t.Fatalf("load context: %v", err)
	}
	if len(contextMessages) != len(history) || len(contextMessages) != 1 || contextMessages[0].Parts[0].Text != "hello" {
		t.Fatalf("context after reopen = %+v, history = %+v", contextMessages, history)
	}
	empty, err := reopened.LoadContext(ctx, "missing")
	if err != nil || len(empty) != 0 {
		t.Fatalf("context of an unknown dialogue = %+v, %v, want empty", empty, err)
	}
}

func TestSessionOptionsSurviveReopen(t *testing.T) {
	root := t.TempDir()
	storage := openStore(t, root)
	withGroup := testState("s-options", "c-options")
	withGroup.Options = &core.Options{DisableAskUser: true}
	if err := storage.CommitTurn(context.Background(), withGroup, []core.Message{userMessage("hi")}); err != nil {
		t.Fatalf("commit state with options: %v", err)
	}
	withoutGroup := testState("s-no-options", "c-no-options")
	if err := storage.CommitTurn(context.Background(), withoutGroup, []core.Message{userMessage("hi")}); err != nil {
		t.Fatalf("commit state without options: %v", err)
	}
	reopened := openStore(t, root)
	loaded, err := reopened.LoadState(context.Background(), "s-options")
	if err != nil {
		t.Fatalf("load state with options: %v", err)
	}
	if loaded.Options == nil || !loaded.Options.DisableAskUser || loaded.Options.SkipInvalidProviderTools {
		t.Fatalf("options after reopen = %+v", loaded.Options)
	}
	plain, err := reopened.LoadState(context.Background(), "s-no-options")
	if err != nil {
		t.Fatalf("load state without options: %v", err)
	}
	if plain.Options != nil {
		t.Fatalf("state without options came back with %+v", plain.Options)
	}
}
