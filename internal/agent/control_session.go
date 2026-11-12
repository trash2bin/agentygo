package agent

import (
	"context"

	"market-agent/internal/agent/control"
	"market-agent/internal/core"
)

// controlSession — реализация control.Session поверх runtimeSession.
type controlSession struct {
	service *Service
	runtime *runtimeSession
}

func (c controlSession) BeginWait(interaction core.Interaction) error {
	session := c.runtime
	session.mu.Lock()
	session.waiting = true
	session.state.Status = "waiting_reply"
	pending := interaction
	session.state.PendingInput = &pending
	session.mu.Unlock()
	return c.service.saveState(session)
}

func (c controlSession) Deliver(interaction core.Interaction) error {
	return c.service.emit(c.runtime, core.Event{Kind: core.EventInteraction, Interaction: &interaction})
}

func (c controlSession) WaitReply(ctx context.Context) (core.Reply, error) {
	select {
	case <-ctx.Done():
		return core.Reply{}, ctx.Err()
	case reply := <-c.runtime.replies:
		return reply, nil
	}
}

func (c controlSession) ResetWait() {
	session := c.runtime
	session.mu.Lock()
	session.waiting = false
	session.state.Status = "running"
	session.state.PendingInput = nil
	session.mu.Unlock()
}

func (c controlSession) CommitWait() error {
	c.ResetWait()
	return c.service.saveState(c.runtime)
}

var _ control.Session = controlSession{}
