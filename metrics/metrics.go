package metrics

import (
	"encoding/json"
	"fmt"
	"math"
	"net/http"
	"sort"
	"strings"
	"sync"
	"sync/atomic"
	"time"
)

const (
	maxResponseSamples = 1000
	maxRecentRequests  = 200
)

// Prometheus text labels escape backslashes, double quotes, and line feeds.
var prometheusLabelEscaper = strings.NewReplacer("\\", "\\\\", "\"", "\\\"", "\n", "\\n")

type Collector struct {
	totalRequests   int64
	cacheHits       int64
	cacheMisses     int64
	cacheBypasses   int64
	blockedRequests int64
	errorRequests   int64

	responseTimes     []time.Duration
	responseTimeIdx   int
	responseTimeFull  bool
	responseTimeMutex sync.RWMutex

	recentRequests []RequestLogEntry
	requestsMutex  sync.RWMutex

	startTime    time.Time
	cacheSizeFn  func() int
	trackedIPsFn func() int
	maxIPs       int
	configMu     sync.RWMutex
	backendURL   string
	rateLimitRPM int
	cacheTTLSec  float64
}

func New() *Collector {
	return &Collector{
		responseTimes:  make([]time.Duration, maxResponseSamples),
		recentRequests: make([]RequestLogEntry, 0, maxRecentRequests),
		startTime:      time.Now(),
	}
}

func (c *Collector) SetCacheSizeFunc(fn func() int) {
	c.configMu.Lock()
	c.cacheSizeFn = fn
	c.configMu.Unlock()
}

func (c *Collector) SetTrackedIPsFunc(fn func() int, maxIPs int) {
	c.configMu.Lock()
	c.trackedIPsFn = fn
	c.maxIPs = maxIPs
	c.configMu.Unlock()
}

func (c *Collector) SetConfig(backendURL string, rateLimitRPM int, cacheTTL time.Duration) {
	c.configMu.Lock()
	c.backendURL = backendURL
	c.rateLimitRPM = rateLimitRPM
	c.cacheTTLSec = cacheTTL.Seconds()
	c.configMu.Unlock()
}

func (c *Collector) IncrementTotalRequests() {
	atomic.AddInt64(&c.totalRequests, 1)
}

func (c *Collector) IncrementCacheHits() {
	atomic.AddInt64(&c.cacheHits, 1)
}

func (c *Collector) IncrementCacheMisses() {
	atomic.AddInt64(&c.cacheMisses, 1)
}

func (c *Collector) IncrementCacheBypasses() {
	atomic.AddInt64(&c.cacheBypasses, 1)
}

func (c *Collector) IncrementBlockedRequests() {
	atomic.AddInt64(&c.blockedRequests, 1)
}

func (c *Collector) IncrementErrorRequests() {
	atomic.AddInt64(&c.errorRequests, 1)
}

func (c *Collector) RecordResponseTime(duration time.Duration) {
	c.responseTimeMutex.Lock()
	c.responseTimes[c.responseTimeIdx] = duration
	c.responseTimeIdx++
	if c.responseTimeIdx >= len(c.responseTimes) {
		c.responseTimeIdx = 0
		c.responseTimeFull = true
	}
	c.responseTimeMutex.Unlock()
}

type Snapshot struct {
	TotalRequests         int64   `json:"total_requests"`
	CacheHits             int64   `json:"cache_hits"`
	CacheMisses           int64   `json:"cache_misses"`
	CacheBypasses         int64   `json:"cache_bypasses"`
	BlockedRequests       int64   `json:"blocked_requests"`
	ErrorRequests         int64   `json:"error_requests"`
	CacheHitRate          float64 `json:"cache_hit_rate"`
	CacheSize             int     `json:"cache_size"`
	AverageResponseTimeMs float64 `json:"average_response_time_ms"`
	P50ResponseTimeMs     float64 `json:"p50_response_time_ms"`
	P95ResponseTimeMs     float64 `json:"p95_response_time_ms"`
	P99ResponseTimeMs     float64 `json:"p99_response_time_ms"`
	ResponseTimeSamples   int     `json:"response_time_samples"`
	UptimeSeconds         int64   `json:"uptime_seconds"`
	BackendURL            string  `json:"backend_url,omitempty"`
	RateLimitPerMin       int     `json:"rate_limit_per_min,omitempty"`
	RateLimitTrackedIPs   int     `json:"rate_limit_tracked_ips"`
	RateLimitMaxIPs       int     `json:"rate_limit_max_ips"`
	CacheTTLSeconds       float64 `json:"cache_ttl_seconds,omitempty"`
}

