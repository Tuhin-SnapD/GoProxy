package cache

import (
	"bytes"
	"io"
	"net/http"
	"slices"
	"sync"
	"time"
)

const DefaultMaxEntries = 10000

// ResponseInput specifies the fields used to construct an immutable Response.
type ResponseInput struct {
	StatusCode  int
	Headers     http.Header
	Body        []byte
	ETag        string
	VaryHeaders []string
	CreatedAt   time.Time
}

// Response is an immutable cached HTTP response.
//
// Construct a Response with NewResponse. Stored responses are shared directly
// across concurrent Get callers without copying the body; all fields are
// unexported and exposed only through read-only accessors so callers cannot
// mutate cached state.
type Response struct {
	statusCode  int
	headers     http.Header
	body        []byte
	etag        string
	varyHeaders []string
	createdAt   time.Time
	expiresAt   time.Time
}

// NewResponse returns an immutable Response containing defensive copies of
// in.Headers, in.Body, and in.VaryHeaders.
func NewResponse(in ResponseInput) *Response {
	var bodyCopy []byte
	if in.Body != nil {
		bodyCopy = make([]byte, len(in.Body))
		copy(bodyCopy, in.Body)
		bodyCopy = bodyCopy[:len(in.Body):len(in.Body)]
	}
	var headersCopy http.Header
	if in.Headers != nil {
		headersCopy = make(http.Header, len(in.Headers))
		for k, vals := range in.Headers {
			vc := make([]string, len(vals))
			copy(vc, vals)
			vc = vc[:len(vals):len(vals)]
			headersCopy[http.CanonicalHeaderKey(k)] = vc
		}
	}
	var varyCopy []string
	if in.VaryHeaders != nil {
		varyCopy = make([]string, len(in.VaryHeaders))
		copy(varyCopy, in.VaryHeaders)
		varyCopy = varyCopy[:len(in.VaryHeaders):len(in.VaryHeaders)]
	}
	return &Response{
		statusCode:  in.StatusCode,
		headers:     headersCopy,
		body:        bodyCopy,
		etag:        in.ETag,
		varyHeaders: varyCopy,
		createdAt:   in.CreatedAt,
	}
}

// StatusCode returns the cached HTTP status code.
func (r *Response) StatusCode() int { return r.statusCode }

// ETag returns the cached ETag value, if any.
func (r *Response) ETag() string { return r.etag }

// CreatedAt returns the time when the response was cached.
func (r *Response) CreatedAt() time.Time { return r.createdAt }

// ExpiresAt returns the time when the cached response expires.
func (r *Response) ExpiresAt() time.Time { return r.expiresAt }

// Header returns the first value associated with the given header key
// (case-insensitive, matching http.Header.Get).
func (r *Response) Header(key string) string { return r.headers.Get(key) }

// HeaderValues returns a copy of all values associated with the given header key.
func (r *Response) HeaderValues(key string) []string {
	vals := r.headers.Values(key)
	if len(vals) == 0 {
		return nil
	}
	return slices.Clone(vals)
}

// CopyHeaders copies all cached headers into dst, replacing any existing
// values for those keys.
func (r *Response) CopyHeaders(dst http.Header) {
	if dst == nil {
		return
	}
	for k, vals := range r.headers {
		dst[k] = slices.Clone(vals)
	}
}

// VaryHeaders returns a copy of the cached Vary header names.
func (r *Response) VaryHeaders() []string { return slices.Clone(r.varyHeaders) }

// BodyLen returns the length of the cached response body in bytes.
func (r *Response) BodyLen() int { return len(r.body) }

// WriteBody writes the cached response body to w without copying it.
func (r *Response) WriteBody(w io.Writer) (int, error) { return w.Write(r.body) }

// BodyReader returns a read-only reader over the cached response body without
// copying the underlying bytes.
func (r *Response) BodyReader() *bytes.Reader { return bytes.NewReader(r.body) }

// Header names are immutable. Only writers under countMu touch the set of keys.
type varyGroup struct {
	headers []string
	keys    map[string]struct{}
}

type Manager struct {
	cache      sync.Map
	varyIndex  sync.Map
	varyBase   map[string]string
	ttl        time.Duration
	maxEntries int
	countMu    sync.Mutex
	count      int
	stopChan   chan struct{}
	closeOnce  sync.Once
}

func New(ttl time.Duration) *Manager {
	return NewWithMaxEntries(ttl, DefaultMaxEntries)
}

func NewWithMaxEntries(ttl time.Duration, maxEntries int) *Manager {
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	manager := &Manager{
		varyBase:   make(map[string]string),
		ttl:        ttl,
		maxEntries: maxEntries,
		stopChan:   make(chan struct{}),
	}

	go manager.cleanup()

	return manager
}

func (m *Manager) TTL() time.Duration {
	return m.ttl
}

func (m *Manager) SetVaryHeaders(baseKey string, headers []string) {
	m.countMu.Lock()
	defer m.countMu.Unlock()
	m.setVaryLocked(baseKey, headers)
}

func (m *Manager) setVaryLocked(baseKey string, headers []string) {
	if current, ok := m.varyIndex.Load(baseKey); ok {
		group := current.(*varyGroup)
		if slices.Equal(group.headers, headers) {
			return
		}
		// Old variants must not reappear if the origin later switches back.
		for key := range group.keys {
			m.deleteLocked(key)
		}
		m.varyIndex.Delete(baseKey)
	}
	if len(headers) > 0 {
		m.varyIndex.Store(baseKey, &varyGroup{slices.Clone(headers), make(map[string]struct{})})
	}
}

