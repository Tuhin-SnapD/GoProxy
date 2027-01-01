package proxy

import (
	"bufio"
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Tuhin-SnapD/GoProxy/cache"
	"github.com/Tuhin-SnapD/GoProxy/metrics"
	"github.com/Tuhin-SnapD/GoProxy/ratelimit"
)

func TestForwardingHeadersTrustProxy(t *testing.T) {
	tests := []struct {
		name          string
		trust         bool
		wantXFF       string
		wantXRI       string
		wantForwarded string
	}{
		{name: "trust off strips client-supplied headers", trust: false, wantXFF: "198.51.100.7", wantXRI: "198.51.100.7", wantForwarded: ""},
		{name: "trust on preserves forwarding headers", trust: true, wantXFF: "6.6.6.6, 198.51.100.7", wantXRI: "6.6.6.6", wantForwarded: "for=6.6.6.6"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got http.Header
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				got = r.Header.Clone()
				w.WriteHeader(http.StatusOK)
			}))
			defer backend.Close()
			cm := cache.New(time.Minute)
			defer cm.Close()
			rl := ratelimit.New(100)
			defer rl.Close()
			rp := NewWithOptions(backend.URL, cm, rl, metrics.New(), Options{TrustProxyHeaders: tt.trust})
			req := httptest.NewRequest(http.MethodGet, "http://proxy.local/forwarding", nil)
			req.RemoteAddr = "198.51.100.7:4321"
			req.Header.Set("X-Forwarded-For", "6.6.6.6")
			req.Header.Set("X-Real-IP", "6.6.6.6")
			req.Header.Set("Forwarded", "for=6.6.6.6")
			rec := httptest.NewRecorder()
			rp.HandleRequest(rec, req)
			if rec.Code != http.StatusOK {
				t.Fatalf("expected status 200, got %d", rec.Code)
			}
			if got.Get("X-Forwarded-For") != tt.wantXFF {
				t.Errorf("X-Forwarded-For = %q, want %q", got.Get("X-Forwarded-For"), tt.wantXFF)
			}
			if got.Get("X-Real-IP") != tt.wantXRI {
				t.Errorf("X-Real-IP = %q, want %q", got.Get("X-Real-IP"), tt.wantXRI)
			}
			if got.Get("Forwarded") != tt.wantForwarded {
				t.Errorf("Forwarded = %q, want %q", got.Get("Forwarded"), tt.wantForwarded)
			}
		})
	}
}

