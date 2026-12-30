package proxy

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"sort"
	"strconv"
	"strings"
	"time"

	"goproxy/cache"
	"goproxy/metrics"
	"goproxy/ratelimit"
)

const (
	DefaultMaxCacheBodyBytes = 5 * 1024 * 1024 // 5 MiB
	DefaultUpstreamTimeout   = 30 * time.Second
)

// Hop-by-hop headers per RFC 9110 section 7.6.1
var hopByHopHeaders = map[string]struct{}{
	"Connection":          {},
	"Keep-Alive":          {},
	"Proxy-Authenticate":  {},
	"Proxy-Authorization": {},
	"Te":                  {},
	"Trailer":             {},
	"Transfer-Encoding":   {},
	"Upgrade":             {},
}

type Options struct {
	TrustProxyHeaders bool
	MaxCacheBodyBytes int
	UpstreamTimeout   time.Duration
	Logger            *slog.Logger
}

type ReverseProxy struct {
	backendURL       string
	backendParsed    *url.URL
	cacheManager     *cache.Manager
	rateLimiter      *ratelimit.Manager
	metricsCollector *metrics.Collector
	proxy            *httputil.ReverseProxy
	logger           *slog.Logger
	opts             Options
}

func New(backendURL string, cacheManager *cache.Manager, rateLimiter *ratelimit.Manager, metricsCollector *metrics.Collector) *ReverseProxy {
	return NewWithOptions(backendURL, cacheManager, rateLimiter, metricsCollector, Options{})
}

func NewWithOptions(backendURL string, cacheManager *cache.Manager, rateLimiter *ratelimit.Manager, metricsCollector *metrics.Collector, opts Options) *ReverseProxy {
	backend, err := url.Parse(backendURL)
	if err != nil || backend.Scheme == "" || backend.Host == "" {
		panic(fmt.Sprintf("invalid backend URL %q: %v", backendURL, err))
	}
	if opts.MaxCacheBodyBytes <= 0 {
		opts.MaxCacheBodyBytes = DefaultMaxCacheBodyBytes
	}
	if opts.UpstreamTimeout <= 0 {
		opts.UpstreamTimeout = DefaultUpstreamTimeout
	}
	logger := opts.Logger
	if logger == nil {
		logger = slog.Default()
	}

	rp := &ReverseProxy{
		backendURL:       backendURL,
		backendParsed:    backend,
		cacheManager:     cacheManager,
		rateLimiter:      rateLimiter,
		metricsCollector: metricsCollector,
		logger:           logger,
		opts:             opts,
	}

	transport := &http.Transport{
		Proxy:                 http.ProxyFromEnvironment,
		DialContext:           (&net.Dialer{Timeout: 10 * time.Second, KeepAlive: 30 * time.Second}).DialContext,
		ForceAttemptHTTP2:     true,
		MaxIdleConns:          512,
		MaxIdleConnsPerHost:   256,
		IdleConnTimeout:       120 * time.Second,
		TLSHandshakeTimeout:   10 * time.Second,
		ResponseHeaderTimeout: opts.UpstreamTimeout,
		ExpectContinueTimeout: 1 * time.Second,
	}

	rp.proxy = &httputil.ReverseProxy{
		Director: func(req *http.Request) {
			origHost := req.Host
			req.URL.Scheme = backend.Scheme
			req.URL.Host = backend.Host
			if backend.Path != "" && backend.Path != "/" {
				req.URL.Path = joinURLPath(backend.Path, req.URL.Path)
			}
			if origHost != "" {
				req.Header.Set("X-Forwarded-Host", origHost)
			}
			if req.TLS != nil {
				req.Header.Set("X-Forwarded-Proto", "https")
			} else {
				req.Header.Set("X-Forwarded-Proto", "http")
			}
			if !opts.TrustProxyHeaders {
			// Do not let clients spoof their address via forwarding headers:
			// drop client-supplied values and report only the peer address.
			// ReverseProxy appends the peer as the sole X-Forwarded-For
			// entry after Director returns.
			clientIP := rp.getClientIP(req)
			req.Header.Del("X-Forwarded-For")
			req.Header.Del("X-Real-IP")
			req.Header.Del("Forwarded")
			if clientIP != "" {
				req.Header.Set("X-Real-IP", clientIP)
			}
		}
		req.Host = backend.Host
		},
		ModifyResponse: rp.modifyResponse,
		ErrorHandler:   rp.errorHandler,
		Transport:      transport,
		FlushInterval:  100 * time.Millisecond,
	}

	return rp
}

