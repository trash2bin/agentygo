// Package prompts embeds the source templates and renders them for the model.
package prompts

import (
	"embed"
	"strings"
	"text/template"
	"time"
)

//go:embed *.tmpl
var sources embed.FS

func WrapUp() string {
	return mustRender("wrap_up.tmpl", nil)
}

func AskUserDescription() string {
	return mustRender("ask_user_description.tmpl", nil)
}

func AskUserDeclined() string {
	return mustRender("ask_user_declined.tmpl", nil)
}

func AskUserSinglePending() string {
	return mustRender("ask_user_single_pending.tmpl", nil)
}

func AskUserDuplicateQuestionID(id string) string {
	return mustRender("ask_user_duplicate_question_id.tmpl", struct{ ID string }{id})
}

func ToolUnknown(name string) string {
	return mustRender("tool_unknown.tmpl", struct{ Name string }{name})
}

func ToolCallInterrupted() string {
	return mustRender("tool_call_interrupted.tmpl", nil)
}

func ToolCallCancelled() string {
	return mustRender("tool_call_cancelled.tmpl", nil)
}

func ToolTimeout(name string, timeout time.Duration) string {
	return mustRender("tool_timeout.tmpl", struct {
		Name    string
		Timeout string
	}{name, timeout.String()})
}

func ToolCallLimit(name string) string {
	return mustRender("tool_call_limit.tmpl", struct{ Name string }{name})
}

func ToolArgumentsTooLarge(name string, limit int) string {
	return mustRender("tool_arguments_too_large.tmpl", struct {
		Name  string
		Limit int
	}{name, limit})
}

func ToolBudgetReached() string {
	return mustRender("tool_budget_reached.tmpl", nil)
}

func ToolUnavailableFinal() string {
	return mustRender("tool_unavailable_final.tmpl", nil)
}

func ToolNotInteractive(name string) string {
	return mustRender("tool_not_interactive.tmpl", struct{ Name string }{name})
}

func InteractionKindRequired() string {
	return mustRender("interaction_kind_required.tmpl", nil)
}

func ToolParkDuplicate() string {
	return mustRender("tool_park_duplicate.tmpl", nil)
}

func ToolArgsInvalidJson(snippet string) string {
	return mustRender("tool_args_invalid_json.tmpl", struct{ Snippet string }{snippet})
}

func mustRender(name string, values any) string {
	parsed, err := template.ParseFS(sources, name)
	if err != nil {
		panic(err)
	}
	var output strings.Builder
	if err := parsed.ExecuteTemplate(&output, name, values); err != nil {
		panic(err)
	}
	return output.String()
}