func TestProxyCachingHeadersAndBypass(t *testing.T) {
	var hits int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&hits, 1)
		switch r.URL.Path {
		case "/ok":
			w.Header().Set("Content-Type", "text/plain")
			w.Header().Set("X-Forwarded-Host-Seen", r.Header.Get("X-Forwarded-Host"))
			fmt.Fprintf(w, "resp-%d", n)
		case "/nostore":
			w.Header().Set("Cache-Control", "no-store")
			fmt.Fprintf(w, "fresh-%d", n)
		case "/big":
			w.Write([]byte(strings.Repeat("a", 2048)))
		case "/err":
			w.WriteHeader(http.StatusInternalServerError)
			w.Write([]byte("boom"))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	cm := cache.New(time.Minute)
	defer cm.Close()
	rl := ratelimit.New(100)
	defer rl.Close()
	mc := metrics.New()

	rp := NewWithOptions(backend.URL, cm, rl, mc, Options{MaxCacheBodyBytes: 1024})

	// 1) Cache MISS then HIT
	r1 := httptest.NewRequest(http.MethodGet, "http://proxy.local/ok", nil)
	w1 := httptest.NewRecorder()
	rp.HandleRequest(w1, r1)
	if w1.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("expected X-Cache=MISS, got %q", w1.Header().Get("X-Cache"))
	}
	if w1.Header().Get("X-Forwarded-Host-Seen") != "proxy.local" {
		t.Fatalf("expected X-Forwarded-Host=proxy.local, got %q", w1.Header().Get("X-Forwarded-Host-Seen"))
	}
	if w1.Body.String() != "resp-1" {
		t.Fatalf("unexpected body: %q", w1.Body.String())
	}

	r2 := httptest.NewRequest(http.MethodGet, "http://proxy.local/ok", nil)
	w2 := httptest.NewRecorder()
	rp.HandleRequest(w2, r2)
	if w2.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("expected X-Cache=HIT, got %q", w2.Header().Get("X-Cache"))
	}
	if w2.Header().Get("Age") == "" {
		t.Fatal("expected Age header on cache hit")
	}
	if w2.Body.String() != "resp-1" {
		t.Fatalf("expected cached body resp-1, got %q", w2.Body.String())
	}

	// 2) Authorization bypasses cache
	rAuth := httptest.NewRequest(http.MethodGet, "http://proxy.local/ok", nil)
	rAuth.Header.Set("Authorization", "Bearer secret")
	wAuth := httptest.NewRecorder()
	rp.HandleRequest(wAuth, rAuth)
	if wAuth.Header().Get("X-Cache") != "BYPASS" {
		t.Fatalf("expected X-Cache=BYPASS for Authorization, got %q", wAuth.Header().Get("X-Cache"))
	}

	// 3) Cache-Control: no-store is never cached
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		rp.HandleRequest(w, httptest.NewRequest(http.MethodGet, "http://proxy.local/nostore", nil))
		if w.Header().Get("X-Cache") != "MISS" {
			t.Fatalf("expected MISS for no-store response, got %q", w.Header().Get("X-Cache"))
		}
	}

	// 4) Oversized body (>1024 B) is served in full but not cached
	wBig1 := httptest.NewRecorder()
	rp.HandleRequest(wBig1, httptest.NewRequest(http.MethodGet, "http://proxy.local/big", nil))
	if wBig1.Body.Len() != 2048 {
		t.Fatalf("expected full 2048 byte body, got %d", wBig1.Body.Len())
	}
	wBig2 := httptest.NewRecorder()
	rp.HandleRequest(wBig2, httptest.NewRequest(http.MethodGet, "http://proxy.local/big", nil))
	if wBig2.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("expected oversized response not to be cached, got %q", wBig2.Header().Get("X-Cache"))
	}

	// 5) 5xx increments error counter
	wErr := httptest.NewRecorder()
	rp.HandleRequest(wErr, httptest.NewRequest(http.MethodGet, "http://proxy.local/err", nil))
	if wErr.Code != http.StatusInternalServerError {
		t.Fatalf("expected 500, got %d", wErr.Code)
	}
	if mc.Snapshot().ErrorRequests != 1 {
		t.Fatalf("expected ErrorRequests=1, got %d", mc.Snapshot().ErrorRequests)
	}
}

func TestProxyRangeRequestsBypassCache(t *testing.T) {
	const content = "0123456789"
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", `"version-1"`)
		w.Header().Set("X-Range-Seen", r.Header.Get("Range"))
		w.Header().Set("X-If-Range-Seen", r.Header.Get("If-Range"))
		http.ServeContent(w, r, "data.txt", time.Time{}, strings.NewReader(content))
	}))
	defer backend.Close()

	cm := cache.New(time.Minute)
	defer cm.Close()
	rl := ratelimit.New(100)
	defer rl.Close()
	rp := NewWithOptions(backend.URL, cm, rl, metrics.New(), Options{MaxCacheBodyBytes: 1024})
	request := func(byteRange, ifRange string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, "http://proxy.local/data.txt", nil)
		if byteRange != "" {
			req.Header.Set("Range", byteRange)
		}
		if ifRange != "" {
			req.Header.Set("If-Range", ifRange)
		}
		rec := httptest.NewRecorder()
		rp.HandleRequest(rec, req)
		return rec
	}

	if rec := request("", ""); rec.Header().Get("X-Cache") != "MISS" || rec.Code != http.StatusOK || rec.Body.String() != content {
		t.Fatalf("warming cache: X-Cache=%q, status=%d, body=%q", rec.Header().Get("X-Cache"), rec.Code, rec.Body.String())
	}

	for _, tc := range []struct {
		name      string
		byteRange string
		ifRange   string
		status    int
		body      string
	}{
		{name: "Range", byteRange: "bytes=0-1", status: http.StatusPartialContent, body: "01"},
		{name: "matching If-Range", byteRange: "bytes=2-3", ifRange: `"version-1"`, status: http.StatusPartialContent, body: "23"},
		{name: "If-Range alone", ifRange: `"version-1"`, status: http.StatusOK, body: content},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := request(tc.byteRange, tc.ifRange)
			if rec.Header().Get("X-Cache") != "BYPASS" || rec.Code != tc.status || rec.Body.String() != tc.body {
				t.Errorf("X-Cache=%q, status=%d, body=%q; want BYPASS, %d, %q", rec.Header().Get("X-Cache"), rec.Code, rec.Body.String(), tc.status, tc.body)
			}
			if got := rec.Header().Get("X-Range-Seen"); got != tc.byteRange {
				t.Errorf("backend saw Range %q, want %q", got, tc.byteRange)
			}
			if got := rec.Header().Get("X-If-Range-Seen"); got != tc.ifRange {
				t.Errorf("backend saw If-Range %q, want %q", got, tc.ifRange)
			}
		})
	}

	if rec := request("", ""); rec.Header().Get("X-Cache") != "HIT" || rec.Code != http.StatusOK || rec.Body.String() != content {
		t.Errorf("plain request after ranges: X-Cache=%q, status=%d, body=%q", rec.Header().Get("X-Cache"), rec.Code, rec.Body.String())
	}
}