func joinURLPath(base, add string) string {
	b := strings.TrimRight(base, "/")
	a := strings.TrimLeft(add, "/")
	if a == "" {
		return b + "/"
	}
	return b + "/" + a
}

func resolveRequestID(r *http.Request) string {
	incoming := strings.TrimSpace(r.Header.Get("X-Request-Id"))
	if isValidRequestID(incoming) {
		return incoming
	}
	var buf [16]byte
	if _, err := rand.Read(buf[:]); err != nil {
		return fmt.Sprintf("req-%d", time.Now().UnixNano())
	}
	return hex.EncodeToString(buf[:])
}

func isValidRequestID(id string) bool {
	if len(id) == 0 || len(id) > 64 {
		return false
	}
	for i := 0; i < len(id); i++ {
		c := id[i]
		if !((c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

func (rp *ReverseProxy) logRequest(entry metrics.RequestLogEntry) {
	level := slog.LevelInfo
	if entry.Status >= 500 {
		level = slog.LevelError
	} else if entry.Status == http.StatusTooManyRequests {
		level = slog.LevelWarn
	}
	rp.logger.Log(context.Background(), level, "proxy request",
		"request_id", entry.RequestID,
		"method", entry.Method,
		"path", entry.Path,
		"status", entry.Status,
		"cache_status", entry.CacheStatus,
		"duration_ms", entry.DurationMs,
		"bytes", entry.Bytes,
		"client_ip", entry.ClientIP,
	)
}

func (rp *ReverseProxy) HandleRequest(w http.ResponseWriter, r *http.Request) {
	start := time.Now()
	clientIP := rp.getClientIP(r)
	clientHost := r.Host // the Director rewrites r.Host to the backend's
	reqID := resolveRequestID(r)
	r.Header.Set("X-Request-Id", reqID)
	w.Header().Set("X-Request-Id", reqID)

	rp.metricsCollector.IncrementTotalRequests()

	if allowed, retryAfter := rp.rateLimiter.AllowWithRetryAfter(clientIP); !allowed {
		rp.metricsCollector.IncrementBlockedRequests()
		retrySec := int(math.Ceil(retryAfter.Seconds()))
		if retrySec < 1 {
			retrySec = 1
		}
		w.Header().Set("Retry-After", strconv.Itoa(retrySec))
		w.Header().Set("X-Proxy-Server", "goproxy")
		w.Header().Set("X-Cache", "BYPASS")
		w.Header().Set("Content-Type", "text/plain; charset=utf-8")
		w.Header().Set("X-Content-Type-Options", "nosniff")
		msg := "Rate limit exceeded\n"
		w.WriteHeader(http.StatusTooManyRequests)
		if r.Method != http.MethodHead {
			_, _ = w.Write([]byte(msg))
		}
		duration := time.Since(start)
		rp.metricsCollector.RecordResponseTime(duration)
		entry := metrics.RequestLogEntry{
			Timestamp:   time.Now(),
			Method:      r.Method,
			Path:        r.URL.String(),
			Status:      http.StatusTooManyRequests,
			ClientIP:    clientIP,
			DurationMs:  float64(duration.Microseconds()) / 1000.0,
			CacheHit:    false,
			CacheStatus: "BLOCKED",
			Bytes:       len(msg),
			Host:        clientHost,
			Scheme:      rp.backendParsed.Scheme,
			UserAgent:   r.UserAgent(),
			Referer:     r.Referer(),
			ContentType: "text/plain; charset=utf-8",
			RequestID:   reqID,
		}
		rp.metricsCollector.AddRequestLog(entry)
		rp.logRequest(entry)
		return
	}

	if r.Method == http.MethodGet && requestAllowsCache(r) {
		rp.handleCachedGetRequest(w, r, clientIP, reqID, start)
		return
	}

	rp.metricsCollector.IncrementCacheBypasses()
	w.Header().Set("X-Cache", "BYPASS")

	capture := &responseCapture{
		ResponseWriter: w,
		statusCode:     http.StatusOK,
		headers:        make(http.Header),
		maxBodyBytes:   0,
	}
	rp.proxy.ServeHTTP(capture, r)
	if capture.statusCode >= 500 {
		rp.metricsCollector.IncrementErrorRequests()
	}

	duration := time.Since(start)
	rp.metricsCollector.RecordResponseTime(duration)
	entry := metrics.RequestLogEntry{
		Timestamp:   time.Now(),
		Method:      r.Method,
		Path:        r.URL.String(),
		Status:      capture.statusCode,
		ClientIP:    clientIP,
		DurationMs:  float64(duration.Microseconds()) / 1000.0,
		CacheHit:    false,
		CacheStatus: "BYPASS",
		Bytes:       capture.bytesWritten,
		Host:        clientHost,
		Scheme:      rp.backendParsed.Scheme,
		UserAgent:   r.UserAgent(),
		Referer:     r.Referer(),
		ContentType: cleanContentType(capture.headers.Get("Content-Type")),
		RequestID:   reqID,
	}
	rp.metricsCollector.AddRequestLog(entry)
	rp.logRequest(entry)
}

func (rp *ReverseProxy) handleCachedGetRequest(w http.ResponseWriter, r *http.Request, clientIP, reqID string, start time.Time) {
	clientHost := r.Host // the Director rewrites r.Host to the backend's
	baseKey := cacheBaseKey(r)
	lookupKey := baseKey
	if varyHeaders := rp.cacheManager.GetVaryHeaders(baseKey); len(varyHeaders) > 0 {
		lookupKey = buildVaryKey(baseKey, varyHeaders, r.Header)
	}

	// A response to a request with a Cookie may be personal, so it is shared only if the origin says so.
	hasCookie := r.Header.Get("Cookie") != ""

	if cached := rp.cacheManager.Get(lookupKey); cached != nil && (!hasCookie || allowsSharedCache(cached.Headers)) {
		rp.metricsCollector.IncrementCacheHits()

		copySafeHeaders(w.Header(), cached.Headers)
		w.Header().Set("X-Proxy-Server", "goproxy")
		w.Header().Set("X-Proxy-Timestamp", time.Now().Format(time.RFC3339))
		w.Header().Set("X-Request-Id", reqID)
		w.Header().Set("X-Cache", "HIT")
		age := int(time.Since(cached.CreatedAt).Seconds())
		if age < 0 {
			age = 0
		}
		w.Header().Set("Age", strconv.Itoa(age))

		status := cached.StatusCode
		written := len(cached.Body)
		if cached.ETag != "" && etagMatches(r.Header.Get("If-None-Match"), cached.ETag) {
			w.Header().Del("Content-Length")
			w.Header().Del("Content-Type")
			w.Header().Set("ETag", cached.ETag)
			status = http.StatusNotModified
			written = 0
			w.WriteHeader(http.StatusNotModified)
		} else {
			w.WriteHeader(cached.StatusCode)
			_, _ = w.Write(cached.Body)
		}

		duration := time.Since(start)
		rp.metricsCollector.RecordResponseTime(duration)
		remaining := time.Until(cached.ExpiresAt)
		if remaining < 0 {
			remaining = 0
		}
		entry := metrics.RequestLogEntry{
			Timestamp:           time.Now(),
			Method:              r.Method,
			Path:                r.URL.String(),
			Status:              status,
			ClientIP:            clientIP,
			DurationMs:          float64(duration.Microseconds()) / 1000.0,
			CacheHit:            true,
			CacheStatus:         "HIT",
			Bytes:               written,
			Host:                clientHost,
			Scheme:              rp.backendParsed.Scheme,
			UserAgent:           r.UserAgent(),
			Referer:             r.Referer(),
			ContentType:         cleanContentType(http.Header(cached.Headers).Get("Content-Type")),
			CacheTTLRemainingMs: float64(remaining.Microseconds()) / 1000.0,
			RequestID:           reqID,
		}
		rp.metricsCollector.AddRequestLog(entry)
		rp.logRequest(entry)
		return
	}

	rp.metricsCollector.IncrementCacheMisses()
	w.Header().Set("X-Cache", "MISS")

	capture := &responseCapture{
		ResponseWriter: w,
		statusCode:     http.StatusOK,
		headers:        make(http.Header),
		body:           &bytes.Buffer{},
		maxBodyBytes:   rp.opts.MaxCacheBodyBytes,
	}

	rp.proxy.ServeHTTP(capture, r)

	if capture.statusCode >= 500 {
		rp.metricsCollector.IncrementErrorRequests()
	}

	if capture.statusCode == http.StatusOK && !capture.truncated {
		varyNames, hasWildcardVary := parseVaryHeader(capture.headers)
		ttl, cacheable := resolveCacheTTL(capture.headers, rp.cacheManager.TTL())
		if cacheable && !hasWildcardVary && ttl > 0 && (!hasCookie || allowsSharedCache(capture.headers)) {
			safeHeaders := make(map[string][]string, len(capture.headers))
			for k, vals := range capture.headers {
				ck := http.CanonicalHeaderKey(k)
				if _, isHop := hopByHopHeaders[ck]; isHop || ck == "X-Cache" || ck == "Age" || ck == "Content-Length" || ck == "X-Request-Id" {
					continue
				}
				vc := make([]string, len(vals))
				copy(vc, vals)
				safeHeaders[ck] = vc
			}

			storeKey := baseKey
			if len(varyNames) > 0 {
				rp.cacheManager.SetVaryHeaders(baseKey, varyNames)
				storeKey = buildVaryKey(baseKey, varyNames, r.Header)
			}

			rp.cacheManager.SetWithTTL(storeKey, &cache.Response{
				StatusCode:  capture.statusCode,
				Headers:     safeHeaders,
				Body:        capture.body.Bytes(),
				ETag:        strings.TrimSpace(capture.headers.Get("ETag")),
				VaryHeaders: varyNames,
				CreatedAt:   time.Now(),
			}, ttl)
		}
	}

	duration := time.Since(start)
	rp.metricsCollector.RecordResponseTime(duration)
	entry := metrics.RequestLogEntry{
		Timestamp:   time.Now(),
		Method:      r.Method,
		Path:        r.URL.String(),
		Status:      capture.statusCode,
		ClientIP:    clientIP,
		DurationMs:  float64(duration.Microseconds()) / 1000.0,
		CacheHit:    false,
		CacheStatus: "MISS",
		Bytes:       capture.bytesWritten,
		Host:        clientHost,
		Scheme:      rp.backendParsed.Scheme,
		UserAgent:   r.UserAgent(),
		Referer:     r.Referer(),
		ContentType: cleanContentType(capture.headers.Get("Content-Type")),
		RequestID:   reqID,
	}
	rp.metricsCollector.AddRequestLog(entry)
	rp.logRequest(entry)
}

// normalizeHost lower-cases a Host header and drops its port, so
// "A.Example.com:8080" and "a.example.com" name the same virtual host.
func normalizeHost(host string) string {
	host = strings.TrimSpace(host)
	if h, _, err := net.SplitHostPort(host); err == nil {
		host = h
	}
	return strings.ToLower(strings.TrimSuffix(host, "."))
}

// cacheBaseKey identifies a cacheable response. The request host is part of
// it: a backend that routes by virtual host (it sees the client's host as
// X-Forwarded-Host) answers differently per host, and r.URL on a server
// request carries only path and query, never the Host header.
func cacheBaseKey(r *http.Request) string {
	return normalizeHost(r.Host) + "|" + r.URL.RequestURI()
}

func requestAllowsCache(r *http.Request) bool {
	if r.Header.Get("Authorization") != "" {
		return false
	}
	// A protocol switch needs the backend; a stored response cannot answer it.
	if r.Header.Get("Upgrade") != "" {
		return false
	}
	// The backend decides how to serve range and conditional range requests.
	if r.Header.Get("Range") != "" || r.Header.Get("If-Range") != "" {
		return false
	}
	cc := strings.ToLower(r.Header.Get("Cache-Control"))
	if strings.Contains(cc, "no-store") || strings.Contains(cc, "no-cache") {
		return false
	}
	return true
}

// allowsSharedCache reports whether Cache-Control has public or s-maxage.
func allowsSharedCache(h http.Header) bool {
	for _, part := range strings.Split(strings.ToLower(h.Get("Cache-Control")), ",") {
		directive := strings.TrimSpace(part)
		if directive == "public" || strings.HasPrefix(directive, "s-maxage=") {
			return true
		}
	}
	return false
}

// resolveCacheTTL inspects Cache-Control and Set-Cookie headers per RFC 9111 basics.
// s-maxage takes precedence over max-age for shared caches; positive values are clamped to maxTTL.
func resolveCacheTTL(h http.Header, maxTTL time.Duration) (time.Duration, bool) {
	if maxTTL <= 0 {
		return 0, false
	}
	if h == nil {
		return maxTTL, true
	}
	if h.Get("Set-Cookie") != "" {
		return 0, false
	}

	cc := strings.ToLower(h.Get("Cache-Control"))
	hasSMaxAge := false
	hasMaxAge := false
	var sMaxAge, maxAge int

	if cc != "" {
		for _, part := range strings.Split(cc, ",") {
			directive := strings.TrimSpace(part)
			switch {
			case directive == "no-store" || directive == "private" || directive == "no-cache":
				return 0, false
			case strings.HasPrefix(directive, "s-maxage="):
				v, err := strconv.Atoi(strings.Trim(strings.TrimPrefix(directive, "s-maxage="), `"`))
				if err == nil {
					hasSMaxAge = true
					sMaxAge = v
				}
			case strings.HasPrefix(directive, "max-age="):
				v, err := strconv.Atoi(strings.Trim(strings.TrimPrefix(directive, "max-age="), `"`))
				if err == nil {
					hasMaxAge = true
					maxAge = v
				}
			}
		}
	}

	if hasSMaxAge {
		if sMaxAge <= 0 {
			return 0, false
		}
		d := time.Duration(sMaxAge) * time.Second
		if d > maxTTL {
			d = maxTTL
		}
		return d, true
	}
	if hasMaxAge {
		if maxAge <= 0 {
			return 0, false
		}
		d := time.Duration(maxAge) * time.Second
		if d > maxTTL {
			d = maxTTL
		}
		return d, true
	}
	if expires := strings.TrimSpace(h.Get("Expires")); expires != "" {
		if expTime, err := http.ParseTime(expires); err == nil {
			refTime := time.Now()
			if dateStr := strings.TrimSpace(h.Get("Date")); dateStr != "" {
				if parsedDate, err := http.ParseTime(dateStr); err == nil {
					refTime = parsedDate
				}
			}
			ttl := expTime.Sub(refTime)
			if ttl <= 0 {
				return 0, false
			}
			if ttl > maxTTL {
				ttl = maxTTL
			}
			return ttl, true
		}
	}
	return maxTTL, true
}

func parseVaryHeader(h http.Header) ([]string, bool) {
	if h == nil {
		return nil, false
	}
	values := h.Values("Vary")
	if len(values) == 0 {
		return nil, false
	}
	seen := make(map[string]struct{})
	var names []string
	for _, val := range values {
		for _, part := range strings.Split(val, ",") {
			name := strings.TrimSpace(part)
			if name == "" {
				continue
			}
			if name == "*" {
				return nil, true
			}
			canonical := http.CanonicalHeaderKey(name)
			if _, ok := seen[canonical]; !ok {
				seen[canonical] = struct{}{}
				names = append(names, canonical)
			}
		}
	}
	sort.Strings(names)
	return names, false
}

func buildVaryKey(baseKey string, varyHeaders []string, reqHeader http.Header) string {
	var b strings.Builder
	b.WriteString(baseKey)
	b.WriteByte(0)
	for i, name := range varyHeaders {
		if i > 0 {
			b.WriteByte('|')
		}
		b.WriteString(name)
		b.WriteByte('=')
		b.WriteString(strings.Join(reqHeader.Values(name), ","))
	}
	return b.String()
}

func normalizeETag(tag string) string {
	tag = strings.TrimSpace(tag)
	if strings.HasPrefix(tag, "W/") || strings.HasPrefix(tag, "w/") {
		tag = strings.TrimSpace(tag[2:])
	}
	return tag
}

func etagMatches(ifNoneMatch, cachedETag string) bool {
	if ifNoneMatch == "" || cachedETag == "" {
		return false
	}
	target := normalizeETag(cachedETag)
	for _, candidate := range strings.Split(ifNoneMatch, ",") {
		c := strings.TrimSpace(candidate)
		if c == "*" || normalizeETag(c) == target {
			return true
		}
	}
	return false
}

func copySafeHeaders(dst http.Header, src map[string][]string) {
	for key, values := range src {
		ck := http.CanonicalHeaderKey(key)
		if _, isHop := hopByHopHeaders[ck]; isHop {
			continue
		}
		dst.Del(ck)
		for _, value := range values {
			dst.Add(ck, value)
		}
	}
}

func cleanContentType(ct string) string {
	if i := strings.IndexByte(ct, ';'); i != -1 {
		return strings.TrimSpace(ct[:i])
	}
	return strings.TrimSpace(ct)
}

func (rp *ReverseProxy) modifyResponse(resp *http.Response) error {
	resp.Header.Set("X-Proxy-Server", "goproxy")
	resp.Header.Set("X-Proxy-Timestamp", time.Now().Format(time.RFC3339))
	// Avoid duplicating X-Request-Id; HandleRequest already sets it on the response writer.
	resp.Header.Del("X-Request-Id")
	return nil
}

func (rp *ReverseProxy) errorHandler(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, context.Canceled) {
		return
	}
	reqID := r.Header.Get("X-Request-Id")
	rp.logger.Error("upstream proxy error",
		"request_id", reqID,
		"method", r.Method,
		"path", r.URL.Path,
		"error", err,
	)

	status := http.StatusBadGateway
	msg := "Bad Gateway: backend service unavailable\n"
	var netErr net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &netErr) && netErr.Timeout()) {
		status = http.StatusGatewayTimeout
		msg = "Gateway Timeout: backend service did not respond in time\n"
	}

	w.Header().Set("Content-Type", "text/plain; charset=utf-8")
	w.Header().Set("X-Content-Type-Options", "nosniff")
	w.Header().Set("X-Proxy-Server", "goproxy")
	if reqID != "" {
		w.Header().Set("X-Request-Id", reqID)
	}
	w.WriteHeader(status)
	if r.Method != http.MethodHead {
		_, _ = fmt.Fprint(w, msg)
	}
}

func (rp *ReverseProxy) getClientIP(r *http.Request) string {
	if rp.opts.TrustProxyHeaders {
		if forwardedFor := r.Header.Get("X-Forwarded-For"); forwardedFor != "" {
			parts := strings.Split(forwardedFor, ",")
			if ip := strings.TrimSpace(parts[0]); ip != "" && net.ParseIP(ip) != nil {
				return ip
			}
		}
		if realIP := strings.TrimSpace(r.Header.Get("X-Real-IP")); realIP != "" && net.ParseIP(realIP) != nil {
			return realIP
		}
	}

	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err == nil && host != "" {
		return host
	}
	return r.RemoteAddr
}

type responseCapture struct {
	http.ResponseWriter
	statusCode   int
	headers      http.Header
	body         *bytes.Buffer
	maxBodyBytes int
	bytesWritten int
	truncated    bool
	captured     bool
}

func (rc *responseCapture) WriteHeader(statusCode int) {
	rc.statusCode = statusCode
	rc.captureHeaders()
	rc.ResponseWriter.WriteHeader(statusCode)
}

func (rc *responseCapture) Write(data []byte) (int, error) {
	if !rc.captured {
		if rc.statusCode == 0 {
			rc.statusCode = http.StatusOK
		}
		rc.captureHeaders()
	}
	if rc.body != nil && !rc.truncated {
		if rc.maxBodyBytes > 0 && rc.body.Len()+len(data) > rc.maxBodyBytes {
			rc.truncated = true
			rc.body.Reset()
		} else if rc.maxBodyBytes > 0 {
			_, _ = rc.body.Write(data)
		}
	}
	n, err := rc.ResponseWriter.Write(data)
	rc.bytesWritten += n
	return n, err
}

func (rc *responseCapture) Flush() {
	if fl, ok := rc.ResponseWriter.(http.Flusher); ok {
		fl.Flush()
	}
}

// Unwrap lets http.ResponseController reach the underlying writer.
func (rc *responseCapture) Unwrap() http.ResponseWriter {
	return rc.ResponseWriter
}

// Hijack records the 101 status, which ReverseProxy writes straight to the connection.
func (rc *responseCapture) Hijack() (net.Conn, *bufio.ReadWriter, error) {
	conn, brw, err := http.NewResponseController(rc.ResponseWriter).Hijack()
	if err == nil {
		rc.statusCode = http.StatusSwitchingProtocols
	}
	return conn, brw, err
}

func (rc *responseCapture) captureHeaders() {
	if rc.captured {
		return
	}
	if rc.headers != nil {
		for k, v := range rc.ResponseWriter.Header() {
			vv := make([]string, len(v))
			copy(vv, v)
			rc.headers[http.CanonicalHeaderKey(k)] = vv
		}
	}
	rc.captured = true
}
