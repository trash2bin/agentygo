package core

// LoopConfig пределы цикла сессии; нулевые значения берут умолчания ядра.
// ExtraTurns: -1 не задано, 0 отключает дополнительные турны.
type LoopConfig struct {
	ExtraTurns              int
	MaxToolParallelism      int
	ToolRatePerSecond       float64
	ToolRateBurst           int
	EventSendTimeoutMillis  int
	ParkingTTLMillis        int64
	MaxConcurrentSessions   int
	StateWriteTimeoutMillis int
	WrapUpPrompt            string
}
