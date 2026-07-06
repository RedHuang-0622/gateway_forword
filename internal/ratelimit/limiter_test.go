package ratelimit

import (
	"context"
	"strconv"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go-http-forward/internal/config"
	"go-http-forward/internal/policy"
	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func (f *fakeClock) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.now
}

func (f *fakeClock) Add(d time.Duration) {
	f.mu.Lock()
	f.now = f.now.Add(d)
	f.mu.Unlock()
}

func TestTokenBucketAllowRefillAndClose(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{now: time.Unix(0, 0)}
	limiter := NewTokenBucketLimiter(ctx, config.LimiterConfig{
		MaxBuckets: 4,
		IdleTTL:    config.Duration(time.Minute),
		KeyBy:      []string{"client_ip", "route"},
	}, clock)
	defer limiter.Close()
	info := policy.RequestInfo{ClientIP: "127.0.0.1", Path: "/x", Method: "GET"}
	route := policy.RoutePolicy{Name: "r", Cost: 1, Capacity: 1, RefillRate: 1}
	if !limiter.Allow(info, route).Allowed {
		t.Fatal("first request should pass")
	}
	if limiter.Allow(info, route).Allowed {
		t.Fatal("second request should be limited")
	}
	clock.Add(time.Second)
	if !limiter.Allow(info, route).Allowed {
		t.Fatal("request should pass after refill")
	}
	limiter.Close()
	if limiter.Allow(info, route).Allowed {
		t.Fatal("closed limiter should reject")
	}
}

func TestTokenBucketMaxBucketsAndCleanup(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{now: time.Unix(0, 0)}
	limiter := NewTokenBucketLimiter(ctx, config.LimiterConfig{
		MaxBuckets: 1,
		IdleTTL:    config.Duration(time.Second),
		KeyBy:      []string{"client_ip"},
	}, clock)
	defer limiter.Close()
	route := policy.RoutePolicy{Name: "r", Cost: 1, Capacity: 1, RefillRate: 0}
	if !limiter.Allow(policy.RequestInfo{ClientIP: "a"}, route).Allowed {
		t.Fatal("first bucket should pass")
	}
	if limiter.Allow(policy.RequestInfo{ClientIP: "b"}, route).Allowed {
		t.Fatal("second bucket should exceed max")
	}
	clock.Add(2 * time.Second)
	if !limiter.Allow(policy.RequestInfo{ClientIP: "b"}, route).Allowed {
		t.Fatal("stale bucket should be cleaned")
	}
}

func TestTokenBucketConcurrent(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	limiter := NewTokenBucketLimiter(ctx, config.LimiterConfig{
		MaxBuckets: 32,
		IdleTTL:    config.Duration(time.Minute),
		KeyBy:      []string{"client_ip", "route"},
	}, RealClock{})
	defer limiter.Close()
	route := policy.RoutePolicy{Name: "r", Cost: 1, Capacity: 1000, RefillRate: 0}
	var wg sync.WaitGroup
	var allowed atomic.Int64
	var denied atomic.Int64
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func(idx int) {
			defer wg.Done()
			// Different keys per goroutine to exercise bucket creation.
			ip := "10.0.0." + strconv.Itoa(idx)
			for k := 0; k < 10; k++ {
				info := policy.RequestInfo{ClientIP: ip, Path: "/x", Method: "GET"}
				if limiter.Allow(info, route).Allowed {
					allowed.Add(1)
				} else {
					denied.Add(1)
				}
			}
		}(i)
	}
	wg.Wait()
	t.Logf("allowed=%d denied=%d", allowed.Load(), denied.Load())
}

func TestTokenBucketCloseRace(t *testing.T) {
	for i := 0; i < 10; i++ {
		ctx, cancel := context.WithCancel(context.Background())
		limiter := NewTokenBucketLimiter(ctx, config.LimiterConfig{
			MaxBuckets: 64,
			IdleTTL:    config.Duration(time.Second),
			KeyBy:      []string{"client_ip"},
		}, RealClock{})
		route := policy.RoutePolicy{Name: "r", Cost: 1, Capacity: 100, RefillRate: 10}

		var wg sync.WaitGroup
		// Send requests continuously from multiple goroutines.
		for g := 0; g < 4; g++ {
			wg.Add(1)
			go func() {
				defer wg.Done()
				for k := 0; k < 20; k++ {
					_ = limiter.Allow(policy.RequestInfo{ClientIP: "127.0.0.1"}, route)
					time.Sleep(time.Microsecond)
				}
			}()
		}
		// Cancel context to trigger CloseWithoutWait via cleanupLoop.
		time.Sleep(2 * time.Millisecond)
		cancel()
		// Also call Close from another goroutine to race with cleanupLoop.
		go limiter.Close()
		wg.Wait()
		limiter.Close()
	}
}

func TestTokenBucketCapacityInvariant(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{now: time.Unix(0, 0)}
	limiter := NewTokenBucketLimiter(ctx, config.LimiterConfig{
		MaxBuckets: 16,
		IdleTTL:    config.Duration(time.Minute),
		KeyBy:      []string{"client_ip"},
	}, clock)
	defer limiter.Close()

	// capacity=10, refill_rate=1/s -- clock is frozen so no refill occurs.
	route := policy.RoutePolicy{Name: "r", Cost: 1, Capacity: 10, RefillRate: 1}

	var allowed, denied atomic.Int64
	var wg sync.WaitGroup
	for i := 0; i < 100; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			info := policy.RequestInfo{ClientIP: "10.0.0.1"}
			if limiter.Allow(info, route).Allowed {
				allowed.Add(1)
			} else {
				denied.Add(1)
			}
		}()
	}
	wg.Wait()

	// With a frozen clock, refill adds zero; exactly 10 out of 100 should pass.
	if a := allowed.Load(); a != 10 {
		t.Errorf("allowed=%d, want exactly 10 (capacity) -- denied=%d", a, denied.Load())
	}
}

func TestTokenBucketMultipleKeysIndependence(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	clock := &fakeClock{now: time.Unix(0, 0)}
	limiter := NewTokenBucketLimiter(ctx, config.LimiterConfig{
		MaxBuckets: 16,
		IdleTTL:    config.Duration(time.Minute),
		KeyBy:      []string{"client_ip"},
	}, clock)
	defer limiter.Close()

	// Three distinct client IPs share the same route; each bucket holds 5 tokens.
	route := policy.RoutePolicy{Name: "r", Cost: 1, Capacity: 5, RefillRate: 0}

	type keyCounters struct {
		allowed atomic.Int64
		denied  atomic.Int64
	}
	var results [3]keyCounters

	var wg sync.WaitGroup
	for keyIdx := 0; keyIdx < 3; keyIdx++ {
		ip := "10.0.0." + strconv.Itoa(keyIdx+1)
		for j := 0; j < 10; j++ {
			wg.Add(1)
			k := keyIdx
			clientIP := ip
			go func() {
				defer wg.Done()
				info := policy.RequestInfo{ClientIP: clientIP}
				if limiter.Allow(info, route).Allowed {
					results[k].allowed.Add(1)
				} else {
					results[k].denied.Add(1)
				}
			}()
		}
	}
	wg.Wait()

	for i := 0; i < 3; i++ {
		a := results[i].allowed.Load()
		if a != 5 {
			t.Errorf("key %d (client_ip 10.0.0.%d): allowed=%d, want 5 (denied=%d)",
				i, i+1, a, results[i].denied.Load())
		}
	}
}
