package cache

import (
	"net/http"
	"slices"
	"sync"
	"time"
)

const DefaultMaxEntries = 10000

// Response represents a cached HTTP response.
//
// Stored responses are immutable once inserted by Set or SetWithTTL.
// Callers receiving a *Response from Get share the stored value and must
// treat it and all referenced fields (Headers, Body, VaryHeaders) as read-only.
type Response struct {
	StatusCode  int
	Headers     map[string][]string
	Body        []byte
	ETag        string
	VaryHeaders []string
	CreatedAt   time.Time
	ExpiresAt   time.Time
}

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

func cloneResponse(r *Response) *Response {
	if r == nil {
		return nil
	}
	var bodyCopy []byte
	if r.Body != nil {
		bodyCopy = make([]byte, len(r.Body))
		copy(bodyCopy, r.Body)
		bodyCopy = bodyCopy[:len(r.Body):len(r.Body)]
	}
	var headersCopy map[string][]string
	if r.Headers != nil {
		headersCopy = make(map[string][]string, len(r.Headers))
		for k, vals := range r.Headers {
			vc := make([]string, len(vals))
			copy(vc, vals)
			vc = vc[:len(vals):len(vals)]
			headersCopy[http.CanonicalHeaderKey(k)] = vc
		}
	}
	var varyCopy []string
	if r.VaryHeaders != nil {
		varyCopy = make([]string, len(r.VaryHeaders))
		copy(varyCopy, r.VaryHeaders)
		varyCopy = varyCopy[:len(r.VaryHeaders):len(r.VaryHeaders)]
	}
	return &Response{
		StatusCode:  r.StatusCode,
		Headers:     headersCopy,
		Body:        bodyCopy,
		ETag:        r.ETag,
		VaryHeaders: varyCopy,
		CreatedAt:   r.CreatedAt,
		ExpiresAt:   r.ExpiresAt,
	}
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
	entry := cloneResponse(response)
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	entry.ExpiresAt = now.Add(ttl)

	m.countMu.Lock()
	defer m.countMu.Unlock()
	base := key
	if baseKey != nil {
		base = *baseKey
		// Concurrent misses can store a plain response before a variant.
		if key != base && len(entry.VaryHeaders) > 0 {
			m.deleteLocked(base)
		}
		m.setVaryLocked(base, entry.VaryHeaders)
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
	m.cache.Store(key, entry)
}

// evictLocked removes expired entries first, and if still full evicts the soonest-to-expire entry.
// Caller must hold m.countMu.
func (m *Manager) evictLocked(now time.Time) {
	var oldestKey string
	var oldestExpiry time.Time

	m.cache.Range(func(key, value interface{}) bool {
		resp := value.(*Response)
		if now.After(resp.ExpiresAt) {
			m.deleteLocked(key.(string))
			return true
		}
		if oldestExpiry.IsZero() || resp.ExpiresAt.Before(oldestExpiry) {
			oldestKey = key.(string)
			oldestExpiry = resp.ExpiresAt
		}
		return true
	})

	if m.count >= m.maxEntries && !oldestExpiry.IsZero() {
		m.deleteLocked(oldestKey)
	}
}

// Get returns the cached response for key, or nil if missing or expired.
//
// The returned *Response is shared directly with the cache without copying and
// must be treated as read-only: callers must not mutate it or its Headers,
// Body, or VaryHeaders fields. Set and SetWithTTL defensively copy inputs on
// write so stored entries remain immutable.
func (m *Manager) Get(key string) *Response {
	value, ok := m.cache.Load(key)
	if !ok {
		return nil
	}
	response := value.(*Response)
	if time.Now().After(response.ExpiresAt) {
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
		if !now.After(resp.ExpiresAt) {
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
		if now.After(response.ExpiresAt) {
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
