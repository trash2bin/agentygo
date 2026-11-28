package agentengine

import (
	"errors"
	"strings"
)

// Движку нужен только интерфейс Guard, поэтому тесты подставляют свои политики:
// реализации правил живут в приложении и проверяются там.

// passGuard принимает любой ввод.
type passGuard struct{}

func (passGuard) Validate(string) error { return nil }

// limitGuard отвергает ввод длиннее лимита: на нём видно, что именно движок
// отдаёт политике — весь ответ целиком, а не отдельные поля.
type limitGuard struct{ runes int }

func (g limitGuard) Validate(input string) error {
	if len([]rune(input)) > g.runes {
		return errInputTooLarge
	}
	return nil
}

var errInputTooLarge = errors.New("input too large")

// blockGuard отвергает ввод с любой из подстрок markers: проверяется проводка
// ошибки политики через Start и Reply, а не сами шаблоны — их проверяет приложение.
type blockGuard struct{ markers []string }

func (g blockGuard) Validate(input string) error {
	for _, marker := range g.markers {
		if strings.Contains(input, marker) {
			return errInputBlocked
		}
	}
	return nil
}

var errInputBlocked = errors.New("input blocked")
