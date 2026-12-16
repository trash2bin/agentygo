package control

import (
	"context"

	"github.com/trash2bin/agentygo/core"
	"github.com/trash2bin/agentygo/prompts"
	"github.com/trash2bin/agentygo/tools"
)

// имя встроенного интерактивного тула.
const AskUserName = "ask_user"

// ставит control-тулзы агента в реестр сессии.
func RegisterAll(r *tools.Registry) error {
	return tools.Register(r, tools.Typed[AskUserInput, core.Reply]{
		Name:        AskUserName,
		Description: prompts.AskUserDescription(),
		Control:     true,
		Handler: func(_ context.Context, _ string, in AskUserInput) (core.Reply, error) {
			interaction, err := in.interaction()
			if err != nil {
				return core.Reply{}, err
			}
			return core.Reply{}, tools.Park(interaction)
		},
	})
}