func TestRateLimitAndTrustProxyHeaders(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer backend.Close()

	cm := cache.New(time.Minute)
	defer cm.Close()
	rl := ratelimit.New(1)
	defer rl.Close()
	mc := metrics.New()

	// Default TrustProxyHeaders=false must ignore spoofed X-Forwarded-For
	rpUntrusted := NewWithOptions(backend.URL, cm, rl, mc, Options{TrustProxyHeaders: false})

	r1 := httptest.NewRequest(http.MethodGet, "http://proxy.local/", nil)
	r1.RemoteAddr = "198.51.100.1:1234"
	r1.Header.Set("X-Forwarded-For", "203.0.113.1")
	w1 := httptest.NewRecorder()
	rpUntrusted.HandleRequest(w1, r1)
	if w1.Code != http.StatusOK {
		t.Fatalf("expected 200, got %d", w1.Code)
	}

	r2 := httptest.NewRequest(http.MethodGet, "http://proxy.local/", nil)
	r2.RemoteAddr = "198.51.100.1:1235"
	r2.Header.Set("X-Forwarded-For", "203.0.113.2") // spoofed different IP
	w2 := httptest.NewRecorder()
	rpUntrusted.HandleRequest(w2, r2)
	if w2.Code != http.StatusTooManyRequests {
		t.Fatalf("expected 429 when X-Forwarded-For is untrusted, got %d", w2.Code)
	}
	if w2.Header().Get("Retry-After") == "" {
		t.Fatal("expected Retry-After header on 429")
	}

	// Trusted proxy headers allow distinct forwarded IPs
	rpTrusted := NewWithOptions(backend.URL, cm, rl, mc, Options{TrustProxyHeaders: true})
	r3 := httptest.NewRequest(http.MethodGet, "http://proxy.local/", nil)
	r3.RemoteAddr = "198.51.100.1:1236"
	r3.Header.Set("X-Forwarded-For", "203.0.113.99")
	w3 := httptest.NewRecorder()
	rpTrusted.HandleRequest(w3, r3)
	if w3.Code != http.StatusOK {
		t.Fatalf("expected 200 with trusted X-Forwarded-For, got %d", w3.Code)
	}
}

func TestBackendDownReturns502(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {}))
	backendURL := backend.URL
	backend.Close()

	cm := cache.New(time.Minute)
	defer cm.Close()
	rl := ratelimit.New(10)
	defer rl.Close()
	mc := metrics.New()

	rp := New(backendURL, cm, rl, mc)
	w := httptest.NewRecorder()
	rp.HandleRequest(w, httptest.NewRequest(http.MethodGet, "http://proxy.local/", nil))
	if w.Code != http.StatusBadGateway {
		t.Fatalf("expected 502 Bad Gateway when backend is down, got %d", w.Code)
	}
	if mc.Snapshot().ErrorRequests != 1 {
		t.Fatalf("expected ErrorRequests=1, got %d", mc.Snapshot().ErrorRequests)
	}
}

