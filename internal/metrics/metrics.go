// Package metrics provides small concurrency-safe counters and latency tracking.
package metrics

import (
	"sort"
	"sync"
)

// Counters stores named integer counters protected by a mutex.
type Counters struct {
	mu     sync.Mutex
	values map[string]int64
}

// NewCounters creates an empty counter registry.
func NewCounters() *Counters {
	return &Counters{values: make(map[string]int64)}
}

// Increment adds delta to a named counter and returns the new value.
func (c *Counters) Increment(name string, delta int64) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	next := c.values[name] + delta
	c.values[name] = next
	return next
}

// Snapshot returns a copy of all current counter values.
func (c *Counters) Snapshot() map[string]int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	out := make(map[string]int64, len(c.values))
	for key, value := range c.values {
		out[key] = value
	}
	return out
}

// LatencySnapshot is a point-in-time copy of computed percentile values.
type LatencySnapshot struct {
	P50 float64
	P95 float64
	P99 float64
}

// LatencyTracker records request latencies and periodically computes p50/p95/p99.
type LatencyTracker struct {
	mu  sync.Mutex
	buf []float64
	P50 float64
	P95 float64
	P99 float64
}

// NewLatencyTracker creates a LatencyTracker ready for use.
func NewLatencyTracker() *LatencyTracker {
	return &LatencyTracker{}
}

// Record adds a latency observation (seconds). Every 1000 observations it
// automatically computes p50/p95/p99 percentiles and resets the buffer.
func (lt *LatencyTracker) Record(seconds float64) {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	lt.buf = append(lt.buf, seconds)
	if len(lt.buf) >= 1000 {
		lt.compute()
	}
}

// compute sorts the buffer and calculates percentiles, then clears the buffer.
// Must be called with lt.mu held.
func (lt *LatencyTracker) compute() {
	sorted := make([]float64, len(lt.buf))
	copy(sorted, lt.buf)
	sort.Float64s(sorted)
	lt.P50 = percentile(sorted, 50)
	lt.P95 = percentile(sorted, 95)
	lt.P99 = percentile(sorted, 99)
	lt.buf = lt.buf[:0]
}

// percentile returns the p-th percentile from a sorted slice.
func percentile(sorted []float64, pct int) float64 {
	n := len(sorted)
	if n == 0 {
		return 0
	}
	// rank = ceil(pct/100 * n) converted to a 0-based index.
	rank := (pct*n + 99) / 100
	if rank > 0 {
		rank--
	}
	if rank >= n {
		rank = n - 1
	}
	return sorted[rank]
}

// Reset clears all buffered latencies and zeros the computed percentiles.
func (lt *LatencyTracker) Reset() {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	lt.buf = lt.buf[:0]
	lt.P50 = 0
	lt.P95 = 0
	lt.P99 = 0
}

// Snapshot returns the latest computed percentile values without locking
// the caller into a multi-step read-then-compute sequence.
func (lt *LatencyTracker) Snapshot() LatencySnapshot {
	lt.mu.Lock()
	defer lt.mu.Unlock()
	return LatencySnapshot{
		P50: lt.P50,
		P95: lt.P95,
		P99: lt.P99,
	}
}
