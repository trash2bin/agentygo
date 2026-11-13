// Package prompts embeds source templates and exposes their generated renderers.
package prompts

import (
	"embed"
	"strings"
	"text/template"
)

//go:generate go run market-agent/cmd/promptgen -source . -output prompts_gen.go

//go:embed *.tmpl
var sources embed.FS

// MustText рендерит статический шаблон: без функций в шаблоне рендер не падает.
func MustText(text string, err error) string {
	if err != nil {
		panic(err)
	}
	return text
}

func render(name string, values any) (string, error) {
	parsed, err := template.ParseFS(sources, name)
	if err != nil {
		return "", err
	}
	var output strings.Builder
	if err := parsed.ExecuteTemplate(&output, name, values); err != nil {
		return "", err
	}
	return output.String(), nil
}