func TestVaryToPlainResponse(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if lang := r.Header.Get("Accept-Language"); lang != "" {
			w.Header().Set("Vary", "Accept-Language")
			fmt.Fprint(w, lang)
			return
		}
		fmt.Fprint(w, "plain")
	}))
	defer backend.Close()
	cm := cache.NewWithMaxEntries(time.Minute, 1)
	defer cm.Close()
	rl := ratelimit.New(100)
	defer rl.Close()
	rp := NewWithOptions(backend.URL, cm, rl, metrics.New(), Options{})
	for _, tc := range []struct{ lang, status, body string }{
		{"en", "MISS", "en"},
		{"fr", "MISS", "fr"},
		{"fr", "HIT", "fr"},
		{"", "MISS", "plain"},
		{"en", "HIT", "plain"},
	} {
		req := httptest.NewRequest(http.MethodGet, "/vary", nil)
		req.Header.Set("Accept-Language", tc.lang)
		w := httptest.NewRecorder()
		rp.HandleRequest(w, req)
		if got := w.Header().Get("X-Cache"); got != tc.status || w.Body.String() != tc.body {
			t.Fatalf("language %q: got %s %q, want %s %q", tc.lang, got, w.Body, tc.status, tc.body)
		}
	}
}

func TestVaryMaxAgeETagAndRequestID(t *testing.T) {
	var hits int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&hits, 1)
		switch r.URL.Path {
		case "/vary":
			enc := r.Header.Get("Accept-Encoding")
			w.Header().Set("Vary", "Accept-Encoding")
			fmt.Fprintf(w, "enc=%s;hit=%d", enc, n)
		case "/vary-star":
			w.Header().Set("Vary", "*")
			fmt.Fprintf(w, "star-%d", n)
		case "/short-ttl":
			w.Header().Set("Cache-Control", "public, s-maxage=1, max-age=60")
			fmt.Fprintf(w, "short-%d", n)
		case "/max-age-zero":
			w.Header().Set("Cache-Control", "max-age=0")
			fmt.Fprintf(w, "zero-%d", n)
		case "/etag":
			w.Header().Set("ETag", `"v1"`)
			w.Header().Set("Content-Type", "text/plain")
			_, _ = w.Write([]byte("etag-body"))
		case "/echo-id":
			_, _ = w.Write([]byte(r.Header.Get("X-Request-Id")))
		default:
			http.NotFound(w, r)
		}
	}))
	defer backend.Close()

	var logBuf bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&logBuf, nil))

	cm := cache.New(time.Minute)
	defer cm.Close()
	rl := ratelimit.New(100)
	defer rl.Close()
	mc := metrics.New()
	rp := NewWithOptions(backend.URL, cm, rl, mc, Options{Logger: logger})

	// 1) Vary: Accept-Encoding separates cache entries
	reqGzip1 := httptest.NewRequest(http.MethodGet, "http://proxy.local/vary", nil)
	reqGzip1.Header.Set("Accept-Encoding", "gzip")
	wGzip1 := httptest.NewRecorder()
	rp.HandleRequest(wGzip1, reqGzip1)

	reqBr := httptest.NewRequest(http.MethodGet, "http://proxy.local/vary", nil)
	reqBr.Header.Set("Accept-Encoding", "br")
	wBr := httptest.NewRecorder()
	rp.HandleRequest(wBr, reqBr)

	reqGzip2 := httptest.NewRequest(http.MethodGet, "http://proxy.local/vary", nil)
	reqGzip2.Header.Set("Accept-Encoding", "gzip")
	wGzip2 := httptest.NewRecorder()
	rp.HandleRequest(wGzip2, reqGzip2)

	if wGzip1.Header().Get("X-Cache") != "MISS" || wBr.Header().Get("X-Cache") != "MISS" || wGzip2.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("unexpected Vary cache statuses: gzip1=%s br=%s gzip2=%s",
			wGzip1.Header().Get("X-Cache"), wBr.Header().Get("X-Cache"), wGzip2.Header().Get("X-Cache"))
	}
	if wGzip2.Body.String() != wGzip1.Body.String() || wBr.Body.String() == wGzip1.Body.String() {
		t.Fatalf("unexpected Vary bodies: gzip1=%q br=%q gzip2=%q",
			wGzip1.Body.String(), wBr.Body.String(), wGzip2.Body.String())
	}

	// 2) Vary: * must never cache
	for i := 0; i < 2; i++ {
		w := httptest.NewRecorder()
		rp.HandleRequest(w, httptest.NewRequest(http.MethodGet, "http://proxy.local/vary-star", nil))
		if w.Header().Get("X-Cache") != "MISS" {
			t.Fatalf("expected MISS for Vary: *, got %s", w.Header().Get("X-Cache"))
		}
	}
	// Verify second request actually hit the backend
	wStar := httptest.NewRecorder()
	rp.HandleRequest(wStar, httptest.NewRequest(http.MethodGet, "http://proxy.local/vary-star", nil))
	if wStar.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("expected Vary: * to stay uncached, got %s", wStar.Header().Get("X-Cache"))
	}

	// 3) s-maxage=1 overrides max-age=60 and expires after 1s
	wS1 := httptest.NewRecorder()
	rp.HandleRequest(wS1, httptest.NewRequest(http.MethodGet, "http://proxy.local/short-ttl", nil))
	wS2 := httptest.NewRecorder()
	rp.HandleRequest(wS2, httptest.NewRequest(http.MethodGet, "http://proxy.local/short-ttl", nil))
	if wS2.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("expected immediate HIT for s-maxage=1, got %s", wS2.Header().Get("X-Cache"))
	}
	time.Sleep(1100 * time.Millisecond)
	wS3 := httptest.NewRecorder()
	rp.HandleRequest(wS3, httptest.NewRequest(http.MethodGet, "http://proxy.local/short-ttl", nil))
	if wS3.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("expected MISS after s-maxage=1 expiry, got %s", wS3.Header().Get("X-Cache"))
	}

	// 4) max-age=0 must not cache
	wZ1 := httptest.NewRecorder()
	rp.HandleRequest(wZ1, httptest.NewRequest(http.MethodGet, "http://proxy.local/max-age-zero", nil))
	wZ2 := httptest.NewRecorder()
	rp.HandleRequest(wZ2, httptest.NewRequest(http.MethodGet, "http://proxy.local/max-age-zero", nil))
	if wZ2.Header().Get("X-Cache") != "MISS" || wZ2.Body.String() == wZ1.Body.String() {
		t.Fatalf("expected max-age=0 not to cache: z1=%q z2=%q cache=%s",
			wZ1.Body.String(), wZ2.Body.String(), wZ2.Header().Get("X-Cache"))
	}

	// 5) ETag conditional GET returns 304 Not Modified on cache hit
	wE1 := httptest.NewRecorder()
	rp.HandleRequest(wE1, httptest.NewRequest(http.MethodGet, "http://proxy.local/etag", nil))
	if wE1.Code != http.StatusOK || wE1.Header().Get("ETag") != `"v1"` {
		t.Fatalf("expected 200 with ETag \"v1\", got %d %q", wE1.Code, wE1.Header().Get("ETag"))
	}
	reqE2 := httptest.NewRequest(http.MethodGet, "http://proxy.local/etag", nil)
	reqE2.Header.Set("If-None-Match", `W/"v1"`)
	wE2 := httptest.NewRecorder()
	rp.HandleRequest(wE2, reqE2)
	if wE2.Code != http.StatusNotModified || wE2.Header().Get("X-Cache") != "HIT" || wE2.Body.Len() != 0 {
		t.Fatalf("expected 304 HIT with empty body, got code=%d cache=%s len=%d",
			wE2.Code, wE2.Header().Get("X-Cache"), wE2.Body.Len())
	}

	// 6) X-Request-Id echoed, forwarded, sanitized, and present in slog JSON output
	reqID := httptest.NewRequest(http.MethodGet, "http://proxy.local/echo-id", nil)
	reqID.Header.Set("X-Request-Id", "client-trace_123")
	wID := httptest.NewRecorder()
	rp.HandleRequest(wID, reqID)
	if len(wID.Header().Values("X-Request-Id")) != 1 {
		t.Fatalf("expected exactly 1 X-Request-Id header, got %v", wID.Header().Values("X-Request-Id"))
	}
	if wID.Header().Get("X-Request-Id") != "client-trace_123" || wID.Body.String() != "client-trace_123" {
		t.Fatalf("expected X-Request-Id echoed and forwarded, got hdr=%q body=%q",
			wID.Header().Get("X-Request-Id"), wID.Body.String())
	}

	reqBadID := httptest.NewRequest(http.MethodGet, "http://proxy.local/echo-id", nil)
	reqBadID.Header.Set("X-Request-Id", "bad id\r\ninjected")
	wBadID := httptest.NewRecorder()
	rp.HandleRequest(wBadID, reqBadID)
	genID := wBadID.Header().Get("X-Request-Id")
	if len(genID) != 32 || genID == "bad id\r\ninjected" {
		t.Fatalf("expected invalid X-Request-Id to be replaced with 32-char hex id, got %q", genID)
	}

	if !strings.Contains(logBuf.String(), `"request_id":"client-trace_123"`) {
		t.Fatalf("expected structured JSON log to include request_id, got:\n%s", logBuf.String())
	}
}

