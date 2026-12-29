package metrics

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"goproxy/cache"
)

func TestSnapshotAndHandlers(t *testing.T) {
	c := New()
	c.SetCacheBytesFunc(func() int64 { return 12345 })
	c.SetCacheSizeFunc(func() int { return 7 })
	c.SetConfig("http://localhost:8081", 100, 5*time.Minute+125*time.Millisecond)

	c.IncrementTotalRequests()
	c.IncrementTotalRequests()
	c.IncrementTotalRequests()
	c.IncrementCacheHits()
	c.IncrementCacheMisses()
	c.IncrementCacheBypasses()
	c.IncrementBlockedRequests()
	c.IncrementErrorRequests()

	for i := 1; i <= 10; i++ {
		c.RecordResponseTime(time.Duration(i) * time.Millisecond)
	}

	s := c.Snapshot()
	if s.TotalRequests != 3 || s.CacheHits != 1 || s.CacheMisses != 1 || s.CacheBypasses != 1 {
		t.Fatalf("unexpected counters: %+v", s)
	}
	if s.CacheHitRate != 50.0 {
		t.Fatalf("expected hit rate 50.0, got %v", s.CacheHitRate)
	}
	if s.CacheBytes != 12345 {
		t.Fatalf("wrong byte gauge: %d", s.CacheBytes)
	}
	if s.CacheSize != 7 {
		t.Fatalf("expected cache size 7, got %d", s.CacheSize)
	}
	if s.P95ResponseTimeMs <= s.P50ResponseTimeMs {
		t.Fatalf("expected p95 > p50, got p50=%v p95=%v", s.P50ResponseTimeMs, s.P95ResponseTimeMs)
	}

	// Prometheus endpoint
	rr := httptest.NewRecorder()
	c.HandleMetrics(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if rr.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", rr.Code)
	}
	body := rr.Body.String()
	if !strings.Contains(body, "# TYPE goproxy_uptime_seconds gauge") {
		t.Fatalf("expected goproxy_uptime_seconds to be gauge, got:\n%s", body)
	}
	if !strings.Contains(body, "goproxy_cache_bytes 12345") {
		t.Fatal("missing byte gauge")
	}
	if !strings.Contains(body, "goproxy_cache_entries 7") {
		t.Fatalf("expected goproxy_cache_entries 7 in metrics:\n%s", body)
	}
	for _, line := range []string{
		"# TYPE goproxy_rate_limit_per_min gauge",
		"goproxy_rate_limit_per_min 100",
		"# TYPE goproxy_cache_ttl_seconds gauge",
		"goproxy_cache_ttl_seconds 300.125",
		"# TYPE goproxy_backend_info gauge",
		`goproxy_backend_info{backend="http://localhost:8081"} 1`,
	} {
		if !strings.Contains(body, "\n"+line+"\n") {
			t.Errorf("missing Prometheus line %q", line)
		}
	}

	// JSON metrics endpoint
	rrJSON := httptest.NewRecorder()
	c.HandleJSONMetrics(rrJSON, httptest.NewRequest(http.MethodGet, "/metrics.json", nil))
	var parsed Snapshot
	if err := json.Unmarshal(rrJSON.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid JSON metrics: %v", err)
	}
	if parsed.CacheBytes != 12345 || parsed.CacheSize != 7 || parsed.BackendURL != "http://localhost:8081" ||
		parsed.RateLimitPerMin != 100 || parsed.CacheTTLSeconds != 300.125 {
		t.Fatalf("unexpected JSON snapshot: %+v", parsed)
	}
}

func TestMetricsEscapesBackendLabel(t *testing.T) {
	c := New()
	c.SetConfig("http://localhost:8081/a\"b\\c\nd", 100, time.Minute)

	rr := httptest.NewRecorder()
	c.HandleMetrics(rr, httptest.NewRequest(http.MethodGet, "/metrics", nil))

	const want = `goproxy_backend_info{backend="http://localhost:8081/a\"b\\c\nd"} 1`
	if !strings.Contains(rr.Body.String(), "\n"+want+"\n") {
		t.Errorf("missing escaped Prometheus line %q", want)
	}
}

func TestRecentRequestsRingBuffer(t *testing.T) {
	c := New()
	for i := 0; i < 250; i++ {
		c.AddRequestLog(RequestLogEntry{Path: "/p", Status: 200, Bytes: i})
	}
	rr := httptest.NewRecorder()
	c.HandleRecentRequests(rr, httptest.NewRequest(http.MethodGet, "/requests.json", nil))
	var list []RequestLogEntry
	if err := json.Unmarshal(rr.Body.Bytes(), &list); err != nil {
		t.Fatalf("invalid JSON requests log: %v", err)
	}
	if len(list) != maxRecentRequests {
		t.Fatalf("expected %d entries, got %d", maxRecentRequests, len(list))
	}
	if list[0].Bytes != 50 || list[len(list)-1].Bytes != 249 {
		t.Fatalf("ring buffer order mismatch: first=%d last=%d", list[0].Bytes, list[len(list)-1].Bytes)
	}
}

func TestSnapshotAfterByteEviction(t *testing.T) {
	m := cache.NewWithLimits(time.Hour, 10, 7)
	defer m.Close()
	c := New()
	c.SetCacheSizeFunc(m.Size)
	c.SetCacheBytesFunc(m.Bytes)
	m.SetWithTTL("first", &cache.Response{Body: []byte("abc")}, time.Minute)
	m.Set("second", &cache.Response{Body: []byte("defg")})
	m.Set("third", &cache.Response{Body: []byte("hi")})
	if s := c.Snapshot(); s.CacheSize != 2 || s.CacheBytes != 6 {
		t.Fatalf("got %d entries and %d bytes, want 2 and 6", s.CacheSize, s.CacheBytes)
	}
}
