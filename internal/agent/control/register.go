package control

import (
	"context"
	"errors"

	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
	"market-agent/prompts"
)

// RegisterAll ставит control-тулзы агента в реестр сессии.
func RegisterAll(r *tools.Registry, session Session) error {
	if session == nil {
		return errors.New("control session is nil")
	}
	if err := tools.Register(r, tools.Typed[AskUserInput, core.Reply]{
		Name:        AskUserName,
		Description: prompts.MustText(prompts.AskUserDescription(prompts.AskUserDescriptionInput{})),
		Control:     true,
		Handler: func(_ context.Context, callID string, in AskUserInput) (core.Reply, error) {
			session.SetPending(core.Interaction{ID: callID, Title: in.Title, Questions: in.Questions})
			return core.Reply{}, ErrParked
		},
	}); err != nil {
		return err
	}
	return nil
}
