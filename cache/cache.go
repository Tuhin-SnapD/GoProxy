package cache

import (
	"net/http"
	"sort"
	"sync"
	"time"
)

const DefaultMaxEntries = 10000
const DefaultMaxBytes int64 = 256 << 20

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
	maxBytes   int64
	bodyBytes  int64
	countMu    sync.Mutex
	count      int
	stopChan   chan struct{}
	closeOnce  sync.Once
}

func New(ttl time.Duration) *Manager {
	return NewWithMaxEntries(ttl, DefaultMaxEntries)
}

func NewWithMaxEntries(ttl time.Duration, maxEntries int) *Manager {
	return NewWithLimits(ttl, maxEntries, DefaultMaxBytes)
}

// NewWithLimits bounds the number of responses and their combined body bytes.
func NewWithLimits(ttl time.Duration, maxEntries int, maxBytes int64) *Manager {
	if maxBytes <= 0 {
		maxBytes = DefaultMaxBytes
	}
	if maxEntries <= 0 {
		maxEntries = DefaultMaxEntries
	}
	manager := &Manager{
		ttl:        ttl,
		maxEntries: maxEntries,
		maxBytes:   maxBytes,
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
	}
	var headersCopy map[string][]string
	if r.Headers != nil {
		headersCopy = make(map[string][]string, len(r.Headers))
		for k, vals := range r.Headers {
			vc := make([]string, len(vals))
			copy(vc, vals)
			headersCopy[http.CanonicalHeaderKey(k)] = vc
		}
	}
	var varyCopy []string
	if r.VaryHeaders != nil {
		varyCopy = make([]string, len(r.VaryHeaders))
		copy(varyCopy, r.VaryHeaders)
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
	size := int64(len(response.Body))
	if size > m.maxBytes {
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
	// Charge a replacement only once, before deciding whether other keys must go.
	m.deleteLocked(key)
	if m.count >= m.maxEntries || m.bodyBytes > m.maxBytes-size {
		m.evictLocked(now, size)
	}
	m.cache.Store(key, entry)
	m.count++
	m.bodyBytes += size
}

func (m *Manager) deleteLocked(key any) {
	if old, ok := m.cache.LoadAndDelete(key); ok {
		m.count--
		m.bodyBytes -= int64(len(old.(*Response).Body))
	}
}

// Expired entries go first. Sort live entries once if the incoming response
// needs more than one eviction.
func (m *Manager) evictLocked(now time.Time, size int64) {
	type candidate struct {
		key    any
		expiry time.Time
	}
	var first candidate
	m.cache.Range(func(key, value any) bool {
		expiry := value.(*Response).ExpiresAt
		if now.After(expiry) {
			m.deleteLocked(key)
		} else {
			if first.key == nil || expiry.Before(first.expiry) {
				first = candidate{key, expiry}
			}
		}
		return true
	})
	if m.count < m.maxEntries && m.bodyBytes <= m.maxBytes-size {
		return
	}
	m.deleteLocked(first.key)
	if m.count < m.maxEntries && m.bodyBytes <= m.maxBytes-size {
		return
	}
	live := make([]candidate, 0, m.count)
	m.cache.Range(func(key, value any) bool {
		live = append(live, candidate{key, value.(*Response).ExpiresAt})
		return true
	})
	sort.Slice(live, func(i, j int) bool { return live[i].expiry.Before(live[j].expiry) })
	for _, item := range live {
		m.deleteLocked(item.key)
		if m.count < m.maxEntries && m.bodyBytes <= m.maxBytes-size {
			break
		}
	}
}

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
	return cloneResponse(response)
}

func (m *Manager) Delete(key string) {
	m.countMu.Lock()
	defer m.countMu.Unlock()
	m.deleteLocked(key)
}

// Bytes reports retained body bytes, including expired entries awaiting cleanup.
func (m *Manager) Bytes() int64 {
	m.countMu.Lock()
	defer m.countMu.Unlock()
	return m.bodyBytes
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
	m.bodyBytes = 0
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
	m.countMu.Lock()
	defer m.countMu.Unlock()
	now := time.Now()
	m.cache.Range(func(key, value any) bool {
		if now.After(value.(*Response).ExpiresAt) {
			m.deleteLocked(key)
		}
		return true
	})
}

func (m *Manager) Close() {
	m.closeOnce.Do(func() {
		close(m.stopChan)
	})
}
