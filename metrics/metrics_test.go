package metrics

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

func TestSnapshotAndHandlers(t *testing.T) {
	c := New()
	c.SetCacheSizeFunc(func() int { return 7 })
	c.SetConfig("http://localhost:8081", 100, 5*time.Minute)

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
	if !strings.Contains(body, "goproxy_cache_entries 7") {
		t.Fatalf("expected goproxy_cache_entries 7 in metrics:\n%s", body)
	}

	// JSON metrics endpoint
	rrJSON := httptest.NewRecorder()
	c.HandleJSONMetrics(rrJSON, httptest.NewRequest(http.MethodGet, "/metrics.json", nil))
	var parsed Snapshot
	if err := json.Unmarshal(rrJSON.Body.Bytes(), &parsed); err != nil {
		t.Fatalf("invalid JSON metrics: %v", err)
	}
	if parsed.CacheSize != 7 || parsed.BackendURL != "http://localhost:8081" {
		t.Fatalf("unexpected JSON snapshot: %+v", parsed)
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
