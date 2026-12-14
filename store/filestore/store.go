// Файловое хранилище стенда: один файл на диалог (метаданные, состояния сессий,
// история), фиксация турна — атомарная замена файла. Один процесс, без блокировок.
package filestore

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/store"
)

const (
	dirPerm  = 0o755
	filePerm = 0o644
	// tempPattern временные файлы фиксации; rename делает их видимыми атомарно.
	tempPattern = ".commit-*.tmp"
)

// dialog — единица хранения: история принадлежит диалогу, состояния сессий живут
// рядом с ним, чтобы фиксация трогала ровно один файл.
type dialog struct {
	Conversation core.Conversation            `json:"conversation"`
	Sessions     map[string]core.SessionState `json:"sessions"`
	Messages     []core.Message               `json:"messages"`
}

type Config struct {
	// Root каталог хранилища; создаётся при открытии.
	Root string
	// DefaultBudget применяется к пользователю без собственного плана.
	DefaultBudget core.Budget
}

type Store struct {
	root       string
	defaultSet core.Budget
	mu         sync.Mutex
	// index адресует сессию к её диалогу: имена файлов — идентификаторы диалогов.
	index    map[string]string
	budgets  map[string]core.Budget
	failNext atomic.Bool
}

var errInjected = errors.New("file store: commit failed on request")

func Open(cfg Config) (*Store, error) {
	root, err := filepath.Abs(cfg.Root)
	if err != nil {
		return nil, fmt.Errorf("resolve store root: %w", err)
	}
	if err := os.MkdirAll(filepath.Join(root, "conversations"), dirPerm); err != nil {
		return nil, fmt.Errorf("create store root: %w", err)
	}
	storage := &Store{
		root:       root,
		defaultSet: cfg.DefaultBudget,
		index:      make(map[string]string),
		budgets:    make(map[string]core.Budget),
	}
	if err := storage.loadIndex(); err != nil {
		return nil, err
	}
	if err := storage.loadBudgets(); err != nil {
		return nil, err
	}
	return storage, nil
}

// failNextCommit заставляет следующую фиксацию вернуть ошибку, не тронув диск:
// так воспроизводятся «store упал между турнами» и «фиксация не применилась».
func (s *Store) failNextCommit() {
	s.failNext.Store(true)
}

func (s *Store) CommitTurn(ctx context.Context, state core.SessionState, messages []core.Message) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := state.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.failNext.Swap(false) {
		return errInjected
	}
	current, err := s.read(state.ConversationID)
	switch {
	case errors.Is(err, errNoDialog):
		current = dialog{
			Conversation: core.Conversation{
				ID: state.ConversationID, UserID: state.UserID,
				CreatedAtUnix: time.Now().Unix(), UpdatedAtUnixMillis: time.Now().UnixMilli(),
			},
			Sessions: make(map[string]core.SessionState),
		}
	case err != nil:
		return err
	}
	if current.Sessions == nil {
		current.Sessions = make(map[string]core.SessionState)
	}
	// повтор или отставший снимок: не трогаем ни состояние, ни историю, ни файл
	if stored, ok := current.Sessions[state.ID]; ok && state.CommitSeq <= stored.CommitSeq {
		return nil
	}
	current.Sessions[state.ID] = state
	if len(messages) > 0 {
		current.Messages = append(current.Messages, messages...)
		current.Conversation.UpdatedAtUnixMillis = time.Now().UnixMilli()
	}
	if err := ctx.Err(); err != nil {
		return err
	}
	if err := s.write(current); err != nil {
		return err
	}
	s.index[state.ID] = state.ConversationID
	return nil
}

