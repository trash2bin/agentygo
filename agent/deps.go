package agent

import (
	"log/slog"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/llm"
	"github.com/trash2bin/agentygo/meter"
	"github.com/trash2bin/agentygo/store"
	"github.com/trash2bin/agentygo/tools"
)

// Публичные типы и ошибки контракта объявлены в core.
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
	ErrInvalidReply          = core.ErrInvalidReply
	ErrConversationNotFound  = core.ErrConversationNotFound
	ErrConversationOwned     = store.ErrConversationOwned
	ErrAdmissionFull         = core.ErrAdmissionFull
)

type Dependencies struct {
	LLM           llm.Client
	Tools         func(core.SessionRef) tools.ToolProvider
	Sessions      store.SessionStore
	Plans         store.PlanResolver
	SessionSink   store.SessionSink
	UsageSink     store.UsageSink
	Conversations store.ConversationStore
	Index         store.SessionIndex
	Guard         InputGuard
	Meter         meter.Meter
	Logger        *slog.Logger
	Loop          LoopConfig
	Options       Options
}
