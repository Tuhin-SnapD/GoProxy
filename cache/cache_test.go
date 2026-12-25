package cache

import (
	"fmt"
	"sync"
	"testing"
	"time"
)

func TestCacheSetGetAndExpiry(t *testing.T) {
	m := New(80 * time.Millisecond)
	defer m.Close()

	m.Set("/hello", &Response{
		StatusCode: 200,
		Headers:    map[string][]string{"content-type": {"text/plain"}},
		Body:       []byte("world"),
	})

	got := m.Get("/hello")
	if got == nil {
		t.Fatal("expected cache hit, got nil")
	}
	if string(got.Body) != "world" {
		t.Fatalf("expected body %q, got %q", "world", string(got.Body))
	}
	if got.Headers["Content-Type"][0] != "text/plain" {
		t.Fatalf("expected canonicalized Content-Type header, got %v", got.Headers)
	}

	// Mutating returned response must not affect cached copy
	got.Body[0] = 'X'
	got.Headers["Content-Type"][0] = "mutated"
	got2 := m.Get("/hello")
	if string(got2.Body) != "world" {
		t.Fatalf("cache body was mutated: %q", string(got2.Body))
	}
	if got2.Headers["Content-Type"][0] != "text/plain" {
		t.Fatalf("cache header was mutated: %v", got2.Headers)
	}

	time.Sleep(100 * time.Millisecond)
	if m.Get("/hello") != nil {
		t.Fatal("expected entry to expire")
	}
	if m.Size() != 0 {
		t.Fatalf("expected size 0 after expiry, got %d", m.Size())
	}
}

func TestCacheMaxEntriesEviction(t *testing.T) {
	m := NewWithMaxEntries(time.Minute, 3)
	defer m.Close()

	for i := 0; i < 5; i++ {
		m.Set(fmt.Sprintf("/k%d", i), &Response{StatusCode: 200, Body: []byte("ok")})
		time.Sleep(2 * time.Millisecond)
	}

	if m.Size() > 3 {
		t.Fatalf("expected cache size <= 3, got %d", m.Size())
	}
}

func TestCacheClearAndConcurrentAccess(t *testing.T) {
	m := New(time.Minute)
	defer m.Close()
	defer m.Close() // must be idempotent

	var wg sync.WaitGroup
	for g := 0; g < 10; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 50; i++ {
				k := fmt.Sprintf("/g%d/%d", id, i)
				m.Set(k, &Response{StatusCode: 200, Body: []byte("data")})
				_ = m.Get(k)
				if i%17 == 0 {
					m.Clear()
				}
			}
		}(g)
	}
	wg.Wait()
	m.Clear()
	if m.Size() != 0 {
		t.Fatalf("expected empty cache after Clear, got %d", m.Size())
	}
}
