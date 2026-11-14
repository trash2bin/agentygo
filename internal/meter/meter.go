// meter: контракт учёта метрик. Add — безлейбловая запись, AddLabels — запись
// с лейблами цели вызова и класса события; Memory хранит и то, и другое.
package meter

import (
	"sort"
	"strings"
	"sync"
)

type Label struct {
	Key   string
	Value string
}

type Meter interface {
	Add(name string, value float64)
	AddLabels(name string, value float64, labels ...Label)
}

type Noop struct{}

func (Noop) Add(string, float64)                 {}
func (Noop) AddLabels(string, float64, ...Label) {}

type Memory struct {
	mu      sync.RWMutex
	totals  map[string]float64
	labeled map[string]float64
}

func NewMemory() *Memory {
	return &Memory{totals: make(map[string]float64), labeled: make(map[string]float64)}
}

func (m *Memory) Add(name string, value float64) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.totals[name] += value
}

func (m *Memory) AddLabels(name string, value float64, labels ...Label) {
	key := labelKey(name, labels)
	m.mu.Lock()
	defer m.mu.Unlock()

	m.totals[name] += value
	m.labeled[key] += value
}

// Value — суммарное значение метрики по всем лейблам.
func (m *Memory) Value(name string) float64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.totals[name]
}

// Labeled — значение метрики для точного набора лейблов.
func (m *Memory) Labeled(name string, labels ...Label) float64 {
	m.mu.RLock()
	defer m.mu.RUnlock()
	return m.labeled[labelKey(name, labels)]
}

func labelKey(name string, labels []Label) string {
	sorted := make([]Label, len(labels))
	copy(sorted, labels)
	sort.Slice(sorted, func(i, j int) bool { return sorted[i].Key < sorted[j].Key })
	var b strings.Builder
	b.WriteString(name)
	for _, label := range sorted {
		b.WriteByte(0)
		b.WriteString(label.Key)
		b.WriteByte(0)
		b.WriteString(label.Value)
	}
	return b.String()
}
