package agent

import (
	"context"

	"github.com/trash2bin/agentygo/core"
)

// StartRequest, Session и SessionRef объявлены в core: их делят контракт и движок.
// Алиасы сохраняют привычные имена для потребителей.
type (
	StartRequest = core.StartRequest
	Session      = core.Session
	SessionRef   = core.SessionRef
)

type Agent interface {
	RegisterFront(id string) error
	Start(ctx context.Context, request StartRequest) (Session, error)
	Attach(ctx context.Context, sessionID, userID string) (Session, error)
	Reply(ctx context.Context, sessionID, userID string, reply core.Reply) error
	Stop(ctx context.Context, sessionID, userID string) error
	State(ctx context.Context, sessionID, userID string) (core.SessionState, error)
	Active(conversationID, userID string) bool
}