func round2(v float64) float64 {
	return math.Round(v*100) / 100
}

func percentile(sorted []time.Duration, p float64) float64 {
	if len(sorted) == 0 {
		return 0
	}
	rank := (p / 100.0) * float64(len(sorted)-1)
	lower := int(math.Floor(rank))
	upper := int(math.Ceil(rank))
	if lower == upper {
		return float64(sorted[lower].Microseconds()) / 1000.0
	}
	weight := rank - float64(lower)
	val := float64(sorted[lower].Microseconds())*(1-weight) + float64(sorted[upper].Microseconds())*weight
	return val / 1000.0
}

func (c *Collector) Snapshot() Snapshot {
	total := atomic.LoadInt64(&c.totalRequests)
	hits := atomic.LoadInt64(&c.cacheHits)
	misses := atomic.LoadInt64(&c.cacheMisses)
	bypasses := atomic.LoadInt64(&c.cacheBypasses)
	blocked := atomic.LoadInt64(&c.blockedRequests)
	errors := atomic.LoadInt64(&c.errorRequests)

	var hitRate float64
	if hits+misses > 0 {
		hitRate = float64(hits) / float64(hits+misses) * 100
	}

	c.responseTimeMutex.RLock()
	var n int
	if c.responseTimeFull {
		n = len(c.responseTimes)
	} else {
		n = c.responseTimeIdx
	}
	samples := make([]time.Duration, n)
	copy(samples, c.responseTimes[:n])
	c.responseTimeMutex.RUnlock()

	var avgMs, p50Ms, p95Ms, p99Ms float64
	if n > 0 {
		var sum time.Duration
		for _, d := range samples {
			sum += d
		}
		avgMs = float64((sum / time.Duration(n)).Microseconds()) / 1000.0
		sort.Slice(samples, func(i, j int) bool { return samples[i] < samples[j] })
		p50Ms = percentile(samples, 50)
		p95Ms = percentile(samples, 95)
		p99Ms = percentile(samples, 99)
	}

	c.configMu.RLock()
	cacheSizeFn := c.cacheSizeFn
	trackedIPsFn := c.trackedIPsFn
	maxIPs := c.maxIPs
	backendURL := c.backendURL
	rateLimitRPM := c.rateLimitRPM
	cacheTTLSec := c.cacheTTLSec
	c.configMu.RUnlock()

	cacheSize := 0
	if cacheSizeFn != nil {
		cacheSize = cacheSizeFn()
	}
	trackedIPs := 0
	if trackedIPsFn != nil {
		trackedIPs = trackedIPsFn()
	}

	return Snapshot{
		TotalRequests:         total,
		CacheHits:             hits,
		CacheMisses:           misses,
		CacheBypasses:         bypasses,
		BlockedRequests:       blocked,
		ErrorRequests:         errors,
		CacheHitRate:          round2(hitRate),
		CacheSize:             cacheSize,
		AverageResponseTimeMs: round2(avgMs),
		P50ResponseTimeMs:     round2(p50Ms),
		P95ResponseTimeMs:     round2(p95Ms),
		P99ResponseTimeMs:     round2(p99Ms),
		ResponseTimeSamples:   n,
		UptimeSeconds:         int64(time.Since(c.startTime).Seconds()),
		BackendURL:            backendURL,
		RateLimitPerMin:       rateLimitRPM,
		RateLimitTrackedIPs:   trackedIPs,
		RateLimitMaxIPs:       maxIPs,
		CacheTTLSeconds:       cacheTTLSec,
	}
}