func TestResolveCacheTTLExpires(t *testing.T) {
	baseDate := time.Date(2026, 12, 25, 12, 0, 0, 0, time.UTC)
	maxTTL := 5 * time.Minute

	cases := []struct {
		name      string
		headers   http.Header
		wantTTL   time.Duration
		wantCache bool
	}{
		{
			name: "expires only +60s",
			headers: http.Header{
				"Date":    []string{baseDate.Format(http.TimeFormat)},
				"Expires": []string{baseDate.Add(60 * time.Second).Format(http.TimeFormat)},
			},
			wantTTL:   60 * time.Second,
			wantCache: true,
		},
		{
			name: "expires in the past",
			headers: http.Header{
				"Date":    []string{baseDate.Format(http.TimeFormat)},
				"Expires": []string{baseDate.Add(-10 * time.Second).Format(http.TimeFormat)},
			},
			wantTTL:   0,
			wantCache: false,
		},
		{
			name: "expires equal to date",
			headers: http.Header{
				"Date":    []string{baseDate.Format(http.TimeFormat)},
				"Expires": []string{baseDate.Format(http.TimeFormat)},
			},
			wantTTL:   0,
			wantCache: false,
		},
		{
			name: "expires clamped to maxTTL",
			headers: http.Header{
				"Date":    []string{baseDate.Format(http.TimeFormat)},
				"Expires": []string{baseDate.Add(30 * time.Minute).Format(http.TimeFormat)},
			},
			wantTTL:   maxTTL,
			wantCache: true,
		},
		{
			name: "max-age wins over expires",
			headers: http.Header{
				"Date":          []string{baseDate.Format(http.TimeFormat)},
				"Expires":       []string{baseDate.Add(120 * time.Second).Format(http.TimeFormat)},
				"Cache-Control": []string{"max-age=30"},
			},
			wantTTL:   30 * time.Second,
			wantCache: true,
		},
		{
			name: "s-maxage wins over max-age and expires",
			headers: http.Header{
				"Date":          []string{baseDate.Format(http.TimeFormat)},
				"Expires":       []string{baseDate.Add(120 * time.Second).Format(http.TimeFormat)},
				"Cache-Control": []string{"s-maxage=15, max-age=30"},
			},
			wantTTL:   15 * time.Second,
			wantCache: true,
		},
		{
			name: "malformed expires falls back to maxTTL",
			headers: http.Header{
				"Expires": []string{"0"},
			},
			wantTTL:   maxTTL,
			wantCache: true,
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			gotTTL, gotCache := resolveCacheTTL(tc.headers, maxTTL)
			if gotCache != tc.wantCache || gotTTL != tc.wantTTL {
				t.Fatalf("resolveCacheTTL() = (%v, %v), want (%v, %v)", gotTTL, gotCache, tc.wantTTL, tc.wantCache)
			}
		})
	}
}

