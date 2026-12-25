package ratelimit

import (
	"sync"
	"time"
)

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
	stopChan  chan struct{}
	closeOnce sync.Once
}

func New(requestsPerMinute int) *Manager {
	if requestsPerMinute <= 0 {
		requestsPerMinute = 1
	}
	manager := &Manager{
		limit:    requestsPerMinute,
		window:   time.Minute,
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

func (m *Manager) getOrCreateLimiter(ip string) *IPLimiter {
	if value, ok := m.limiters.Load(ip); ok {
		return value.(*IPLimiter)
	}

	candidate := &IPLimiter{
		timestamps: make([]time.Time, 0, min(m.limit, 64)),
		limit:      m.limit,
		window:     m.window,
	}

	actual, _ := m.limiters.LoadOrStore(ip, candidate)
	return actual.(*IPLimiter)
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

	m.limiters.Range(func(key, value interface{}) bool {
		limiter := value.(*IPLimiter)
		limiter.mutex.RLock()
		hasRecent := len(limiter.timestamps) > 0 && limiter.timestamps[len(limiter.timestamps)-1].After(cutoff)
		limiter.mutex.RUnlock()

		if !hasRecent {
			m.limiters.Delete(key)
		}

		return true
	})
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
