package prompts

import (
	"embed"
	"strings"
	"text/template"
)

//go:embed *.tmpl
var sources embed.FS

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
