package control

import (
	"context"
	"errors"

	"market-agent/internal/core"
)

// ErrResumption — ошибка записи при возобновлении: ответ уже потреблён,
// турн нельзя продолжать в состоянии, расходящемся с сохранённым.
var ErrResumption = errors.New("resumption state write failed")

// Session — узкий контур сессии, нужный хендлерам control-тулов:
// ожидание Reply, запись состояния/истории и доставка событий.
type Session interface {
	// BeginWait фиксирует ожидание ответа в памяти и сохраняет состояние сессии.
	BeginWait(interaction core.Interaction) error
	// Deliver доставляет опросник фронту.
	Deliver(interaction core.Interaction) error
	// WaitReply ждёт Reply или отмены сессии.
	WaitReply(ctx context.Context) (core.Reply, error)
	// ResetWait сбрасывает ожидание в памяти без сохранения.
	ResetWait()
	// CommitWait снимает ожидание в памяти и сохраняет состояние сессии.
	CommitWait() error
}