func (m *Manager) GetVaryHeaders(baseKey string) []string {
	val, ok := m.varyIndex.Load(baseKey)
	if !ok {
		return nil
	}
	return slices.Clone(val.(*varyGroup).headers)
}

func (m *Manager) Set(key string, response *Response) {
	m.SetWithTTL(key, response, m.ttl)
}

func (m *Manager) SetWithTTL(key string, response *Response, ttl time.Duration) {
	m.store(key, response, ttl, nil)
}

// SetVariantWithTTL updates the URL's Vary policy together with its response.
// A response without Vary switches the URL back to its plain cache key.
func (m *Manager) SetVariantWithTTL(baseKey, key string, response *Response, ttl time.Duration) {
	m.store(key, response, ttl, &baseKey)
}

func (m *Manager) store(key string, response *Response, ttl time.Duration, baseKey *string) {
	if response == nil || ttl <= 0 {
		return
	}
	now := time.Now()
	entry := *response
	if entry.createdAt.IsZero() {
		entry.createdAt = now
	}
	entry.expiresAt = now.Add(ttl)

	m.countMu.Lock()
	defer m.countMu.Unlock()
	base := key
	if baseKey != nil {
		base = *baseKey
		// Concurrent misses can store a plain response before a variant.
		if key != base && len(entry.varyHeaders) > 0 {
			m.deleteLocked(base)
		}
		m.setVaryLocked(base, entry.varyHeaders)
	}
	if previous, ok := m.varyBase[key]; ok && previous != base {
		m.deleteLocked(key)
	}
	if current, ok := m.varyIndex.Load(base); ok {
		// Register first: eviction may remove the last *other* variant.
		current.(*varyGroup).keys[key] = struct{}{}
		m.varyBase[key] = base
	}
	if _, loaded := m.cache.Load(key); !loaded {
		if m.count >= m.maxEntries {
			m.evictLocked(now)
		}
		m.count++
	}
	m.cache.Store(key, &entry)
}

// evictLocked removes expired entries first, and if still full evicts the soonest-to-expire entry.
// Caller must hold m.countMu.
func (m *Manager) evictLocked(now time.Time) {
	var oldestKey string
	var oldestExpiry time.Time

	m.cache.Range(func(key, value interface{}) bool {
		resp := value.(*Response)
		if now.After(resp.expiresAt) {
			m.deleteLocked(key.(string))
			return true
		}
		if oldestExpiry.IsZero() || resp.expiresAt.Before(oldestExpiry) {
			oldestKey = key.(string)
			oldestExpiry = resp.expiresAt
		}
		return true
	})

	if m.count >= m.maxEntries && !oldestExpiry.IsZero() {
		m.deleteLocked(oldestKey)
	}
}

// Get returns the cached response for key, or nil if missing or expired.
//
// The returned *Response is shared directly with the cache without copying the
// body; its fields are unexported and only readable through accessor methods.
func (m *Manager) Get(key string) *Response {
	value, ok := m.cache.Load(key)
	if !ok {
		return nil
	}
	response := value.(*Response)
	if time.Now().After(response.expiresAt) {
		m.countMu.Lock()
		if current, _ := m.cache.Load(key); current == response {
			m.deleteLocked(key)
		}
		m.countMu.Unlock()
		return nil
	}
	return response
}

func (m *Manager) Delete(key string) {
	m.countMu.Lock()
	defer m.countMu.Unlock()
	m.deleteLocked(key)
	m.setVaryLocked(key, nil)
}

func (m *Manager) deleteLocked(key string) {
	if _, loaded := m.cache.LoadAndDelete(key); loaded {
		m.count--
	}
	if base, ok := m.varyBase[key]; ok {
		delete(m.varyBase, key)
		current, _ := m.varyIndex.Load(base)
		group := current.(*varyGroup)
		delete(group.keys, key)
		if len(group.keys) == 0 {
			m.varyIndex.Delete(base)
		}
	}
}

func (m *Manager) Clear() {
	m.countMu.Lock()
	defer m.countMu.Unlock()
	m.cache.Range(func(key, _ interface{}) bool {
		m.cache.Delete(key)
		return true
	})
	m.varyIndex.Range(func(key, _ interface{}) bool {
		m.varyIndex.Delete(key)
		return true
	})
	clear(m.varyBase)
	m.count = 0
}

func (m *Manager) Size() int {
	count := 0
	now := time.Now()
	m.cache.Range(func(_, value interface{}) bool {
		resp := value.(*Response)
		if !now.After(resp.expiresAt) {
			count++
		}
		return true
	})
	return count
}

func (m *Manager) cleanup() {
	ticker := time.NewTicker(1 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.removeExpired()
		case <-m.stopChan:
			return
		}
	}
}

func (m *Manager) removeExpired() {
	now := time.Now()
	m.countMu.Lock()
	defer m.countMu.Unlock()
	m.cache.Range(func(key, value interface{}) bool {
		response := value.(*Response)
		if now.After(response.expiresAt) {
			m.deleteLocked(key.(string))
		}
		return true
	})
}

func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		close(m.stopChan)
	})
}
