package core

// LoopConfig задаёт пределы цикла сессии. Нулевые значения означают умолчания ядра,
// кроме ExtraTurns: -1 значит "не задано", 0 отключает дополнительные турны.
type LoopConfig struct {
	ExtraTurns         int
	MaxToolParallelism int
	// ToolRatePerSecond и ToolRateBurst — настройка процесса, а не контракт:
	// без явных значений действует умолчание ядра 5 вызовов/с и всплеск 1.
	// Гейт применяется к тулам провайдера в пределах одной сессии.
	ToolRatePerSecond float64
	ToolRateBurst     int
	// EventSendTimeoutMillis ограничивает ожидание фронта при отправке события:
	// по истечении событие отбрасывается, а нечитающий фронт не тормозит сессию.
	EventSendTimeoutMillis int
	// ParkingTTLMillis сколько живёт запаркованное состояние; 0 = значение по умолчанию.
	ParkingTTLMillis int64
	// MaxConcurrentSessions задаёт ёмкость приёма: сколько сессий исполняется одновременно;
	// 0 и меньше означает значение по умолчанию.
	MaxConcurrentSessions int
	// StateWriteTimeoutMillis ограничивает долговременную запись конца цикла: она идёт
	// на отвязанном от сессии контексте, но не бесконечно.
	StateWriteTimeoutMillis int
	WrapUpPrompt            string
}
