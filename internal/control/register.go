package control

import (
	"context"
	"errors"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/tools"
)

// RegisterAll ставит control-тулзы агента в реестр сессии.
func RegisterAll(r *tools.Registry, session Session) error {
	if session == nil {
		return errors.New("control session is nil")
	}
	if err := tools.Register(r, tools.Typed[AskUserInput, core.Reply]{
		Name:        AskUserName,
		Description: prompts.AskUserDescription(),
		Control:     true,
		Handler: func(_ context.Context, callID string, in AskUserInput) (core.Reply, error) {
			interaction, err := in.interaction(callID)
			if err != nil {
				return core.Reply{}, err
			}
			session.SetPending(interaction)
			return core.Reply{}, ErrParked
		},
	}); err != nil {
		return err
	}
	return nil
}
