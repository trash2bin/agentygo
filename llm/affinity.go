package llm

import (
	"container/list"
	"time"
)

const affinityCapacity = 1024

type affinityValue struct {
	provider string
	model    string
	updated  time.Time
	session  string
}

type affinityEntry struct {
	key   string
	value affinityValue
}

type affinityMap struct {
	items map[string]*list.Element
	order *list.List
}

func newAffinityMap() *affinityMap {
	return &affinityMap{items: make(map[string]*list.Element), order: list.New()}
}

func (m *affinityMap) get(conversation string) (affinityValue, bool) {
	element, ok := m.items[conversation]
	if !ok {
		return affinityValue{}, false
	}
	return element.Value.(*affinityEntry).value, true
}

func (m *affinityMap) set(conversation string, value affinityValue) {
	if element, ok := m.items[conversation]; ok {
		element.Value.(*affinityEntry).value = value
		m.order.MoveToFront(element)
		return
	}
	m.items[conversation] = m.order.PushFront(&affinityEntry{key: conversation, value: value})
	for m.order.Len() > affinityCapacity {
		oldest := m.order.Back()
		m.order.Remove(oldest)
		delete(m.items, oldest.Value.(*affinityEntry).key)
	}
}

func (m *affinityMap) len() int {
	return len(m.items)
}
