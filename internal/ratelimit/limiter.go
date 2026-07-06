// Package ratelimit implements concurrency-safe token bucket limiting.
package ratelimit

import (
	"context"
	"strings"
	"sync"
	"time"

	"go-http-forward/internal/config"
	"go-http-forward/internal/policy"
)

// Decision reports the outcome of a rate-limit check.
type Decision struct {
	Allowed    bool
	Route      string
	Cost       float64
	TokensLeft float64
	Reason     string
}

// Limiter decides whether a request may proceed.
type Limiter interface {
	Allow(info policy.RequestInfo, route policy.RoutePolicy) Decision
	Close()
}

// Clock abstracts time for deterministic refill tests.
type Clock interface {
	Now() time.Time
}

// RealClock returns wall-clock time.
type RealClock struct{}

// Now returns the current wall-clock time.
func (RealClock) Now() time.Time {
	return time.Now()
}

// TokenBucketLimiter owns per-key token buckets and their cleanup lifecycle.
type TokenBucketLimiter struct {
	mu         sync.Mutex
	closeOnce  sync.Once
	clock      Clock
	keyBy      []string
	maxBuckets int
	idleTTL    time.Duration
	buckets    map[string]*bucket
	closed     bool
	stop       chan struct{}
	done       chan struct{}
}

type bucket struct {
	capacity   float64
	refillRate float64
	tokens     float64
	lastRefill time.Time
	lastSeen   time.Time
}

// NewTokenBucketLimiter creates a limiter and starts its idle cleanup loop.
func NewTokenBucketLimiter(ctx context.Context, cfg config.LimiterConfig, clock Clock) *TokenBucketLimiter {
	if clock == nil {
		clock = RealClock{}
	}
	l := &TokenBucketLimiter{
		clock:      clock,
		keyBy:      append([]string(nil), cfg.KeyBy...),
		maxBuckets: cfg.MaxBuckets,
		idleTTL:    time.Duration(cfg.IdleTTL),
		buckets:    make(map[string]*bucket),
		stop:       make(chan struct{}),
		done:       make(chan struct{}),
	}
	go l.cleanupLoop(ctx)
	return l
}

// Allow consumes tokens for the request route when capacity is available.
func (l *TokenBucketLimiter) Allow(info policy.RequestInfo, route policy.RoutePolicy) Decision {
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.closed {
		return Decision{Allowed: false, Route: route.Name, Cost: route.Cost, Reason: "closed"}
	}
	key := l.key(info, route)
	b := l.buckets[key]
	now := l.clock.Now()
	if b == nil {
		l.cleanupLocked(now)
		if len(l.buckets) >= l.maxBuckets {
			return Decision{Allowed: false, Route: route.Name, Cost: route.Cost, Reason: "max_buckets"}
		}
		b = &bucket{
			capacity:   route.Capacity,
			refillRate: route.RefillRate,
			tokens:     route.Capacity,
			lastRefill: now,
			lastSeen:   now,
		}
		l.buckets[key] = b
	}
	b.lastSeen = now
	l.refillLocked(b, route, now)
	if b.tokens < route.Cost {
		return Decision{Allowed: false, Route: route.Name, Cost: route.Cost, TokensLeft: b.tokens, Reason: "tokens"}
	}
	b.tokens -= route.Cost
	return Decision{Allowed: true, Route: route.Name, Cost: route.Cost, TokensLeft: b.tokens}
}

// Close stops cleanup and releases all bucket references.
func (l *TokenBucketLimiter) Close() {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		l.buckets = make(map[string]*bucket)
		close(l.stop)
		l.mu.Unlock()
	})
	<-l.done
}

// BucketCount returns the current number of live buckets for tests and metrics.
func (l *TokenBucketLimiter) BucketCount() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.buckets)
}

func (l *TokenBucketLimiter) cleanupLoop(ctx context.Context) {
	defer close(l.done)
	interval := l.idleTTL / 2
	if interval <= 0 {
		interval = time.Second
	}
	timer := time.NewTimer(interval)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			l.CloseWithoutWait()
			return
		case <-l.stop:
			return
		case <-timer.C:
			l.mu.Lock()
			if !l.closed {
				l.cleanupLocked(l.clock.Now())
			}
			l.mu.Unlock()
			timer.Reset(interval)
		}
	}
}

func (l *TokenBucketLimiter) CloseWithoutWait() {
	l.closeOnce.Do(func() {
		l.mu.Lock()
		l.closed = true
		l.buckets = make(map[string]*bucket)
		close(l.stop)
		l.mu.Unlock()
	})
}

func (l *TokenBucketLimiter) refillLocked(b *bucket, route policy.RoutePolicy, now time.Time) {
	b.capacity = route.Capacity
	b.refillRate = route.RefillRate
	elapsed := now.Sub(b.lastRefill).Seconds()
	if elapsed < 0 {
		elapsed = 0
	}
	b.lastRefill = now
	b.tokens += elapsed * b.refillRate
	if b.tokens > b.capacity {
		b.tokens = b.capacity
	}
}

func (l *TokenBucketLimiter) cleanupLocked(now time.Time) {
	for key, b := range l.buckets {
		if now.Sub(b.lastSeen) > l.idleTTL {
			delete(l.buckets, key)
		}
	}
}

func (l *TokenBucketLimiter) key(info policy.RequestInfo, route policy.RoutePolicy) string {
	parts := make([]string, 0, len(l.keyBy))
	for _, item := range l.keyBy {
		switch item {
		case "client_ip":
			parts = append(parts, info.ClientIP)
		case "route":
			parts = append(parts, route.Name)
		case "path":
			parts = append(parts, info.Path)
		case "method":
			parts = append(parts, info.Method)
		default:
			if strings.HasPrefix(item, "header:") {
				parts = append(parts, info.Header.Get(strings.TrimPrefix(item, "header:")))
			}
		}
	}
	if len(parts) == 0 {
		return route.Name
	}
	return strings.Join(parts, "\x00")
}