func TestExpiresHeaderEndToEnd(t *testing.T) {
	var hits int64
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		n := atomic.AddInt64(&hits, 1)
		now := time.Now().UTC()
		w.Header().Set("Date", now.Format(http.TimeFormat))
		w.Header().Set("Expires", now.Add(time.Second).Format(http.TimeFormat))
		fmt.Fprintf(w, "hit-%d", n)
	}))
	defer backend.Close()

	cm := cache.New(5 * time.Minute)
	defer cm.Close()
	rl := ratelimit.New(10)
	defer rl.Close()
	mc := metrics.New()

	rp := New(backend.URL, cm, rl, mc)

	w1 := httptest.NewRecorder()
	rp.HandleRequest(w1, httptest.NewRequest(http.MethodGet, "http://proxy.local/exp", nil))
	if w1.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("first request: expected MISS, got %q", w1.Header().Get("X-Cache"))
	}

	w2 := httptest.NewRecorder()
	rp.HandleRequest(w2, httptest.NewRequest(http.MethodGet, "http://proxy.local/exp", nil))
	if w2.Header().Get("X-Cache") != "HIT" {
		t.Fatalf("second request: expected HIT, got %q", w2.Header().Get("X-Cache"))
	}

	time.Sleep(1200 * time.Millisecond)

	w3 := httptest.NewRecorder()
	rp.HandleRequest(w3, httptest.NewRequest(http.MethodGet, "http://proxy.local/exp", nil))
	if w3.Header().Get("X-Cache") != "MISS" {
		t.Fatalf("third request after Expires: expected MISS, got %q", w3.Header().Get("X-Cache"))
	}
}

