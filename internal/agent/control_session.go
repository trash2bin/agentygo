package agent

import (
	"market-agent/internal/agent/control"
	"market-agent/internal/core"
)

// controlSession — реализация control.Session поверх runtimeSession.
type controlSession struct {
	runtime *runtimeSession
}

func (c controlSession) SetPending(interaction core.Interaction) {
	session := c.runtime
	pending := interaction
	session.mu.Lock()
	session.waiting = true
	session.state.PendingInput = &pending
	session.state.PendingCallID = interaction.ID
	session.mu.Unlock()
}

var _ control.Session = controlSession{}
