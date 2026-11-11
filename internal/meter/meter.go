package meter

import "sync"

type Meter interface {
	Add(name string, value float64)
}

type Noop struct{}

func (Noop) Add(string, float64) {}

type Memory struct {
	mu     sync.RWMutex
	values map[string]float64
}

func NewMemory() *Memory {
	return &Memory{values: make(map[string]float64)}
}

func (m *Memory) Add(name string, value float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.values[name] += value
}

func (m *Memory) Value(name string) float64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.values[name]
}
