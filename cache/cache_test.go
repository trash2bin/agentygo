package cache

import (
	"context"
	"testing"
	"time"
)

func TestNewDefaultReturnsUsableCache(t *testing.T) {
	cache, err := NewDefault()
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	if err := cache.Set(ctx, "k", []byte("v"), time.Minute); err != nil {
		t.Fatal(err)
	}
	value, ok, err := cache.Get(ctx, "k")
	if err != nil || !ok || string(value) != "v" {
		t.Fatalf("default cache = %q, %v, %v", value, ok, err)
	}
}

func TestMemoryHonorsTTLAndEvictsLeastRecentlyUsed(t *testing.T) {
	cache, err := NewMemory(2)
	if err != nil {
		t.Fatal(err)
	}
	now := time.Now()
	cache.now = func() time.Time { return now }
	ctx := context.Background()
	if err := cache.Set(ctx, "a", []byte("one"), time.Minute); err != nil {
		t.Fatal(err)
	}
	if err := cache.Set(ctx, "b", []byte("two"), 0); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := cache.Get(ctx, "a"); !ok {
		t.Fatal("expected a to be cached")
	}
	if err := cache.Set(ctx, "c", []byte("three"), 0); err != nil {
		t.Fatal(err)
	}
	if _, ok, _ := cache.Get(ctx, "b"); ok {
		t.Fatal("least recently used entry b was not evicted")
	}
	now = now.Add(time.Minute)
	if _, ok, _ := cache.Get(ctx, "a"); ok {
		t.Fatal("expired entry a was returned")
	}
}
