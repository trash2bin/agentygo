package control

import (
	"errors"
	"fmt"
	"slices"

	jsonschemav6 "github.com/santhosh-tekuri/jsonschema/v6"
	"github.com/santhosh-tekuri/jsonschema/v6/kind"
)

// MapValidationError переводит ошибки JSON Schema в русские сообщения для модели:
// решение принимает схема, текст результата — здесь.
func MapValidationError(err error) error {
	var validation *jsonschemav6.ValidationError
	if !errors.As(err, &validation) {
		return err
	}
	if message := localizeCause(validation); message != "" {
		return errors.New(message)
	}
	return err
}

func localizeCause(e *jsonschemav6.ValidationError) string {
	if message := messageFor(e); message != "" {
		return message
	}
	for _, cause := range e.Causes {
		if message := localizeCause(cause); message != "" {
			return message
		}
	}
	return ""
}

func messageFor(e *jsonschemav6.ValidationError) string {
	location := e.InstanceLocation
	switch k := e.ErrorKind.(type) {
	case *kind.Required:
		switch {
		case len(location) == 0:
			return "опросник должен содержать вопросы"
		case len(location) == 2 && location[0] == "questions":
			if slices.Contains(k.Missing, "id") || slices.Contains(k.Missing, "title") {
				return "вопросы должны иметь идентификаторы и заголовки"
			}
			if slices.Contains(k.Missing, "options") {
				return "вопросы с выбором должны содержать варианты"
			}
			if slices.Contains(k.Missing, "kind") {
				return "вопрос должен иметь тип"
			}
		case len(location) == 4 && location[2] == "options":
			if slices.Contains(k.Missing, "id") {
				return "варианты ответов должны иметь идентификаторы"
			}
			if slices.Contains(k.Missing, "label") {
				return "варианты ответов должны иметь заголовки"
			}
		}
	case *kind.MinItems:
		switch {
		case len(location) == 1 && location[0] == "questions":
			return "опросник должен содержать вопросы"
		case len(location) == 3 && location[2] == "options":
			return "вопросы с выбором должны содержать варианты"
		}
	case *kind.MinLength:
		switch {
		case len(location) == 3 && location[0] == "questions" && (location[2] == "id" || location[2] == "title"):
			return "вопросы должны иметь идентификаторы и заголовки"
		case len(location) == 5 && location[2] == "options" && location[4] == "id":
			return "варианты ответов должны иметь идентификаторы"
		case len(location) == 5 && location[2] == "options" && location[4] == "label":
			return "варианты ответов должны иметь заголовки"
		}
	case *kind.Enum:
		if len(location) == 3 && location[0] == "questions" && location[2] == "kind" {
			return fmt.Sprintf("неизвестный тип вопроса %q", k.Got)
		}
	}
	return ""
}
