package control

import (
	"context"
	"errors"
	"fmt"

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
		Name:        "ask_user",
		Description: prompts.MustText(prompts.AskUserDescription(prompts.AskUserDescriptionInput{})),
		Control:     true,
		Handler: func(ctx context.Context, callID string, in AskUserInput) (core.Reply, error) {
			interaction := in.Interaction
			if interaction.ID == "" {
				interaction.ID = callID
			}
			if err := session.BeginWait(interaction); err != nil {
				session.ResetWait()
				return core.Reply{}, fmt.Errorf("%s: %w", prompts.MustText(prompts.ControlErrSaveWait(prompts.ControlErrSaveWaitInput{})), err)
			}
			if err := session.Deliver(interaction); err != nil {
				session.ResetWait()
				return core.Reply{}, fmt.Errorf("%s: %w", prompts.MustText(prompts.ControlErrDeliver(prompts.ControlErrDeliverInput{})), err)
			}
			reply, err := session.WaitReply(ctx)
			if err != nil {
				return core.Reply{}, fmt.Errorf("%s: %w", prompts.MustText(prompts.ControlErrWaitCancelled(prompts.ControlErrWaitCancelledInput{})), err)
			}
			if err := session.CommitWait(); err != nil {
				session.ResetWait()
				return core.Reply{}, fmt.Errorf("%w: %v", ErrResumption, err)
			}
			return reply, nil
		},
	}); err != nil {
		return err
	}
	return nil
}
