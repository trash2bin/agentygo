package agentengine

import (
	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/internal/control"
)

// controlSession — реализация control.Session поверх runtimeSession.
type controlSession struct {
	runtime *runtimeSession
}

func (c controlSession) SetPending(interaction core.Interaction) {
	session := c.runtime
	pending := interaction
	session.mu.Lock()
	session.state.PendingInput = &pending
	session.state.PendingCallID = interaction.ID
	session.mu.Unlock()
}

var _ control.Session = controlSession{}
