package cache

import (
	"bytes"
	"fmt"
	"io"
	"net/http"
	"sync"
	"testing"
	"time"
)

func TestCacheSetGetAndExpiry(t *testing.T) {
	m := New(80 * time.Millisecond)
	defer m.Close()

	input := ResponseInput{
		StatusCode:  http.StatusOK,
		Headers:     http.Header{"content-type": {"text/plain"}, "X-Multi": {"a", "b"}},
		Body:        []byte("world"),
		ETag:        `"v1"`,
		VaryHeaders: []string{"Accept-Encoding"},
	}
	m.Set("/hello", NewResponse(input))

	// Mutating the caller's input after NewResponse/Set must not affect the cached entry.
	input.Body[0] = 'X'
	input.Headers["content-type"][0] = "mutated"
	input.Headers["X-Multi"][0] = "mutated"
	input.VaryHeaders[0] = "mutated"

	got := m.Get("/hello")
	if got == nil {
		t.Fatal("expected cache hit, got nil")
	}
	if got.StatusCode() != http.StatusOK {
		t.Fatalf("expected status 200, got %d", got.StatusCode())
	}
	if got.ETag() != `"v1"` {
		t.Fatalf("expected ETag %q, got %q", `"v1"`, got.ETag())
	}
	if got.BodyLen() != len("world") {
		t.Fatalf("expected body len %d, got %d", len("world"), got.BodyLen())
	}
	bodyBytes, err := io.ReadAll(got.BodyReader())
	if err != nil {
		t.Fatalf("BodyReader() error: %v", err)
	}
	if string(bodyBytes) != "world" {
		t.Fatalf("expected body %q, got %q", "world", string(bodyBytes))
	}
	var buf bytes.Buffer
	if n, err := got.WriteBody(&buf); err != nil || n != len("world") || buf.String() != "world" {
		t.Fatalf("WriteBody() = (%d, %v, %q), want (%d, nil, %q)", n, err, buf.String(), len("world"), "world")
	}
	if got.Header("Content-Type") != "text/plain" {
		t.Fatalf("expected canonicalized Content-Type header, got %q", got.Header("Content-Type"))
	}

	// Mutating slices or maps returned/populated by accessors must not affect cached state.
	multi := got.HeaderValues("X-Multi")
	if len(multi) != 2 || multi[0] != "a" || multi[1] != "b" {
		t.Fatalf("expected X-Multi [a b], got %v", multi)
	}
	multi[0] = "mutated"

	copied := make(http.Header)
	got.CopyHeaders(copied)
	copied.Set("Content-Type", "mutated")
	copied["X-Multi"][1] = "mutated"

	vary := got.VaryHeaders()
	if len(vary) != 1 || vary[0] != "Accept-Encoding" {
		t.Fatalf("expected VaryHeaders [Accept-Encoding], got %v", vary)
	}
	vary[0] = "mutated"

	got2 := m.Get("/hello")
	if got2.Header("Content-Type") != "text/plain" {
		t.Fatalf("cached Content-Type mutated: %q", got2.Header("Content-Type"))
	}
	if vals := got2.HeaderValues("X-Multi"); len(vals) != 2 || vals[0] != "a" || vals[1] != "b" {
		t.Fatalf("cached X-Multi mutated: %v", vals)
	}
	if vary2 := got2.VaryHeaders(); len(vary2) != 1 || vary2[0] != "Accept-Encoding" {
		t.Fatalf("cached VaryHeaders mutated: %v", vary2)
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
	m.Set("/big", NewResponse(ResponseInput{
		StatusCode:  http.StatusOK,
		Headers:     http.Header{"Content-Type": {"application/octet-stream"}},
		Body:        payload,
		ETag:        `"big"`,
		VaryHeaders: []string{"Accept-Encoding"},
	}))

	allocs := testing.AllocsPerRun(100, func() {
		got := m.Get("/big")
		if got == nil || got.BodyLen() != len(payload) {
			t.Fatal("unexpected cache miss or truncated body")
		}
		if got.StatusCode() != http.StatusOK || got.Header("Content-Type") != "application/octet-stream" || got.ETag() != `"big"` {
			t.Fatal("unexpected response metadata")
		}
		n, err := got.WriteBody(io.Discard)
		if err != nil || n != len(payload) {
			t.Fatalf("WriteBody() = (%d, %v), want (%d, nil)", n, err, len(payload))
		}
	})
	if allocs != 0 {
		t.Fatalf("Get() + read-only accessors allocated %.1f times per hit for a 1 MiB body, want 0", allocs)
	}
}

func TestCacheConcurrentGetSetSameKey(t *testing.T) {
	m := New(time.Minute)
	defer m.Close()

	m.Set("/shared", NewResponse(ResponseInput{
		StatusCode: http.StatusOK,
		Headers:    http.Header{"Content-Type": {"text/plain"}},
		Body:       []byte("initial"),
	}))

	var wg sync.WaitGroup
	for g := 0; g < 8; g++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for i := 0; i < 200; i++ {
				if i%4 == 0 {
					m.Set("/shared", NewResponse(ResponseInput{
						StatusCode: http.StatusOK,
						Headers:    http.Header{"Content-Type": {"text/plain"}, "X-Gen": {fmt.Sprintf("%d-%d", id, i)}},
						Body:       []byte(fmt.Sprintf("body-%d-%d", id, i)),
					}))
				} else if got := m.Get("/shared"); got != nil {
					_ = got.BodyLen()
					_ = got.Header("Content-Type")
					_, _ = got.WriteBody(io.Discard)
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
		m.Set(fmt.Sprintf("/k%d", i), NewResponse(ResponseInput{StatusCode: http.StatusOK, Body: []byte("ok")}))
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
		{"eviction", time.Minute, func(m *Manager) { m.Set("other", NewResponse(ResponseInput{})) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			m := NewWithMaxEntries(time.Hour, 1)
			defer m.Close()
			m.SetVaryHeaders("k", []string{"Accept"})
			m.SetWithTTL("k", NewResponse(ResponseInput{}), tc.ttl)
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
	page := NewResponse(ResponseInput{VaryHeaders: []string{"Accept-Language"}})
	m.SetVariantWithTTL("/", "/", NewResponse(ResponseInput{}), time.Hour)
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
	m.SetVariantWithTTL("/", "br", NewResponse(ResponseInput{VaryHeaders: []string{"Accept-Encoding"}}), time.Hour)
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
				m.Set(k, NewResponse(ResponseInput{StatusCode: http.StatusOK, Body: []byte("data")}))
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

func BenchmarkCacheGet(b *testing.B) {
	for _, size := range []int{4 << 10, 64 << 10, 1 << 20, 5 << 20} {
		name := fmt.Sprintf("%dKiB", size>>10)
		if size >= 1<<20 {
			name = fmt.Sprintf("%dMiB", size>>20)
		}
		b.Run(name, func(b *testing.B) {
			m := New(time.Minute)
			defer m.Close()

			payload := make([]byte, size)
			m.Set("/item", NewResponse(ResponseInput{
				StatusCode:  http.StatusOK,
				Headers:     http.Header{"Content-Type": {"application/octet-stream"}},
				Body:        payload,
				ETag:        `"bench"`,
				VaryHeaders: []string{"Accept-Encoding"},
			}))

			b.ReportAllocs()
			b.ResetTimer()
			for i := 0; i < b.N; i++ {
				got := m.Get("/item")
				if got == nil || got.BodyLen() != size {
					b.Fatal("unexpected cache miss")
				}
				if _, err := got.WriteBody(io.Discard); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
