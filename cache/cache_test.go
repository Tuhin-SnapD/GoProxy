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

	input := &Response{
		StatusCode:  200,
		Headers:     map[string][]string{"content-type": {"text/plain"}},
		Body:        []byte("world"),
		VaryHeaders: []string{"Accept-Encoding"},
	}
	m.Set("/hello", input)

	// Mutating the caller's input after Set must not affect the cached entry.
	input.Body[0] = 'X'
	input.Headers["content-type"][0] = "mutated"
	input.VaryHeaders[0] = "mutated"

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
	if len(got.VaryHeaders) != 1 || got.VaryHeaders[0] != "Accept-Encoding" {
		t.Fatalf("expected VaryHeaders [Accept-Encoding], got %v", got.VaryHeaders)
	}

	// Capacity-clipped slices ensure append cannot overwrite cached backing storage.
	_ = append(got.Body, '!')
	_ = append(got.VaryHeaders, "Accept")
	got2 := m.Get("/hello")
	if string(got2.Body) != "world" {
		t.Fatalf("cache body changed after append: %q", string(got2.Body))
	}
	if len(got2.VaryHeaders) != 1 || got2.VaryHeaders[0] != "Accept-Encoding" {
		t.Fatalf("cache VaryHeaders changed after append: %v", got2.VaryHeaders)
	}

	time.Sleep(100 * time.Millisecond)
	if m.Get("/hello") != nil {
		t.Fatal("expected entry to expire")
	}
	if m.Size() != 0 {
		t.Fatalf("expected size 0 after expiry, got %d", m.Size())
	}
}

func TestCacheGetZeroCopyAllocs(t *testing.T) {
	m := New(time.Minute)
	defer m.Close()

	payload := make([]byte, 1<<20) // 1 MiB
	for i := range payload {
		payload[i] = byte(i)
	}
	m.Set("/big", &Response{
		StatusCode:  200,
		Headers:     map[string][]string{"Content-Type": {"application/octet-stream"}},
		Body:        payload,
		VaryHeaders: []string{"Accept-Encoding"},
	})

	allocs := testing.AllocsPerRun(100, func() {
		got := m.Get("/big")
		if got == nil || len(got.Body) != len(payload) {
			t.Fatal("unexpected cache miss or truncated body")
		}
	})
	if allocs != 0 {
		t.Fatalf("Get() allocated %.1f times per hit for a 1 MiB body, want 0", allocs)
	}
}

func TestCacheConcurrentGetSetSameKey(t *testing.T) {
	m := New(time.Minute)
	defer m.Close()

	m.Set("/shared", &Response{
		StatusCode: 200,
		Headers:    map[string][]string{"Content-Type": {"text/plain"}},
		Body:       []byte("initial"),
	})

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if i%4 == 0 {
					m.Set("/shared", &Response{
						StatusCode: 200,
						Headers:    map[string][]string{"Content-Type": {"text/plain"}, "X-Gen": {fmt.Sprintf("%d-%d", id, i)}},
						Body:       []byte(fmt.Sprintf("body-%d-%d", id, i)),
					})
				} else if got := m.Get("/shared"); got != nil {
					_ = len(got.Body)
					_ = got.Headers["Content-Type"]
				}
			}
		}(g)
	}
	wg.Wait()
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

func TestVaryIndexFollowsEntry(t *testing.T) {
	for _, tc := range []struct {
		name   string
		ttl    time.Duration
		remove func(*Manager)
	}{
		{"delete", time.Minute, func(m *Manager) { m.Delete("k") }},
		{"cleanup", time.Nanosecond, func(m *Manager) { m.removeExpired() }},
		{"lookup", time.Nanosecond, func(m *Manager) { m.Get("k") }},
		{"eviction", time.Minute, func(m *Manager) { m.Set("other", &Response{}) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewWithMaxEntries(time.Hour, 1)
			defer m.Close()
			m.SetVaryHeaders("k", []string{"Accept"})
			m.SetWithTTL("k", &Response{}, tc.ttl)
			if m.GetVaryHeaders("k") == nil {
				t.Fatal("missing Vary index after insertion")
			}
			if tc.ttl == time.Nanosecond {
				time.Sleep(time.Millisecond)
			}
			tc.remove(m)
			if got := m.GetVaryHeaders("k"); got != nil {
				t.Fatalf("stale Vary index after removal: %v", got)
			}
		})
	}
}

func TestVarySiblingsAndPolicyChange(t *testing.T) {
	m := New(time.Hour)
	defer m.Close()
	page := &Response{VaryHeaders: []string{"Accept-Language"}}
	m.SetVariantWithTTL("/", "/", &Response{}, time.Hour)
	m.SetVariantWithTTL("/", "en", page, time.Hour)
	if m.Get("/") != nil {
		t.Fatal("plain response could resurface after the last variant expires")
	}
	m.SetVariantWithTTL("/", "fr", page, time.Hour)
	m.SetVariantWithTTL("/", "fr", page, time.Hour)
	m.Delete("en")
	if m.Get("fr") == nil || m.GetVaryHeaders("/") == nil {
		t.Fatal("deleting one variant hid its sibling")
	}
	m.SetVariantWithTTL("/", "br", &Response{VaryHeaders: []string{"Accept-Encoding"}}, time.Hour)
	if m.Get("fr") != nil || m.Size() != 1 {
		t.Fatal("a change of Vary headers left obsolete variants")
	}
	m.Delete("br")
	if m.GetVaryHeaders("/") != nil {
		t.Fatal("removing the last variant left its index")
	}
	m.SetVariantWithTTL("/", "en", page, time.Hour)
	m.Delete("/")
	if m.Get("en") != nil || m.GetVaryHeaders("/") != nil {
		t.Fatal("deleting the base key left a variant behind")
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
