package ratelimit

import (
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestAllowAndRetryAfter(t *testing.T) {
	m := New(3)
	defer m.Close()
	defer m.Close() // must be idempotent

	for i := 0; i < 3; i++ {
		allowed, retry := m.AllowWithRetryAfter("192.0.2.1")
		if !allowed || retry != 0 {
			t.Fatalf("request %d should be allowed, got allowed=%v retry=%v", i+1, allowed, retry)
		}
	}

	allowed, retry := m.AllowWithRetryAfter("192.0.2.1")
	if allowed {
		t.Fatal("4th request should be blocked")
	}
	if retry < time.Second {
		t.Fatalf("expected retry >= 1s, got %v", retry)
	}

	// Separate IP must remain unaffected
	if !m.Allow("192.0.2.2") {
		t.Fatal("different IP should be allowed")
	}
}

func TestConcurrentFirstAccessNoRace(t *testing.T) {
	m := New(5)
	defer m.Close()

	var allowed int64
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if m.Allow("198.51.100.7") {
				atomic.AddInt64(&allowed, 1)
			}
		}()
	}
	wg.Wait()

	if allowed != 5 {
		t.Fatalf("expected exactly 5 allowed requests under concurrency, got %d", allowed)
	}
}

func TestMaxIPsCapEviction(t *testing.T) {
	m := NewWithMaxIPs(5, 3)
	defer m.Close()

	for _, ip := range []string{"192.0.2.1", "192.0.2.2", "192.0.2.3", "192.0.2.4", "192.0.2.5"} {
		if !m.Allow(ip) {
			t.Fatalf("expected %s to be allowed", ip)
		}
		time.Sleep(2 * time.Millisecond)
	}

	if got := m.TrackedIPs(); got > 3 {
		t.Fatalf("expected tracked IPs <= 3, got %d", got)
	}
}
