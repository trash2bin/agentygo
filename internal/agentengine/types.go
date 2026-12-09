// Package agentengine держит машинерию сессии: цикл, фазы, парковку, возобновление,
// бюджет. Наружу пакет не виден: контракт и фабрика живут в github.com/trash2bin/agentygo/agent.
package agentengine

import (
	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/store"
)

// Проводные типы и ошибки объявлены в core: их делят публичный контракт и движок.
type (
	Session         = core.Session
	StartRequest    = core.StartRequest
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
