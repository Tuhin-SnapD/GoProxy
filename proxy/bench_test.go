package proxy

import (
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/Tuhin-SnapD/GoProxy/cache"
	"github.com/Tuhin-SnapD/GoProxy/metrics"
	"github.com/Tuhin-SnapD/GoProxy/ratelimit"
)

// benchProxy builds a proxy in front of a backend that answers every GET with
// the same cacheable body.
func benchProxy(b *testing.B) (*ReverseProxy, func()) {
	b.Helper()
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Cache-Control", "public, max-age=60")
		w.Header().Set("Content-Type", "application/json")
		_, _ = io.WriteString(w, `{"status":"ok","items":[1,2,3,4,5]}`)
	}))
	rp := NewWithOptions(
		backend.URL,
		cache.NewWithMaxEntries(time.Minute, 10000),
		ratelimit.New(1_000_000),
		metrics.New(),
		Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
	)
	return rp, backend.Close
}

// BenchmarkCacheHit measures a GET answered from the in-memory cache: no
// upstream call, one request object and one recorder per iteration.
//
//	go test -bench=BenchmarkCacheHit -benchmem -run=^$ ./proxy
func BenchmarkCacheHit(b *testing.B) {
	rp, closeBackend := benchProxy(b)
	defer closeBackend()

	warm := httptest.NewRecorder()
	rp.HandleRequest(warm, httptest.NewRequest(http.MethodGet, "/api/items", nil))
	if warm.Code != http.StatusOK || warm.Header().Get("X-Cache") != "MISS" {
		b.Fatalf("warm-up: status %d, X-Cache %q", warm.Code, warm.Header().Get("X-Cache"))
	}

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		rp.HandleRequest(rec, httptest.NewRequest(http.MethodGet, "/api/items", nil))
		if rec.Code != http.StatusOK {
			b.Fatalf("status %d", rec.Code)
		}
		if got := rec.Header().Get("X-Cache"); got != "HIT" {
			b.Fatalf("expected a cache hit, got X-Cache %q", got)
		}
	}
}

// BenchmarkUpstreamPassthrough measures the same request with caching turned
// off by the client, so every iteration reaches the backend.
func BenchmarkUpstreamPassthrough(b *testing.B) {
	rp, closeBackend := benchProxy(b)
	defer closeBackend()

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		req := httptest.NewRequest(http.MethodGet, "/api/items", nil)
		req.Header.Set("Cache-Control", "no-store")
		rec := httptest.NewRecorder()
		rp.HandleRequest(rec, req)
		if rec.Code != http.StatusOK {
			b.Fatalf("status %d", rec.Code)
		}
		if got := rec.Header().Get("X-Cache"); got != "BYPASS" {
			b.Fatalf("expected a bypass, got X-Cache %q", got)
		}
	}
}

// BenchmarkRateLimitedReject measures the cost of a request that the limiter
// refuses, which is the cheapest path through the proxy.
func BenchmarkRateLimitedReject(b *testing.B) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.WriteString(w, "ok")
	}))
	defer backend.Close()
	rp := NewWithOptions(
		backend.URL,
		cache.NewWithMaxEntries(time.Minute, 100),
		ratelimit.New(1),
		metrics.New(),
		Options{Logger: slog.New(slog.NewTextHandler(io.Discard, nil))},
	)

	// Spend the single allowed request.
	rp.HandleRequest(httptest.NewRecorder(), httptest.NewRequest(http.MethodGet, "/limited", nil))

	b.ReportAllocs()
	b.ResetTimer()
	for i := 0; i < b.N; i++ {
		rec := httptest.NewRecorder()
		rp.HandleRequest(rec, httptest.NewRequest(http.MethodGet, "/limited", nil))
		if rec.Code != http.StatusTooManyRequests {
			b.Fatalf("expected 429, got %d", rec.Code)
		}
	}
}
