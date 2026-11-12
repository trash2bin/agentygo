package control

import (
	"context"
	"errors"
	"fmt"

	"market-agent/internal/agent/tools"
	"market-agent/internal/core"
)

// RegisterAll ставит control-тулзы агента в реестр сессии.
func RegisterAll(r *tools.Registry, session Session) error {
	if session == nil {
		return errors.New("control session is nil")
	}
	if err := tools.Register(r, tools.Typed[AskUserInput, core.Reply]{
		Name:        "ask_user",
		Description: "Ask the user for missing information and wait for a reply.",
		Control:     &tools.ControlMeta{},
		MapError:    MapValidationError,
		Handler: func(ctx context.Context, callID string, in AskUserInput) (core.Reply, error) {
			interaction := in.Interaction
			if interaction.ID == "" {
				interaction.ID = callID
			}
			if err := session.BeginWait(interaction); err != nil {
				session.ResetWait()
				return core.Reply{}, fmt.Errorf("не удалось сохранить ожидание ответа: %w", err)
			}
			if err := session.Deliver(interaction); err != nil {
				session.ResetWait()
				return core.Reply{}, fmt.Errorf("не удалось доставить опросник: %w", err)
			}
			reply, err := session.WaitReply(ctx)
			if err != nil {
				return core.Reply{}, fmt.Errorf("сессия отменена: %w", err)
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
	return tools.Register(r, tools.Typed[FinishInput, string]{
		Name:        "finish",
		Description: "Finish the session and return the final answer.",
		Control:     &tools.ControlMeta{Terminal: true, Reject: "finish вызывается отдельно"},
		Handler: func(_ context.Context, _ string, in FinishInput) (string, error) {
			return in.Answer, nil
		},
	})
}
