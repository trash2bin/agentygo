package agent

import (
	"log/slog"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

// Публичные типы и ошибки, которые делят контракт и движок, объявлены в core;
// здесь остаются имена, на которые опираются потребители.
type (
	LoopConfig      = core.LoopConfig
	Options         = core.Options
	BudgetResource  = core.BudgetResource
	BudgetExhausted = core.BudgetExhausted
)

const (
	ResourceTurns     = core.ResourceTurns
	ResourceToolCalls = core.ResourceToolCalls
	ResourceCost      = core.ResourceCost
	ResourceDuration  = core.ResourceDuration
)

var (
	ErrActiveSession         = core.ErrActiveSession
	ErrSessionNotFound       = core.ErrSessionNotFound
	ErrSessionNotWaiting     = core.ErrSessionNotWaiting
	ErrReplyAlreadySubmitted = core.ErrReplyAlreadySubmitted
	ErrSessionDetached       = core.ErrSessionDetached
	ErrSessionOwned          = core.ErrSessionOwned
	ErrSessionFinished       = core.ErrSessionFinished
	ErrSessionExpired        = core.ErrSessionExpired
	ErrConversationNotFound  = core.ErrConversationNotFound
	ErrConversationOwned     = store.ErrConversationOwned
	ErrAdmissionFull         = core.ErrAdmissionFull
)

type Dependencies struct {
	LLM llm.Client
	// Tools выдаёт провайдера тулов на сессию: адрес сессии — часть контракта с
	// провайдером. Фабрика обычно замыкается на общий клиент и хранилище, а возвращает
	// лёгкую обёртку с адресом. Экземпляр живёт, пока сессия живёт в процессе (включая
	// паузу), и ядро его не освобождает: у провайдера нет Close.
	Tools         func(core.SessionRef) tools.ToolProvider
	Sessions      store.SessionStore
	Plans         store.PlanResolver
	SessionSink   store.SessionSink
	UsageSink     store.UsageSink
	Conversations store.ConversationStore
	// Index необязателен: по нему ядро находит сохранённую паузу диалога после
	// рестарта процесса и замещает её успешным запуском; nil — только пауза в памяти.
	Index  store.SessionIndex
	Guard  InputGuard
	Meter  meter.Meter
	Logger *slog.Logger
	Loop   LoopConfig
	// Options необязательные настройки сборки; нулевое значение значит поумолчанию
	Options Options
}
