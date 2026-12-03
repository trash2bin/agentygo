package control

import (
	"errors"

	"github.com/trash2bin/agentygo/core"
)

// ErrParked — не ошибка: интерактивный тул объявил ожидаемый ввод, loop
// приостанавливает сессию до Reply, горутина loop завершается.
var ErrParked = errors.New("session parked awaiting user reply")

// AskUserName — имя интерактивного тула: единственный тул, который паркует сессию.
const AskUserName = "ask_user"

// Session — узкий контур сессии для хендлеров control-тулов: хендлер только
// объявляет, что именно спросить. Запись состояния паузы и выдача опросника
// фронту — шаги loop, у которого есть полный турн.
type Session interface {
	// SetPending объявляет ожидаемый ввод в памяти: в store ничего не пишет
	// и парковку не фиксирует.
	SetPending(interaction core.Interaction)
}
