// Регрессионные тесты владения состоянием: быстрый ответ в окне между публикацией
// паузы и выходом парк-горутины не теряет историю и не теряет итоговый текст.
package agent

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"market-agent/internal/agent/llm"
	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
	"market-agent/internal/store"
)

// gatedProvider блокирует Discover возобновления после захвата паузы: парк-горутина
// проходит оставшийся путь, пока возобновление стоит в buildTools.
type gatedProvider struct {
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (p *gatedProvider) Discover(ctx context.Context, marketplaces []string) ([]core.ToolDef, error) {
	if p.armed.Swap(false) {
		close(p.entered)
		<-p.release
	}
	return parkingToolProvider{}.Discover(ctx, marketplaces)
}

func (p *gatedProvider) Execute(ctx context.Context, name string, arguments json.RawMessage) (json.RawMessage, error) {
	return parkingToolProvider{}.Execute(ctx, name, arguments)
}

// gatedSink блокирует запись результата возобновления между дописыванием итогового
// текста и чтением его финализацией.
type gatedSink struct {
	testStore
	armed   atomic.Bool
	entered chan struct{}
	release chan struct{}
}

func (g *gatedSink) AppendSession(ctx context.Context, record store.SessionRecord) error {
	if g.armed.Swap(false) {
		close(g.entered)
		<-g.release
	}
	return g.testStore.AppendSession(ctx, record)
}

func ownershipService(t *testing.T, model llm.Client, provider tools.ToolProvider, sink store.SessionSink, storage testStore) *Service {
	t.Helper()
	guard, err := NewPatternGuard(GuardConfig{MaxRunes: 10000, InjectionPatterns: []string{"ignore previous instructions"}}, nil)
	if err != nil {
		t.Fatal(err)
	}
	service, err := NewService(Dependencies{
		LLM: model, ToolProvider: provider, Sessions: storage, Plans: storage,
		SessionSink: sink, UsageSink: storage, Guard: guard,
		Loop: LoopConfig{ExtraTurns: 2, MaxToolParallelism: 2},
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := service.RegisterFront("cli", FrontCapabilities{}); err != nil {
		t.Fatal(err)
	}
	return service
}

func setParkHook(t *testing.T, hook func(*runtimeSession)) {
	t.Helper()
	afterParkPublish.Store(&hook)
	t.Cleanup(func() { afterParkPublish.Store(nil) })
}

func historyHasText(messages []core.Message, text string) bool {
	for _, message := range messages {
		for _, part := range message.Parts {
			if strings.Contains(part.Text, text) {
				return true
			}
		}
	}
	return false
}

// Быстрый ответ до выхода парк-горутины: возобновление видит историю целиком,
// публикация паузы уже включает все записи владельца.
func TestFastReplyKeepsHistoryAfterPublication(t *testing.T) {
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer("Answered after fast reply.")},
	}}
	provider := &gatedProvider{entered: make(chan struct{}), release: make(chan struct{})}
	storage := parkingMemory()
	service := ownershipService(t, model, provider, storage, storage)

	setParkHook(t, func(session *runtimeSession) {
		provider.armed.Store(true)
		if err := service.Reply(context.Background(), session.id, core.Reply{Text: "computers"}); err != nil {
			t.Errorf("fast reply: %v", err)
			return
		}
		<-provider.entered // возобновление захватило состояние и встало в buildTools
	})

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-fast-reply", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	// опросник уходит только после публикации: к этому моменту парк-горутина
	// уже прошла оставшиеся записи в состояние
	readKind(t, session.Events, core.EventInteraction)
	close(provider.release)
	readTerminal(t, session.Events)

	if len(model.Requests) != 2 {
		t.Fatalf("model calls = %d, want 2", len(model.Requests))
	}
	if !historyHasText(model.Requests[1].Messages, "find a laptop") {
		t.Errorf("resumed request lost history: %+v", model.Requests[1].Messages)
	}
}

// Итоговый текст переживает парковку: быстрое возобновление завершается до выхода
// парк-горутины, и её пустой текст не затирает результат.
func TestFinalTextSurvivesFastResume(t *testing.T) {
	const want = "Answered after fast reply."
	model := &llm.ScriptedClient{Responses: []llm.Response{
		{Message: parkingAskUser("ask-1")},
		{Message: parkingAnswer(want)},
	}}
	storage := parkingMemory()
	sink := &gatedSink{testStore: storage, entered: make(chan struct{}), release: make(chan struct{})}
	service := ownershipService(t, model, parkingToolProvider{}, sink, storage)

	var runtime *runtimeSession
	setParkHook(t, func(session *runtimeSession) {
		runtime = session
		sink.armed.Store(true)
		if err := service.Reply(context.Background(), session.id, core.Reply{Text: "computers"}); err != nil {
			t.Errorf("fast reply: %v", err)
			return
		}
		<-sink.entered // возобновление дописало итог и замерло в финализации до его чтения
	})

	session, err := service.Start(context.Background(), StartRequest{FrontID: "cli", UserID: "u-final-text", Text: "find a laptop"})
	if err != nil {
		t.Fatalf("start: %v", err)
	}
	readKind(t, session.Events, core.EventInteraction)
	close(sink.release)
	if event := readTerminal(t, session.Events); event.Kind != core.EventCompleted {
		t.Fatalf("terminal event = %q, want completed", event.Kind)
	}
	// синхронизация с выходом парк-горутины: её последняя возможная запись —
	// пустой итоговый текст; тест дожидается либо самой записи, либо таймаута,
	// когда записи нет (корректный код её не делает), и только потом сверяет итог
	parkingAwait(500*time.Millisecond, func() bool { return runtime.finalAnswer() == "" })
	if got := runtime.finalAnswer(); got != want {
		t.Errorf("final text after fast resume = %q, want %q", got, want)
	}
}