func TestCookieRequestsNotSharedUnlessPublic(t *testing.T) {
	tests := []struct {
		name         string
		cacheControl string
		vary         string
		// cookies are sent in order to the same URL; "" sends no Cookie header.
		cookies []string
		want    []string // X-Cache per request
	}{
		{"different cookies", "", "", []string{"session=alice", "session=bob"}, []string{"MISS", "MISS"}},
		{"cookie response not stored for anonymous", "", "", []string{"session=alice", ""}, []string{"MISS", "MISS"}},
		{"anonymous response not served to cookie", "max-age=60", "", []string{"", "session=bob"}, []string{"MISS", "MISS"}},
		{"vary cookie without opt-in", "", "Cookie", []string{"session=alice", "session=alice"}, []string{"MISS", "MISS"}},
		{"public with vary cookie", "public", "Cookie", []string{"session=alice", "session=bob", "session=alice", "session=bob"}, []string{"MISS", "MISS", "HIT", "HIT"}},
		{"s-maxage", "s-maxage=60", "", []string{"session=alice", "session=bob"}, []string{"MISS", "HIT"}},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			var hits int64
			backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				atomic.AddInt64(&hits, 1)
				if tc.cacheControl != "" {
					w.Header().Set("Cache-Control", tc.cacheControl)
				}
				if tc.vary != "" {
					w.Header().Set("Vary", tc.vary)
				}
				fmt.Fprintf(w, "hello %s", r.Header.Get("Cookie"))
			}))
			defer backend.Close()

			cm := cache.New(time.Minute)
			defer cm.Close()
			rl := ratelimit.New(100)
			defer rl.Close()
			rp := New(backend.URL, cm, rl, metrics.New())

			var wantHits int64
			for i, cookie := range tc.cookies {
				req := httptest.NewRequest(http.MethodGet, "http://proxy.local/me", nil)
				if cookie != "" {
					req.Header.Set("Cookie", cookie)
				}
				w := httptest.NewRecorder()
				rp.HandleRequest(w, req)

				if got := w.Header().Get("X-Cache"); got != tc.want[i] {
					t.Errorf("request %d: X-Cache = %q, want %q", i, got, tc.want[i])
				}
				if tc.want[i] == "MISS" {
					wantHits++
				}
				// Only an opted-in response without Vary may be shared across cookies.
				want := "hello " + cookie
				if tc.name == "s-maxage" {
					want = "hello session=alice"
				}
				if got := w.Body.String(); got != want {
					t.Errorf("request %d: body = %q, want %q", i, got, want)
				}
			}
			if got := atomic.LoadInt64(&hits); got != wantHits {
				t.Errorf("backend hits = %d, want %d", got, wantHits)
			}
		})
	}
}