func (s *Store) LoadState(ctx context.Context, sessionID string) (core.SessionState, error) {
	if err := ctx.Err(); err != nil {
		return core.SessionState{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	conversationID, ok := s.index[sessionID]
	if !ok {
		return core.SessionState{}, store.ErrNotFound
	}
	current, err := s.read(conversationID)
	if err != nil {
		return core.SessionState{}, err
	}
	state, ok := current.Sessions[sessionID]
	if !ok {
		return core.SessionState{}, store.ErrNotFound
	}
	if err := state.Validate(); err != nil {
		return core.SessionState{}, fmt.Errorf("session state %q is not resumable: %w", sessionID, err)
	}
	return state, nil
}

// отдаёт самый свежий живой сессией диалога: стенду нужно к чему
// прицепиться после рестарта, а номер сессии человек запоминать не обязан.
func (s *Store) LatestSession(ctx context.Context, conversationID string) (core.SessionState, error) {
	if err := ctx.Err(); err != nil {
		return core.SessionState{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.read(conversationID)
	if err != nil {
		return core.SessionState{}, err
	}
	var latest core.SessionState
	found := false
	for _, state := range current.Sessions {
		if found && state.UpdatedAtUnix <= latest.UpdatedAtUnix {
			continue
		}
		latest, found = state, true
	}
	if !found {
		return core.SessionState{}, store.ErrNotFound
	}
	return latest, nil
}

func (s *Store) LoadHistory(ctx context.Context, conversationID string) ([]core.Message, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.read(conversationID)
	if errors.Is(err, errNoDialog) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return current.Messages, nil
}

// LoadContext отдаёт то же, что история: сжатие контекста — дело потребителя.
func (s *Store) LoadContext(ctx context.Context, conversationID string) ([]core.Message, error) {
	return s.LoadHistory(ctx, conversationID)
}

func (s *Store) CreateConversation(ctx context.Context, conversation core.Conversation) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if conversation.ID == "" || conversation.UserID == "" {
		return errors.New("conversation id and user id are required")
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.read(conversation.ID)
	switch {
	case errors.Is(err, errNoDialog):
		current = dialog{
			Conversation: conversation,
			Sessions:     make(map[string]core.SessionState),
		}
		if current.Conversation.CreatedAtUnix == 0 {
			current.Conversation.CreatedAtUnix = time.Now().Unix()
		}
		if current.Conversation.UpdatedAtUnixMillis == 0 {
			current.Conversation.UpdatedAtUnixMillis = current.Conversation.CreatedAtUnix * 1000
		}
		return s.write(current)
	case err != nil:
		return err
	}
	if current.Conversation.UserID != conversation.UserID {
		return store.ErrConversationOwned
	}
	return nil
}

func (s *Store) LoadConversation(ctx context.Context, conversationID string) (core.Conversation, error) {
	if err := ctx.Err(); err != nil {
		return core.Conversation{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	current, err := s.read(conversationID)
	if errors.Is(err, errNoDialog) {
		return core.Conversation{}, store.ErrNotFound
	}
	if err != nil {
		return core.Conversation{}, err
	}
	return current.Conversation, nil
}

func (s *Store) ListConversations(ctx context.Context, userID string) ([]core.Conversation, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	entries, err := os.ReadDir(s.dialogDir())
	if err != nil {
		return nil, err
	}
	listed := make([]core.Conversation, 0, len(entries))
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		current, err := s.read(trimExtension(entry.Name()))
		if err != nil {
			return nil, err
		}
		if current.Conversation.UserID == userID {
			listed = append(listed, current.Conversation)
		}
	}
	sort.Slice(listed, func(i, j int) bool {
		if listed[i].UpdatedAtUnixMillis != listed[j].UpdatedAtUnixMillis {
			return listed[i].UpdatedAtUnixMillis > listed[j].UpdatedAtUnixMillis
		}
		return listed[i].ID < listed[j].ID
	})
	return listed, nil
}

func (s *Store) ResolveBudget(ctx context.Context, userID string) (core.Budget, error) {
	if err := ctx.Err(); err != nil {
		return core.Budget{}, err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if budget, ok := s.budgets[userID]; ok {
		return budget, nil
	}
	return s.defaultSet, nil
}

// SetBudget задаёт план пользователя и пишет его на диск: план переживает рестарт.
func (s *Store) SetBudget(userID string, budget core.Budget) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.budgets[userID] = budget
	data, err := json.Marshal(s.budgets)
	if err != nil {
		return fmt.Errorf("encode budgets: %w", err)
	}
	return writeFileAtomic(filepath.Join(s.root, "budgets.json"), data)
}

func (s *Store) AppendUsage(ctx context.Context, record store.UsageRecord) error {
	return s.appendJSONL(ctx, "usage.jsonl", record)
}

// читает журнал попыток. Журнал только дописывается, поэтому
// недописанная последняя строка после падения процесса не портит остальные записи.
func (s *Store) LoadUsage(ctx context.Context, sessionID string) ([]store.UsageRecord, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	data, err := os.ReadFile(filepath.Join(s.root, "usage.jsonl"))
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	records := make([]store.UsageRecord, 0)
	for _, line := range bytes.Split(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(line)) == 0 {
			continue
		}
		var record store.UsageRecord
		if err := json.Unmarshal(line, &record); err != nil {
			continue
		}
		if record.SessionID == sessionID {
			records = append(records, record)
		}
	}
	return records, nil
}

func (s *Store) AppendToolUsage(ctx context.Context, record store.ToolUsageRecord) error {
	return s.appendJSONL(ctx, "tool_usage.jsonl", record)
}

func (s *Store) AppendSession(ctx context.Context, record store.SessionRecord) error {
	return s.appendJSONL(ctx, "sessions.jsonl", record)
}

func (s *Store) appendJSONL(ctx context.Context, name string, record any) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	data, err := json.Marshal(record)
	if err != nil {
		return fmt.Errorf("encode %s record: %w", name, err)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	file, err := os.OpenFile(filepath.Join(s.root, name), os.O_APPEND|os.O_CREATE|os.O_WRONLY, filePerm)
	if err != nil {
		return err
	}
	defer func() { _ = file.Close() }()
	if _, err := file.Write(append(data, '\n')); err != nil {
		return err
	}
	return file.Sync()
}

func (s *Store) read(conversationID string) (dialog, error) {
	data, err := os.ReadFile(s.dialogPath(conversationID))
	if errors.Is(err, os.ErrNotExist) {
		return dialog{}, errNoDialog
	}
	if err != nil {
		return dialog{}, err
	}
	var current dialog
	if err := json.Unmarshal(data, &current); err != nil {
		return dialog{}, fmt.Errorf("dialog %q is corrupted: %w", conversationID, err)
	}
	return current, nil
}

func (s *Store) write(current dialog) error {
	data, err := json.Marshal(current)
	if err != nil {
		return fmt.Errorf("encode dialog: %w", err)
	}
	return writeFileAtomic(s.dialogPath(current.Conversation.ID), data)
}

func (s *Store) loadIndex() error {
	entries, err := os.ReadDir(s.dialogDir())
	if err != nil {
		return err
	}
	for _, entry := range entries {
		if entry.IsDir() || filepath.Ext(entry.Name()) != ".json" {
			continue
		}
		current, err := s.read(trimExtension(entry.Name()))
		if err != nil {
			return err
		}
		for sessionID := range current.Sessions {
			s.index[sessionID] = current.Conversation.ID
		}
	}
	return nil
}

func (s *Store) loadBudgets() error {
	data, err := os.ReadFile(filepath.Join(s.root, "budgets.json"))
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &s.budgets); err != nil {
		return fmt.Errorf("budgets file is corrupted: %w", err)
	}
	return nil
}

func (s *Store) dialogDir() string {
	return filepath.Join(s.root, "conversations")
}

func (s *Store) dialogPath(conversationID string) string {
	return filepath.Join(s.dialogDir(), conversationID+".json")
}

var errNoDialog = errors.New("dialog file not found")

func trimExtension(name string) string {
	return name[:len(name)-len(filepath.Ext(name))]
}

// writeFileAtomic пишет временный файл рядом, сбрасывает его на диск и подменяет
// им целевой: читатель видит либо старую фиксацию целиком, либо новую.
func writeFileAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	temp, err := os.CreateTemp(dir, tempPattern)
	if err != nil {
		return err
	}
	name := temp.Name()
	defer func() { _ = os.Remove(name) }()
	if _, err := temp.Write(data); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Sync(); err != nil {
		_ = temp.Close()
		return err
	}
	if err := temp.Close(); err != nil {
		return err
	}
	if err := os.Chmod(name, filePerm); err != nil {
		return err
	}
	return os.Rename(name, path)
}

var (
	_ store.SessionStore      = (*Store)(nil)
	_ store.ConversationStore = (*Store)(nil)
	_ store.PlanResolver      = (*Store)(nil)
	_ store.SessionIndex      = (*Store)(nil)
	_ store.UsageSink         = (*Store)(nil)
	_ store.UsageReader       = (*Store)(nil)
	_ store.SessionSink       = (*Store)(nil)
)
