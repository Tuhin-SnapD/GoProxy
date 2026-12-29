package ratelimit

import (
	"sync"
	"time"
)

const DefaultMaxIPs = 50000

type IPLimiter struct {
	timestamps []time.Time
	limit      int
	window     time.Duration
	mutex      sync.RWMutex
}

type Manager struct {
	limiters  sync.Map
	limit     int
	window    time.Duration
	maxIPs    int
	countMu   sync.Mutex
	count     int
	stopChan  chan struct{}
	closeOnce sync.Once
}

func New(requestsPerMinute int) *Manager {
	return NewWithMaxIPs(requestsPerMinute, DefaultMaxIPs)
}

func NewWithMaxIPs(requestsPerMinute, maxIPs int) *Manager {
	if requestsPerMinute <= 0 {
		requestsPerMinute = 1
	}
	if maxIPs <= 0 {
		maxIPs = DefaultMaxIPs
	}
	manager := &Manager{
		limit:    requestsPerMinute,
		window:   time.Minute,
		maxIPs:   maxIPs,
		stopChan: make(chan struct{}),
	}

	go manager.cleanup()

	return manager
}

func (m *Manager) Allow(ip string) bool {
	allowed, _ := m.AllowWithRetryAfter(ip)
	return allowed
}

// AllowWithRetryAfter checks whether the IP is within its sliding window limit.
// When denied, retryAfter indicates how long until the oldest request expires.
func (m *Manager) AllowWithRetryAfter(ip string) (bool, time.Duration) {
	limiter := m.getOrCreateLimiter(ip)
	return limiter.AllowWithRetryAfter()
}

func (m *Manager) Limit() int {
	return m.limit
}

func (m *Manager) TrackedIPs() int {
	// A map scan can count both an evicted IP and its replacement.
	m.countMu.Lock()
	defer m.countMu.Unlock()
	return m.count
}

func (m *Manager) getOrCreateLimiter(ip string) *IPLimiter {
	if value, ok := m.limiters.Load(ip); ok {
		return value.(*IPLimiter)
	}

	candidate := &IPLimiter{
		timestamps: make([]time.Time, 0, min(m.limit, 64)),
		limit:      m.limit,
		window:     m.window,
	}

	m.countMu.Lock()
	if value, ok := m.limiters.Load(ip); ok {
		m.countMu.Unlock()
		return value.(*IPLimiter)
	}
	if m.count >= m.maxIPs {
		m.evictLocked(time.Now())
	}
	actual, loaded := m.limiters.LoadOrStore(ip, candidate)
	if !loaded {
		m.count++
	}
	m.countMu.Unlock()
	return actual.(*IPLimiter)
}

// evictLocked drops inactive limiters first, then evicts the least-recently-active IP.
// Caller must hold m.countMu.
func (m *Manager) evictLocked(now time.Time) {
	cutoff := now.Add(-m.window)
	removed := 0
	var oldestKey any
	var oldestTime time.Time

	m.limiters.Range(func(key, value interface{}) bool {
		limiter := value.(*IPLimiter)
		limiter.mutex.RLock()
		var last time.Time
		if len(limiter.timestamps) > 0 {
			last = limiter.timestamps[len(limiter.timestamps)-1]
		}
		limiter.mutex.RUnlock()

		if last.IsZero() || !last.After(cutoff) {
			if _, deleted := m.limiters.LoadAndDelete(key); deleted {
				removed++
			}
			return true
		}
		if oldestKey == nil || last.Before(oldestTime) {
			oldestKey = key
			oldestTime = last
		}
		return true
	})

	if removed > 0 {
		m.count -= removed
		if m.count < 0 {
			m.count = 0
		}
	}
	if m.count >= m.maxIPs && oldestKey != nil {
		if _, deleted := m.limiters.LoadAndDelete(oldestKey); deleted {
			m.count--
			if m.count < 0 {
				m.count = 0
			}
		}
	}
}

func (m *Manager) cleanup() {
	ticker := time.NewTicker(5 * time.Minute)
	defer ticker.Stop()

	for {
		select {
		case <-ticker.C:
			m.removeInactiveLimiters()
		case <-m.stopChan:
			return
		}
	}
}

func (m *Manager) removeInactiveLimiters() {
	cutoff := time.Now().Add(-10 * time.Minute)
	removed := 0

	m.limiters.Range(func(key, value interface{}) bool {
		limiter := value.(*IPLimiter)
		limiter.mutex.RLock()
		hasRecent := len(limiter.timestamps) > 0 && limiter.timestamps[len(limiter.timestamps)-1].After(cutoff)
		limiter.mutex.RUnlock()

		if !hasRecent {
			if _, deleted := m.limiters.LoadAndDelete(key); deleted {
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

func (l *IPLimiter) Allow() bool {
	allowed, _ := l.AllowWithRetryAfter()
	return allowed
}

func (l *IPLimiter) AllowWithRetryAfter() (bool, time.Duration) {
	l.mutex.Lock()
	defer l.mutex.Unlock()

	now := time.Now()
	windowStart := now.Add(-l.window)
	l.pruneLocked(windowStart)

	if len(l.timestamps) < l.limit {
		l.timestamps = append(l.timestamps, now)
		return true, 0
	}

	oldest := l.timestamps[0]
	retryAfter := oldest.Add(l.window).Sub(now)
	if retryAfter < time.Second {
		retryAfter = time.Second
	}
	return false, retryAfter
}

// pruneLocked drops timestamps at or before windowStart in-place without leaking capacity.
func (l *IPLimiter) pruneLocked(windowStart time.Time) {
	idx := 0
	for idx < len(l.timestamps) && !l.timestamps[idx].After(windowStart) {
		idx++
	}
	if idx == 0 {
		return
	}
	remaining := copy(l.timestamps, l.timestamps[idx:])
	l.timestamps = l.timestamps[:remaining]
}

func (l *IPLimiter) GetCurrentCount() int {
	l.mutex.RLock()
	defer l.mutex.RUnlock()

	windowStart := time.Now().Add(-l.window)
	count := 0
	for i := len(l.timestamps) - 1; i >= 0; i-- {
		if l.timestamps[i].After(windowStart) {
			count++
		} else {
			break
		}
	}
	return count
}