func TestProxyUpgradeRequest(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Header.Get("Upgrade") == "" {
			fmt.Fprint(w, "plain")
			return
		}
		conn, brw, err := w.(http.Hijacker).Hijack()
		if err != nil {
			t.Errorf("backend hijack: %v", err)
			return
		}
		defer conn.Close()
		fmt.Fprint(brw, "HTTP/1.1 101 Switching Protocols\r\nUpgrade: websocket\r\nConnection: Upgrade\r\n\r\nfrom-backend\n")
		if err := brw.Flush(); err != nil {
			t.Errorf("backend flush: %v", err)
		}
	}))
	defer backend.Close()

	cm := cache.New(time.Minute)
	defer cm.Close()
	rl := ratelimit.New(100)
	defer rl.Close()
	mc := metrics.New()
	rp := New(backend.URL, cm, rl, mc)

	done := make(chan struct{}, 1)
	front := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		rp.HandleRequest(w, r)
		if r.Header.Get("Upgrade") != "" {
			done <- struct{}{}
		}
	}))
	defer front.Close()

	get := func() (string, string) {
		t.Helper()
		resp, err := http.Get(front.URL + "/ws")
		if err != nil {
			t.Fatalf("GET: %v", err)
		}
		defer resp.Body.Close()
		body, err := io.ReadAll(resp.Body)
		if err != nil {
			t.Fatalf("read body: %v", err)
		}
		return resp.Header.Get("X-Cache"), string(body)
	}

	// A cached plain response for the same URL must not answer the upgrade.
	get()
	if status, body := get(); status != "HIT" || body != "plain" {
		t.Fatalf("expected cached plain response, got %q %q", status, body)
	}

	conn, err := net.Dial("tcp", front.Listener.Addr().String())
	if err != nil {
		t.Fatalf("dial: %v", err)
	}
	defer conn.Close()
	if err := conn.SetDeadline(time.Now().Add(5 * time.Second)); err != nil {
		t.Fatalf("set deadline: %v", err)
	}
	fmt.Fprint(conn, "GET /ws HTTP/1.1\r\nHost: proxy.local\r\nConnection: keep-alive, Upgrade\r\nUpgrade: websocket\r\n\r\n")

	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil {
		t.Fatalf("read response: %v", err)
	}
	if resp.StatusCode != http.StatusSwitchingProtocols {
		t.Fatalf("expected 101, got %d", resp.StatusCode)
	}
	line, err := br.ReadString('\n')
	if err != nil || line != "from-backend\n" {
		t.Fatalf("expected data from backend, got %q, %v", line, err)
	}

	// The tunnel stays open until both ends close.
	if err := conn.Close(); err != nil {
		t.Fatalf("close: %v", err)
	}
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("proxy handler did not finish")
	}
	rec := httptest.NewRecorder()
	mc.HandleRecentRequests(rec, httptest.NewRequest(http.MethodGet, "/requests.json", nil))
	var logs []metrics.RequestLogEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &logs); err != nil {
		t.Fatalf("decode logs: %v", err)
	}
	last := logs[len(logs)-1]
	if last.Status != http.StatusSwitchingProtocols || last.CacheStatus != "BYPASS" {
		t.Fatalf("expected a logged 101 BYPASS request, got %+v", last)
	}

	if status, body := get(); status != "HIT" || body != "plain" {
		t.Fatalf("upgrade must not replace the cached response, got %q %q", status, body)
	}
}

func TestCacheKeyIncludesRequestHost(t *testing.T) {
	backend := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fmt.Fprintf(w, "host=%s", r.Header.Get("X-Forwarded-Host"))
	}))
	defer backend.Close()

	cm := cache.New(time.Minute)
	defer cm.Close()
	rl := ratelimit.New(100)
	defer rl.Close()
	mc := metrics.New()
	rp := New(backend.URL, cm, rl, mc)

	get := func(host string) *httptest.ResponseRecorder {
		r := httptest.NewRequest(http.MethodGet, "http://"+host+"/", nil)
		w := httptest.NewRecorder()
		rp.HandleRequest(w, r)
		return w
	}

	if w := get("a.example.com"); w.Header().Get("X-Cache") != "MISS" || w.Body.String() != "host=a.example.com" {
		t.Fatalf("first host: X-Cache=%q body=%q, want MISS host=a.example.com", w.Header().Get("X-Cache"), w.Body.String())
	}
	// Same path, different Host: must not be served the first host's entry.
	if w := get("b.example.com"); w.Header().Get("X-Cache") != "MISS" || w.Body.String() != "host=b.example.com" {
		t.Fatalf("second host: X-Cache=%q body=%q, want MISS host=b.example.com", w.Header().Get("X-Cache"), w.Body.String())
	}
	// Case and port do not make a new virtual host.
	if w := get("A.Example.COM:8080"); w.Header().Get("X-Cache") != "HIT" || w.Body.String() != "host=a.example.com" {
		t.Fatalf("same host other case/port: X-Cache=%q body=%q, want HIT host=a.example.com", w.Header().Get("X-Cache"), w.Body.String())
	}

	// The request log names the client's host, not the backend's.
	rec := httptest.NewRecorder()
	mc.HandleRecentRequests(rec, httptest.NewRequest(http.MethodGet, "/recent", nil))
	var entries []metrics.RequestLogEntry
	if err := json.Unmarshal(rec.Body.Bytes(), &entries); err != nil {
		t.Fatalf("decode request log: %v", err)
	}
	if len(entries) != 3 || entries[0].Host != "a.example.com" || entries[1].Host != "b.example.com" {
		t.Fatalf("request log hosts = %+v, want a.example.com then b.example.com", entries)
	}
}
