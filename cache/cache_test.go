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

func TestCacheBodyBudget(t *testing.T) {
	const mib = 1 << 20
	m := NewWithLimits(time.Minute, 10, 2*mib)
	defer m.Close()
	put := func(key string, n int, ttl time.Duration) { m.SetWithTTL(key, &Response{Body: make([]byte, n)}, ttl) }
	check := func(count int, bytes int64) {
		t.Helper()
		if m.Size() != count || m.Bytes() != bytes {
			t.Fatalf("got %d entries, %d bytes; want %d, %d", m.Size(), m.Bytes(), count, bytes)
		}
	}
	put("a", mib, time.Minute)
	put("b", mib, 2*time.Minute)
	put("c", mib, 3*time.Minute)
	check(2, 2*mib)
	if m.Get("a") != nil || m.Get("b") == nil || m.Get("c") == nil {
		t.Fatal("expected eviction in expiry order")
	}
	put("huge", 3*mib, time.Minute)
	if m.Get("huge") != nil {
		t.Fatal("oversized response retained")
	}
	check(2, 2*mib)
	put("b", 1, time.Minute)
	check(2, mib+1)
	put("d", 2*mib, time.Hour)
	check(1, 2*mib)
	m.Delete("d")
	check(0, 0)
	put("expire", 3, time.Nanosecond)
	time.Sleep(time.Millisecond)
	m.removeExpired()
	check(0, 0)
	put("clear", 7, time.Hour)
	m.Clear()
	check(0, 0)
}

func TestConcurrentReplacementAccounting(t *testing.T) {
	m := NewWithLimits(time.Minute, 20, 128)
	defer m.Close()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for n := 0; n < 50; n++ {
				m.Set("shared", &Response{Body: []byte("abc")})
				m.Delete("shared")
			}
		}()
	}
	wg.Wait()
	m.Set("shared", &Response{Body: []byte("done")})
	if m.Size() != 1 || m.Bytes() != 4 {
		t.Fatalf("count=%d bytes=%d", m.Size(), m.Bytes())
	}
}
