package agent

import (
	"context"

	"github.com/trash2bin/agentygo/core"
)

// StartRequest и Session объявлены в core: их делят контракт и движок сессии.
// Алиасы сохраняют привычные имена для потребителей.
type (
	StartRequest = core.StartRequest
	Session      = core.Session
)

type Agent interface {
	RegisterFront(id string) error
	Start(ctx context.Context, request StartRequest) (Session, error)
	Attach(ctx context.Context, sessionID, userID string) (Session, error)
	Reply(ctx context.Context, sessionID string, reply core.Reply) error
	Stop(ctx context.Context, sessionID string) error
}
