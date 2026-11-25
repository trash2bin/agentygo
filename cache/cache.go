package cache

import (
	"container/list"
	"context"
	"errors"
	"sync"
	"time"
)

const DefaultCapacity = 1024

type Cache interface {
	Get(context.Context, string) ([]byte, bool, error)
	Set(context.Context, string, []byte, time.Duration) error
}

func NewDefault() (Cache, error) {
	return NewMemory(DefaultCapacity)
}

type entry struct {
	key       string
	value     []byte
	expiresAt time.Time
}

type Memory struct {
	mu       sync.Mutex
	capacity int
	items    map[string]*list.Element
	lru      *list.List
	now      func() time.Time
}

func NewMemory(capacity int) (*Memory, error) {
	if capacity < 1 {
		return nil, errors.New("cache capacity must be positive")
	}
	return &Memory{capacity: capacity, items: make(map[string]*list.Element), lru: list.New(), now: time.Now}, nil
}

func (m *Memory) Get(_ context.Context, key string) ([]byte, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	element, ok := m.items[key]
	if !ok {
		return nil, false, nil
	}
	value := element.Value.(*entry)
	if !value.expiresAt.IsZero() && !m.now().Before(value.expiresAt) {
		m.remove(element)
		return nil, false, nil
	}
	m.lru.MoveToFront(element)
	return append([]byte(nil), value.value...), true, nil
}

func (m *Memory) Set(_ context.Context, key string, value []byte, ttl time.Duration) error {
	if key == "" {
		return errors.New("cache key is empty")
	}
	if ttl < 0 {
		return errors.New("cache ttl cannot be negative")
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	expiresAt := time.Time{}
	if ttl > 0 {
		expiresAt = m.now().Add(ttl)
	}
	if element, ok := m.items[key]; ok {
		valueEntry := element.Value.(*entry)
		valueEntry.value = append(valueEntry.value[:0], value...)
		valueEntry.expiresAt = expiresAt
		m.lru.MoveToFront(element)
		return nil
	}
	element := m.lru.PushFront(&entry{key: key, value: append([]byte(nil), value...), expiresAt: expiresAt})
	m.items[key] = element
	for len(m.items) > m.capacity {
		m.remove(m.lru.Back())
	}
	return nil
}

func (m *Memory) remove(element *list.Element) {
	if element == nil {
		return
	}
	delete(m.items, element.Value.(*entry).key)
	m.lru.Remove(element)
}
