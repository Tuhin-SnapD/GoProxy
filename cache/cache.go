package cache

import (
	"net/http"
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

type Manager struct {
	cache      sync.Map
	varyIndex  sync.Map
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
	if len(headers) == 0 {
		m.varyIndex.Delete(baseKey)
		return
	}
	cp := make([]string, len(headers))
	copy(cp, headers)
	m.varyIndex.Store(baseKey, cp)
}

func (m *Manager) GetVaryHeaders(baseKey string) []string {
	val, ok := m.varyIndex.Load(baseKey)
	if !ok {
		return nil
	}
	src := val.([]string)
	cp := make([]string, len(src))
	copy(cp, src)
	return cp
}

func (m *Manager) Set(key string, response *Response) {
	m.SetWithTTL(key, response, m.ttl)
}

func (m *Manager) SetWithTTL(key string, response *Response, ttl time.Duration) {
	if response == nil || ttl <= 0 {
		return
	}
	now := time.Now()
	entry := cloneResponse(response)
	if entry.CreatedAt.IsZero() {
		entry.CreatedAt = now
	}
	entry.ExpiresAt = now.Add(ttl)

	if _, loaded := m.cache.Load(key); !loaded {
		m.countMu.Lock()
		if m.count >= m.maxEntries {
			m.evictLocked(now)
		}
		m.cache.Store(key, entry)
		m.count++
		m.countMu.Unlock()
		return
	}

	m.cache.Store(key, entry)
}

// evictLocked removes expired entries first, and if still full evicts the soonest-to-expire entry.
// Caller must hold m.countMu.
func (m *Manager) evictLocked(now time.Time) {
	removed := 0
	var oldestKey any
	var oldestExpiry time.Time

	m.cache.Range(func(key, value interface{}) bool {
		resp := value.(*Response)
		if now.After(resp.ExpiresAt) {
			m.cache.Delete(key)
			removed++
			return true
		}
		if oldestKey == nil || resp.ExpiresAt.Before(oldestExpiry) {
			oldestKey = key
			oldestExpiry = resp.ExpiresAt
		}
		return true
	})

	if removed > 0 {
		m.count -= removed
		if m.count < 0 {
			m.count = 0
		}
	}

	if m.count >= m.maxEntries && oldestKey != nil {
		if _, deleted := m.cache.LoadAndDelete(oldestKey); deleted {
			m.count--
			if m.count < 0 {
				m.count = 0
			}
		}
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
		m.Delete(key)
		return nil
	}
	return response
}

func (m *Manager) Delete(key string) {
	if _, loaded := m.cache.LoadAndDelete(key); loaded {
		m.countMu.Lock()
		if m.count > 0 {
			m.count--
		}
		m.countMu.Unlock()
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
	removed := 0
	m.cache.Range(func(key, value interface{}) bool {
		response := value.(*Response)
		if now.After(response.ExpiresAt) {
			if _, deleted := m.cache.LoadAndDelete(key); deleted {
				removed++
			}
		}
		return true
	})
	if removed > 0 {
		m.countMu.Lock()
		m.count -= removed
		if m.count < 0 {
			m.count = 0
		}
		m.countMu.Unlock()
	}
}

func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		close(m.stopChan)
	})
}
