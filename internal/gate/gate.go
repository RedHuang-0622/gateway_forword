// Package gate limits active requests and controls waiting request lifecycle.
package gate

import (
	"context"
	"sync"
	"time"
)

// State describes the terminal or current state of a request ticket.
type State string

const (
	// Waiting means a request has not yet been granted or rejected.
	Waiting State = "WAITING"
	// Granted means a request may use an active slot.
	Granted State = "GRANTED"
	// Expired means a newer completed request superseded this waiting request.
	Expired State = "EXPIRED"
	// Timeout means the request waited longer than the configured timeout.
	Timeout State = "TIMEOUT"
	// Canceled means the waiting request context was canceled by the caller.
	Canceled State = "CANCELED"
	// QueueFull means the waiting queue had no capacity.
	QueueFull State = "QUEUE_FULL"
	// Closed means the gate is shutting down.
	Closed State = "CLOSED"
)

// Ticket is the lifecycle handle returned by Enter and passed to Leave.
type Ticket struct {
	Sequence int64
	State    State
	waiter   *waiter
}

// Rejected reports whether the ticket cannot proceed.
func (t Ticket) Rejected() bool {
	return t.State == Expired || t.State == Timeout || t.State == Canceled || t.State == QueueFull || t.State == Closed
}

// Gate controls request admission.
type Gate interface {
	Enter(ctx context.Context) Ticket
	Leave(ticket Ticket)
	Close()
}

// LifoGate grants newest waiters first and expires stale waiters.
type LifoGate struct {
	mu              sync.Mutex
	maxActive       int
	maxWaiting      int
	waitTimeout     time.Duration
	active          int
	nextSequence    int64
	latestCompleted int64
	waiters         []*waiter
	closed          bool
}

type waiter struct {
	sequence int64
	state    State
	ready    chan State
}

// NewLifoGate creates a request gate with bounded active and waiting counts.
func NewLifoGate(maxActive int, maxWaiting int, waitTimeout time.Duration) *LifoGate {
	return &LifoGate{
		maxActive:   maxActive,
		maxWaiting:  maxWaiting,
		waitTimeout: waitTimeout,
	}
}

// Enter waits for an active slot or returns a rejected ticket.
func (g *LifoGate) Enter(ctx context.Context) Ticket {
	w := &waiter{state: Waiting, ready: make(chan State, 1)}
	g.mu.Lock()
	g.nextSequence++
	w.sequence = g.nextSequence
	if g.closed {
		g.mu.Unlock()
		return Ticket{Sequence: w.sequence, State: Closed}
	}
	if g.active < g.maxActive && len(g.waiters) == 0 {
		g.active++
		g.mu.Unlock()
		return Ticket{Sequence: w.sequence, State: Granted}
	}
	if len(g.waiters) >= g.maxWaiting {
		g.mu.Unlock()
		return Ticket{Sequence: w.sequence, State: QueueFull}
	}
	g.waiters = append(g.waiters, w)
	g.mu.Unlock()

	timer := time.NewTimer(g.waitTimeout)
	defer timer.Stop()
	select {
	case state := <-w.ready:
		return Ticket{Sequence: w.sequence, State: state, waiter: w}
	case <-timer.C:
		return g.reject(w, Timeout)
	case <-ctx.Done():
		return g.reject(w, Canceled)
	}
}

// Leave releases an active slot for a granted ticket and wakes eligible waiters.
func (g *LifoGate) Leave(ticket Ticket) {
	if ticket.State != Granted {
		return
	}
	g.mu.Lock()
	if g.active > 0 {
		g.active--
	}
	if ticket.Sequence > g.latestCompleted {
		g.latestCompleted = ticket.Sequence
	}
	g.expireSupersededLocked()
	g.grantNewestLocked()
	g.mu.Unlock()
}

// Close rejects all waiters and prevents new admissions.
func (g *LifoGate) Close() {
	g.mu.Lock()
	if g.closed {
		g.mu.Unlock()
		return
	}
	g.closed = true
	waiters := g.waiters
	g.waiters = nil
	// Set state before notifying to prevent reject() from returning Waiting.
	for _, w := range waiters {
		w.state = Closed
	}
	g.mu.Unlock()
	for _, w := range waiters {
		notify(w, Closed)
	}
}

func (g *LifoGate) reject(w *waiter, state State) Ticket {
	g.mu.Lock()
	defer g.mu.Unlock()
	for i, candidate := range g.waiters {
		if candidate == w {
			g.waiters = append(g.waiters[:i], g.waiters[i+1:]...)
			w.state = state
			return Ticket{Sequence: w.sequence, State: state}
		}
	}
	// Waiter was already removed by another path (expireSupersededLocked, Close).
	// Return its resolved state; if still Waiting, treat as Canceled.
	if w.state == Waiting {
		return Ticket{Sequence: w.sequence, State: Canceled}
	}
	return Ticket{Sequence: w.sequence, State: w.state}
}

func (g *LifoGate) expireSupersededLocked() {
	kept := g.waiters[:0]
	var expired []*waiter
	for _, w := range g.waiters {
		if w.sequence < g.latestCompleted {
			w.state = Expired
			expired = append(expired, w)
			continue
		}
		kept = append(kept, w)
	}
	g.waiters = kept
	for _, w := range expired {
		notify(w, Expired)
	}
}

func (g *LifoGate) grantNewestLocked() {
	for !g.closed && g.active < g.maxActive && len(g.waiters) > 0 {
		idx := len(g.waiters) - 1
		w := g.waiters[idx]
		g.waiters = g.waiters[:idx]
		w.state = Granted
		g.active++
		notify(w, Granted)
	}
}

func notify(w *waiter, state State) {
	select {
	case w.ready <- state:
	default:
	}
}
