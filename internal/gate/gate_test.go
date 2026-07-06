package gate

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"go.uber.org/goleak"
)

func TestMain(m *testing.M) {
	goleak.VerifyTestMain(m)
}

func TestLifoGateGrantQueueFullTimeoutAndClose(t *testing.T) {
	g := NewLifoGate(1, 1, 20*time.Millisecond)
	first := g.Enter(context.Background())
	if first.State != Granted {
		t.Fatalf("first=%s", first.State)
	}
	result := make(chan Ticket, 1)
	go func() { result <- g.Enter(context.Background()) }()
	time.Sleep(5 * time.Millisecond)
	full := g.Enter(context.Background())
	if full.State != QueueFull {
		t.Fatalf("full=%s", full.State)
	}
	got := <-result
	if got.State != Timeout {
		t.Fatalf("waiter=%s", got.State)
	}
	g.Leave(first)
	g.Close()
	closed := g.Enter(context.Background())
	if closed.State != Closed {
		t.Fatalf("closed=%s", closed.State)
	}
}

func TestLifoGateNewestFirstAndSuperseded(t *testing.T) {
	g := NewLifoGate(1, 8, time.Second)
	first := g.Enter(context.Background())
	if first.State != Granted {
		t.Fatal(first.State)
	}
	results := make(chan Ticket, 2)
	go func() { results <- g.Enter(context.Background()) }()
	time.Sleep(5 * time.Millisecond)
	go func() { results <- g.Enter(context.Background()) }()
	time.Sleep(5 * time.Millisecond)
	g.Leave(first)
	second := <-results
	if second.State != Granted {
		t.Fatalf("newest should be granted, got %s", second.State)
	}
	g.Leave(second)
	third := <-results
	if third.State != Expired {
		t.Fatalf("older waiter should expire, got %s", third.State)
	}
}

func TestLifoGateCanceledContextReturnsCanceled(t *testing.T) {
	g := NewLifoGate(1, 1, time.Second)
	first := g.Enter(context.Background())
	if first.State != Granted {
		t.Fatal(first.State)
	}
	ctx, cancel := context.WithCancel(context.Background())
	result := make(chan Ticket, 1)
	go func() { result <- g.Enter(ctx) }()
	time.Sleep(5 * time.Millisecond)
	cancel()
	got := <-result
	if got.State != Canceled {
		t.Fatalf("waiter=%s", got.State)
	}
	g.Leave(first)
}

func TestLifoGateConcurrentEnterLeaveNoDataRace(t *testing.T) {
	g := NewLifoGate(4, 32, 5*time.Second)
	var wg sync.WaitGroup
	// 16 goroutines enter and leave concurrently.
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				ticket := g.Enter(context.Background())
				if !ticket.Rejected() {
					time.Sleep(time.Microsecond)
					g.Leave(ticket)
				}
			}
		}()
	}
	wg.Wait()
}

// testActiveCount returns the number of currently active (granted) slots safely.
func (g *LifoGate) testActiveCount() int {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.active
}

func TestLifoGateConcurrentInvariants(t *testing.T) {
	const maxActive = 4
	const maxWaiting = 32
	g := NewLifoGate(maxActive, maxWaiting, 5*time.Second)

	var (
		totalEnter       atomic.Int64
		granted          atomic.Int64
		expired          atomic.Int64
		timeout          atomic.Int64
		canceled         atomic.Int64
		queueFull        atomic.Int64
		closedState      atomic.Int64
		inFlight         atomic.Int64
		maxActiveObserved atomic.Int64
	)

	ctx := context.Background()
	var stop atomic.Bool

	// Probe goroutine periodically reads the Gate's internal active count and
	// records the maximum observed value.
	go func() {
		for !stop.Load() {
			cur := int64(g.testActiveCount())
			for {
				old := maxActiveObserved.Load()
				if cur <= old || maxActiveObserved.CompareAndSwap(old, cur) {
					break
				}
			}
		}
	}()

	var wg sync.WaitGroup
	for i := 0; i < 32; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for !stop.Load() {
				totalEnter.Add(1)
				ticket := g.Enter(ctx)
				switch ticket.State {
				case Granted:
					inFlight.Add(1)
					time.Sleep(time.Microsecond)
					g.Leave(ticket)
					inFlight.Add(-1)
					granted.Add(1)
				case Expired:
					expired.Add(1)
				case Timeout:
					timeout.Add(1)
				case Canceled:
					canceled.Add(1)
				case QueueFull:
					queueFull.Add(1)
				case Closed:
					closedState.Add(1)
				}
			}
		}()
	}

	// Let concurrent activity run for long enough to exercise interleavings.
	time.Sleep(50 * time.Millisecond)

	// Close the gate — stops new admissions and rejects all queued waiters.
	g.Close()
	// Signal all worker goroutines to exit.
	stop.Store(true)
	wg.Wait()

	// Invariant: all granted tickets must have had Leave called.
	if remain := inFlight.Load(); remain != 0 {
		t.Errorf("in-flight tickets remain after close and drain: %d", remain)
	}

	// Invariant: the Gate's active count must never exceed maxActive.
	if mo := maxActiveObserved.Load(); mo > int64(maxActive) {
		t.Errorf("max observed active=%d exceeds maxActive=%d", mo, maxActive)
	}

	// Invariant: every Enter call produces exactly one ticket state.
	sum := granted.Load() + expired.Load() + timeout.Load() + canceled.Load() + queueFull.Load() + closedState.Load()
	if sum != totalEnter.Load() {
		t.Errorf("ticket state total=%d does not match Enter calls=%d", sum, totalEnter.Load())
	}

	t.Logf("enter=%d granted=%d expired=%d timeout=%d canceled=%d queueFull=%d closed=%d maxActive=%d",
		totalEnter.Load(), granted.Load(), expired.Load(), timeout.Load(), canceled.Load(), queueFull.Load(), closedState.Load(), maxActiveObserved.Load())
}

func TestLifoGateCloseWhileWaitersBlocked(t *testing.T) {
	g := NewLifoGate(1, 8, 5*time.Second)
	first := g.Enter(context.Background())
	if first.State != Granted {
		t.Fatal(first.State)
	}
	// Start 8 waiters that will queue.
	results := make(chan Ticket, 8)
	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			results <- g.Enter(context.Background())
		}()
	}
	time.Sleep(10 * time.Millisecond)
	// Close while waiters are queued.
	g.Close()
	wg.Wait()
	close(results)
	closedCount := 0
	for ticket := range results {
		if ticket.State == Closed {
			closedCount++
		}
	}
	if closedCount != 8 {
		t.Fatalf("expected 8 Closed, got %d", closedCount)
	}
	g.Leave(first)
}