func (c *Collector) HandleMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	s := c.Snapshot()

	out := fmt.Sprintf(`# HELP goproxy_total_requests Total number of requests processed
# TYPE goproxy_total_requests counter
goproxy_total_requests %d

# HELP goproxy_cache_hits Total number of cache hits
# TYPE goproxy_cache_hits counter
goproxy_cache_hits %d

# HELP goproxy_cache_misses Total number of cache misses
# TYPE goproxy_cache_misses counter
goproxy_cache_misses %d

# HELP goproxy_cache_bypasses Total number of requests that bypassed the cache
# TYPE goproxy_cache_bypasses counter
goproxy_cache_bypasses %d

# HELP goproxy_blocked_requests Total number of blocked requests due to rate limiting
# TYPE goproxy_blocked_requests counter
goproxy_blocked_requests %d

# HELP goproxy_error_requests Total number of error responses (5xx)
# TYPE goproxy_error_requests counter
goproxy_error_requests %d

# HELP goproxy_cache_entries Current number of active cached entries
# TYPE goproxy_cache_entries gauge
goproxy_cache_entries %d

# HELP goproxy_cache_hit_rate Cache hit rate percentage
# TYPE goproxy_cache_hit_rate gauge
goproxy_cache_hit_rate %.2f

# HELP goproxy_average_response_time Average response time in milliseconds
# TYPE goproxy_average_response_time gauge
goproxy_average_response_time %.2f

# HELP goproxy_response_time_p50_ms 50th percentile response time in milliseconds
# TYPE goproxy_response_time_p50_ms gauge
goproxy_response_time_p50_ms %.2f

# HELP goproxy_response_time_p95_ms 95th percentile response time in milliseconds
# TYPE goproxy_response_time_p95_ms gauge
goproxy_response_time_p95_ms %.2f

# HELP goproxy_response_time_p99_ms 99th percentile response time in milliseconds
# TYPE goproxy_response_time_p99_ms gauge
goproxy_response_time_p99_ms %.2f

# HELP goproxy_response_time_samples Number of response time samples
# TYPE goproxy_response_time_samples gauge
goproxy_response_time_samples %d

# HELP goproxy_uptime_seconds Server uptime in seconds
# TYPE goproxy_uptime_seconds gauge
goproxy_uptime_seconds %d

# HELP goproxy_rate_limit_per_min Configured request limit per IP per minute
# TYPE goproxy_rate_limit_per_min gauge
goproxy_rate_limit_per_min %d

# HELP goproxy_rate_limit_tracked_ips Current number of client IPs tracked by the rate limiter
# TYPE goproxy_rate_limit_tracked_ips gauge
goproxy_rate_limit_tracked_ips %d

# HELP goproxy_rate_limit_max_ips Maximum number of client IPs tracked by the rate limiter
# TYPE goproxy_rate_limit_max_ips gauge
goproxy_rate_limit_max_ips %d

# HELP goproxy_cache_ttl_seconds Configured maximum cache lifetime in seconds
# TYPE goproxy_cache_ttl_seconds gauge
goproxy_cache_ttl_seconds %g

# HELP goproxy_backend_info Configured upstream backend
# TYPE goproxy_backend_info gauge
goproxy_backend_info{backend="%s"} 1
`,
		s.TotalRequests,
		s.CacheHits,
		s.CacheMisses,
		s.CacheBypasses,
		s.BlockedRequests,
		s.ErrorRequests,
		s.CacheSize,
		s.CacheHitRate,
		s.AverageResponseTimeMs,
		s.P50ResponseTimeMs,
		s.P95ResponseTimeMs,
		s.P99ResponseTimeMs,
		s.ResponseTimeSamples,
		s.UptimeSeconds,
		s.RateLimitPerMin,
		s.RateLimitTrackedIPs,
		s.RateLimitMaxIPs,
		s.CacheTTLSeconds,
		prometheusLabelEscaper.Replace(s.BackendURL),
	)

	_, _ = w.Write([]byte(out))
}

func (c *Collector) HandleJSONMetrics(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(c.Snapshot())
}

// RequestLogEntry captures a single proxied request summary
type RequestLogEntry struct {
	Timestamp           time.Time `json:"timestamp"`
	Method              string    `json:"method"`
	Path                string    `json:"path"`
	Status              int       `json:"status"`
	ClientIP            string    `json:"client_ip"`
	DurationMs          float64   `json:"duration_ms"`
	CacheHit            bool      `json:"cache_hit"`
	CacheStatus         string    `json:"cache_status"`
	Bytes               int       `json:"bytes"`
	Host                string    `json:"host"`
	Scheme              string    `json:"scheme"`
	UserAgent           string    `json:"user_agent"`
	Referer             string    `json:"referer"`
	ContentType         string    `json:"content_type"`
	CacheTTLRemainingMs float64   `json:"cache_ttl_remaining_ms"`
	RequestID           string    `json:"request_id,omitempty"`
}

func (c *Collector) AddRequestLog(entry RequestLogEntry) {
	c.requestsMutex.Lock()
	defer c.requestsMutex.Unlock()
	if len(c.recentRequests) >= maxRecentRequests {
		copy(c.recentRequests, c.recentRequests[1:])
		c.recentRequests[len(c.recentRequests)-1] = entry
		return
	}
	c.recentRequests = append(c.recentRequests, entry)
}

func (c *Collector) HandleRecentRequests(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")

	c.requestsMutex.RLock()
	snapshot := make([]RequestLogEntry, len(c.recentRequests))
	copy(snapshot, c.recentRequests)
	c.requestsMutex.RUnlock()

	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	_ = enc.Encode(snapshot)
}
