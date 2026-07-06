package metrics

import (
	"sync"
	"testing"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestCountersConcurrentIncrementAndSnapshot(t *testing.T) {
	counters := NewCounters()
	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			counters.Increment("requests", 1)
		}()
	}
	wg.Wait()
	snapshot := counters.Snapshot()
	if snapshot["requests"] != 16 {
		t.Fatalf("requests=%d", snapshot["requests"])
	}
	snapshot["requests"] = 0
	if counters.Snapshot()["requests"] != 16 {
		t.Fatal("snapshot should be a copy")
	}
}

func TestLatencyTrackerRecordsAndComputesPercentiles(t *testing.T) {
	lt := NewLatencyTracker()
	for i := 0; i < 1000; i++ {
		lt.Record(float64(i) / 1000.0) // 0.000s to 0.999s
	}
	snap := lt.Snapshot()
	if snap.P50 < 0.45 || snap.P50 > 0.55 {
		t.Fatalf("p50=%f (expected ~0.5)", snap.P50)
	}
	if snap.P95 < 0.90 || snap.P95 > 0.99 {
		t.Fatalf("p95=%f (expected ~0.95)", snap.P95)
	}
	if snap.P99 < 0.94 || snap.P99 > 1.0 {
		t.Fatalf("p99=%f (expected ~0.99)", snap.P99)
	}
}

func TestLatencyTrackerConcurrentRecordings_NoDataRace(t *testing.T) {
	lt := NewLatencyTracker()
	var wg sync.WaitGroup
	for i := 0; i < 50; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 40; j++ {
				lt.Record(0.1)
			}
		}()
	}
	wg.Wait()
	snap := lt.Snapshot()
	// 50*40 = 2000 records => at least two auto-compute cycles
	if snap.P50 <= 0 {
		t.Fatalf("expected non-zero p50, got %f", snap.P50)
	}
}

func TestLatencyTrackerReset(t *testing.T) {
	lt := NewLatencyTracker()
	for i := 0; i < 1000; i++ {
		lt.Record(float64(i) / 1000.0)
	}
	snap := lt.Snapshot()
	if snap.P50 == 0 {
		t.Fatal("expected non-zero p50 before reset")
	}
	lt.Reset()
	snap = lt.Snapshot()
	if snap.P50 != 0 || snap.P95 != 0 || snap.P99 != 0 {
		t.Fatal("expected zero percentiles after reset")
	}
}

func TestLatencyTrackerSnapshotIsolated(t *testing.T) {
	lt := NewLatencyTracker()
	for i := 0; i < 1000; i++ {
		lt.Record(float64(i) / 1000.0)
	}
	snap1 := lt.Snapshot()
	// Second batch of 1000 records replaces the internal percentiles.
	for i := 0; i < 1000; i++ {
		lt.Record(2.0)
	}
	snap2 := lt.Snapshot()
	// snap1 must still hold the original values (not mutated by later records).
	if snap1.P50 < 0.45 || snap1.P50 > 0.55 {
		t.Fatalf("snap1 p50=%f (expected ~0.5, should be isolated)", snap1.P50)
	}
	if snap2.P50 < 1.9 {
		t.Fatalf("snap2 p50=%f (expected ~2.0 after second batch)", snap2.P50)
	}
}

func TestLatencyTrackerEmptySnapshot(t *testing.T) {
	lt := NewLatencyTracker()
	snap := lt.Snapshot()
	if snap.P50 != 0 || snap.P95 != 0 || snap.P99 != 0 {
		t.Fatal("expected zero values for empty tracker")
	}
	lt.Reset()
	snap = lt.Snapshot()
	if snap.P50 != 0 || snap.P95 != 0 || snap.P99 != 0 {
		t.Fatal("expected zero values after reset of empty tracker")
	}
}
