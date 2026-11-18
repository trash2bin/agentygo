// affinity: заметка «какая цель последней успешно обслужила диалог».
// Карта живёт в памяти процесса и ограничена ёмкостью: протухшая запись не
// удаляется отдельно, её просто не применяют, поэтому обхода всей карты нет.
package llm

import (
	"container/list"
	"time"
)

// Предел числа диалогов в карте; запись это две строки и время.
const affinityCapacity = 1024

type affinityValue struct {
	provider string
	model    string
	updated  time.Time
	// session: прогон, обновивший запись. Внутри прогона прилипание не зависит от
	// срока годности prefix cache провайдера, между репликами — зависит.
	session string
}

type affinityEntry struct {
	key   string
	value affinityValue
}

// Карта заметок с вытеснением по порядку обновления.
// Методы не берут лок: состояние принадлежит Router.mu, который уже держит вызывающий.
type affinityMap struct {
	items map[string]*list.Element
	order *list.List
}

func newAffinityMap() *affinityMap {
	return &affinityMap{items: make(map[string]*list.Element), order: list.New()}
}

// get не меняет порядок: заметка читается на каждом плане, а порядок задаёт
// только успех, поэтому чтению достаточно read-лока.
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
